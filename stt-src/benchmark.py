#!/usr/bin/env python3
"""Prepare 16 kHz mono f32le clips after CMake configure; optionally run dictation.

Dev: handy-computer/transcribe.cpp samples pinned by CMakeLists.txt. See
build/_deps/transcribe-src/samples/README.md under .stt-cache for provenance:
Pipecat smart-turn and Google FLEURS (CC BY 4.0), Inworld SAVA (Apache 2.0
plus public-domain background); the remaining fixtures have unrecorded licenses.
Held: LibriSpeech, Panayotov et al., https://www.openslr.org/12/ (CC BY 4.0,
https://creativecommons.org/licenses/by/4.0/). Whole clips from one reader in
clean validation, converted to float PCM with unchanged normalized references.
"""

import argparse
import hashlib
import json
import math
import os
from pathlib import Path
import re
from statistics import median
import subprocess
import sys

CACHE = Path('.stt-cache')
OUT = CACHE / 'benchmark'
SAMPLES = CACHE / 'build/_deps/transcribe-src/samples'
DEV = {
    'turn-complete-en': 60, 'turn-uncertain-en': 60, 'turn-incomplete-en': 60,
    'turn-incomplete-en-long': 60, 'jfk': 60, 'fleurs-en': 60, 'dots': 20,
    'love-loss': 16, 'death': 24, 'product-names': 18, 'whole-earth': 26,
    'sava-speech': 60,
}
LIBRI = ('https://huggingface.co/datasets/hf-internal-testing/librispeech_asr_dummy/resolve/'
         '5be91486e11a2d616f4ec5db8d3fd248585ac07a/clean/validation-00000-of-00001.parquet')
SHA256 = '4e69a06fa5edc90921e5e7e39a7084881f8b3ed9c805c574f4f39c6fde27c603'


def convert(split, uid, source, limit, reference=None):
    path = OUT / (uid + '.pcm')
    subprocess.run(['ffmpeg', '-v', 'error', '-y', '-i', source, '-t', str(limit),
                    '-ar', '16000', '-ac', '1', '-f', 'f32le', path], check=True)
    samples, remainder = divmod(path.stat().st_size, 4)
    if not samples or remainder:
        raise ValueError(f'Invalid PCM: {path}')
    return dict(split=split, id=uid, file=str(path), seconds=samples / 16000, reference=reference)


def held():
    import pyarrow.parquet as pq

    path = OUT / 'validation.parquet'
    if not path.exists():
        data = subprocess.check_output(['curl', '-fsSL', '--max-time', '90',
                                        '--max-filesize', '9300000', LIBRI])
        if hashlib.sha256(data).hexdigest() != SHA256:
            raise ValueError('Unexpected LibriSpeech download checksum')
        path.write_bytes(data)
    elif hashlib.sha256(path.read_bytes()).hexdigest() != SHA256:
        raise ValueError(f'Bad checksum; remove {path} and retry')
    rows = {row['id']: row for row in pq.read_table(path).to_pylist()}
    for chapter, indices in [(128104, [2, 8, 9, 11]), (135031, [2, 9, 18, 24]),
                             (141231, [0, 2, 10, 12])]:
        for i in indices:
            uid = f'1272-{chapter}-{i:04d}'
            row = rows[uid]
            wav = OUT / (uid + '.wav')
            subprocess.run(['ffmpeg', '-v', 'error', '-y', '-i', '-', '-c:a', 'pcm_s16le', wav],
                           input=row['audio']['bytes'], check=True)
            yield convert('held', uid, wav, 60, row['text'])


def words(text):
    return re.findall(r'[a-z0-9]+', text.lower())


def distance(ref, hyp):
    """Levenshtein edits on words, retaining one row per reference prefix."""
    row = list(range(len(hyp) + 1))
    for i, a in enumerate(ref, 1):
        prev, row = row, [i]
        for j, b in enumerate(hyp, 1):
            row.append(min(prev[j] + 1, row[-1] + 1, prev[j - 1] + (a != b)))
    return row[-1]


def benchmark(runner, runs, split, clips):
    cmd = [runner, CACHE / 'ggml-parakeet-tdt-0.6b-v3-q8_0.bin',
           CACHE / 'Qwen3-ASR-0.6B-Q8_0.gguf', str(runs), *(c['file'] for c in clips)]
    lines = subprocess.check_output(cmd, encoding='utf-8').splitlines()
    if len(lines) != len(clips):
        raise ValueError(f'{split}: expected {len(clips)} results, got {len(lines)}')
    total = edits = count = 0
    for clip, line in zip(clips, lines):
        result = json.loads(line)
        times = result['ms']
        if (result['file'] != clip['file'] or not isinstance(result['text'], str)
                or not isinstance(times, list) or len(times) != runs
                or not all(type(t) in (float, int) and math.isfinite(t) and t >= 0 for t in times)):
            raise ValueError(f'Invalid result for {clip["file"]}: {line}')
        print(line, flush=True)
        total += median(times)
        if split == 'held':
            ref = words(clip['reference'])
            edits += distance(ref, words(result['text']))
            count += len(ref)
    summary = f'{split}: {len(clips)} clips, sum of medians {total:.2f} ms'
    if count:
        summary += f', WER {edits/count:.2%} ({edits}/{count})'
    print(summary, file=sys.stderr)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--librispeech', action='store_true', help='include held clips (curl, pyarrow)')
    parser.add_argument('--runner', type=Path, help='run binary and emit raw JSONL to stdout')
    parser.add_argument('--runs', type=int, default=3, help='passes per clip (default 3)')
    args = parser.parse_args()
    if args.runs < 1:
        parser.error('--runs must be positive')
    runner = args.runner.resolve() if args.runner else None
    os.chdir(Path(__file__).resolve().parents[1])
    if not SAMPLES.is_dir():
        parser.error('configure first: cmake -S stt-src -B .stt-cache/build -G Ninja')
    OUT.mkdir(exist_ok=True)
    sets = {'dev': [convert('dev', uid, SAMPLES / (uid + '.wav'), t) for uid, t in DEV.items()]}
    if args.librispeech:
        sets['held'] = list(held())
    with (OUT / 'manifest.jsonl').open('w', encoding='utf-8') as manifest:
        for clips in sets.values():
            for clip in clips:
                print(json.dumps(clip), file=manifest)
    if runner:
        for split, clips in sets.items():
            benchmark(runner, args.runs, split, clips)


if __name__ == '__main__':
    main()
