package sandboxrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
	"github.com/Mark-Panda/harness-agent/pkg/sandbox"
	"github.com/google/uuid"
)

type fakeLifecycleRunner struct {
	skillScripts   bool
	execResp       sandbox.Response
	execErr        error
	lastReq        sandbox.Request
	releasedUser   uuid.UUID
	releasedSess   uuid.UUID
	releaseUserHit bool
	releaseErr     error
}

func (f *fakeLifecycleRunner) Execute(_ context.Context, req sandbox.Request) (sandbox.Response, error) {
	f.lastReq = req
	return f.execResp, f.execErr
}

func (f *fakeLifecycleRunner) SupportsSkillScripts() bool { return f.skillScripts }

func (f *fakeLifecycleRunner) ReleaseSession(_ context.Context, userID, sessionID uuid.UUID) error {
	f.releasedUser = userID
	f.releasedSess = sessionID
	return f.releaseErr
}

func (f *fakeLifecycleRunner) ReleaseUser(_ context.Context, userID uuid.UUID) error {
	f.releasedUser = userID
	f.releaseUserHit = true
	return f.releaseErr
}

func (f *fakeLifecycleRunner) Close(context.Context) error { return nil }

type fakeMCPRepo struct {
	servers map[uuid.UUID]biz.MCP
	creds   map[uuid.UUID]biz.ProviderCredential
	err     error
}

func (r *fakeMCPRepo) GetMCPCredential(_ context.Context, mcpID uuid.UUID) (biz.MCP, biz.ProviderCredential, error) {
	if r.err != nil {
		return biz.MCP{}, biz.ProviderCredential{}, r.err
	}
	server, ok := r.servers[mcpID]
	if !ok {
		return biz.MCP{}, biz.ProviderCredential{}, biz.ErrResourceNotFound
	}
	return server, r.creds[mcpID], nil
}

type fakeOpener struct {
	plaintext []byte
	err       error
}

func (o *fakeOpener) Open(_ string, _ []byte) ([]byte, error) {
	if o.err != nil {
		return nil, o.err
	}
	return o.plaintext, nil
}

type fakeMCPCaller struct {
	result       mcp.CallResult
	err          error
	capturedName string
	capturedArgs json.RawMessage
	capturedMeta map[string]any
}

func (c *fakeMCPCaller) CallToolWithMeta(_ context.Context, name string, arguments json.RawMessage, meta map[string]any) (mcp.CallResult, error) {
	c.capturedName = name
	c.capturedArgs = arguments
	c.capturedMeta = meta
	return c.result, c.err
}

func (c *fakeMCPCaller) CloseIdleConnections() {}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestServerValidationAndHealth(t *testing.T) {
	if _, err := NewServer(Config{}); !errors.Is(err, sandbox.ErrInvalidConfig) {
		t.Fatalf("missing token err = %v", err)
	}
	if _, err := NewServer(Config{Token: "tok"}); !errors.Is(err, sandbox.ErrInvalidConfig) {
		t.Fatalf("missing backends err = %v", err)
	}
	srv, err := NewServer(Config{Token: "secret-tok", Runner: &fakeLifecycleRunner{skillScripts: true}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/health")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("health = %v, %v", resp, err)
	}
	_ = resp.Body.Close()

	// 缺少或错误的 Bearer 令牌返回 401；非 POST 返回 405。
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/execute", strings.NewReader(`{}`))
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no auth status = %v, %v", resp, err)
	}
	_ = resp.Body.Close()

	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/execute", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad auth status = %v, %v", resp, err)
	}
	_ = resp.Body.Close()

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/execute", nil)
	req.Header.Set("Authorization", "Bearer secret-tok")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method status = %v, %v", resp, err)
	}
	_ = resp.Body.Close()
}

func TestServerExecuteAndReleaseViaSandboxClient(t *testing.T) {
	runner := &fakeLifecycleRunner{
		skillScripts: true,
		execResp:     sandbox.Response{Output: json.RawMessage(`{"status":"ok","stdout":"hello"}`)},
	}
	srv, err := NewServer(Config{Token: "runner-token", Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client, err := sandbox.NewClient(sandbox.Config{
		Endpoint: ts.URL, Token: "runner-token", AllowInsecure: true,
		Timeout: 5 * time.Second, SkillScripts: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	userID, sessionID, runID := uuid.New(), uuid.New(), uuid.New()
	got, err := client.Execute(context.Background(), sandbox.Request{
		Tool: "shell_exec", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"echo hello"}`), RiskLevel: "high", TimeoutMS: 2000,
	})
	if err != nil || !strings.Contains(string(got.Output), "hello") {
		t.Fatalf("builtin execute = %+v, %v", got, err)
	}

	// 技能包脚本转发。
	skillID := uuid.New()
	got, err = client.Execute(context.Background(), sandbox.Request{
		UserID: &userID, SessionID: &sessionID, RunID: &runID, RiskLevel: "high",
		Arguments: json.RawMessage(`{}`),
		SkillScript: &sandbox.SkillScriptTarget{
			SkillID: skillID, SkillName: "ops", ScriptPath: "run.sh", Interpreter: "sh",
			Files: []sandbox.SkillFile{{Path: "run.sh", Content: []byte("echo ok"), Mode: 0o700}},
		},
	})
	if err != nil || runner.lastReq.SkillScript == nil || runner.lastReq.SkillScript.SkillID != skillID {
		t.Fatalf("skill execute = %+v, err=%v, req=%+v", got, err, runner.lastReq)
	}

	// 未注册工具必须返回 4xx。
	if _, err := client.Execute(context.Background(), sandbox.Request{
		Tool: "evil_unknown_tool", UserID: &userID, RunID: &runID, Arguments: json.RawMessage(`{}`),
	}); !errors.Is(err, sandbox.ErrSandboxUnavailable) || errors.Is(err, sandbox.ErrToolOutcomeUnknown) {
		t.Fatalf("unregistered tool err = %v", err)
	}

	// 副作用未知错误映射 504，客户端必须识别为 ErrToolOutcomeUnknown。
	runner.execErr = sandbox.ErrToolOutcomeUnknown
	if _, err := client.Execute(context.Background(), sandbox.Request{
		Tool: "shell_exec", UserID: &userID, RunID: &runID, Arguments: json.RawMessage(`{"command":"sleep 9"}`),
	}); !errors.Is(err, sandbox.ErrToolOutcomeUnknown) {
		t.Fatalf("unknown outcome err = %v, want ErrToolOutcomeUnknown", err)
	}
	runner.execErr = nil

	// ReleaseSession / ReleaseUser 端到端链路。
	if err := client.ReleaseSession(context.Background(), userID, sessionID); err != nil {
		t.Fatalf("ReleaseSession = %v", err)
	}
	if runner.releasedUser != userID || runner.releasedSess != sessionID {
		t.Fatalf("released = (%s, %s)", runner.releasedUser, runner.releasedSess)
	}
	if err := client.ReleaseUser(context.Background(), userID); err != nil {
		t.Fatalf("ReleaseUser = %v", err)
	}
	if !runner.releaseUserHit || runner.releasedUser != userID {
		t.Fatalf("ReleaseUser not recorded")
	}
}

func TestServerExecuteMCPProxyVerificationAndExecution(t *testing.T) {
	serverID := uuid.New()
	userID := uuid.New()
	endpoint := "https://mcp.example.com/v1"
	fp := sha256Hex(endpoint)

	repo := &fakeMCPRepo{
		servers: map[uuid.UUID]biz.MCP{
			serverID: {
				ID: serverID, Name: "deploy-mcp", Endpoint: endpoint,
				AuthType: "bearer", Status: "enabled", RiskLevel: "high",
				ToolTimeouts: map[string]int{"deploy_": 45},
			},
		},
		creds: map[uuid.UUID]biz.ProviderCredential{
			serverID: {KeyVersion: "k1", Encrypted: []byte("cipher")},
		},
	}
	opener := &fakeOpener{plaintext: []byte("mcp-secret-token")}
	var capturedHeaders http.Header
	var capturedTimeout time.Duration
	caller := &fakeMCPCaller{
		result: mcp.CallResult{Content: []mcp.Content{{Type: "text", Text: "deployed"}}},
	}
	mcpExec, err := NewMCPExecutor(repo, opener, MCPExecutorConfig{
		DefaultTimeout:   10 * time.Second,
		MaxResponseBytes: 4096,
		ClientFactory: func(_ string, headers http.Header, timeout time.Duration, _ bool) (MCPCaller, error) {
			capturedHeaders = headers
			capturedTimeout = timeout
			return caller, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Config{Token: "proxy-token", MCP: mcpExec})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client, err := sandbox.NewClient(sandbox.Config{
		Endpoint: ts.URL, Token: "proxy-token", AllowInsecure: true, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	target := &sandbox.MCPTarget{
		UserID: userID, ServerID: serverID, OriginalName: "deploy_service", EndpointFingerprint: fp,
	}
	resp, err := client.Execute(context.Background(), sandbox.Request{
		MCP: target, Arguments: json.RawMessage(`{"env":"prod"}`), RiskLevel: "high",
	})
	if err != nil || resp.ErrorCode != "" || !strings.Contains(string(resp.Output), "deployed") {
		t.Fatalf("MCP execute = %+v, err=%v", resp, err)
	}
	if capturedHeaders.Get("Authorization") != "Bearer mcp-secret-token" || capturedTimeout != 45*time.Second {
		t.Fatalf("headers=%v timeout=%v", capturedHeaders, capturedTimeout)
	}
	if caller.capturedName != "deploy_service" || caller.capturedMeta["user_id"] != userID.String() {
		t.Fatalf("caller captured name=%q meta=%v", caller.capturedName, caller.capturedMeta)
	}

	// MCP 业务错误返回 200 + tool_business_error，供上层回填模型。
	caller.result = mcp.CallResult{IsError: true, Content: []mcp.Content{{Type: "text", Text: "invalid env"}}}
	resp, err = client.Execute(context.Background(), sandbox.Request{
		MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	})
	if err != nil || resp.ErrorCode != "tool_business_error" || !strings.Contains(string(resp.Output), "invalid env") {
		t.Fatalf("business error resp = %+v, err=%v", resp, err)
	}

	// 端点指纹篡改必须返回 403，禁止调用远端。
	badTarget := *target
	badTarget.EndpointFingerprint = strings.Repeat("b", 64)
	if _, err := client.Execute(context.Background(), sandbox.Request{
		MCP: &badTarget, Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	}); !errors.Is(err, sandbox.ErrSandboxUnavailable) || errors.Is(err, sandbox.ErrToolOutcomeUnknown) {
		t.Fatalf("fingerprint mismatch err = %v", err)
	}

	// 禁用服务必须拒绝。
	disabled := repo.servers[serverID]
	disabled.Status = "disabled"
	repo.servers[serverID] = disabled
	if _, err := client.Execute(context.Background(), sandbox.Request{
		MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	}); !errors.Is(err, sandbox.ErrSandboxUnavailable) {
		t.Fatalf("disabled mcp err = %v", err)
	}
	disabled.Status = "enabled"
	repo.servers[serverID] = disabled

	// 未知 MCP 返回 404。
	missingTarget := *target
	missingTarget.ServerID = uuid.New()
	if _, err := client.Execute(context.Background(), sandbox.Request{
		MCP: &missingTarget, Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	}); !errors.Is(err, sandbox.ErrSandboxUnavailable) {
		t.Fatalf("missing mcp err = %v", err)
	}

	// 上游结果不确定返回 504 -> 客户端 ErrToolOutcomeUnknown。
	caller.err = mcp.ErrToolOutcomeUnknown
	if _, err := client.Execute(context.Background(), sandbox.Request{
		MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high",
	}); !errors.Is(err, sandbox.ErrToolOutcomeUnknown) {
		t.Fatalf("unknown mcp outcome err = %v", err)
	}
	caller.err = nil

	// 仅配置 MCP 代理时，/release 幂等返回 200 且 /execute 返回 503。
	rawReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/release", bytes.NewBufferString(`{"user_id":"`+userID.String()+`"}`))
	rawReq.Header.Set("Authorization", "Bearer proxy-token")
	rawResp, err := http.DefaultClient.Do(rawReq)
	if err != nil || rawResp.StatusCode != http.StatusOK {
		t.Fatalf("mcp-only release status = %v, %v", rawResp, err)
	}
	_ = rawResp.Body.Close()

	// 仅配置 MCP 代理时，/execute 必须返回 503。
	rawReq, _ = http.NewRequest(http.MethodPost, ts.URL+"/execute", bytes.NewBufferString(`{"tool":"shell_exec","arguments":{}}`))
	rawReq.Header.Set("Authorization", "Bearer proxy-token")
	rawResp, err = http.DefaultClient.Do(rawReq)
	if err != nil || rawResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("mcp-only execute status = %v, %v", rawResp, err)
	}
	_ = rawResp.Body.Close()
}

func TestServerAndMCPExecutorErrorBranches(t *testing.T) {
	if _, err := NewMCPExecutor(nil, &fakeOpener{}, MCPExecutorConfig{}); !errors.Is(err, sandbox.ErrInvalidConfig) {
		t.Fatalf("nil repo err = %v", err)
	}

	serverID := uuid.New()
	userID := uuid.New()
	endpoint := "https://mcp.example.com/v2"
	fp := sha256Hex(endpoint)

	repo := &fakeMCPRepo{
		servers: map[uuid.UUID]biz.MCP{
			serverID: {ID: serverID, Name: "m", Endpoint: endpoint, AuthType: "bearer", Status: "enabled"},
		},
		creds: map[uuid.UUID]biz.ProviderCredential{
			serverID: {KeyVersion: "k1", Encrypted: []byte("cipher")},
		},
	}
	opener := &fakeOpener{err: errors.New("decrypt failed")}
	mcpExec, err := NewMCPExecutor(repo, opener, MCPExecutorConfig{MaxResponseBytes: 64})
	if err != nil {
		t.Fatal(err)
	}

	runner := &fakeLifecycleRunner{skillScripts: false, releaseErr: errors.New("redis down")}
	srv, err := NewServer(Config{Token: "tok", Runner: runner, MCP: mcpExec, MaxResponseBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	doPost := func(path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// POST /health -> 405
	if code := doPost("/health", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health = %d, want 405", code)
	}
	// 未知字段、尾随垃圾、错误路径路由、不支持技能脚本 -> 400
	if code := doPost("/execute", `{"unknown":1}`); code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d, want 400", code)
	}
	if code := doPost("/execute", `{"tool":"shell_exec","arguments":{}} trailing`); code != http.StatusBadRequest {
		t.Fatalf("trailing data = %d, want 400", code)
	}
	if code := doPost("/execute", `{"mcp":{"user_id":"`+userID.String()+`"},"arguments":{}}`); code != http.StatusBadRequest {
		t.Fatalf("mcp on /execute = %d, want 400", code)
	}
	if code := doPost("/execute", `{"skill_script":{"skill_id":"`+uuid.NewString()+`","script_path":"a.sh","interpreter":"sh"},"arguments":{}}`); code != http.StatusBadRequest {
		t.Fatalf("unsupported skill_script = %d, want 400", code)
	}
	if code := doPost("/execute/mcp", `{"tool":"shell_exec","arguments":{}}`); code != http.StatusBadRequest {
		t.Fatalf("tool on /execute/mcp = %d, want 400", code)
	}
	if code := doPost("/release", `{}`); code != http.StatusBadRequest {
		t.Fatalf("missing user_id on /release = %d, want 400", code)
	}
	// Release 失败返回 502。
	if code := doPost("/release", `{"user_id":"`+userID.String()+`"}`); code != http.StatusBadGateway {
		t.Fatalf("release error = %d, want 502", code)
	}
	// 响应过大返回 502。
	runner.execResp = sandbox.Response{Output: json.RawMessage(`{"data":"` + strings.Repeat("x", 200) + `"}`)}
	if code := doPost("/execute", `{"tool":"shell_exec","arguments":{}}`); code != http.StatusBadGateway {
		t.Fatalf("oversize response = %d, want 502", code)
	}
	// 凭据解密失败返回 503。
	mcpBody := `{"mcp":{"user_id":"` + userID.String() + `","server_id":"` + serverID.String() + `","original_name":"run","endpoint_fingerprint":"` + fp + `"},"arguments":{}}`
	if code := doPost("/execute/mcp", mcpBody); code != http.StatusServiceUnavailable {
		t.Fatalf("decrypt failure = %d, want 503", code)
	}
	// 非法指纹 -> 400。
	badFPBody := `{"mcp":{"user_id":"` + userID.String() + `","server_id":"` + serverID.String() + `","original_name":"run","endpoint_fingerprint":"short"},"arguments":{}}`
	if code := doPost("/execute/mcp", badFPBody); code != http.StatusBadRequest {
		t.Fatalf("bad fingerprint = %d, want 400", code)
	}
	// MCP 响应超限 -> 504 (ErrToolOutcomeUnknown 包装 ErrResponseTooLarge)。
	opener.err = nil
	opener.plaintext = []byte("ok")
	mcpExec.clientFactory = func(string, http.Header, time.Duration, bool) (MCPCaller, error) {
		return &fakeMCPCaller{result: mcp.CallResult{Content: []mcp.Content{{Type: "text", Text: strings.Repeat("z", 200)}}}}, nil
	}
	if code := doPost("/execute/mcp", mcpBody); code != http.StatusGatewayTimeout {
		t.Fatalf("oversize mcp response = %d, want 504", code)
	}
}

type fakeFullLifecycleRunner struct {
	fakeLifecycleRunner
	cleanedRuns []uuid.UUID
	renewedSess []uuid.UUID
	cleanupErr  error
	renewErr    error
}

func (f *fakeFullLifecycleRunner) CleanupRunBackgroundCommands(_ context.Context, _, _, runID uuid.UUID) error {
	f.cleanedRuns = append(f.cleanedRuns, runID)
	return f.cleanupErr
}

func (f *fakeFullLifecycleRunner) RenewSession(_ context.Context, _, sessionID uuid.UUID) error {
	f.renewedSess = append(f.renewedSess, sessionID)
	return f.renewErr
}

func TestServerCleanupBGAndRenew(t *testing.T) {
	runner := &fakeFullLifecycleRunner{fakeLifecycleRunner: fakeLifecycleRunner{skillScripts: true}}
	srv, err := NewServer(Config{Token: "tok", Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client, err := sandbox.NewClient(sandbox.Config{
		Endpoint: ts.URL, Token: "tok", AllowInsecure: true, SkillScripts: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	uid, sid, rid := uuid.New(), uuid.New(), uuid.New()
	if err := client.CleanupRunBackgroundCommands(context.Background(), uid, sid, rid); err != nil {
		t.Fatalf("CleanupRunBackgroundCommands: %v", err)
	}
	if err := client.RenewSession(context.Background(), uid, sid); err != nil {
		t.Fatalf("RenewSession: %v", err)
	}
	if len(runner.cleanedRuns) != 1 || runner.cleanedRuns[0] != rid {
		t.Fatalf("cleanedRuns = %v", runner.cleanedRuns)
	}
	if len(runner.renewedSess) != 1 || runner.renewedSess[0] != sid {
		t.Fatalf("renewedSess = %v", runner.renewedSess)
	}
	// 缺少必填字段返回 400。
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/cleanup-bg", `{"user_id":"` + uid.String() + `"}`},
		{"/renew", `{"user_id":"` + uid.String() + `"}`},
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s invalid body = %v, %v", tc.path, resp, err)
		}
		_ = resp.Body.Close()
	}
}
