#pragma once

#include "causal_lm/causal_lm.h"
#include "qwen3_asr.h"
#include "qwen_step.h"
#include "transcribe-backend.h"
#include "transcribe-repetition-guard.h"

#include <cstdint>
#include <numeric>
#include <utility>
#include <vector>

namespace stt {
// Run after reading all prefill outputs. Inputs are the correction followed by
// proposed tokens; predictions[i] predicts the token AFTER inputs[i]. The caller
// must rewind n/head to exclude rejected inputs before resuming decode.
inline transcribe_status verifyBatch(transcribe::qwen3_asr::QwenAsrSession *cc,
                                     const transcribe::qwen3_asr::QwenAsrModel *cm, int past,
                                     const std::vector<int32_t> &inputs, std::vector<int32_t> &predictions) {
    namespace lm = transcribe::causal_lm;
    if (!cc || !cm || cc->model != cm || !cc->sched || !cc->compute_ctx || inputs.empty()) {
        return TRANSCRIBE_ERR_INVALID_ARG;
    }
    auto &kv = cc->kv_cache;
    if (!kv.self_k || !kv.self_v || kv.n_batch != 1 || past < 0 || past > kv.n || past > kv.n_ctx) {
        return TRANSCRIBE_ERR_INVALID_ARG;
    }
    if (inputs.size() > static_cast<size_t>(kv.n_ctx - past)) {
        return TRANSCRIBE_ERR_INPUT_TOO_LONG;
    }
    const auto &hp = cm->hparams;
    for (int32_t id : inputs) {
        if (id < 0 || id >= hp.dec_vocab_size) return TRANSCRIBE_ERR_INVALID_ARG;
    }
    if (cc->poll_abort()) return TRANSCRIBE_ERR_ABORTED;

    // Reuse the runner's no-alloc graph arena, not the separate KV context.
    // Release scheduler references before recycling it and on every exit, so
    // the runner can free it as usual when switching to the step graph.
    auto *ctx = cc->compute_ctx;
    ggml_backend_sched_reset(cc->sched);
    ggml_reset(ctx);
    struct ResetScheduler {
        ggml_backend_sched_t sched;
        ~ResetScheduler() { ggml_backend_sched_reset(sched); }
    } reset{cc->sched};

    const int count = static_cast<int>(inputs.size());
    const int end = past + count;
    auto *graph = ggml_new_graph_custom(ctx, 8192, false);
    if (!graph) return TRANSCRIBE_ERR_OOM;
    auto *ids = ggml_new_tensor_1d(ctx, GGML_TYPE_I32, count);
    auto *positions = ggml_new_tensor_1d(ctx, GGML_TYPE_I32, count);
    auto *indices = ggml_new_tensor_1d(ctx, GGML_TYPE_I64, count);
    auto *mask = ggml_new_tensor_2d(ctx, GGML_TYPE_F16, end, count);
    ggml_set_input(ids);
    ggml_set_input(positions);
    ggml_set_input(indices);
    ggml_set_input(mask);

    // Qwen's weight adapters are private to decoder.cpp. block_step_n handles
    // consecutive positions in one sequence, unlike block_step_batched.
    const auto &weights = cm->weights;
    const lm::BlockParams params{hp.dec_n_heads, hp.dec_n_kv_heads, hp.dec_head_dim,
                                 hp.dec_max_position_embeddings, hp.dec_rms_norm_eps, hp.dec_rope_theta};
    auto *x = ggml_get_rows(ctx, weights.dec_embed.token_w, ids);
    for (int layer = 0; layer < hp.dec_n_layers; ++layer) {
        const auto &b = weights.dec_blocks[layer];
        const lm::BlockView view{b.norm_attn_w, b.norm_ffn_w, b.attn_q_w, b.attn_k_w, b.attn_v_w,
                                 b.attn_o_w, b.attn_q_norm, b.attn_k_norm, b.ffn_gate_up_w, b.ffn_down_w};
        x = lm::block_step_n(ctx, graph, x, view, params, kv, layer, count, end, mask, positions, indices,
                             cc->decoder_use_flash);
    }
    x = ggml_mul(ctx, ggml_rms_norm(ctx, x, hp.dec_rms_norm_eps), weights.dec_final.norm_w);
    auto *next = ggml_argmax(ctx, ggml_mul_mat(ctx, weights.dec_embed.token_w, x));
    ggml_set_output(next);
    ggml_build_forward_expand(graph, next);
    if (!TRANSCRIBE_ALLOC_SCHED_GRAPH(cc->sched, graph, "qwen3_asr verify")) return TRANSCRIBE_ERR_OOM;

    // Absolute RoPE positions and KV destinations coincide. Query i can see
    // the entire prefix and only the new rows through past+i, inclusive.
    std::vector<int32_t> pos(count);
    std::iota(pos.begin(), pos.end(), past);
    std::vector<int64_t> rows(pos.begin(), pos.end());
    std::vector<ggml_fp16_t> causal(inputs.size() * end);
    lm::fill_prefill_chunk_mask(causal.data(), end, count, past);
    ggml_backend_tensor_set(ids, inputs.data(), 0, ggml_nbytes(ids));
    ggml_backend_tensor_set(positions, pos.data(), 0, ggml_nbytes(positions));
    ggml_backend_tensor_set(indices, rows.data(), 0, ggml_nbytes(indices));
    ggml_backend_tensor_set(mask, causal.data(), 0, ggml_nbytes(mask));

    if (ggml_backend_sched_graph_compute(cc->sched, graph) != GGML_STATUS_SUCCESS) {
        return TRANSCRIBE_ERR_BACKEND;
    }
    predictions.resize(count);
    ggml_backend_tensor_get(next, predictions.data(), 0, ggml_nbytes(next));
    kv.n = kv.head = end;
    return TRANSCRIBE_OK;
}

// The initial predictions come from prefill. Subsequent batches start with
// the last committed correction and overwrite the rejected KV suffix in place.
inline transcribe_status verifyDraft(transcribe::qwen3_asr::QwenAsrSession *cc,
                                     const transcribe::qwen3_asr::QwenAsrModel *cm,
                                     int prompt, int budget, Tokens draft, Tokens predictions,
                                     Tokens &output, bool &repeating) {
    DraftState state{prompt, budget, cm->hparams.eos_token_id, std::move(draft), {}};
    auto stop = [](Tokens &ids) { return transcribe::stop_on_repetition(ids, "qwen3_asr run"); };
    for (int retry = 0;; ++retry) {
        const auto inputs = state.advance(cm->tok, predictions, retry, stop);
        cc->kv_cache.n = cc->kv_cache.head = state.past();
        if (inputs.empty())
            break;
        const auto status = verifyBatch(cc, cm, state.past(), inputs, predictions);
        if (status != TRANSCRIBE_OK)
            return status;
    }
    repeating = state.repeating;
    if (repeating)
        cc->mark_repetition_stop();
    output = std::move(state.output);
    return TRANSCRIBE_OK;
}
} // namespace stt
