#include "desktop.h"
#include "overlay.h"
#include "preview.h"

#include <QApplication>
#include <QClipboard>
#include <QElapsedTimer>
#include <QLineEdit>
#include <QThread>
#include <X11/extensions/XTest.h>
#include <X11/keysym.h>
#include <cstdio>
#include <stdexcept>

static void check(bool ok, const char *message) {
    if (!ok)
        throw std::runtime_error(message);
}

static void waitFor(auto ready, const char *message) {
    QElapsedTimer timer;
    timer.start();
    do {
        QApplication::processEvents();
        if (ready())
            return;
        QThread::msleep(5);
    } while (timer.elapsed() < 2000);
    throw std::runtime_error(message);
}

int main(int argc, char **argv) try {
    QString draft;
    stt::extendDraft(draft, "late words only", false);
    check(draft.isEmpty(), "a trailing window cannot start a draft");
    stt::extendDraft(draft, "We have three more days.", true);
    stt::extendDraft(draft, "Three more days to go.", false);
    check(draft == "We have three more days to go.", "overlap lost words or kept the old ending");
    stt::extendDraft(draft, "Go somewhere else", false);
    check(draft == "We have three more days to go.", "a single word is not an anchor");
    stt::extendDraft(draft, "New recording", true);
    check(draft == "New recording", "a full prefix must replace the draft");
    QApplication app(argc, argv);
    auto *x11 = app.nativeInterface<QNativeInterface::QX11Application>();
    check(x11, "requires Qt X11 (run under xvfb-run)");
    Display *display = x11->display();
    auto key = [&](KeySym sym, bool down) {
        auto code = XKeysymToKeycode(display, sym);
        check(code && XTestFakeKeyEvent(display, code, down, CurrentTime), "XTest key failed");
    };
    auto tap = [&](KeySym sym) {
        key(sym, true);
        key(sym, false);
        XSync(display, False);
    };

    QLineEdit edit;
    stt::Overlay overlay;
    stt::Desktop desktop;
    desktop.initialize();
    int starts = 0, stops = 0, releases = 0, cancels = 0, returns = 0;
    QObject::connect(&desktop, &stt::Desktop::startRequested, [&] { ++starts; });
    QObject::connect(&desktop, &stt::Desktop::stopRequested, [&] { ++stops; });
    QObject::connect(&desktop, &stt::Desktop::stopReleased, [&] { ++releases; });
    QObject::connect(&desktop, &stt::Desktop::cancelRequested, [&] { ++cancels; });
    QObject::connect(&edit, &QLineEdit::returnPressed, [&] { ++returns; });
    edit.show();
    QApplication::sync();
    XSetInputFocus(display, edit.winId(), RevertToParent, CurrentTime);
    XSync(display, False);
    waitFor([&] { return edit.hasFocus(); }, "line edit did not receive focus");

    auto start = [&](int expected) {
        key(XK_Super_L, true);
        key(XK_q, true);
        XSync(display, False);
        waitFor([&] { return starts == expected; }, "Super+Q did not start on press");
        key(XK_q, false);
        key(XK_Super_L, false);
        XSync(display, False);
        check(desktop.begin(), "keyboard grab failed");
        overlay.begin();
        overlay.setTranscript("hello world");
        QApplication::sync();
        Window focus;
        int revert;
        XGetInputFocus(display, &focus, &revert);
        check(overlay.isVisible(), "overlay not visible");
        check(focus == edit.winId() && edit.hasFocus(), "dictation stole focus");
    };

    start(1);
    key(XK_Return, true);
    XSync(display, False);
    waitFor([&] { return stops == 1; }, "Enter did not stop on press");
    desktop.end();
    overlay.showTranscribing();
    QApplication::sync();
    check(overlay.isVisible() && edit.hasFocus(), "transcribing indicator missing or stole focus");
    const auto frame = overlay.grab().toImage();
    waitFor([&] { return overlay.grab().toImage() != frame; }, "spinner did not animate");
    check(releases == 0, "finish triggered before Enter release");
    key(XK_Return, false);
    XSync(display, False);
    waitFor([&] { return releases == 1; }, "missing Enter release");
    overlay.hide();
    key(XK_Shift_L, true);
    XSync(display, False);
    QApplication::clipboard()->setText("preserve");
    check(!desktop.paste("wrong") && QApplication::clipboard()->text() == "preserve",
          "held modifier must prevent paste and preserve clipboard");
    key(XK_Shift_L, false);
    XSync(display, False);
    const QString text = QStringLiteral("[dictated] hello world");
    check(desktop.paste("[dictated] hello\r\nworld"), "paste failed");
    waitFor([&] { return edit.text() == text; }, "transcript not pasted into line edit");
    check(returns == 0 && cancels == 0, "dictation Enter leaked or cancelled");

    start(2);
    tap(XK_Escape);
    waitFor([&] { return cancels == 1; }, "Escape did not request cancel");
    desktop.end();
    overlay.hide();
    tap(XK_Return);
    waitFor([&] { return returns == 1; }, "normal Enter did not reach line edit");
    check(starts == 2 && stops == 1 && cancels == 1, "unexpected desktop signals");
    check(edit.hasFocus() && edit.text() == text, "focus or transcript changed");
    XSetInputFocus(display, PointerRoot, RevertToPointerRoot, CurrentTime);
    XSync(display, False);
    check(!desktop.paste("wrong"), "pasted despite a focus change");
    return 0;
} catch (const std::exception &e) {
    std::fprintf(stderr, "desktop_test: %s\n", e.what());
    return 1;
}
