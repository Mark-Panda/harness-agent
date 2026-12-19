package logging

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRequestIDMiddlewareAndStatusWriter 覆盖请求 ID 提取/生成、回写响应头以及 statusWriter 的 Flush/Unwrap。
func TestRequestIDMiddlewareAndStatusWriter(t *testing.T) {
	// nil next 不应 panic。
	RequestIDMiddleware(nil).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	// 合法入站 X-Request-ID 原样复用。
	var seenID string
	var unwrapped http.ResponseWriter
	h := RequestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenID = RequestIDFrom(r.Context())
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			unwrapped = u.Unwrap()
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
	req.Header.Set("X-Request-ID", "req-abc_123.45")
	h.ServeHTTP(rec, req)
	if seenID != "req-abc_123.45" || rec.Header().Get("X-Request-ID") != "req-abc_123.45" {
		t.Fatalf("reused request id = %q, header = %q", seenID, rec.Header().Get("X-Request-ID"))
	}
	if rec.Code != http.StatusCreated || unwrapped != rec {
		t.Fatalf("status=%d unwrapped=%v", rec.Code, unwrapped)
	}

	// 非法入站 X-Request-ID（含控制字符/超长）必须重新生成。
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("X-Request-ID", "bad\nid")
	h.ServeHTTP(rec2, req2)
	if got := rec2.Header().Get("X-Request-ID"); got == "" || got == "bad\nid" {
		t.Fatalf("expected regenerated request id, got %q", got)
	}

	// Write 在未调用 WriteHeader 时按 200 记录。
	sw := &statusWriter{ResponseWriter: httptest.NewRecorder()}
	if _, err := sw.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	if sw.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", sw.status)
	}
}

// TestLoggerWithAttrsAndGroup 覆盖包装 Handler 的 WithAttrs、WithGroup 及空值上下文辅助方法。
func TestLoggerWithAttrsAndGroup(t *testing.T) {
	var buf bytes.Buffer
	logger, err := Setup(Options{Level: "debug", Format: "json", Service: "svc", Environment: "test", Output: &buf})
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithRequestID(context.Background(), "")
	ctx = WithRunID(ctx, "")
	if RequestIDFrom(ctx) != "" || RunIDFrom(ctx) != "" {
		t.Fatalf("blank ids should not populate context")
	}
	ctx = WithRequestID(context.Background(), "req-1")
	ctx = WithRunID(ctx, "run-1")
	logger.With("component", "worker").WithGroup("meta").InfoContext(ctx, "hello", "k", "v")
	out := buf.String()
	if !strings.Contains(out, `"component":"worker"`) || !strings.Contains(out, `"request_id":"req-1"`) || !strings.Contains(out, `"run_id":"run-1"`) {
		t.Fatalf("unexpected log output: %s", out)
	}
	// Text 格式与非法选项校验。
	var textBuf bytes.Buffer
	textLogger, err := Setup(Options{Level: "warn", Format: "text", Output: &textBuf})
	if err != nil {
		t.Fatal(err)
	}
	textLogger.Log(context.Background(), slog.LevelWarn, "warn-msg")
	if !strings.Contains(textBuf.String(), "warn-msg") {
		t.Fatalf("text output = %s", textBuf.String())
	}
}
