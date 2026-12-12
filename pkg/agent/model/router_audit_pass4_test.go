package model

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

func TestRouterMidStreamFailureRecordsCircuitBreaker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		// Corrupt SSE JSON after emitting a delta to trigger a mid-stream failure.
		_, _ = w.Write([]byte("data: {corrupt-json\n\n"))
	}))
	defer server.Close()

	health := newFakeHealth()
	router, err := NewRouter([]Candidate{{
		Priority: 1,
		Ref:      ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test", ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096},
		BaseURL:  server.URL, APIKey: "sk-test",
	}}, health, testConfig(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var gotDelta string
	_, err = router.CompleteStream(context.Background(), []react.Message{{Role: react.RoleUser, Content: "hi"}}, nil, func(delta string) {
		gotDelta += delta
	})
	if err == nil {
		t.Fatal("expected mid-stream failure")
	}
	if gotDelta != "partial" {
		t.Fatalf("delta = %q, want partial", gotDelta)
	}
	if health.failures["p1/m1"] != 1 {
		t.Fatalf("health failures = %d, want 1 after mid-stream error", health.failures["p1/m1"])
	}
}

func TestRouterBudgetWithinWindowIgnoresUnreachableLargerCandidate(t *testing.T) {
	// 1. MaxSwitchesPerRun == 0: cannot switch to larger candidate 1, so candidate 0 must tighten outputBudget.
	cfg := testConfig()
	cfg.MaxSwitchesPerRun = 0
	router := &Router{
		candidates: []Candidate{
			{Ref: ModelRef{ProviderID: "p1", ModelID: "m1", ContextWindowTokens: 1_000_000, MaxOutputTokens: 4096}},
			{Ref: ModelRef{ProviderID: "p2", ModelID: "m2", ContextWindowTokens: 2_000_000, MaxOutputTokens: 4096}},
		},
		config:   cfg,
		current:  0,
		excluded: map[int]string{},
	}
	if got := router.budgetWithinWindowWithContext(context.Background(), router.candidates[0], 999_000, false, 4096); got != 1000 {
		t.Fatalf("budget with MaxSwitchesPerRun=0 = %d, want 1000", got)
	}

	// 2. Larger candidate's circuit breaker is open: must also tighten candidate 0's outputBudget.
	cfg2 := testConfig()
	cfg2.MaxSwitchesPerRun = 2
	health := newFakeHealth()
	health.allowed["p2/m2"] = false
	router2 := &Router{
		candidates: router.candidates,
		config:     cfg2,
		current:    0,
		excluded:   map[int]string{},
		health:     health,
	}
	if got := router2.budgetWithinWindowWithContext(context.Background(), router2.candidates[0], 999_000, false, 4096); got != 1000 {
		t.Fatalf("budget with unhealthy larger candidate = %d, want 1000", got)
	}
}
