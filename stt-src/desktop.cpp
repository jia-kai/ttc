#include "desktop.h"

#include <QAbstractEventDispatcher>
#include <QClipboard>
#include <QGuiApplication>
#include <QRegularExpression>
#include <QSocketNotifier>
#include <algorithm>
#include <stdexcept>

#include <X11/XKBlib.h>
#include <X11/Xutil.h>
#include <X11/extensions/XTest.h>
#include <X11/keysym.h>

namespace stt {
namespace {
// Keep focus stable between the final check and the XTest requests. Never call
// Qt's clipboard API while the other X connections are blocked.
struct ServerLock {
    Display *display;
    explicit ServerLock(Display *d) : display(d) { XGrabServer(d); }
    ~ServerLock() {
        XUngrabServer(display);
        XFlush(display);
    }
};

bool isKitty(Display *display, Window window) {
    // Focus can belong to a child of the window carrying WM_CLASS.
    while (window) {
        XClassHint hint{};
        if (XGetClassHint(display, window, &hint)) {
            const bool kitty = !qstricmp(hint.res_class, "kitty") || !qstricmp(hint.res_name, "kitty");
            XFree(hint.res_class);
            XFree(hint.res_name);
            return kitty;
        }
        Window root, parent, *children;
        unsigned count;
        if (!XQueryTree(display, window, &root, &parent, &children, &count))
            break;
        XFree(children);
        window = parent;
    }
    return false;
}
} // namespace

Desktop::~Desktop() {
    if (display)
        XCloseDisplay(display); // also releases all passive grabs
}

void Desktop::initialize() {
    if (QGuiApplication::platformName() != "xcb" || !(display = XOpenDisplay(nullptr)))
        throw std::runtime_error("An X11 desktop with Qt's xcb platform is required");
    int event, error, major, minor;
    Bool supported = False;
    if (!XTestQueryExtension(display, &event, &error, &major, &minor) ||
        !XkbSetDetectableAutoRepeat(display, True, &supported) || !supported)
        throw std::runtime_error("X11 requires XTEST and XKB detectable auto-repeat");

    root = DefaultRootWindow(display);
    locks = LockMask | XkbKeysymToModifiers(display, XK_Num_Lock) |
            XkbKeysymToModifiers(display, XK_Scroll_Lock);
    super = XkbKeysymToModifiers(display, XK_Super_L);
    startKey = XKeysymToKeycode(display, XK_q);
    recordingKeys = {XKeysymToKeycode(display, XK_Return), XKeysymToKeycode(display, XK_KP_Enter),
                     XKeysymToKeycode(display, XK_Escape)};
    if (!super || !startKey || std::ranges::contains(recordingKeys, 0))
        throw std::runtime_error("Missing required X11 hotkey mapping");
    if (!grab(true))
        throw std::runtime_error("Cannot grab Super+Q; another shortcut may already use it");

    auto *socket = new QSocketNotifier(ConnectionNumber(display), QSocketNotifier::Read, this);
    connect(socket, &QSocketNotifier::activated, this, &Desktop::processKeys);
    // Synchronous Xlib queries can buffer events without leaving the fd readable.
    connect(QAbstractEventDispatcher::instance(), &QAbstractEventDispatcher::aboutToBlock,
            this, &Desktop::processKeys);
}

bool Desktop::grab(bool start) {
    // XGrabKey reports conflicts asynchronously via the Xlib error handler.
    static bool failed;
    failed = false;
    auto previous = XSetErrorHandler([](Display *, XErrorEvent *) {
        failed = true;
        return 0;
    });
    for (unsigned mask = locks;; mask = (mask - 1) & locks) {
        auto bind = [&](KeyCode key, unsigned mods) {
            XGrabKey(display, key, mods | mask, root, False, GrabModeAsync, GrabModeAsync);
        };
        if (start)
            bind(startKey, super);
        else
            for (auto key : recordingKeys)
                bind(key, 0);
        if (!mask)
            break;
    }
    XSync(display, False);
    XSetErrorHandler(previous);
    return !failed;
}

Window Desktop::focus() const {
    Window window;
    int revert;
    XGetInputFocus(display, &window, &revert);
    return window == PointerRoot || window == root ? None : window;
}

bool Desktop::begin() {
    if (recording || !(target = focus()))
        return false;
    if (!grab(false)) {
        releaseRecordingKeys();
        target = None;
        return false;
    }
    recording = true;
    return true;
}

void Desktop::releaseRecordingKeys() {
    for (auto key : recordingKeys)
        XUngrabKey(display, key, AnyModifier, root);
    XFlush(display);
}

void Desktop::end() {
    if (recording) {
        recording = false;
        releaseRecordingKeys();
    }
}

void Desktop::processKeys() {
    while (XPending(display)) {
        XEvent event;
        XNextEvent(display, &event);
        if (event.type != KeyPress && event.type != KeyRelease)
            continue;
        const auto key = event.xkey.keycode;
        const bool enter = key == recordingKeys[0] || key == recordingKeys[1];
        if (event.type == KeyPress) {
            // A passive grab also delivers unrelated keys until its trigger is
            // released. Detectable repeat gives just one real KeyRelease.
            if (pressed)
                continue;
            pressed = key;
            if (key == startKey && !recording)
                emit startRequested();
            else if (recording && key == recordingKeys[2])
                emit cancelRequested();
            else if (recording && enter)
                emit stopRequested();
        } else if (key == pressed) {
            pressed = 0;
            // The active X11 keyboard grab lasts until release. Synthesizing
            // a paste before then would send the shortcut back to us.
            if (enter)
                emit stopReleased();
        }
    }
}

bool Desktop::paste(const QString &text) {
    auto safe = [this] {
        XkbStateRec state{};
        return focus() == target && XkbGetState(display, XkbUseCoreKbd, &state) == Success &&
               !(state.mods & ~locks);
    };
    if (!target || recording || !safe())
        return false;
    QString line = text;
    line.replace(QRegularExpression("[\\p{Cc}\\p{Zl}\\p{Zp}]+"), " ");
    if (line.trimmed().isEmpty())
        return false;
    auto *clipboard = QGuiApplication::clipboard();
    clipboard->setText(line);
    if (!clipboard->ownsClipboard())
        return false;

    ServerLock lock(display);
    if (!safe())
        return false;
    const bool kitty = isKitty(display, target);
    const KeyCode ctrl = XKeysymToKeycode(display, XK_Control_L);
    const KeyCode shift = XKeysymToKeycode(display, XK_Shift_L);
    const KeyCode v = XKeysymToKeycode(display, XK_v);
    if (!ctrl || (kitty && !shift) || !v)
        return false;
    bool ok = true;
    auto send = [&](KeyCode key, bool down) {
        if (!XTestFakeKeyEvent(display, key, down, CurrentTime))
            ok = false;
    };
    send(ctrl, true);
    if (kitty)
        send(shift, true);
    send(v, true);
    send(v, false);
    if (kitty)
        send(shift, false);
    send(ctrl, false);
    return ok;
}
} // namespace stt
