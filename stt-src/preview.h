#pragma once

#include "qwen_step.h"
#include <QStringList>
#include <algorithm>
#include <cmath>
#include <numeric>
#include <span>

namespace stt {
inline constexpr int previewWindow = 8 * 16000;

inline int previewIntervalMs(qsizetype samples) {
    return samples > 4 * 16000 ? 900 : 500;
}

inline float rms(std::span<const float> audio) {
    return std::sqrt(std::inner_product(audio.begin(), audio.end(), audio.begin(), 0.f) / audio.size());
}

inline bool previewEligible(std::span<const float> audio) {
    return audio.size() >= 16000 / 5 && rms(audio) >= 0.001f;
}

// Only for proposing tokens. Neither the overlay nor the final transcript is
// assembled from fragments. Keep the original spelling for Qwen's tokenizer.
inline void extendDraft(QString &draft, const QString &preview, bool fromStart) {
    if (preview.isEmpty())
        return;
    if (fromStart) {
        draft = preview;
        return;
    }
    if (draft.isEmpty())
        return;
    const auto left = draft.split(' ');
    // Beyond this point even one token per word fills the verification budget.
    if (left.size() >= maxDraft)
        return;
    const auto right = preview.split(' ');
    auto key = [](const QString &word) {
        QString result;
        for (auto c : word)
            if (c.isLetterOrNumber())
                result += c.toCaseFolded();
        return result;
    };
    // Consecutive eight-second windows normally overlap by about seven
    // seconds. Find the longest common run near the seam and splice halfway
    // through it to avoid the less reliable words at either window edge.
    constexpr int window = 40;
    const int n = std::min<qsizetype>(right.size(), window);
    QStringList keys;
    for (int j = 0; j < n; ++j)
        keys += key(right[j]);
    int run[window + 1]{}, best = 1, cut = 0, start = 0;
    for (int i = std::max(0, int(left.size()) - window); i < left.size(); ++i) {
        const auto word = key(left[i]);
        for (int j = n; j > 0; --j) {
            run[j] = !word.isEmpty() && word == keys[j - 1] ? run[j - 1] + 1 : 0;
            if (run[j] > best) {
                best = run[j];
                cut = i + 1 - (best + 1) / 2;
                start = j - (best + 1) / 2;
            }
        }
    }
    if (best >= 2)
        draft = (left.first(cut) + right.sliced(start)).join(' ');
}
} // namespace stt
