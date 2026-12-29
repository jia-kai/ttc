#pragma once

#include <QObject>
#include <array>

struct _XDisplay;
namespace stt {
class Desktop : public QObject {
    Q_OBJECT
public:
    Desktop() = default;
    ~Desktop() override;
    void initialize();
    bool begin();
    void end();
    bool paste(const QString &text);

signals:
    void startRequested();
    void stopRequested();
    void stopReleased();
    void cancelRequested();

private:
    void processKeys();
    bool grab(bool start);
    void releaseRecordingKeys();
    unsigned long focus() const;

    struct _XDisplay *display = nullptr;
    unsigned long root = 0, target = 0;
    unsigned locks = 0, super = 0;
    unsigned char startKey = 0, pressed = 0;
    std::array<unsigned char, 3> recordingKeys{};
    bool recording = false;
};
} // namespace stt
