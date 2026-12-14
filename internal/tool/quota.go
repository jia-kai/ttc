package tool

import (
	"context"
	"strings"
	"time"

	"ttc/internal/prompts"
)

// AddSubscriptionQuota registers an on-demand lookup. Only successful summaries,
// never raw provider errors, are suitable for conversation history.
func AddSubscriptionQuota(r *Registry, lookup func(context.Context) (string, error)) {
	Register(r, "subscription_quota", prompts.ToolDescription("subscription_quota"), nil, nil, func(struct{}) error { return nil }, func(ctx context.Context, _ Execution, _ struct{}) (any, error) {
		if lookup == nil {
			return nil, Fail("unsupported_operation", prompts.QuotaUnsupported)
		}
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		summary, err := lookup(ctx)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		summary = strings.TrimSpace(summary)
		if err != nil || summary == "" {
			return nil, Fail("quota_unavailable", prompts.QuotaUnavailable)
		}
		return map[string]any{"quota": summary}, nil
	})
	r.SetProjector("subscription_quota", func(p Projection) string {
		summary, _ := projectionField[string](p, "quota")
		return summary
	})
}
