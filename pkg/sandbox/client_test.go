package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestBlockedSandboxAddress 验证拨号期地址校验拒绝元数据与链路本地地址，同时保留内网与回环。
func TestBlockedSandboxAddress(t *testing.T) {
	cases := []struct {
		address string
		blocked bool
	}{
		{"169.254.169.254", true},
		{"169.254.1.1", true},
		{"100.100.100.200", true},
		{"fe80::1", true},
		{"ff02::1", true},
		{"224.0.0.1", true},
		{"255.255.255.255", true},
		{"0.0.0.0", true},
		{"127.0.0.1", false},
		{"10.0.0.8", false},
		{"192.168.1.20", false},
		{"172.16.0.5", false},
		{"8.8.8.8", false},
	}
	for _, testCase := range cases {
		if got := blockedSandboxAddress(net.ParseIP(testCase.address)); got != testCase.blocked {
			t.Errorf("blockedSandboxAddress(%s) = %v, want %v", testCase.address, got, testCase.blocked)
		}
	}
}

// TestClientExecuteAuthenticatesAndParses 验证 Sandbox 调用携带认证头并正确解析输出。
func TestClientExecuteAuthenticatesAndParses(t *testing.T) {
	var received Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sandbox-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"ok":true}}`))
	}))
	defer server.Close()
	client, err := NewClient(Config{Endpoint: server.URL, Token: "sandbox-token", AllowInsecure: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	response, err := client.Execute(context.Background(), Request{
		Tool: "mcp_admin_delete", Arguments: json.RawMessage(`{"id":1}`), RiskLevel: "high", TimeoutMS: 1000,
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(response.Output), `"ok":true`) {
		t.Fatalf("output = %s", response.Output)
	}
	if received.Tool != "mcp_admin_delete" || received.RiskLevel != "high" || string(received.Arguments) != `{"id":1}` {
		t.Fatalf("received request = %+v", received)
	}
}

// TestRequestJSONScopesIdentityToBuiltinTools 验证 MCP 请求不携带顶层 user_id/run_id。
func TestRequestJSONScopesIdentityToBuiltinTools(t *testing.T) {
	mcpRequest := Request{
		MCP: &MCPTarget{
			UserID: uuid.New(), ServerID: uuid.New(), OriginalName: "search",
			EndpointFingerprint: strings.Repeat("a", 64),
		},
		Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	}
	encoded, err := json.Marshal(mcpRequest)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["user_id"]; exists {
		t.Fatalf("MCP request contains top-level user_id: %s", encoded)
	}
	if _, exists := fields["run_id"]; exists {
		t.Fatalf("MCP request contains top-level run_id: %s", encoded)
	}

	userID, runID := uuid.New(), uuid.New()
	encoded, err = json.Marshal(Request{
		Tool: "shell_exec", UserID: &userID, RunID: &runID,
		Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	})
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["user_id"]; !exists {
		t.Fatalf("builtin request is missing user_id: %s", encoded)
	}
	if _, exists := fields["run_id"]; !exists {
		t.Fatalf("builtin request is missing run_id: %s", encoded)
	}
}

func TestClientUsesMCPIdentityWithoutAliasFallback(t *testing.T) {
	target := MCPTarget{
		UserID: uuid.New(), ServerID: uuid.New(), OriginalName: "delete",
		EndpointFingerprint: strings.Repeat("a", 64),
	}
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request Request
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || r.URL.Path != "/execute/mcp" ||
					request.Tool != "" || request.MCP == nil || *request.MCP != target {
					t.Errorf("unexpected dispatch route %s, request %+v, error %v", r.URL.Path, request, err)
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"output":{}}`))
			}))
			defer server.Close()
			client, err := NewClient(Config{Endpoint: server.URL, Token: "t", AllowInsecure: true})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Execute(context.Background(), Request{MCP: &target, Arguments: json.RawMessage(`{}`), RiskLevel: "high"})
			if status == http.StatusOK && err != nil || status != http.StatusOK && !errors.Is(err, ErrSandboxUnavailable) {
				t.Fatalf("execute with status %d = %v", status, err)
			}
		})
	}
}

// TestClientRejectsInsecureConfigAndBadRequests 验证不安全配置、非法参数与上游错误被拒绝。
func TestClientRejectsInsecureConfigAndBadRequests(t *testing.T) {
	if _, err := NewClient(Config{Endpoint: "http://sandbox:8080", Token: "t"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("plain http without allow_insecure error = %v", err)
	}
	if _, err := NewClient(Config{Endpoint: "https://sandbox:8080"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing token error = %v", err)
	}
	client, err := NewClient(Config{Endpoint: "https://sandbox.example", Token: "t"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if _, err := client.Execute(context.Background(), Request{Tool: "", Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("empty tool error = %v", err)
	}
	if _, err := client.Execute(context.Background(), Request{Tool: "x", Arguments: json.RawMessage(`not-json`)}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid arguments error = %v", err)
	}
}

// TestClientHandlesUpstreamFailureAndOversize 验证上游 5xx、超大响应与非法输出被分类。
func TestClientHandlesUpstreamFailureAndOversize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"down"}`))
	}))
	defer server.Close()
	client, err := NewClient(Config{Endpoint: server.URL, Token: "t", AllowInsecure: true})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if _, err := client.Execute(context.Background(), Request{Tool: "x", Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrSandboxUnavailable) || !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("upstream error = %v", err)
	}

	largeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"output":{"data":"` + strings.Repeat("x", 2048) + `"}}`))
	}))
	defer largeServer.Close()
	small, err := NewClient(Config{Endpoint: largeServer.URL, Token: "t", AllowInsecure: true, MaxResponseBytes: 128})
	if err != nil {
		t.Fatalf("new small client: %v", err)
	}
	if _, err := small.Execute(context.Background(), Request{Tool: "x", Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrResponseTooLarge) || !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("oversize error = %v", err)
	}

	invalidOutput := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"output":`))
	}))
	defer invalidOutput.Close()
	invalidClient, err := NewClient(Config{Endpoint: invalidOutput.URL, Token: "t", AllowInsecure: true})
	if err != nil {
		t.Fatalf("new invalid client: %v", err)
	}
	if _, err := invalidClient.Execute(context.Background(), Request{Tool: "x", Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrSandboxUnavailable) || !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("invalid output error = %v", err)
	}
}

// TestClientRespectsContextTimeout 验证调用受上下文超时约束。
func TestClientRespectsContextTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"output":{}}`))
	}))
	defer server.Close()
	client, err := NewClient(Config{Endpoint: server.URL, Token: "t", AllowInsecure: true, Timeout: time.Second})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := client.Execute(ctx, Request{Tool: "x", Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("timeout error = %v", err)
	}
}

// TestClientLifecycleSkillScriptsAndRelease 验证启用 SkillScripts 后的技能脚本转发与 /release 生命周期接口。
func TestClientLifecycleSkillScriptsAndRelease(t *testing.T) {
	var releaseReqs []ReleaseRequest
	var failRelease bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/execute":
			var req Request
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SkillScript == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"output":{"ok":true}}`))
		case "/release":
			if failRelease {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var req ReleaseRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			releaseReqs = append(releaseReqs, req)
			_, _ = w.Write([]byte(`{"released":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// 未启用 SkillScripts 时为兼容模式：Release 为空操作且 SupportsSkillScripts=false。
	legacy, err := NewClient(Config{Endpoint: server.URL, Token: "tok", AllowInsecure: true})
	if err != nil {
		t.Fatal(err)
	}
	if legacy.SupportsSkillScripts() {
		t.Fatal("legacy client should not report SupportsSkillScripts")
	}
	userID, sessionID := uuid.New(), uuid.New()
	if err := legacy.ReleaseSession(context.Background(), userID, sessionID); err != nil {
		t.Fatalf("legacy ReleaseSession = %v", err)
	}
	if err := legacy.ReleaseUser(context.Background(), userID); err != nil {
		t.Fatalf("legacy ReleaseUser = %v", err)
	}
	if len(releaseReqs) != 0 {
		t.Fatalf("legacy client should not call /release, got %d", len(releaseReqs))
	}
	_ = legacy.Close(context.Background())

	// 启用 SkillScripts 后转发 skill_script 并调用 /release。
	client, err := NewClient(Config{
		Endpoint: server.URL, Token: "tok", AllowInsecure: true,
		Timeout: 5 * time.Second, SkillScripts: true, AcquireGrace: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !client.SupportsSkillScripts() {
		t.Fatal("expected SupportsSkillScripts=true")
	}
	resp, err := client.Execute(context.Background(), Request{
		UserID: &userID, SessionID: &sessionID, Arguments: json.RawMessage(`{}`), TimeoutMS: 500,
		SkillScript: &SkillScriptTarget{SkillID: uuid.New(), ScriptPath: "run.sh", Interpreter: "sh"},
	})
	if err != nil || !strings.Contains(string(resp.Output), `"ok":true`) {
		t.Fatalf("skill execute = %+v, %v", resp, err)
	}
	if err := client.ReleaseSession(context.Background(), userID, sessionID); err != nil {
		t.Fatalf("ReleaseSession = %v", err)
	}
	if err := client.ReleaseUser(context.Background(), userID); err != nil {
		t.Fatalf("ReleaseUser = %v", err)
	}
	if err := client.ReleaseSession(context.Background(), uuid.Nil, sessionID); err != nil {
		t.Fatalf("nil user ReleaseSession = %v", err)
	}
	if err := client.ReleaseUser(context.Background(), uuid.Nil); err != nil {
		t.Fatalf("nil user ReleaseUser = %v", err)
	}
	if len(releaseReqs) != 2 || releaseReqs[0].SessionID == nil || *releaseReqs[0].SessionID != sessionID || releaseReqs[1].SessionID != nil {
		t.Fatalf("unexpected release requests: %+v", releaseReqs)
	}
	failRelease = true
	if err := client.ReleaseUser(context.Background(), userID); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("failed release err = %v, want ErrSandboxUnavailable", err)
	}
	_ = client.Close(context.Background())
}
