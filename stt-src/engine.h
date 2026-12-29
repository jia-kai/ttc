#pragma once

#include <QString>
#include <memory>
#include <span>
#include <string_view>
#include <parakeet.h>
#include <transcribe.h>
#include <whisper.h>

namespace stt {
class Engine {
public:
    Engine(std::string_view backend, const char *parakeetPath, const char *finalPath,
           std::string_view device, int threads, bool fullContext);
    enum class Pass { Preview, Final };
    bool separateFinal() const { return whisper || qwen; }
    bool hybridQwen() const { return decoder != nullptr; }
    // Mono PCM at 16 kHz, normalized to [-1, 1]. One caller per model at a time.
    QString recognize(std::span<const float> pcm, Pass pass, const QString &prefix = {});

private:
    int finalThreads;
    bool fullContext;
    std::unique_ptr<parakeet_context, decltype(&parakeet_free)> parakeet{nullptr, parakeet_free};
    std::unique_ptr<whisper_context, decltype(&whisper_free)> whisper{nullptr, whisper_free};
    using Session = std::unique_ptr<transcribe_session, decltype(&transcribe_close)>;
    Session qwen{nullptr, transcribe_close};
    Session decoder{nullptr, transcribe_close};
};
} // namespace stt
