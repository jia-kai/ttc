#pragma once

#include "desktop.h"
#include "engine.h"
#include "overlay.h"
#include <QAudioSource>
#include <QFutureWatcher>

namespace stt {
class Dictation : public QObject {
public:
    explicit Dictation(Engine &engine);
    ~Dictation() override;

private:
    void begin();
    void readAudio();
    void stop(bool cancel);
    void returnToIdle();
    void schedule();
    void complete(Engine::Pass pass);

    Desktop desktop;
    Overlay overlay;
    Engine &engine;
    std::unique_ptr<QAudioSource> mic;
    QIODevice *input = nullptr;
    QTimer preview;
    QElapsedTimer latency;
    QVector<float> recording;
    QFutureWatcher<QString> previewWorker, finalWorker;
    QString prefix;
    bool previewFromStart = false;
    const bool parallelFinal;
    bool enterDown = false;
    enum class State { Idle, Recording, AwaitRelease, Finishing } state = State::Idle;
    enum class Preview { Idle, Running, Discard } previewState = Preview::Idle;
};
} // namespace stt
