#include "ggml-cpu-impl.h"
#include "llamafile/sgemm.h"
#include "quants.h"
#include <immintrin.h>
#include <cstring>

namespace stt {
namespace {
// One 32-element weight block from each of eight output channels. Each
// VNNI lane holds four signed bytes from a single channel.
struct alignas(32) Panel {
    int8_t weights[8][8][4];
    int32_t bias[8];
    float scale[8];
};

void pack(Panel &panel, const block_q5_0 *weights, int64_t stride) {
    for (int row = 0; row < 8; ++row) {
        const auto &w = weights[row * stride];
        uint32_t high;
        std::memcpy(&high, w.qh, sizeof high);
        int sum = 0;
        for (int i = 0; i < 32; ++i) {
            const int nibble = (w.qs[i % 16] >> (i / 16 * 4)) & 15;
            const int value = nibble + int((high >> i) & 1) * 16 - 16;
            panel.weights[i / 4][row][i % 4] = value;
            sum += value;
        }
        // VPDPBUSD takes unsigned activations. Cancel the +128 offset once
        // per weight block, outside the loop over audio frames.
        panel.bias[row] = -128 * sum;
        panel.scale[row] = _cvtsh_ss(w.d);
    }
}

// Compute 8 output channels for 4 frames, sharing the unpacked weights.
void multiply(const Panel *panels, int blocks, const block_q8_0 *x, int64_t stride,
              float *out, int64_t outStride) {
    __m256 sums[4]{};
    for (int k = 0; k < blocks; ++k) {
        const auto &panel = panels[k];
        const auto bias = _mm256_load_si256(reinterpret_cast<const __m256i *>(panel.bias));
        __m256i dots[] = {bias, bias, bias, bias};
        for (int group = 0; group < 8; ++group) {
            const auto w = _mm256_load_si256(reinterpret_cast<const __m256i *>(panel.weights[group]));
            for (int frame = 0; frame < 4; ++frame) {
                uint32_t bytes;
                std::memcpy(&bytes, x[frame * stride + k].qs + group * 4, sizeof bytes);
                const auto a = _mm256_set1_epi32(bytes ^ 0x80808080u);
                dots[frame] = _mm256_dpbusd_avx_epi32(dots[frame], a, w);
            }
        }
        const auto scale = _mm256_load_ps(panel.scale);
        for (int frame = 0; frame < 4; ++frame) {
            auto d = _mm256_set1_ps(_cvtsh_ss(x[frame * stride + k].d));
            sums[frame] = _mm256_fmadd_ps(_mm256_cvtepi32_ps(dots[frame]), _mm256_mul_ps(scale, d), sums[frame]);
        }
    }
    for (int frame = 0; frame < 4; ++frame)
        _mm256_storeu_ps(out + frame * outStride, sums[frame]);
}
} // namespace

// ggml's optional GEMM hook. Strides count quantization blocks (floats for
// output). Forward other shapes to the pinned backend's normal dispatcher.
extern "C" decltype(llamafile_sgemm) stt_sgemm;
extern "C" bool stt_sgemm(const ggml_compute_params *params, int64_t m, int64_t n, int64_t k,
                                const void *a, int64_t lda, const void *b, int64_t ldb,
                                void *c, int64_t ldc, int typeA, int typeB, int typeC) {
    if (typeA != GGML_TYPE_Q5_0 || typeB != GGML_TYPE_Q8_0 || typeC != GGML_TYPE_F32 ||
        (k != 40 && k != 160) || (m != 1280 && m != 5120) || n < 64 || n % 4)
        return llamafile_sgemm(params, m, n, k, a, lda, b, ldb, c, ldc, typeA, typeB, typeC);

    Panel panels[160];
    const auto *weights = static_cast<const block_q5_0 *>(a);
    const auto *frames = static_cast<const block_q8_0 *>(b);
    // Direct Q8 inputs can bypass ggml's quantization pass and its counter reset.
    if (params->ith == 0)
        ggml_threadpool_chunk_set(params->threadpool, params->nth);
    ggml_barrier(params->threadpool);
    for (int tile = params->ith; tile < m / 8; tile = ggml_threadpool_chunk_add(params->threadpool, 1)) {
        const int row = tile * 8;
        for (int i = 0; i < k; ++i)
            pack(panels[i], weights + row * lda + i, lda);
        for (int64_t j = 0; j < n; j += 4)
            multiply(panels, k, frames + j * ldb, ldb, static_cast<float *>(c) + j * ldc + row, ldc);
    }
    ggml_barrier(params->threadpool);
    return true;
}
} // namespace stt
