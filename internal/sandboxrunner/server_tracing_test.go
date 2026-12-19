package sandboxrunner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
)

type traceTestMCPExecutor struct{}

func (traceTestMCPExecutor) ExecuteMCP(context.Context, sandbox.Request, string) (sandbox.Response, error) {
	return sandbox.Response{Output: []byte(`{"ok":true}`)}, nil
}

// TestServerExtractsInboundTraceparent 验证 sandbox-runner HTTP 入口提取入站 W3C traceparent 并回写 X-Trace-Id。
func TestServerExtractsInboundTraceparent(t *testing.T) {
	srv, err := NewServer(Config{
		Token: "runner-token",
		MCP:   traceTestMCPExecutor{},
	})
	if err != nil {
		t.Fatalf("NewServer() = %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Trace-Id"); got != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("X-Trace-Id = %q, want 4bf92f3577b34da6a3ce929d0e0e4736", got)
	}
}
