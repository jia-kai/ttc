# MathJax dependencies

## Setup and cache

- Install host Node 20 or 22+ and `rsvg-convert`; npm is needed only for setup.
  On Arch: `sudo pacman -S nodejs npm librsvg`. Graphics-capable TUI startup
  prepares dependencies in the background. First setup needs network access; a
  ready cache needs neither npm nor network. Plain output and terminals without
  graphics skip setup. Missing prerequisites or failures warn and leave literal
  TeX.
- TTC embeds the helper, [manifest](../internal/assets/mathjax-package.json) and
  [lockfile](../internal/assets/mathjax-package-lock.json), not dependencies.
  `npm ci` checks locked integrity without running scripts or resolving latest
  versions. A version or lockfile change selects a new private cache under
  `${XDG_CACHE_HOME:-~/.cache}/ttc/mathjax`.
- Setup stages and test-renders before publication, under a cancelable lock and
  two-minute deadline. Damaged metadata triggers rebuild; unsafe permissions or
  symlinks fail explicitly.

## Rendering

- A warm Node worker reuses fonts and the output engine, but isolates each
  formula's parser state. Base TeX, AMS and local macros are available; dynamic
  loading and Node hooks are disabled. Broken or interrupted workers restart on
  the next render; TeX errors show labeled source without restarting the worker.
- Conversation and `ttc FILE` Markdown use the same renderer and
  [viewport asset/cache worker](design.md#binary-image-and-math-assets). Inline
  formulas are indivisible boxes, with display-style typography. Fit to the
  available text or cell width; tall formulas can span terminal rows, even from
  a single-line GFM cell. If columns cannot fit, stack cells in row order. Strip
  list/quote prefixes from multiline formula source. See the
  [demo notebook](../tests/fixtures/research/markdown.md) for examples.

| Limit                   | Value            |
| ----------------------- | ---------------- |
| Formula source          | 1–4096 bytes     |
| Render deadline         | 10 seconds       |
| JSON-line reply/SVG/PNG | 32 MiB each      |
| Captured worker stderr  | 4 KiB            |
| Logical dimensions      | 4096×1024 pixels |
| Physical canvas         | 16×1024² pixels  |

Markdown formula spans are limited to 4100 source bytes, including delimiters
and interior container prefixes; oversized or unfinished spans remain literal.

- Cache full 3× rasters. Fit uniformly without enlargement using premultiplied
  sRGB/alpha area averaging; transparent padding aligns to the cell grid without
  stretching. Font-size changes invalidate placement; missing cell measurements
  warn and assume 8×16 pixels/cell. Kitty enables RGB without `COLORTERM`;
  `NO_COLOR` or `TCELL_TRUECOLOR=disable` disables graphics.

## Updating and measuring

- Update manifest and Go version constant; regenerate the lockfile with npm in
  private cache and review URL/integrity changes. Run `make build` and
  `python3 tests/pty_math.py` to exercise automatic setup, then run unit,
  real-math and Kitty checks.
- Benchmark warm rendering plus PNG conversion, excluding downloads:

```sh
go test ./internal/assets -run '^$' -bench BenchmarkMathJax -benchtime=10x
```
