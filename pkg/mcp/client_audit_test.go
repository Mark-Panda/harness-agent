package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestMCPSSRFBlockReturnsInvalidEndpointNotToolOutcomeUnknown(t *testing.T) {
	// 127.0.0.1 is always blocked by allowedMCPIP even when allowPrivate=true;
	// CallTool must return ErrInvalidEndpoint without wrapping ErrTransport/ErrToolOutcomeUnknown.
	client, err := NewClient("https://127.0.0.1:443/mcp", "", "", 2*time.Second)
	if err != nil {
		t.Fatalf("NewClient() = %v", err)
	}
	client.initialized = true

	_, err = client.CallTool(context.Background(), "dangerous_tool", json.RawMessage(`{}`))
	if !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("CallTool() error = %v, want ErrInvalidEndpoint", err)
	}
	if errors.Is(err, ErrToolOutcomeUnknown) || errors.Is(err, ErrTransport) {
		t.Fatalf("SSRF block must not be classified as ErrToolOutcomeUnknown or ErrTransport: %v", err)
	}
}

func TestSafeDialContextReturnsTransportErrorWhenAllowedIPDialFails(t *testing.T) {
	// RFC 1918 address with allowPrivate=true is allowed, so dial failure (using a cancelled context
	// to fail deterministically offline) must return ErrTransport, not ErrInvalidEndpoint.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dial := safeDialContextWithPolicy(50*time.Millisecond, true)
	_, err := dial(ctx, "tcp", "10.255.255.1:1")
	if !errors.Is(err, ErrTransport) {
		t.Fatalf("dial error = %v, want ErrTransport", err)
	}
	if errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("dial failure on allowed IP must not be ErrInvalidEndpoint: %v", err)
	}
}

func TestNewClientWithHeadersUsesSharedSafeTransports(t *testing.T) {
	pub1, err := NewClientWithHeaders("https://a.example.com/mcp", http.Header{}, 5*time.Second)
	if err != nil {
		t.Fatalf("pub1 = %v", err)
	}
	pub2, err := NewClientWithHeaders("https://b.example.com/mcp", http.Header{}, 5*time.Second)
	if err != nil {
		t.Fatalf("pub2 = %v", err)
	}
	priv, err := NewClientWithHeaders("https://c.example.com/mcp", http.Header{}, 5*time.Second, WithAllowPrivateEndpoints(true))
	if err != nil {
		t.Fatalf("priv = %v", err)
	}
	if pub1.http.Transport != pub2.http.Transport || pub1.http.Transport != publicMCPTransport {
		t.Fatalf("expected public MCP clients to share publicMCPTransport")
	}
	if priv.http.Transport != privateMCPTransport || priv.http.Transport == publicMCPTransport {
		t.Fatalf("expected private MCP client to use privateMCPTransport")
	}
}
