package model

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
)

func TestClientStatusErrorParsesStructured4xxAnd408(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		body       string
		wantClass  error
	}{
		{
			name:       "http 400 context_length_exceeded code",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"prompt too long"}}`,
			wantClass:  ErrContextExceeded,
		},
		{
			name:       "http 400 context length message without code",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"type":"invalid_request_error","message":"This model's maximum context length is 128000 tokens."}}`,
			wantClass:  ErrContextExceeded,
		},
		{
			name:       "http 413 payload too large",
			statusCode: http.StatusRequestEntityTooLarge,
			body:       `request entity too large`,
			wantClass:  ErrContextExceeded,
		},
		{
			name:       "http 408 request timeout is retryable",
			statusCode: http.StatusRequestTimeout,
			body:       `timeout`,
			wantClass:  ErrRetryable,
		},
		{
			name:       "http 400 insufficient_quota is rate limited",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"code":"insufficient_quota","message":"quota exceeded"}}`,
			wantClass:  ErrRateLimited,
		},
		{
			name:       "http 400 ordinary invalid request remains permanent",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"type":"invalid_request_error","message":"temperature must be between 0 and 2"}}`,
			wantClass:  ErrPermanent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			client, err := NewClient(server.URL, "secret-key", 5*time.Second)
			if err != nil {
				t.Fatalf("NewClient() = %v", err)
			}
			_, err = client.Chat(context.Background(), ChatRequest{
				Model:    ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "gpt-test", ContextWindowTokens: 1_000_000, MaxOutputTokens: 1024},
				Messages: []ChatMessage{{Role: "user", Content: "hello"}},
			})
			if !errors.Is(err, tc.wantClass) {
				t.Fatalf("Chat() error = %v, want %v", err, tc.wantClass)
			}
		})
	}
}

func TestRouterSwitchesCandidateOnHTTP400ContextLengthExceeded(t *testing.T) {
	smallServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"maximum context length exceeded"}}`)
	}))
	defer smallServer.Close()

	largeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"req-large","choices":[{"message":{"content":"ok from larger model"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`)
	}))
	defer largeServer.Close()

	router, err := NewRouter([]Candidate{
		{
			Priority: 1,
			Ref:      ModelRef{ProviderID: "p1", ModelID: "m1", RemoteModelName: "small", ContextWindowTokens: 1_000_000, MaxOutputTokens: 1024},
			BaseURL:  smallServer.URL, APIKey: "k1",
		},
		{
			Priority: 2,
			Ref:      ModelRef{ProviderID: "p2", ModelID: "m2", RemoteModelName: "large", ContextWindowTokens: 2_000_000, MaxOutputTokens: 1024},
			BaseURL:  largeServer.URL, APIKey: "k2",
		},
	}, nil, RouterConfig{MinContextTokens: 1_000_000, MaxAttemptsPerModel: 1, MaxAttemptsPerRun: 4, MaxSwitchesPerRun: 2}, nil)
	if err != nil {
		t.Fatalf("NewRouter() = %v", err)
	}

	completion, err := router.Complete(context.Background(), []react.Message{{Role: react.RoleUser, Content: "hello"}}, nil)
	if err != nil {
		t.Fatalf("Complete() = %v", err)
	}
	if completion.Content != "ok from larger model" {
		t.Fatalf("Content = %q, want ok from larger model", completion.Content)
	}
}

func TestNewClientSharesDefaultTransport(t *testing.T) {
	c1, err := NewClient("https://api.example.com/v1", "k1", 5*time.Second)
	if err != nil {
		t.Fatalf("NewClient 1 = %v", err)
	}
	c2, err := NewClient("https://api.example.com/v1", "k2", 10*time.Second)
	if err != nil {
		t.Fatalf("NewClient 2 = %v", err)
	}
	if c1.http.Transport != c2.http.Transport || c1.http.Transport != defaultModelTransport {
		t.Fatalf("expected clients to share defaultModelTransport")
	}
}
