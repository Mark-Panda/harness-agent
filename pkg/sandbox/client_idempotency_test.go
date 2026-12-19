package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// TestClientExecuteForwardsIdempotencyKeyAndTraceparent 验证 HTTP 客户端把 Idempotency-Key 与 traceparent 透传至 /execute/mcp 且不污染 JSON 请求体。
func TestClientExecuteForwardsIdempotencyKeyAndTraceparent(t *testing.T) {
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var gotIdem, gotTrace string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIdem = r.Header.Get("Idempotency-Key")
		gotTrace = r.Header.Get("traceparent")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"ok":true}}`))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Endpoint:      srv.URL,
		Token:         "runner-secret",
		AllowInsecure: true,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient() = %v", err)
	}
	traceID, _ := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	spanID, _ := trace.SpanIDFromHex("0102030405060708")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	}))
	fp := sha256.Sum256([]byte("https://mcp.example.com"))
	resp, err := client.Execute(ctx, Request{
		MCP: &MCPTarget{
			UserID:              uuid.New(),
			ServerID:            uuid.New(),
			OriginalName:        "deploy_release",
			EndpointFingerprint: hex.EncodeToString(fp[:]),
		},
		Arguments:      json.RawMessage(`{"env":"staging"}`),
		RiskLevel:      "high",
		IdempotencyKey: "approval-idem-42",
	})
	if err != nil {
		t.Fatalf("Execute() = %v", err)
	}
	if string(resp.Output) != `{"ok":true}` {
		t.Fatalf("output = %s", resp.Output)
	}
	if gotIdem != "approval-idem-42" {
		t.Fatalf("Idempotency-Key header = %q, want approval-idem-42", gotIdem)
	}
	if gotTrace == "" {
		t.Fatalf("expected W3C traceparent header to be propagated")
	}
	if _, leaked := gotBody["idempotency_key"]; leaked {
		t.Fatalf("idempotency_key must not leak into JSON body: %#v", gotBody)
	}
}
