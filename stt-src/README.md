# Local dictation

Run `./stt` in a local terminal on the Arch Linux/XFCE X11 desktop. Leave it in
the foreground and focus the destination, such as Kitty connected to TTC over
SSH.

Choose an English dictation model at startup:

- `./stt` or `./stt --model qwen` uses Qwen3-ASR 0.6B Q8, with hybrid GPU/CPU
  inference on Intel Iris Xe.
- `./stt --model parakeet` uses Parakeet TDT v3 Q8.
- `./stt --model whisper` uses Whisper Large v3 Turbo Q5.

The selected model transcribes the full recording. All modes use Parakeet for
the live preview.

## Controls

- **Super+Q** starts recording from the default microphone. Start speaking when
  the floating preview appears. It opens after the first audio samples arrive
  and shows a provisional transcript of the most recent audio.
- **Enter** stops capture and replaces the preview with a “Transcribing…”
  spinner and elapsed time. The selected model transcribes the full recording;
  previews are never pasted directly. Paste waits for Enter release and inserts
  a single line beginning with `[dictated] ` without submitting it. **Esc**
  cancels instead.
- **Ctrl+C** in the launching terminal exits. `./stt --debug` logs inference
  timings. Terminal logs use color unless you set `NO_COLOR`.

Paste replaces the X11 clipboard. The app sends Ctrl+Shift+V to Kitty and Ctrl+V
elsewhere. Keep the same X11 window focused and release modifiers before paste.
A changed window at paste time prevents insertion; switching panes or tabs
within one window is not detected. Review the text before submitting it.

## Final inference

`--device auto` uses Vulkan for Whisper and Qwen when available, CPU otherwise.
On Intel Iris Xe, Qwen uses **hybrid** mode: Vulkan encodes the audio and
processes the prompt, then four CPU threads generate tokens. This also maps the
weights on CPU and allocates a second attention cache. Requests exceeding the
CPU cache stay on Vulkan. Use `--device cpu`, `--device vulkan` or
`--device hybrid` (Qwen only) to override. Explicit GPU modes require Vulkan.
GPU startup runs a short silent warm-up before `Ready` to compile shaders.

Hybrid Qwen uses completed Parakeet previews as a draft. Overlapping windows can
extend it beyond eight seconds. Qwen checks up to 96 proposed tokens on the GPU
against the full recording. At a mismatch it keeps its own correction, discards
the rejected attention cache entries and can check a revised suffix up to three
more times. It never accepts an unchecked preview word. Short or poorly aligned
drafts can add work, and batching can change close or tied token decisions.
`--benchmark` has no previews. See the [draft benchmark](benchmark.md) for
reproducible replay, or compare `ms after Enter` logs for live dictation.

Whisper uses the entire recording but reduces trailing padding and skips
timestamp prediction on short clips. This can change recognition, especially on
incomplete phrases. If the last phrase repeats, the app retries once with full
context rather than deleting words. Use `--full-context` for the original
30-second windows. The CPU path retains the AVX-VNNI Q5 encoder kernel.

`--threads N` overrides final inference CPU threads. Defaults for the i7-1260P
are 1 with Vulkan, 4 with hybrid or CPU Qwen, 10 with CPU Whisper and 6 with
Parakeet. Previews always use six CPU threads. A Whisper or Qwen final can start
without waiting for the last preview to finish.

For eligible batched CPU products in Qwen and Parakeet, the AVX-VNNI kernel
packs eight Q8 weight rows at a time and reuses them across frames. Single-token
generation uses ggml's native Q8 layout, including in hybrid mode. No model
conversion or additional weight cache is needed.

## Setup and testing

Requires C++23, CMake 3.28+, Ninja, patch, Qt 6 Widgets/Multimedia/Concurrent,
X11, XTest, curl, flock and a default input supporting 16 kHz mono signed 16-bit
PCM. For Iris Xe on Arch install `vulkan-intel`, `vulkan-icd-loader` and
`shaderc`. CMake enables Vulkan if it finds the loader and `glslc` on the first
configure, fetching pinned Vulkan and SPIR-V headers if missing. To change an
existing build run `cmake -S stt-src -B .stt-cache/build -DSTT_VULKAN=ON` (or
`OFF`). The launcher downloads pinned
[whisper.cpp](https://github.com/ggml-org/whisper.cpp) and
[transcribe.cpp](https://github.com/handy-computer/transcribe.cpp) sources and
[Parakeet](https://huggingface.co/ggml-org/parakeet-GGUF) (638 MiB) on first
use. [Whisper](https://huggingface.co/ggerganov/whisper.cpp) (547 MiB) and
[Qwen](https://huggingface.co/handy-computer/Qwen3-ASR-0.6B-gguf) (811 MiB)
download only when selected. The build, `build/compile_commands.json` and models
are cached under the Git-ignored `.stt-cache/`. Recognition runs locally; the
app does not save audio. No TTC installation or server changes are needed.

To compare three final passes without X11 or a microphone, pipe normalized 16
kHz mono float32 PCM into `--benchmark`. It prints timings and transcripts,
excluding model loading, warm-up and paste. Compare against the original Whisper
settings with `--device cpu --threads 12 --full-context` or original Qwen
settings with `--device cpu --threads 6`.

```sh
ffmpeg -v error -i speech.wav -ac 1 -ar 16000 -f f32le - | ./stt --model qwen --benchmark
```

To compare the kernel against ggml's reference dot products and test the
overlay, shortcuts, focus and paste on a private X server without downloading
the models, run from the repository root:

```sh
cmake -S stt-src -B .stt-cache/build -G Ninja -DCMAKE_BUILD_TYPE=Release
cmake --build .stt-cache/build --target kernel_test desktop_test
.stt-cache/build/kernel_test
xvfb-run -a .stt-cache/build/desktop_test
```
