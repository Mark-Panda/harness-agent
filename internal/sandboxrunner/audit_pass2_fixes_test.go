package sandboxrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

type failingBuiltinRunner struct {
	err error
}

func (f failingBuiltinRunner) Execute(context.Context, sandbox.Request) (sandbox.Response, error) {
	return sandbox.Response{}, f.err
}
func (failingBuiltinRunner) SupportsSkillScripts() bool                                 { return true }
func (failingBuiltinRunner) ReleaseSession(context.Context, uuid.UUID, uuid.UUID) error { return nil }
func (failingBuiltinRunner) ReleaseUser(context.Context, uuid.UUID) error               { return nil }
func (failingBuiltinRunner) Close(context.Context) error                                { return nil }

// TestUnclassified503DoesNotClaimKnownOutcome 验证普通未分类 503 不得打标 X-Harness-Outcome: known，
// 仅显式 ErrToolNotDispatched 才标记 known。
func TestUnclassified503DoesNotClaimKnownOutcome(t *testing.T) {
	userID := uuid.New()
	body, _ := json.Marshal(sandbox.Request{Tool: "fs_write_file", UserID: &userID, Arguments: json.RawMessage(`{"path":"a","content":"b"}`)})

	// 1. 未分类 503：不打标 known。
	srvUnknown, err := NewServer(Config{
		Token:  "tok",
		Runner: failingBuiltinRunner{err: fmt.Errorf("%w: backend dropped", sandbox.ErrSandboxUnavailable)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/execute", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	srvUnknown.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if got := rec.Header().Get(sandbox.HeaderOutcome); got != "" {
		t.Fatalf("unclassified 503 set %s=%q, want empty", sandbox.HeaderOutcome, got)
	}

	// 2. 显式 ErrToolNotDispatched：打标 known。
	srvKnown, err := NewServer(Config{
		Token:  "tok",
		Runner: failingBuiltinRunner{err: fmt.Errorf("%w: %w", sandbox.ErrToolNotDispatched, sandbox.ErrSandboxUnavailable)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/execute", bytes.NewReader(body))
	req2.Header.Set("Authorization", "Bearer tok")
	srvKnown.handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable || rec2.Header().Get(sandbox.HeaderOutcome) != "known" {
		t.Fatalf("pre-dispatch 503 status=%d header=%q", rec2.Code, rec2.Header().Get(sandbox.HeaderOutcome))
	}
}

func TestMCPExecutorEffectiveTimeoutAllowsLoweringBelowDefault(t *testing.T) {
	exec := &MCPExecutor{defaultTimeout: 30 * time.Second}
	got := exec.effectiveTimeout(0, map[string]int{"fast_": 5}, "fast_query")
	if got != 5*time.Second {
		t.Fatalf("effectiveTimeout = %v, want 5s", got)
	}
	if !errors.Is(fmt.Errorf("%w", sandbox.ErrToolNotDispatched), sandbox.ErrToolNotDispatched) {
		t.Fatal("sentinel error mismatch")
	}
}
