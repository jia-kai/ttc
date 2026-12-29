#pragma once

#include <QElapsedTimer>
#include <QTextLayout>
#include <QTimer>
#include <QWidget>
#include <array>

namespace stt {
class Overlay : public QWidget {
public:
    Overlay();
    void begin();
    void showTranscribing();
    void setLevel(float rms);
    void setTranscript(const QString &partial);

private:
    void paintEvent(QPaintEvent *) override;
    void hideEvent(QHideEvent *) override;

    QTimer tick;
    QElapsedTimer elapsed;
    bool transcribing = false;
    std::array<float, 32> levels{};
    float peak = 0;
    QTextLayout preview;
    QRect available;
};
} // namespace stt
