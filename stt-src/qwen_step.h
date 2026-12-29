#pragma once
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

// Each causal prediction depends only on earlier draft tokens. Keep Qwen's
// prediction at the first disagreement (or EOS), never anything after it.
// A fully matched draft earns one more prediction from the last prefill row.
// Return the next input position, excluding that final unprocessed prediction.
inline int verifyDraft(int prompt, const std::vector<int32_t> &draft, std::vector<int32_t> &predictions,
                       int32_t bonus, int32_t eos) {
    for (size_t i = 0; i < draft.size(); ++i) {
        if (predictions[i] != draft[i] || predictions[i] == eos) {
            predictions.resize(i + 1);
            return prompt + static_cast<int>(i);
        }
    }
    predictions.push_back(bonus);
    return prompt + static_cast<int>(draft.size());
}
}
