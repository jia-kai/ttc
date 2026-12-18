package tui

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gdamore/tcell/v3"
	"ttc/internal/llm"
)

func TestQuotaRefreshCoalescesResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		calls := 0
		release := make(chan struct{})
		q := quotaRefresh{lookup: func(ctx context.Context) (string, error) {
			calls++
			select {
			case <-release:
			case <-ctx.Done():
				return "", ctx.Err()
			}
			if calls == 1 {
				return "discard this summary", errors.New("unavailable")
			}
			return "  75% weekly left  ", nil
		}}
		defer q.close()
		q.start(ctx, time.Now())
		if q.done != nil {
			t.Fatal("lookup started before a model result")
		}
		q.request(ctx, time.Now())
		synctest.Wait()
		first := q.done
		if calls != 1 || first == nil {
			t.Fatal("first model result did not start a lookup")
		}
		q.request(ctx, time.Now())
		q.request(ctx, time.Now())
		if q.done != first {
			t.Fatal("lookup overlapped an in-flight request")
		}
		close(release)
		result := <-first
		if result.summary != "" {
			t.Fatalf("failed refresh returned %q", result.summary)
		}
		q.finish(result)
		time.Sleep(60*time.Second - time.Millisecond)
		q.start(ctx, time.Now())
		if q.done != nil {
			t.Fatal("lookup started before the 60-second interval elapsed")
		}
		time.Sleep(time.Millisecond)
		q.start(ctx, time.Now())
		if q.done == nil {
			t.Fatal("coalesced lookup did not start at the deadline")
		}
		result = <-q.done
		if result.summary != "75% weekly left" || calls != 2 {
			t.Fatalf("coalesced lookup: got %q after %d calls", result.summary, calls)
		}
		q.finish(result)
		time.Sleep(time.Minute)
		q.start(ctx, time.Now())
		if q.done != nil {
			t.Fatal("unexpected periodic lookup with no new model result")
		}
	})
}

func TestQuotaRefreshCloseCancelsAndJoins(t *testing.T) {
	finished := make(chan struct{})
	q := quotaRefresh{lookup: func(ctx context.Context) (string, error) {
		defer close(finished)
		<-ctx.Done()
		return "", ctx.Err()
	}}
	q.request(t.Context(), time.Now())
	q.close()
	select {
	case <-finished:
	default:
		t.Fatal("closing quota refresh left the worker running")
	}
}

func TestModelResultRefreshesSidebarWithoutBlockingFrontend(t *testing.T) {
	p := &questionTestProvider{
		Script: llm.Script{Responses: []llm.ScriptResponse{{Text: "Model answer"}}},
		ready:  make(chan struct{}), release: make(chan struct{}),
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	u := newQuestionTestUIWithFrontend(t, p, nil, nil, func(f *Frontend) {
		f.SubscriptionQuota = func(ctx context.Context) (string, error) {
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "75% 5h left, 12.50 credits left", nil
			}
		}
	})
	u.typeText("First prompt")
	u.key(tcell.KeyEnter)
	select {
	case <-p.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("inference did not start")
	}
	select {
	case <-started:
		t.Fatal("quota lookup started before the model returned")
	default:
	}
	close(p.release)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("model result did not trigger a quota lookup")
	}
	u.wait(t, "Model answer")
	u.typeText("draft while quota loads")
	u.wait(t, "draft while quota loads")
	close(release)
	u.wait(t, "75% 5h left, 12.50 credits left")
}
