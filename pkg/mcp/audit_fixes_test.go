package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInitializeDoesNotBlockWaitingContextCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			select {
			case <-started:
			default:
				close(started)
			}
			<-release
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-1")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "Authorization", "Bearer tok", 5*time.Second, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	done1 := make(chan error, 1)
	go func() {
		done1 <- client.Initialize(context.Background())
	}()
	<-started

	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	if err := client.Initialize(ctx2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Initialize should honor ctx cancellation, got %v", err)
	}
	close(release)
	if err := <-done1; err != nil {
		t.Fatalf("first Initialize = %v", err)
	}
}

func TestListToolsRetriesOnSessionExpiredAndSendsProtocolVersionAndRedactsSecrets(t *testing.T) {
	var initCount atomic.Int32
	var gotProtoHeader atomic.Value
	var listCount atomic.Int32
	secret := "super-secret-mcp-token-999"

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotProtoHeader.Store(r.Header.Get("MCP-Protocol-Version"))
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			n := initCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "s-"+string(rune('0'+n)))
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+mustMarshalID(req.ID)+`,"result":{"protocolVersion":"2025-06-18"}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if listCount.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, "expired session for "+secret)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+mustMarshalID(req.ID)+`,"result":{"tools":[{"name":"ping","description":"ping"}]}}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "rejected bearer "+secret)
		}
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, "Authorization", "Bearer "+secret, 5*time.Second, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	tools, err := client.ListTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "ping" {
		t.Fatalf("ListTools() = %+v, %v", tools, err)
	}
	if initCount.Load() != 2 {
		t.Fatalf("expected 2 initializations after 404 retry, got %d", initCount.Load())
	}
	if gotProtoHeader.Load() != "2025-06-18" {
		t.Fatalf("MCP-Protocol-Version = %v", gotProtoHeader.Load())
	}

	// CAS reset: stale session ID must not wipe newly initialized session.
	client.resetSessionIfMatch("s-1")
	if client.currentSessionID() != "s-2" {
		t.Fatalf("CAS reset wiped newer session: %q", client.currentSessionID())
	}

	// 4xx rejection body must redact auth secrets.
	_, callErr := client.CallTool(context.Background(), "other", json.RawMessage(`{}`))
	if callErr == nil || strings.Contains(callErr.Error(), secret) {
		t.Fatalf("4xx error leaked secret or nil: %v", callErr)
	}
}

func TestRegistryAcceptsCriticalRiskLevel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, "", "", time.Second, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry([]Server{{
		Name: "prod-ops", Client: client, RiskLevel: "critical",
		ToolsKnown: true, Tools: []Tool{{Name: "drop_db", Description: "critical op"}},
	}})
	if err := reg.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	if len(reg.List()) != 1 {
		t.Fatalf("expected critical risk server tools to be registered, got %d", len(reg.List()))
	}
}

func mustMarshalID(id any) string {
	raw, _ := json.Marshal(id)
	return string(raw)
}
