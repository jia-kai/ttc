#pragma once
#include <algorithm>
#include <cassert>
#include <cstdint>
#include <string>
#include <vector>

struct transcribe_session;

namespace stt {
// The pinned offline runner builds and executes the step graph synchronously
// on the calling thread. Bound only for the duration of one transcribe_run.
struct HybridStep {
    transcribe_session *decoder = nullptr;
    std::string draft;
};
inline thread_local HybridStep hybrid;

using Tokens = std::vector<int32_t>;
inline constexpr int maxDraft = 96;

// Each row predicts the token at the corresponding draft position. The extra
// row predicts the next token if the entire draft matches. Keep the prediction
// at the first mismatch, never later rows conditioned on rejected tokens.
inline size_t matchingPrefix(const Tokens &draft, const Tokens &predictions, int32_t eos) {
    assert(predictions.size() == draft.size() + 1);
    size_t i = 0;
    while (i < draft.size() && predictions[i] == draft[i] && predictions[i] != eos)
        ++i;
    return i;
}

// Build another *proposal*, not output. Stale rows often predict the right
// substitutions farther along in the sentence. Repair those in parallel with
// the first mismatch, then score every proposed token in its new context.
// Qwen's GPT-2 vocabulary spells a leading space as Ġ.
template<class Vocabulary>
Tokens repairDraft(const Vocabulary &vocab, const Tokens &draft, const Tokens &predictions,
                   size_t first, int32_t eos) {
    auto punctuation = [](const std::string &piece) {
        return piece == "Ġ\"" || (!piece.empty() && piece.find_first_not_of(".,!?;:\"") == std::string::npos);
    };
    Tokens inputs;
    for (size_t i = first; i < draft.size() && predictions[i] != eos; ++i) {
        const auto id = predictions[i];
        inputs.push_back(id);
        if (id == draft[i])
            continue;
        const auto &piece = vocab.token(id);
        const auto &old = vocab.token(draft[i]);
        // Skip an extra word or a short false start. Only use a longer jump
        // for a substantial first correction, not a common subword or comma.
        const size_t ahead = i == first && piece.size() > 5 && !punctuation(piece) ? 6 : 1;
        const auto end = draft.begin() + std::min(draft.size(), i + 1 + ahead);
        const auto found = std::find(draft.begin() + i + 1, end, id);
        if (found != end) {
            i = found - draft.begin();
        } else if (punctuation(piece) && !punctuation(old)) {
            // Insert punctuation without losing the following word.
            int joined = piece == "Ġ\"" && old.rfind("Ġ", 0) == 0 ? vocab.find(old.substr(2)) : -1;
            inputs.push_back(joined >= 0 ? joined : draft[i]);
        } else if ((old == "." || old == "?") && (piece == "," || piece == ";" || piece == ":") &&
                   i + 1 < draft.size()) {
            // A sentence boundary became a clause. Try a lowercase continuation.
            auto word = vocab.token(draft[i + 1]);
            if (word.size() > 3 && word.rfind("Ġ", 0) == 0 && word[2] >= 'A' && word[2] <= 'Z') {
                word[2] += 'a' - 'A';
                if (int token = vocab.find(word); token >= 0) {
                    inputs.push_back(token);
                    ++i;
                }
            }
        }
    }
    return inputs;
}

// One state per utterance. The last committed token is still an input for the
// next evaluation, so it has no reusable KV row yet.
struct DraftState {
    int prompt, budget, eos;
    Tokens draft, output;
    bool repeating = false;

    int past() const { return prompt + int(output.size()) - 1; }

    template<class Vocabulary, class Stop>
    Tokens advance(const Vocabulary &vocab, const Tokens &predictions, int retry, Stop stop) {
        const auto matched = matchingPrefix(draft, predictions, eos);
        for (size_t i = 0; i <= matched; ++i) {
            output.push_back(predictions[i]);
            if (output.back() == eos)
                return {};
            if (stop(output)) {
                repeating = true;
                return {};
            }
        }
        // On Iris Xe a batch costs several CPU steps. Avoid short tails and
        // repeated stalls, and always leave space for the bonus prediction.
        const int remaining = std::min(maxDraft + 1, budget) - int(output.size());
        if (matched == draft.size() || retry >= 3 || remaining < 6 || (retry >= 2 && !matched))
            return {};
        auto inputs = repairDraft(vocab, draft, predictions, matched, eos);
        if (int(inputs.size()) > remaining)
            inputs.resize(remaining);
        if (inputs.size() < 6 || (retry && !matched && inputs.size() < 14))
            return {};
        draft.assign(inputs.begin() + 1, inputs.end());
        return inputs;
    }
};
} // namespace stt
