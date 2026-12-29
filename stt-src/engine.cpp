#include "engine.h"
#include "qwen_step.h"

#include <QDebug>
#include <QElapsedTimer>
#include <QRegularExpression>
#include <QScopedValueRollback>
#include <algorithm>
#include <ggml-backend.h>
#include <limits>
#include <stdexcept>
#include <vector>

namespace stt {
static_assert(PARAKEET_SAMPLE_RATE == WHISPER_SAMPLE_RATE);

// Whisper subsamples by two after the mel transform. Reduce only the padding
// of single-window recordings: multi-window seeking assumes a full 30 s.
static constexpr int audioContext(size_t samples, int capacity) {
    constexpr size_t stride = 2 * WHISPER_HOP_LENGTH;
    constexpr size_t padding = 2 * WHISPER_SAMPLE_RATE / stride;
    const auto positions = (samples + stride - 1) / stride + padding;
    const auto aligned = std::max<size_t>(448, (positions + 63) / 64 * 64);
    return aligned < size_t(capacity) ? int(aligned) : 0; // 0 selects the model default
}
static_assert(audioContext(11 * WHISPER_SAMPLE_RATE, 1500) == 704);
static_assert(audioContext(30 * WHISPER_SAMPLE_RATE, 1500) == 0);

// Some short windows cause Whisper to repeat the last phrase. Never strip
// words: give the original audio to the full-context decoder to disambiguate.
static bool repeatedEnding(const QString &text) {
    static const QRegularExpression separators(QStringLiteral("\\W+"));
    const auto words = text.toCaseFolded().split(separators, Qt::SkipEmptyParts);
    for (qsizetype n = 3; n <= words.size() / 2; ++n) {
        if (std::equal(words.end() - n, words.end(), words.end() - 2 * n))
            return true;
    }
    return false;
}

Engine::Engine(std::string_view backend, const char *parakeetPath, const char *finalPath,
               std::string_view device, int threads, bool fullContext) : fullContext(fullContext) {
    if (device != "auto" && device != "cpu" && device != "vulkan" && device != "hybrid")
        throw std::invalid_argument("Unknown inference device");
    const bool isQwen = backend == "qwen";
    const bool cpuOnly = device == "cpu" || backend == "parakeet";
    if (cpuOnly)
        qputenv("GGML_DISABLE_VULKAN", "1"); // skip driver initialization in this process
    const auto gpu = cpuOnly ? nullptr : ggml_backend_dev_by_name("Vulkan0");
    if (!gpu && (device == "vulkan" || device == "hybrid"))
        throw std::runtime_error("No Vulkan device available; check vulkaninfo and the STT_VULKAN build option");
    const QString name = gpu ? QString::fromUtf8(ggml_backend_dev_description(gpu)) : QString();
    const bool iris = name.contains("Iris(R) Xe");
    const bool hybrid = isQwen && (device == "hybrid" || (device == "auto" && iris));
    const int cpuThreads = isQwen ? 4 : (backend == "whisper" ? 10 : 6);
    finalThreads = threads ? threads : (gpu && !hybrid ? 1 : cpuThreads);
    if (gpu)
        qInfo().noquote() << "Vulkan:" << name;
    qInfo() << "Final inference:" << (hybrid ? "Vulkan + CPU decoder" : gpu ? "Vulkan" : "CPU")
            << "· CPU threads:" << finalThreads;
    if (isQwen) {
        transcribe_log_set([](transcribe_log_level level, const char *message, void *) {
            if (level == TRANSCRIBE_LOG_LEVEL_WARN || level == TRANSCRIBE_LOG_LEVEL_ERROR)
                qWarning().noquote() << QString::fromUtf8(message).trimmed();
        }, nullptr);
    }
    const auto log = [](ggml_log_level level, const char *message, void *) {
        if (level == GGML_LOG_LEVEL_ERROR || level == GGML_LOG_LEVEL_WARN)
            qWarning().noquote() << QString::fromUtf8(message).trimmed();
    };
    QElapsedTimer timer;
    timer.start();
    if (parakeetPath) {
        parakeet_log_set(log, nullptr);
        auto params = parakeet_context_default_params();
        params.use_gpu = false;
        parakeet.reset(parakeet_init_from_file_with_params(parakeetPath, params));
        if (!parakeet)
            throw std::runtime_error("Cannot load Parakeet model");
        qInfo() << "Parakeet TDT v3 Q8 loaded in" << timer.elapsed() << "ms";
    }
    timer.restart();
    if (backend == "whisper") {
        whisper_log_set(log, nullptr);
        auto params = whisper_context_default_params();
        params.use_gpu = gpu != nullptr;
        whisper.reset(whisper_init_from_file_with_params(finalPath, params));
        if (!whisper)
            throw std::runtime_error("Cannot load Whisper model");
        qInfo() << "Whisper Large v3 Turbo Q5 loaded in" << timer.elapsed() << "ms";
    } else if (isQwen) {
        auto open = [&](transcribe_backend_request placement) {
            transcribe_model_load_params load;
            transcribe_model_load_params_init(&load);
            load.backend = placement;
            transcribe_session_params params;
            transcribe_session_params_init(&params);
            params.n_threads = finalThreads;
            params.kv_type = TRANSCRIBE_KV_TYPE_F16;
            transcribe_session *session = nullptr;
            const auto status = transcribe_open(finalPath, &load, &params, &session);
            if (status != TRANSCRIBE_OK)
                throw std::runtime_error(std::string("Cannot load Qwen: ") + transcribe_status_string(status));
            return Session(session, transcribe_close);
        };
        qwen = open(gpu ? TRANSCRIBE_BACKEND_VULKAN : TRANSCRIBE_BACKEND_CPU);
        if (hybrid)
            decoder = open(TRANSCRIBE_BACKEND_CPU);
        qInfo() << "Qwen3-ASR 0.6B Q8 loaded in" << timer.elapsed() << "ms";
    } else if (backend != "parakeet") {
        throw std::invalid_argument("Unknown dictation backend");
    }
    if (gpu) {
        // Trigger lazy Vulkan pipeline compilation before the first Enter.
        qInfo() << "Warming up Vulkan";
        recognize(std::vector<float>(2 * WHISPER_SAMPLE_RATE), Pass::Final);
    }
}

QString Engine::recognize(std::span<const float> pcm, Pass pass, const QString &prefix) {
    QElapsedTimer timer;
    timer.start();
    if (pcm.size() > std::numeric_limits<int>::max())
        throw std::length_error("Recording exceeds the inference API sample limit");
    QString text;
    if (pass == Pass::Final && qwen) {
        transcribe_run_params params;
        transcribe_run_params_init(&params);
        params.language = "en";
        QScopedValueRollback bind(hybrid, decoder ? HybridStep{decoder.get(), prefix.toStdString()} : HybridStep{});
        const auto status = transcribe_run(qwen.get(), pcm.data(), pcm.size(), &params);
        if (status != TRANSCRIBE_OK)
            throw std::runtime_error(std::string("Qwen inference failed: ") + transcribe_status_string(status));
        text = QString::fromUtf8(transcribe_full_text(qwen.get()));
    } else if (pass == Pass::Final && whisper) {
        auto params = whisper_full_default_params(WHISPER_SAMPLING_GREEDY);
        params.n_threads = finalThreads;
        if (!fullContext)
            params.audio_ctx = audioContext(pcm.size(), whisper_n_audio_ctx(whisper.get()));
        params.no_context = true;
        params.language = "en";
        params.print_progress = params.print_timestamps = params.print_realtime = false;
        params.suppress_nst = true;
        for (;;) {
            // A reduced window covers the entire clip. It needs no timestamp
            // tokens to locate a subsequent window or advance the seek offset.
            params.no_timestamps = params.audio_ctx != 0;
            if (whisper_full(whisper.get(), params, pcm.data(), pcm.size()) != 0)
                throw std::runtime_error("Whisper inference failed");
            for (int i = 0; i < whisper_full_n_segments(whisper.get()); ++i)
                text += QString::fromUtf8(whisper_full_get_segment_text(whisper.get(), i));
            if (!params.audio_ctx || !repeatedEnding(text))
                break;
            qDebug() << "Repeated ending; retrying with full Whisper context";
            params.audio_ctx = 0;
            text.clear();
        }
    } else {
        auto params = parakeet_full_default_params(PARAKEET_SAMPLING_GREEDY);
        params.n_threads = pass == Pass::Preview ? 6 : finalThreads;
        params.no_context = true;
        if (parakeet_full(parakeet.get(), params, pcm.data(), pcm.size()) != 0) {
            throw std::runtime_error("Parakeet inference failed");
        }
        for (int i = 0; i < parakeet_full_n_segments(parakeet.get()); ++i)
            text += QString::fromUtf8(parakeet_full_get_segment_text(parakeet.get(), i));
    }
    qDebug() << pcm.size() / 16 << "ms audio decoded in" << timer.elapsed() << "ms";
    return text.simplified();
}
} // namespace stt
