package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestClient4xxPreservesStatusCodeAndTriggers401Refresh(t *testing.T) {
	var tokenCalls atomic.Int32
	var patchCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			n := tokenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok-1", "expire": 3600})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok-2", "expire": 3600})
		case "/open-apis/im/v1/messages/om_401":
			attempt := patchCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if attempt == 1 {
				// HTTP 401 without a Feishu business code must still trigger token refresh.
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
		case "/open-apis/im/v1/messages/om_400":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"bad request"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		BaseURL: server.URL, AppID: "cli_test", AppSecret: "sec_test", HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. HTTP 401 with non-Feishu JSON refreshes token and succeeds on retry.
	if err := client.UpdateCard(context.Background(), "om_401", map[string]any{"ok": true}); err != nil {
		t.Fatalf("UpdateCard 401 refresh error = %v", err)
	}
	if tokenCalls.Load() != 2 || patchCalls.Load() != 2 {
		t.Fatalf("tokenCalls=%d patchCalls=%d, want 2 and 2", tokenCalls.Load(), patchCalls.Load())
	}

	// 2. HTTP 400 with JSON lacking "code" must fail instead of returning nil.
	err = client.UpdateCard(context.Background(), "om_400", map[string]any{"ok": true})
	if err == nil {
		t.Fatal("UpdateCard on HTTP 400 must return an error")
	}
	var apiErr *APIError
	if !AsAPIError(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected APIError status 400, got %v", err)
	}
}

func TestTenantAccessTokenReturnsClassifiedAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 99991400, "msg": "rate limited"})
	}))
	defer server.Close()

	client, err := NewClient(ClientConfig{
		BaseURL: server.URL, AppID: "cli_test", AppSecret: "sec_test", HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.TenantAccessToken(context.Background())
	if !IsRateLimited(err) {
		t.Fatalf("expected IsRateLimited(err)=true, got %v", err)
	}
}

func AsAPIError(err error, target **APIError) bool {
	if err == nil {
		return false
	}
	apiErr, ok := err.(*APIError)
	if ok {
		*target = apiErr
	}
	return ok
}
