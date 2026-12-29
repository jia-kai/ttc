#include "engine.h"
#include "preview.h"
#include <QElapsedTimer>
#include <QFile>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <algorithm>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <stdexcept>
#include <vector>

// Replay ideal timer ticks, reserving 600 ms for the last worker to finish.
// Unlike a live microphone this gives identical cut points under load. Skip
// superseded full-prefix previews unless the latest recognition is empty.
static QString propose(stt::Engine &engine, std::span<const float> pcm) {
    constexpr int rate = 16000;
    const int last = int(pcm.size()) - 600 * rate / 1000;
    QString draft;
    std::vector<int> cuts;
    int interval = rate / 2;
    for (int end = interval; end <= last; end += interval) {
        const int start = std::max(0, end - stt::previewWindow);
        if (stt::previewEligible(pcm.subspan(start, end - start))) {
            cuts.push_back(end);
            interval = stt::previewIntervalMs(end - start) * rate / 1000;
        }
    }
    const auto rolling = std::upper_bound(cuts.begin(), cuts.end(), stt::previewWindow);
    for (auto it = rolling; it != cuts.begin() && draft.isEmpty();) {
        --it;
        draft = engine.recognize(pcm.first(*it), stt::Engine::Pass::Preview);
    }
    for (auto it = rolling; it != cuts.end(); ++it) {
        const auto window = pcm.first(*it).last(stt::previewWindow);
        const auto text = engine.recognize(window, stt::Engine::Pass::Preview);
        stt::extendDraft(draft, text, false);
    }
    return draft;
}

int main(int argc, char **argv) try {
    const int runs = argc >= 5 ? QString::fromLocal8Bit(argv[3]).toInt() : 0;
    if (runs <= 0)
        throw std::invalid_argument("Usage: draft_bench PARAKEET QWEN RUNS FILE.pcm ...");
    stt::Engine engine("qwen", argv[1], argv[2], "hybrid", 0, false);
    for (int i = 4; i < argc; ++i) {
        QFile file(QString::fromLocal8Bit(argv[i]));
        if (!file.open(QIODevice::ReadOnly))
            throw std::runtime_error(file.errorString().toStdString());
        const auto data = file.readAll();
        if (file.error() != QFileDevice::NoError || data.size() % sizeof(float) || data.size() < 320 * 4 ||
            data.size() > 60 * 16000 * 4)
            throw std::runtime_error("Expected 20 ms to 60 s of mono 16 kHz float32 PCM");
        std::vector<float> audio(data.size() / sizeof(float));
        std::memcpy(audio.data(), data.data(), data.size());
        if (!std::ranges::all_of(audio, [](float v) { return std::abs(v) <= 1; }))
            throw std::runtime_error("Expected normalized samples");
        auto draft = propose(engine, audio);
        QJsonArray timings;
        QString text;
        for (int run = 0; run < runs; ++run) {
            QElapsedTimer timer;
            timer.start();
            const auto result = engine.recognize(audio, stt::Engine::Pass::Final, draft);
            timings.append(timer.elapsed());
            if (run && result != text)
                throw std::runtime_error("Transcript changed between passes: " + file.fileName().toStdString());
            text = result;
        }
        const QJsonObject record{{"file", file.fileName()}, {"ms", timings}, {"text", text}, {"draft", draft}};
        std::puts(QJsonDocument(record).toJson(QJsonDocument::Compact).constData());
    }
} catch (const std::exception &e) {
    std::fprintf(stderr, "draft_bench: %s\n", e.what());
    return 1;
}
