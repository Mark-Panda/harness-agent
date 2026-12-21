package sandboxrunner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

func TestMCPExecutorEffectiveTimeoutDeterministic(t *testing.T) {
	exec := &MCPExecutor{defaultTimeout: 10 * time.Second}
	overrides := map[string]int{
		"deploy_":      120,
		"deploy_fast_": 30,
	}
	for i := 0; i < 100; i++ {
		if got := exec.effectiveTimeout(0, overrides, "deploy_fast_app"); got != 30*time.Second {
			t.Fatalf("iteration %d: effectiveTimeout = %v, want 30s (longest prefix must win deterministically)", i, got)
		}
	}
}

func TestMCPProxyKnownRejectionDoesNotTriggerToolOutcomeUnknown(t *testing.T) {
	serverID := uuid.New()
	userID := uuid.New()
	endpoint := "https://mcp.example.com/known-reject"
	fp := sha256Hex(endpoint)
	repo := &fakeMCPRepo{
		servers: map[uuid.UUID]biz.MCP{
			serverID: {ID: serverID, Name: "m", Endpoint: endpoint, AuthType: "bearer", Status: "enabled"},
		},
		creds: map[uuid.UUID]biz.ProviderCredential{
			serverID: {KeyVersion: "k1", Encrypted: []byte("cipher")},
		},
	}
	caller := &fakeMCPCaller{err: mcp.ErrRateLimited}
	mcpExec, err := NewMCPExecutor(repo, &fakeOpener{plaintext: []byte("tok")}, MCPExecutorConfig{
		ClientFactory: func(string, http.Header, time.Duration, bool) (MCPCaller, error) {
			return caller, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Config{Token: "proxy-tok", MCP: mcpExec})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client, err := sandbox.NewClient(sandbox.Config{Endpoint: ts.URL, Token: "proxy-tok", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	target := &sandbox.MCPTarget{UserID: userID, ServerID: serverID, OriginalName: "deploy", EndpointFingerprint: fp}
	_, err = client.Execute(context.Background(), sandbox.Request{MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high"})
	if !errors.Is(err, sandbox.ErrSandboxUnavailable) || errors.Is(err, sandbox.ErrToolOutcomeUnknown) {
		t.Fatalf("rate-limited MCP rejection err = %v, must NOT wrap ErrToolOutcomeUnknown", err)
	}

	// JSON-RPC 参数错误应返回业务错误而非触发人工对账。
	caller.err = mcp.ErrRPC
	resp, err := client.Execute(context.Background(), sandbox.Request{MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high"})
	if err != nil || resp.ErrorCode != "tool_business_error" {
		t.Fatalf("JSON-RPC error resp = %+v, err = %v", resp, err)
	}
}
