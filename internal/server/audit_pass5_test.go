package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
)

type pass5CloseNotifyRecorder struct {
	*httptest.ResponseRecorder
	gone chan bool
}

func (r *pass5CloseNotifyRecorder) CloseNotify() <-chan bool { return r.gone }

type pass5UnwrapWriter struct {
	http.ResponseWriter
}

func (w *pass5UnwrapWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestUnwrapCloseNotifierThroughMiddleware(t *testing.T) {
	base := &pass5CloseNotifyRecorder{ResponseRecorder: httptest.NewRecorder(), gone: make(chan bool, 1)}
	wrapped := &pass5UnwrapWriter{ResponseWriter: base}

	notifier, ok := unwrapCloseNotifier(wrapped)
	if !ok || notifier == nil {
		t.Fatal("unwrapCloseNotifier must unwrap middleware writers to reach http.CloseNotifier")
	}
	base.gone <- true
	select {
	case <-notifier.CloseNotify():
	default:
		t.Fatal("expected signal from unwrapped CloseNotifier")
	}
}

type pass5ServerIdemRepo struct {
	lastKey string
	stored  []byte
}

func (r *pass5ServerIdemRepo) Begin(_ context.Context, _ uuid.UUID, key string, _ []byte, _ string, _ time.Time) (biz.IdempotencyOutcome, error) {
	r.lastKey = key
	if len(r.stored) > 0 {
		return biz.ReplayOutcome(r.stored)
	}
	return biz.IdempotencyOutcome{}, nil
}

func (r *pass5ServerIdemRepo) Complete(_ context.Context, _ uuid.UUID, key string, response []byte, _ string) error {
	r.lastKey = key
	r.stored = response
	return nil
}

func (r *pass5ServerIdemRepo) Fail(context.Context, uuid.UUID, string) error { return nil }

func TestWithIdempotencyTrimsKeyAndReplays204WithoutBody(t *testing.T) {
	repo := &pass5ServerIdemRepo{}
	svc, err := biz.NewIdempotencyService(repo)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	handler := withIdempotency(svc, "attachment", func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusNoContent)
	})
	userID := uuid.New()
	newReq := func(key string) *http.Request {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/attachments/123", nil)
		req.Header.Set("Idempotency-Key", key)
		return req.WithContext(biz.WithPrincipal(req.Context(), biz.Principal{UserID: userID}))
	}

	first := httptest.NewRecorder()
	handler(first, newReq("  k-204  "))
	if first.Code != http.StatusNoContent || repo.lastKey != "k-204" {
		t.Fatalf("first code=%d key=%q, want 204 and trimmed k-204", first.Code, repo.lastKey)
	}

	replay := httptest.NewRecorder()
	handler(replay, newReq("k-204"))
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	if replay.Code != http.StatusNoContent || replay.Body.Len() != 0 || replay.Header().Get("Content-Type") != "" {
		t.Fatalf("replay 204 invalid: code=%d body=%q content-type=%q", replay.Code, replay.Body.String(), replay.Header().Get("Content-Type"))
	}
}
