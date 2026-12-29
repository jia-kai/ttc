#include "overlay.h"

#include <QGuiApplication>
#include <QPainter>
#include <QScreen>
#include <algorithm>
#include <cmath>
#include <utility>

namespace stt {
Overlay::Overlay()
    : QWidget(nullptr, Qt::Tool | Qt::FramelessWindowHint | Qt::WindowStaysOnTopHint |
                       Qt::WindowDoesNotAcceptFocus | Qt::WindowTransparentForInput |
                       Qt::X11BypassWindowManagerHint) {
    setAttribute(Qt::WA_TranslucentBackground);
    setAttribute(Qt::WA_ShowWithoutActivating);
    setAttribute(Qt::WA_TransparentForMouseEvents);
    QFont body = font();
    body.setPixelSize(16);
    preview.setFont(body);
    QTextOption option;
    option.setWrapMode(QTextOption::WrapAtWordBoundaryOrAnywhere);
    preview.setTextOption(option);
    connect(&tick, &QTimer::timeout, this, [this] {
        std::shift_left(levels.begin(), levels.end(), 1);
        levels.back() = std::exchange(peak, 0.f);
        update();
    });
}

void Overlay::begin() {
    transcribing = false;
    auto *target = QGuiApplication::screenAt(QCursor::pos());
    available = (target ? target : screen())->availableGeometry();
    setFixedWidth(std::min(560, available.width() - 24));
    levels.fill(0);
    peak = 0;
    elapsed.start();
    setTranscript({});
    show();
    tick.start(50);
}

void Overlay::showTranscribing() {
    transcribing = true;
    elapsed.restart();
    setFixedSize(224, 46);
    move(available.center().x() - width() / 2, available.bottom() - height() - 28);
    update();
}

void Overlay::hideEvent(QHideEvent *event) {
    tick.stop();
    QWidget::hideEvent(event);
}

void Overlay::setLevel(float rms) {
    peak = std::max(peak, std::clamp(rms, 0.f, 1.f));
}

void Overlay::setTranscript(const QString &partial) {
    QString text = partial.right(1024).simplified();
    if (text.isEmpty())
        text = tr("Listening…");
    preview.setText(text);
    preview.beginLayout();
    while (true) {
        auto line = preview.createLine();
        if (!line.isValid())
            break;
        line.setLineWidth(width() - 36);
    }
    preview.endLayout();
    int y = 45;
    for (int i = std::max(0, preview.lineCount() - 3); i < preview.lineCount(); ++i) {
        auto line = preview.lineAt(i);
        line.setPosition({18, qreal(y)});
        y += qCeil(line.height()) + 3;
    }
    setFixedHeight(y + 11);
    move(available.center().x() - width() / 2, available.bottom() - height() - 28);
    update();
}

void Overlay::paintEvent(QPaintEvent *) {
    QPainter p(this);
    p.setRenderHint(QPainter::Antialiasing);
    p.setPen(QColor("#394352"));
    p.setBrush(QColor(19, 24, 33, 248));
    p.drawRoundedRect(QRectF(rect()).adjusted(.5, .5, -.5, -.5), 16, 16);
    if (transcribing) {
        const auto ms = elapsed.elapsed();
        p.setPen(QPen(QColor("#54ddbf"), 2.5, Qt::SolidLine, Qt::RoundCap));
        p.drawArc(QRectF(17, 15, 16, 16), -int(ms % 1000) * 360 * 16 / 1000, 260 * 16);
        p.setFont(preview.font());
        p.setPen(QColor("#edf2fa"));
        p.drawText(rect().adjusted(45, 0, 0, 0), Qt::AlignVCenter, tr("Transcribing…"));
        p.setPen(QColor("#a4b8ce"));
        p.drawText(rect().adjusted(0, 0, -16, 0), Qt::AlignRight | Qt::AlignVCenter,
                   tr("%1s").arg(ms / 1000));
        return;
    }
    p.drawLine(18, 39, width() - 18, 39);
    p.setPen(Qt::NoPen);
    p.setBrush(QColor("#ff6479"));
    p.drawEllipse(QPoint(22, 21), 4, 4);

    QFont small = font();
    small.setPixelSize(13);
    small.setWeight(QFont::Medium);
    p.setFont(small);
    p.setPen(QColor("#edf2fa"));
    const auto seconds = elapsed.elapsed() / 1000;
    p.drawText(QRect(35, 10, 84, 22), Qt::AlignVCenter,
               QString("%1:%2").arg(seconds / 60, 2, 10, QChar('0')).arg(seconds % 60, 2, 10, QChar('0')));

    int x = width() - 18;
    auto hint = [&](const QString &key, const QString &label) {
        x -= p.fontMetrics().horizontalAdvance(label);
        p.setPen(QColor("#aab6c6"));
        p.drawText(QRect(x, 10, width(), 22), Qt::AlignVCenter, label);
        const int w = p.fontMetrics().horizontalAdvance(key) + 12;
        x -= w + 6;
        p.setPen(Qt::NoPen);
        p.setBrush(QColor("#303a49"));
        p.drawRoundedRect(x, 11, w, 20, 5, 5);
        p.setPen(QColor("#edf2fa"));
        p.drawText(QRect(x, 11, w, 20), Qt::AlignCenter, key);
        x -= 15;
    };
    hint("Esc", tr("cancel"));
    hint("Enter", tr("finish"));

    p.setPen(QPen(QColor("#54ddbf"), 3, Qt::SolidLine, Qt::RoundCap));
    const int count = std::clamp((x - 100) / 6, 0, int(levels.size()));
    for (int i = 0; i < count; ++i) {
        const int cx = (100 + x - count * 6) / 2 + i * 6;
        const qreal h = 0.5 + 9 * std::sqrt(levels[levels.size() - count + i]);
        p.drawLine(QLineF(cx, 21 - h, cx, 21 + h));
    }
    p.setPen(QColor("#edf2fa"));
    for (int i = std::max(0, preview.lineCount() - 3); i < preview.lineCount(); ++i)
        preview.lineAt(i).draw(&p, {});
}
} // namespace stt
