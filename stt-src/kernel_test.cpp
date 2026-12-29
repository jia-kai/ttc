#include "ggml.h"
#include "ggml-cpu.h"
#include "ggml-cpu/quants.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <limits>
#include <memory>
#include <random>
#include <vector>

static bool checkMatmul(int k, int n) {
    constexpr int m = 1280;
    std::unique_ptr<ggml_context, decltype(&ggml_free)> ctx(
        ggml_init({16 << 20, nullptr, false}), ggml_free);
    if (!ctx) {
        std::fprintf(stderr, "ggml_init failed\n");
        return false;
    }
    auto *weights = ggml_new_tensor_2d(ctx.get(), GGML_TYPE_Q5_0, k, m);
    auto *input = ggml_new_tensor_2d(ctx.get(), GGML_TYPE_F32, k, n);
    auto *output = ggml_mul_mat(ctx.get(), weights, input);
    auto *graph = ggml_new_graph(ctx.get());
    ggml_build_forward_expand(graph, output);

    std::mt19937 rng(42);
    auto sample = [&] { return float(rng() & 0xffff) / 32768.f - 1.f; };
    std::vector<float> row(k);
    auto *w = static_cast<block_q5_0 *>(weights->data);
    for (int i = 0; i < m; ++i) {
        std::generate(row.begin(), row.end(), sample);
        quantize_row_q5_0(row.data(), w + i * (k / QK5_0), k);
    }
    auto *x = static_cast<float *>(input->data);
    std::generate_n(x, k * n, sample);
    auto *y = static_cast<float *>(output->data);
    std::fill_n(y, m * n, std::numeric_limits<float>::quiet_NaN());
    if (ggml_graph_compute_with_ctx(ctx.get(), graph, 6) != GGML_STATUS_SUCCESS) {
        std::fprintf(stderr, "graph failed for K=%d N=%d\n", k, n);
        return false;
    }

    // Pack the F32 activations independently of the graph's threaded Q8_0 conversion.
    std::vector<block_q8_0> packed(k / QK8_0);
    for (int j = 0; j < n; ++j) {
        quantize_row_q8_0(x + j * k, packed.data(), k);
        for (int i = 0; i < m; ++i) {
            float expected;
            ggml_vec_dot_q5_0_q8_0(k, &expected, 0, w + i * (k / QK5_0), 0, packed.data(), 0, 1);
            float actual = y[j * m + i];
            if (!(std::abs(actual - expected) <= 1e-4f + 1e-5f * std::abs(expected))) {
                std::fprintf(stderr, "K=%d N=%d output[%d,%d]: got %.9g, expected %.9g\n",
                             k, n, i, j, actual, expected);
                return false;
            }
        }
    }
    return true;
}

int main() {
    ggml_cpu_init();
    return checkMatmul(1280, 68) && checkMatmul(5120, 68) && checkMatmul(1280, 1) ? 0 : 1;
}
