package openai

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestSubscriptionQuota(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":18000,"reset_at":123},"secondary_window":{"used_percent":10,"limit_window_seconds":604800}},"credits":{"has_credits":true,"unlimited":false,"balance":"12.56","approx_local_messages":[1,5]},"email":"private"}`, "75% 5h left, 90% weekly left, 12.6 credits left"},
		{`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800}}}`, "100% weekly left"},
		{`{"rate_limit":{"secondary_window":{"used_percent":100,"limit_window_seconds":86400}},"credits":null}`, "0% daily left"},
		{`{"rate_limit":null,"credits":{"has_credits":false,"unlimited":false,"balance":"0"}}`, "0.0 credits left"},
		{`{"credits":{"has_credits":true,"unlimited":true,"balance":null}}`, "unlimited credits"},
		{`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}},"credits":{"has_credits":true,"balance":null}}`, "100% 5h left"},
		{`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}},"credits":{"balance":"12\nprivate"}}`, "100% 5h left"},
		{`{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}},"credits":{"balance":12}}`, "100% 5h left"},
		{`{"credits":{"balance":"` + strings.Repeat("9", 33) + `"}}`, ""},
		{`{"rate_limit":null}`, ""},
		{`{"rate_limit":{"primary_window":{"limit_window_seconds":18000}}}`, ""},
		{`{"rate_limit":{"primary_window":{"used_percent":101,"limit_window_seconds":18000}}}`, ""},
		{`{`, ""},
	} {
		a := adapterFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.String() != "https://mock.test/backend-api/wham/usage" || r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("ChatGPT-Account-ID") != "account" {
				t.Error("unexpected quota request")
			}
			io.WriteString(w, tc.body)
		})
		a.BaseURL += "/backend-api/codex/"
		got, err := a.SubscriptionQuota(t.Context())
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("body %s: got %q, %v; want %q", tc.body, got, err, tc.want)
		}
	}
}

func TestSubscriptionQuotaRejectsRedirect(t *testing.T) {
	a := adapterFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/wham/usage" {
			t.Fatal("followed redirect")
		}
		w.Header().Set("Location", "/elsewhere")
		http.Error(w, "private", http.StatusFound)
	})
	if _, err := a.SubscriptionQuota(t.Context()); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("unexpected redirect error: %v", err)
	}
}
