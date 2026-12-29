#include "ggml.h"
#include "ggml-cpu.h"
#include "ggml-cpu/quants.h"
#include "qwen_step.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <limits>
#include <memory>
#include <random>
#include <vector>

static bool checkMatmul(int k, int n, bool q8 = false, bool direct = false) {
    const int m = q8 ? 1024 : 1280;
    std::unique_ptr<ggml_context, decltype(&ggml_free)> ctx(
        ggml_init({16 << 20, nullptr, false}), ggml_free);
    if (!ctx) {
        std::fprintf(stderr, "ggml_init failed\n");
        return false;
    }
    auto *weights = ggml_new_tensor_2d(ctx.get(), q8 ? GGML_TYPE_Q8_0 : GGML_TYPE_Q5_0, k, m);
    auto *input = ggml_new_tensor_2d(ctx.get(), direct ? GGML_TYPE_Q8_0 : GGML_TYPE_F32, k, n);
    auto *output = ggml_mul_mat(ctx.get(), weights, input);
    auto *graph = ggml_new_graph(ctx.get());
    ggml_build_forward_expand(graph, output);

    std::mt19937 rng(42);
    auto sample = [&] { return float(rng() & 0xffff) / 32768.f - 1.f; };
    std::vector<float> row(k);
    auto weightRow = [&](int i) { return static_cast<char *>(weights->data) + i * weights->nb[1]; };
    for (int i = 0; i < m; ++i) {
        std::generate(row.begin(), row.end(), sample);
        if (q8)
            quantize_row_q8_0(row.data(), weightRow(i), k);
        else
            quantize_row_q5_0(row.data(), weightRow(i), k);
    }
    std::vector<float> x(k * n);
    std::generate(x.begin(), x.end(), sample);
    if (direct)
        quantize_row_q8_0(x.data(), input->data, k * n);
    else
        std::copy(x.begin(), x.end(), static_cast<float *>(input->data));
    auto *y = static_cast<float *>(output->data);
    std::fill_n(y, m * n, std::numeric_limits<float>::quiet_NaN());
    if (ggml_graph_compute_with_ctx(ctx.get(), graph, 6) != GGML_STATUS_SUCCESS) {
        std::fprintf(stderr, "graph failed for K=%d N=%d\n", k, n);
        return false;
    }

    // Pack the F32 activations independently of the graph's threaded Q8_0 conversion.
    std::vector<block_q8_0> packed(k / QK8_0);
    for (int j = 0; j < n; ++j) {
        quantize_row_q8_0(x.data() + j * k, packed.data(), k);
        for (int i = 0; i < m; ++i) {
            float expected;
            auto dot = q8 ? ggml_vec_dot_q8_0_q8_0 : ggml_vec_dot_q5_0_q8_0;
            dot(k, &expected, 0, weightRow(i), 0, packed.data(), 0, 1);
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

static bool checkDraft() {
    auto check = [](std::vector<int32_t> proposal, std::vector<int32_t> expected, int position, int bonus = 4) {
        std::vector<int32_t> predictions{1, 2, 3, 9};
        predictions.resize(proposal.size());
        return stt::verifyDraft(80, proposal, predictions, bonus, 3) == position && predictions == expected;
    };
    return check({}, {4}, 80) && check({9, 2}, {1}, 80) && check({1, 9, 3}, {1, 2}, 81) &&
           check({1, 2}, {1, 2, 4}, 82) && check({1, 2, 3, 9}, {1, 2, 3}, 82) &&
           check({1, 2}, {1, 2, 3}, 82, 3);
}

int main() {
    ggml_cpu_init();
    return checkDraft() && checkMatmul(1280, 68) && checkMatmul(5120, 68) && checkMatmul(1280, 1) &&
           checkMatmul(896, 32, true) && checkMatmul(3584, 143, true) &&
           checkMatmul(1024, 161, true) && checkMatmul(2048, 34, true) &&
           checkMatmul(3072, 143, true) && checkMatmul(1024, 1, true) &&
           checkMatmul(1024, 65, true, true) ? 0 : 1;
}
