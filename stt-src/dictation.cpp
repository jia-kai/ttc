#include "dictation.h"
#include <QMediaDevices>
#include <QPointer>
#include <QtConcurrentRun>
#include <algorithm>
#include <cmath>
#include <cstring>
#include <numeric>
#include <utility>

namespace stt {
namespace {
constexpr int rate = PARAKEET_SAMPLE_RATE;

float rms(std::span<const float> audio) {
    return std::sqrt(std::inner_product(audio.begin(), audio.end(), audio.begin(), 0.f) / audio.size());
}

} // namespace

// ggml's scheduler diagnostics format tensor sizes in a shared static buffer.
Dictation::Dictation(Engine &engine)
    : engine(engine), parallelFinal(engine.separateFinal() && !qEnvironmentVariableIsSet("GGML_SCHED_DEBUG")) {
    desktop.initialize();
    connect(&desktop, &Desktop::startRequested, this, &Dictation::begin);
    connect(&desktop, &Desktop::stopRequested, this, [this] { stop(false); });
    connect(&desktop, &Desktop::stopReleased, this, [this] {
        enterDown = false;
        if (state == State::AwaitRelease)
            complete(Engine::Pass::Final);
    });
    connect(&desktop, &Desktop::cancelRequested, this, [this] { stop(true); });
    connect(&preview, &QTimer::timeout, this, &Dictation::schedule);
    connect(&previewWorker, &QFutureWatcher<QString>::finished, this, [this] { complete(Engine::Pass::Preview); });
    connect(&finalWorker, &QFutureWatcher<QString>::finished, this, [this] { complete(Engine::Pass::Final); });
    qInfo() << "Ready · Super+Q to dictate · Enter to paste · Esc to cancel";
}

Dictation::~Dictation() {
    if (state == State::Recording)
        stop(true);
    for (auto *worker : {&previewWorker, &finalWorker}) {
        try {
            worker->future().waitForFinished();
        } catch (...) {
            qCritical() << "Last inference failed during shutdown";
        }
    }
}

void Dictation::begin() {
    if (state != State::Idle) {
        qWarning() << "Still finishing the last dictation";
        return;
    }
    if (!desktop.begin()) {
        qWarning() << "No focused target or Enter/Esc already grabbed";
        return;
    }
    state = State::Recording;
    recording.clear();
    prefix.clear();
    QAudioFormat format;
    format.setSampleRate(rate);
    format.setChannelCount(1);
    format.setSampleFormat(QAudioFormat::Int16);
    auto device = QMediaDevices::defaultAudioInput();
    if (device.isNull() || !device.isFormatSupported(format)) {
        qCritical() << "No default microphone supporting 16 kHz mono S16";
        stop(true);
        return;
    }
    mic = std::make_unique<QAudioSource>(device, format);
    input = mic->start();
    if (!input || mic->error() != QtAudio::NoError) {
        qCritical() << "Cannot start microphone:" << mic->error();
        stop(true);
        return;
    }
    connect(input, &QIODevice::readyRead, this, &Dictation::readAudio);
    connect(mic.get(), &QAudioSource::stateChanged, this, [this, source = QPointer(mic.get())](QtAudio::State s) {
        if (source && s == QtAudio::StoppedState && state == State::Recording) {
            qCritical() << "Microphone stopped:" << mic->error();
            stop(true);
        }
    }, Qt::QueuedConnection);
    overlay.begin();
    preview.start(500);
    qInfo().noquote() << "Recording ·" << device.description();
}

void Dictation::readAudio() {
    if (!input)
        return;
    const auto bytes = input->readAll();
    if (bytes.size() < 2)
        return;
    const auto offset = recording.size();
    recording.resize(offset + bytes.size() / 2);
    auto samples = std::span(recording).subspan(offset);
    for (size_t i = 0; i < samples.size(); ++i) {
        qint16 sample;
        std::memcpy(&sample, bytes.constData() + 2 * i, sizeof sample);
        samples[i] = sample / 32768.f;
    }
    overlay.setLevel(rms(samples));
}

void Dictation::stop(bool cancel) {
    if (state == State::Recording) {
        latency.start();
        if (!cancel)
            readAudio();
        input = nullptr;
        mic.reset();
        preview.stop();
        desktop.end();
    }
    // A stale preview can outlive the final and even the start of another recording.
    if (previewState == Preview::Running)
        previewState = Preview::Discard;
    if (cancel) {
        recording.clear();
        returnToIdle();
        qInfo() << "Cancelled";
    } else {
        state = State::Finishing;
        enterDown = true;
        overlay.showTranscribing();
        qDebug() << "Captured" << recording.size() << "samples";
        schedule();
    }
}

void Dictation::returnToIdle() {
    overlay.hide();
    state = State::Idle;
}

void Dictation::schedule() {
    QVector<float> audio;
    if (state == State::Recording) {
        if (previewState != Preview::Idle)
            return;
        // Only previews starting at sample zero can propose a transcript prefix.
        audio = recording.last(std::min<qsizetype>(recording.size(), 8 * rate));
        previewFromStart = audio.size() == recording.size();
        if (audio.size() < rate / 5 || rms(audio) < 0.001f)
            return;
        preview.setInterval(audio.size() > 4 * rate ? 900 : 500);
        previewState = Preview::Running;
    } else if (state == State::Finishing) {
        if (!parallelFinal && previewState != Preview::Idle)
            return;
        audio = std::move(recording);
        // Fewer than two 10 ms feature frames cannot be normalized.
        if (audio.size() < rate / 50 || std::ranges::all_of(audio, [](float sample) { return sample == 0; })) {
            returnToIdle();
            qInfo() << "No speech recognized";
            return;
        }
        qDebug() << "Final decode:" << audio.size() << "samples";
    } else {
        return;
    }
    const auto pass = state == State::Finishing ? Engine::Pass::Final : Engine::Pass::Preview;
    auto &worker = pass == Engine::Pass::Final ? finalWorker : previewWorker;
    auto proposal = pass == Engine::Pass::Final ? std::move(prefix) : QString{};
    worker.setFuture(QtConcurrent::run([this, pass, audio = std::move(audio), proposal = std::move(proposal)] {
        try {
            return engine.recognize(audio, pass, proposal);
        } catch (const std::exception &e) {
            // QtConcurrent wraps std::exception, losing the engine diagnostic.
            qCritical().noquote() << e.what();
            throw;
        }
    }));
}

void Dictation::complete(Engine::Pass pass) {
    // Decode on key press, but the X11 grab must end before sending paste.
    if (pass == Engine::Pass::Final && enterDown) {
        state = State::AwaitRelease;
        return;
    }
    if (pass == Engine::Pass::Preview && std::exchange(previewState, Preview::Idle) == Preview::Discard) {
        if (!parallelFinal && state == State::Finishing)
            schedule();
        return;
    }
    QString text;
    try {
        text = (pass == Engine::Pass::Final ? finalWorker : previewWorker).result();
    } catch (...) {
        qCritical() << "Inference failed";
        if (pass == Engine::Pass::Final)
            returnToIdle();
        return;
    }
    if (pass == Engine::Pass::Preview) {
        if (previewFromStart)
            prefix = text;
        overlay.setTranscript(text);
        return;
    }
    returnToIdle();
    if (text.isEmpty())
        qInfo() << "No speech recognized";
    else if (desktop.paste("[dictated] " + text))
        qInfo() << "Paste requested ·" << text.size() << "characters ·" << latency.elapsed() << "ms after Enter";
    else
        qWarning() << "Paste skipped: check focus, modifiers and clipboard";
}
} // namespace stt
