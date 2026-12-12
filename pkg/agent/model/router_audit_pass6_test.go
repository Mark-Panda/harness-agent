package model

import (
	"context"
	"net/http"
	"testing"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

type pass6TightBudget struct {
	remainingTokens int64
	refunds         int
}

func (b *pass6TightBudget) ReserveAttempt(_ context.Context, _ Candidate, inputTokens int64, maxOutputTokens int) (int, func(*AttemptRecord) error, error) {
	if b.remainingTokens < inputTokens+int64(maxOutputTokens) {
		return 0, nil, react.ErrBudgetExceeded
	}
	reserved := inputTokens + int64(maxOutputTokens)
	b.remainingTokens -= reserved
	return maxOutputTokens, func(rec *AttemptRecord) error {
		b.remainingTokens += reserved
		if rec == nil {
			b.refunds++
			return nil
		}
		b.remainingTokens -= int64(rec.InputTokens + rec.OutputTokens)
		return nil
	}, nil
}

func TestRouterRefundsAttemptBudgetOnUnbilled429AndZerosOutputTokens(t *testing.T) {
	rateLimited := newChatServer(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	healthy := newChatServer(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		writeCompletion(w, "recovered")
	})

	cfg := testConfig()
	cfg.MaxOutputTokens = 100
	budget := &pass6TightBudget{remainingTokens: 200} // only enough for 1 attempt; must refund after 429!
	cfg.AttemptBudget = budget
	recorder := &attemptRecorder{}
	router, err := NewRouter([]Candidate{
		candidateFor(rateLimited, "p1", "m1", 1_000_000),
		candidateFor(healthy, "p2", "m2", 1_000_000),
	}, newFakeHealth(), cfg, recorder)
	if err != nil {
		t.Fatal(err)
	}
	completion, err := router.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "hi"}}, nil)
	if err != nil || completion.Content != "recovered" {
		t.Fatalf("Complete() = (%#v, %v), want recovered after 429 refund", completion, err)
	}
	if budget.refunds != 1 {
		t.Fatalf("budget refunds = %d, want 1", budget.refunds)
	}
	if len(recorder.finished) < 2 || recorder.finished[0].OutputTokens != 0 {
		t.Fatalf("failed 429 attempt must have OutputTokens=0, got %#v", recorder.finished)
	}
}
