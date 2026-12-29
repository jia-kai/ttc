# Hybrid Qwen draft replay

Measure **final inference** with previews available, not the time to record or
generate the previews. Run from the repository root after `./stt` has cached
both models and a Vulkan build. Requires Python 3 and FFmpeg. The optional
LibriSpeech set also needs curl and PyArrow.

```sh
cmake --build .stt-cache/build --target draft_bench
python3 stt-src/benchmark.py --librispeech --runner .stt-cache/build/draft_bench > /tmp/draft.jsonl
```

Omit `--runner` to just prepare the PCM files and manifest in
`.stt-cache/benchmark/`. Omit `--librispeech` for the 12 development clips from
the pinned transcribe.cpp samples (3.6–26 s). The script specifies exact crops
and sources. The second set is 12 whole LibriSpeech validation utterances
(1.9–18.3 s), one reader across three chapters. It was held out of algorithm
selection, not necessarily model training. Neither set is a representative
sample of dictation.

The runner replays eight-second Parakeet windows at fixed cut points, leaving
600 ms for preview completion. It times three final passes per clip after Vulkan
warm-up. JSONL includes the proposal, timings in milliseconds and transcript.
The summary sums per-clip medians; longer clips carry more weight. Word error
rate (WER) uses lowercase ASCII alphanumeric runs, without number normalization.
Only the LibriSpeech set has reference text. This replay does not model
contention with a running preview or measure paste delivery.

## Experiment on i7-1260P and Iris Xe

The baseline (`62f4499`) checked up to 32 tokens from the last completed preview
beginning at sample zero. Both versions used Qwen3-ASR 0.6B Q8, F16 KV, Vulkan
prefill, four CPU decoder threads and Parakeet TDT v3 Q8. For a baseline replay
in a disposable checkout, restore `qwen.patch` and `qwen_step.h` from that
commit. Remove `extendDraft` from `preview.h` and replace its call in
`draft_bench.cpp` with `(void)text;` so the runner still computes every rolling
preview but ignores its output. Build only `draft_bench`.

| Set         |  Baseline |   Revised | Reduction |
| ----------- | --------: | --------: | --------: |
| Development | 15,549 ms | 12,095 ms |     22.2% |
| LibriSpeech | 10,995 ms |  9,756 ms |     11.3% |
| Combined    | 26,544 ms | 21,851 ms |     17.7% |

All 12 LibriSpeech transcripts matched across versions (12 errors in 290 words,
4.14% WER). On `product-names` the revised transcript omitted “our” and a comma
relative to baseline. There is no reference for that clip. Batched and
single-token evaluation can differ on close logits. Individual clips can regress
when a batch recovers few tokens. Five of 24 clips were slower; the largest
increase was 273 ms on `1272-128104-0009`.

### Live check

With a private PipeWire microphone and Kitty under Xvfb, XTest pressed Enter
during an eight-second preview. Timing ended when the pasted text reached
Kitty's PTY. Each row is the median of two runs per build in ABBA order.
Trailing silence varied. All four transcripts agreed for each recording. These
are small spot checks of the recovery algorithm, before the final change to skip
CPU setup when verification has already reached EOS.

| Recording                 | Baseline |  Revised |
| ------------------------- | -------: | -------: |
| `dots` (first 20 s)       | 1,945 ms | 1,071 ms |
| `turn-incomplete-en-long` | 1,207 ms |   704 ms |
| `jfk`                     |   739 ms |   660 ms |

### Why retry a single suffix?

In a one-pass-per-clip development sweep with a fixed 7.6 s initial window on
long clips, rolling alignment alone did not help overall (15.56 s vs 15.28 s
baseline). Even a comma can end the first match. Retrying substitutions alone
also saved little (15.22 s). Inserting punctuation without dropping the next
word, skipping nearby extra words and proposing several corrections together
worked better. A bounded local search and an edit-distance prototype were within
1% in aggregate (10.18 vs 10.08 s); the local approach avoided a quadratic
alignment table. These exploratory runs are not the three-pass measurements
above.

The approach combines [overlap alignment](https://arxiv.org/abs/1911.02242),
[ASR draft recycling](https://doi.org/10.1109/DAC63849.2025.11132579) and
[parallel token updates](https://arxiv.org/abs/2305.10427). Only the matching
prefix and first correction are committed. Later predictions become guesses that
**must** pass another causal check against the corrected history. A GPU retry
cost roughly 40–150 ms in the sweep, so retries stop on short tails or repeated
stalls. A [branching verifier](https://arxiv.org/abs/2402.12374) would need
branch-specific masks, position IDs and cache compaction. It was considered but
not timed; the comparison is between linear drafts only.
