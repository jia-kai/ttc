package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"ttc/internal/prompts"
)

// SubscriptionQuota fetches the account's Codex usage windows and credit
// balance when available. The caller supplies the deadline.
func (a *Adapter) SubscriptionQuota(ctx context.Context) (string, error) {
	tokens, err := a.credentials(ctx)
	if err != nil {
		return "", err
	}
	// Usage is a sibling of the Codex API under the same backend root.
	root := strings.TrimSuffix(strings.TrimRight(a.BaseURL, "/"), "/codex")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"/wham/usage", nil)
	if err != nil {
		return "", err
	}
	headers(req, tokens)
	client := *a.Client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("subscription usage HTTP %d", resp.StatusCode)
	}
	const maxBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxBytes {
		return "", errors.New("subscription usage exceeds 1 MiB")
	}
	type window struct {
		Used    *int `json:"used_percent"`
		Seconds int  `json:"limit_window_seconds"`
	}
	var usage struct {
		Limit struct {
			Primary   *window `json:"primary_window"`
			Secondary *window `json:"secondary_window"`
		} `json:"rate_limit"`
		Credits json.RawMessage `json:"credits"`
	}
	if err := json.Unmarshal(raw, &usage); err != nil {
		return "", err
	}
	var parts []string
	for _, w := range []*window{usage.Limit.Primary, usage.Limit.Secondary} {
		if w == nil {
			continue
		}
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 || w.Seconds <= 0 {
			return "", errors.New("invalid subscription usage window")
		}
		parts = append(parts, fmt.Sprintf(prompts.OpenAIQuotaRemaining, 100-*w.Used, quotaPeriod(w.Seconds)))
	}
	if credits := quotaCredits(usage.Credits); credits != "" {
		parts = append(parts, credits)
	}
	if len(parts) == 0 {
		return "", errors.New("no subscription quota data")
	}
	return strings.Join(parts, ", "), nil
}

var creditDecimal = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)

func quotaCredits(raw json.RawMessage) string {
	var credits struct {
		Unlimited bool   `json:"unlimited"`
		Balance   string `json:"balance"`
	}
	// Missing or malformed credit data must not hide otherwise valid windows.
	if len(raw) == 0 || json.Unmarshal(raw, &credits) != nil {
		return ""
	}
	if credits.Unlimited {
		return prompts.OpenAIQuotaUnlimitedCredits
	}
	if len(credits.Balance) > 32 || !creditDecimal.MatchString(credits.Balance) {
		return ""
	}
	balance, err := strconv.ParseFloat(credits.Balance, 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(prompts.OpenAIQuotaCreditsRemaining, balance)
}

func quotaPeriod(seconds int) string {
	switch {
	case seconds == 7*86400:
		return prompts.OpenAIQuotaWeekly
	case seconds == 86400:
		return prompts.OpenAIQuotaDaily
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
