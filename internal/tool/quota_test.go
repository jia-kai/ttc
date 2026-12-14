package tool

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestSubscriptionQuota(t *testing.T) {
	r := NewRegistry()
	calls := 0
	AddSubscriptionQuota(r, func(ctx context.Context) (string, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("missing deadline")
		}
		if calls == 1 {
			return "90% weekly left", nil
		}
		return "", errors.New("private")
	})
	invoke := func(args string) Record {
		return r.Invoke(t.Context(), Execution{}, "subscription_quota", []byte(args))
	}
	if got := invoke(`{"provider":"other"}`).ProjectedText(); !strings.Contains(got, "invalid_input") || calls != 0 {
		t.Fatal(got)
	}
	if got := invoke(`{}`).ProjectedText(); got != "90% weekly left" {
		t.Fatal(got)
	}
	if got := invoke(`{}`); !strings.Contains(got.ProjectedText(), "quota_unavailable") || strings.Contains(string(got.Result), "private") {
		t.Fatal(got)
	}
	r = NewRegistry()
	AddSubscriptionQuota(r, nil)
	if got := invoke(`{}`).ProjectedText(); !strings.Contains(got, "unsupported_operation") {
		t.Fatal(got)
	}
}
