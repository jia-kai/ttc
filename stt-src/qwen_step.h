#pragma once

struct transcribe_session;

namespace stt {
// The pinned offline runner builds and executes the step graph synchronously
// on the calling thread. Bound only for the duration of one transcribe_run.
inline thread_local transcribe_session *cpuDecoder = nullptr;
}
