#include "dictation.h"
#include <QApplication>
#include <QFile>
#include <QTime>
#include <algorithm>
#include <cmath>
#include <csignal>
#include <cstdio>
#include <cstring>
#include <stdexcept>
#include <vector>
#include <unistd.h>

namespace stt {
static volatile std::sig_atomic_t interrupted;
static bool debug;

static int benchmark(Engine &engine) {
    QFile input;
    if (isatty(STDIN_FILENO) || !input.open(stdin, QIODevice::ReadOnly))
        throw std::runtime_error("Pipe 16 kHz mono float32 audio into --benchmark");
    const auto bytes = input.readAll();
    if (input.error() != QFileDevice::NoError || bytes.size() % sizeof(float) ||
        bytes.size() < qsizetype(WHISPER_SAMPLE_RATE / 50 * sizeof(float)))
        throw std::runtime_error("Expected at least 20 ms of float32 audio");
    std::vector<float> pcm(bytes.size() / sizeof(float));
    std::memcpy(pcm.data(), bytes.constData(), bytes.size());
    if (!std::ranges::all_of(pcm, [](float sample) { return std::isfinite(sample) && std::abs(sample) <= 1; }))
        throw std::runtime_error("Expected normalized samples in [-1, 1]");
    for (int i = 0; i < 3; ++i) {
        QElapsedTimer timer;
        timer.start();
        auto text = engine.recognize(pcm, Engine::Pass::Final);
        qInfo().noquote() << "Run" << i + 1 << "·" << timer.elapsed() << "ms ·" << text;
    }
    return 0;
}

static void log(QtMsgType type, const QMessageLogContext &, const QString &message) {
    if (type == QtDebugMsg && !debug)
        return;
    static const bool color = isatty(STDERR_FILENO) && !qEnvironmentVariableIsSet("NO_COLOR");
    const char *label = "INFO ", *style = "\033[36m";
    switch (type) {
    case QtDebugMsg: label = "DEBUG"; style = "\033[35m"; break;
    case QtWarningMsg: label = "WARN "; style = "\033[33m"; break;
    case QtFatalMsg:
    case QtCriticalMsg: label = "ERROR"; style = "\033[31m"; break;
    default: break;
    }
    std::fprintf(stderr, "%s  %s%s%s  %s\n", qPrintable(QTime::currentTime().toString("HH:mm:ss.zzz")),
                 color ? style : "", label, color ? "\033[0m" : "", qPrintable(message));
}
} // namespace stt

int main(int argc, char **argv) try {
    if (argc < 6) {
        std::fprintf(stderr, "Launch this application through ./stt (see ./stt --help)\n");
        return 2;
    }
    bool fullContext = false;
    bool benchmark = false;
    for (int i = 6; i < argc; ++i) {
        const std::string_view arg(argv[i]);
        if (arg == "--debug") stt::debug = true;
        else if (arg == "--full-context") fullContext = true;
        else if (arg == "--benchmark") benchmark = true;
        else throw std::invalid_argument("Unknown option");
    }
    bool ok;
    const int threads = QString::fromLatin1(argv[5]).toInt(&ok);
    if (!ok || threads < 0 || threads > GGML_MAX_N_THREADS)
        throw std::invalid_argument("Invalid inference thread count");
    qInstallMessageHandler(stt::log);
    const bool needParakeet = !benchmark || std::string_view(argv[1]) == "parakeet";
    stt::Engine engine(argv[1], needParakeet ? argv[2] : nullptr, argv[3], argv[4], threads, fullContext);
    if (benchmark)
        return stt::benchmark(engine);
    QApplication app(argc, argv);
    app.setQuitOnLastWindowClosed(false);
    stt::Dictation dictation(engine);
    QTimer shutdown;
    for (int sig : {SIGINT, SIGTERM})
        std::signal(sig, [](int) { stt::interrupted = 1; });
    QObject::connect(&shutdown, &QTimer::timeout, &app, [&] {
        if (stt::interrupted)
            app.quit();
    });
    shutdown.start(200);
    return app.exec();
} catch (const std::exception &e) {
    qCritical() << e.what();
    return 1;
}
