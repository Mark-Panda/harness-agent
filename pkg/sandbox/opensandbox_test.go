package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type fakeOpenSandboxInstance struct {
	id         string
	mu         sync.Mutex
	files      map[string][]byte
	dirs       map[string]bool
	commands   []opensandbox.RunCommandRequest
	renewCount int
	killed     bool
	closed     bool
	onCommand  func(ctx context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error)
}

func newFakeOpenSandboxInstance(id string) *fakeOpenSandboxInstance {
	return &fakeOpenSandboxInstance{
		id:    id,
		files: map[string][]byte{},
		dirs:  map[string]bool{"/": true},
	}
}

func (f *fakeOpenSandboxInstance) ID() string { return f.id }

func (f *fakeOpenSandboxInstance) RunCommand(ctx context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
	f.mu.Lock()
	if f.killed {
		f.mu.Unlock()
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
	}
	f.commands = append(f.commands, req)
	handler := f.onCommand
	f.mu.Unlock()
	if handler != nil {
		return handler(ctx, req)
	}
	zero := 0
	return &opensandbox.Execution{
		Stdout:   []opensandbox.OutputMessage{{Text: "ok\n"}},
		ExitCode: &zero,
		Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
	}, nil
}

func (f *fakeOpenSandboxInstance) DownloadFile(_ context.Context, remotePath string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
	}
	data, ok := f.files[remotePath]
	if !ok {
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "not found"}}
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (f *fakeOpenSandboxInstance) UploadFiles(_ context.Context, entries []opensandbox.UploadFileEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, entry := range entries {
		data, err := io.ReadAll(entry.File)
		if err != nil {
			return err
		}
		f.files[entry.Options.Metadata.Path] = data
	}
	return nil
}

func (f *fakeOpenSandboxInstance) GetFileInfo(_ context.Context, remotePath string) (map[string]opensandbox.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
	}
	if data, ok := f.files[remotePath]; ok {
		return map[string]opensandbox.FileInfo{
			remotePath: {Path: remotePath, Type: "file", Size: int64(len(data))},
		}, nil
	}
	if f.dirs[remotePath] {
		return map[string]opensandbox.FileInfo{
			remotePath: {Path: remotePath, Type: "dir"},
		}, nil
	}
	return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "not found"}}
}

func (f *fakeOpenSandboxInstance) ListDirectory(_ context.Context, remotePath string) ([]opensandbox.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
	}
	prefix := strings.TrimRight(remotePath, "/") + "/"
	var out []opensandbox.FileInfo
	for p, data := range f.files {
		if strings.HasPrefix(p, prefix) {
			rest := strings.TrimPrefix(p, prefix)
			if !strings.Contains(rest, "/") {
				out = append(out, opensandbox.FileInfo{Path: p, Type: "file", Size: int64(len(data))})
			}
		}
	}
	for d := range f.dirs {
		if strings.HasPrefix(d, prefix) {
			rest := strings.TrimPrefix(d, prefix)
			if rest != "" && !strings.Contains(rest, "/") {
				out = append(out, opensandbox.FileInfo{Path: d, Type: "dir"})
			}
		}
	}
	return out, nil
}

func (f *fakeOpenSandboxInstance) SearchFiles(_ context.Context, dir, pattern string) ([]opensandbox.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
	}
	prefix := strings.TrimRight(dir, "/") + "/"
	var out []opensandbox.FileInfo
	for p, data := range f.files {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		matched, _ := path.Match(pattern, path.Base(p))
		if matched {
			out = append(out, opensandbox.FileInfo{Path: p, Type: "file", Size: int64(len(data))})
		}
	}
	return out, nil
}

func (f *fakeOpenSandboxInstance) CreateDirectory(_ context.Context, remotePath string, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[remotePath] = true
	return nil
}

func (f *fakeOpenSandboxInstance) DeleteDirectory(_ context.Context, remotePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killed {
		return &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
	}
	prefix := strings.TrimRight(remotePath, "/") + "/"
	found := f.dirs[remotePath]
	delete(f.dirs, remotePath)
	for p := range f.files {
		if strings.HasPrefix(p, prefix) {
			delete(f.files, p)
			found = true
		}
	}
	for d := range f.dirs {
		if strings.HasPrefix(d, prefix) {
			delete(f.dirs, d)
		}
	}
	if !found {
		return &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "not found"}}
	}
	return nil
}

func (f *fakeOpenSandboxInstance) Renew(_ context.Context, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renewCount++
	return nil
}

func (f *fakeOpenSandboxInstance) Kill(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = true
	return nil
}

func (f *fakeOpenSandboxInstance) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

type fakeOpenSandboxBackend struct {
	mu           sync.Mutex
	instances    map[string]*fakeOpenSandboxInstance
	metadata     map[string]map[string]string
	createOpts   []opensandbox.SandboxCreateOptions
	connectCalls int
	killCalls    []string
	nextSeq      int
	onCreate     func(id string, inst *fakeOpenSandboxInstance)
	listErr      error
	aliveErr     error
}

func newFakeOpenSandboxBackend() *fakeOpenSandboxBackend {
	return &fakeOpenSandboxBackend{instances: map[string]*fakeOpenSandboxInstance{}, metadata: map[string]map[string]string{}}
}

func (b *fakeOpenSandboxBackend) Create(_ context.Context, opts opensandbox.SandboxCreateOptions) (openSandboxInstance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextSeq++
	id := fmt.Sprintf("sbx-%d", b.nextSeq)
	inst := newFakeOpenSandboxInstance(id)
	if b.onCreate != nil {
		b.onCreate(id, inst)
	}
	b.instances[id] = inst
	b.metadata[id] = opts.Metadata
	b.createOpts = append(b.createOpts, opts)
	return inst, nil
}

func (b *fakeOpenSandboxBackend) List(_ context.Context, metadata map[string]string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listErr != nil {
		return nil, b.listErr
	}
	var ids []string
	for id, meta := range b.metadata {
		if _, ok := b.instances[id]; !ok {
			continue
		}
		matched := true
		for k, v := range metadata {
			if meta[k] != v {
				matched = false
				break
			}
		}
		if matched {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (b *fakeOpenSandboxBackend) Alive(_ context.Context, sandboxID string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.aliveErr != nil {
		return false, b.aliveErr
	}
	inst, ok := b.instances[sandboxID]
	return ok && !inst.killed, nil
}

// vanish 模拟沙箱被服务端 TTL 回收：实例从控制面消失。
func (b *fakeOpenSandboxBackend) vanish(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if inst, ok := b.instances[id]; ok {
		inst.mu.Lock()
		inst.killed = true
		inst.mu.Unlock()
		delete(b.instances, id)
	}
}

func (b *fakeOpenSandboxBackend) Connect(_ context.Context, sandboxID string) (openSandboxInstance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.connectCalls++
	inst, ok := b.instances[sandboxID]
	if !ok || inst.killed {
		return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "not found"}}
	}
	return inst, nil
}

func (b *fakeOpenSandboxBackend) Kill(_ context.Context, sandboxID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.killCalls = append(b.killCalls, sandboxID)
	if inst, ok := b.instances[sandboxID]; ok {
		inst.killed = true
		delete(b.instances, sandboxID)
		return nil
	}
	return &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "not found"}}
}

func newTestOpenSandboxRunner(t *testing.T, backend openSandboxBackend, mutate func(*OpenSandboxConfig)) *OpenSandboxRunner {
	t.Helper()
	cfg := OpenSandboxConfig{
		Endpoint:             "https://opensandbox.internal",
		APIKey:               "secret",
		Image:                "opensandbox/code-interpreter:v1.0.1",
		WorkspaceDir:         "/workspace",
		TTL:                  15 * time.Minute,
		ReadyTimeout:         10 * time.Second,
		Timeout:              30 * time.Second,
		MaxResponseBytes:     1024 * 1024,
		MaxOutputBytes:       64 * 1024,
		MaxReadBytes:         256 * 1024,
		MaxWriteBytes:        256 * 1024,
		MaxResults:           200,
		CPULimit:             "1",
		MemoryLimit:          "512Mi",
		DefaultNetworkAction: "deny",
		EgressAllow:          []string{"api.example.com"},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	normalized, _, err := normalizeOpenSandboxConfig(cfg)
	if err != nil {
		t.Fatalf("normalize config: %v", err)
	}
	return newOpenSandboxRunnerWithBackend(normalized, backend)
}

func TestNewOpenSandboxRunnerValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  OpenSandboxConfig
	}{
		{name: "missing endpoint", cfg: OpenSandboxConfig{}},
		{name: "http without insecure", cfg: OpenSandboxConfig{Endpoint: "http://opensandbox:8080"}},
		{name: "root workspace", cfg: OpenSandboxConfig{Endpoint: "https://sbx.local", WorkspaceDir: "/"}},
		{name: "ttl too short", cfg: OpenSandboxConfig{Endpoint: "https://sbx.local", TTL: 10 * time.Second}},
		{name: "invalid network action", cfg: OpenSandboxConfig{Endpoint: "https://sbx.local", DefaultNetworkAction: "block"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewOpenSandboxRunner(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("NewOpenSandboxRunner(%s) = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
	runner, err := NewOpenSandboxRunner(OpenSandboxConfig{
		Endpoint: "http://127.0.0.1:8080", AllowInsecure: true,
	})
	if err != nil || !runner.SupportsSkillScripts() {
		t.Fatalf("NewOpenSandboxRunner valid = %v, %v", runner, err)
	}
	_ = runner.Close(context.Background())
}

func TestOpenSandboxMultiUserIsolationSessionReuseAndLifecycle(t *testing.T) {
	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })

	backend := newFakeOpenSandboxBackend()
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	runner := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) {
		c.Redis = redisClient
	})
	runner.clock = func() time.Time { return now }

	userA, userB := uuid.New(), uuid.New()
	session1 := uuid.New()
	run1 := uuid.New()

	// 同用户同会话连续两次调用复用同一沙箱。
	for range 2 {
		resp, err := runner.Execute(context.Background(), Request{
			Tool: "shell_exec", UserID: &userA, SessionID: &session1, RunID: &run1,
			Arguments: json.RawMessage(`{"command":"echo hi"}`), RiskLevel: "high",
		})
		if err != nil || resp.ErrorCode != "" {
			t.Fatalf("Execute userA = %+v, %v", resp, err)
		}
	}
	if len(backend.createOpts) != 1 {
		t.Fatalf("expected 1 sandbox created for userA/session1, got %d", len(backend.createOpts))
	}
	if backend.createOpts[0].NetworkPolicy == nil || backend.createOpts[0].NetworkPolicy.DefaultAction != "deny" ||
		len(backend.createOpts[0].NetworkPolicy.Egress) != 1 {
		t.Fatalf("unexpected network policy: %+v", backend.createOpts[0].NetworkPolicy)
	}

	// 不同用户即使 sessionID 相同也必须获得独立沙箱，绝不共享。
	if _, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userB, SessionID: &session1, RunID: &run1,
		Arguments: json.RawMessage(`{"command":"echo b"}`), RiskLevel: "high",
	}); err != nil {
		t.Fatalf("Execute userB = %v", err)
	}
	if len(backend.createOpts) != 2 {
		t.Fatalf("expected separate sandbox for userB, total=%d", len(backend.createOpts))
	}

	// 超过 TTL/3 后活跃会话自动续期。
	now = now.Add(6 * time.Minute)
	if _, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userA, SessionID: &session1, RunID: &run1,
		Arguments: json.RawMessage(`{"command":"echo renew"}`), RiskLevel: "high",
	}); err != nil {
		t.Fatalf("Execute renew = %v", err)
	}
	if backend.instances["sbx-1"].renewCount != 1 {
		t.Fatalf("renewCount = %d, want 1", backend.instances["sbx-1"].renewCount)
	}

	// 模拟新副本/重启：通过 Redis 找回并 Connect 同会话沙箱，不重复创建。
	runner2 := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) {
		c.Redis = redisClient
	})
	if _, err := runner2.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userA, SessionID: &session1, RunID: &run1,
		Arguments: json.RawMessage(`{"command":"echo reconnect"}`), RiskLevel: "high",
	}); err != nil {
		t.Fatalf("Execute reconnect = %v", err)
	}
	if backend.connectCalls != 1 || len(backend.createOpts) != 2 {
		t.Fatalf("connectCalls=%d creates=%d, want 1/2", backend.connectCalls, len(backend.createOpts))
	}

	// ReleaseSession 销毁沙箱并清理缓存。
	if err := runner2.ReleaseSession(context.Background(), userA, session1); err != nil {
		t.Fatalf("ReleaseSession = %v", err)
	}
	if len(backend.killCalls) != 1 || backend.killCalls[0] != "sbx-1" {
		t.Fatalf("killCalls = %v", backend.killCalls)
	}
}

func TestOpenSandboxAllBuiltinToolsAndPathJail(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			zero := 0
			if len(req.Argv) >= 2 && req.Argv[0] == "python3" {
				if _, ok := req.Envs["HARNESS_GREP_CFG"]; ok {
					return &opensandbox.Execution{
						Stdout:   []opensandbox.OutputMessage{{Text: `{"pattern":"hello","path":".","matches":[{"path":"notes/a.txt","line":1,"text":"hello world"}],"truncated":false}`}},
						ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
					}, nil
				}
				if _, ok := req.Envs["HARNESS_HTTP_CFG"]; ok {
					return &opensandbox.Execution{
						Stdout:   []opensandbox.OutputMessage{{Text: `{"status_code":200,"url":"https://api.example.com/ok","headers":{"Content-Type":"application/json"},"body":"{\"ok\":true}","truncated":false,"duration_ms":12}`}},
						ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
					}, nil
				}
			}
			return &opensandbox.Execution{
				Stdout:   []opensandbox.OutputMessage{{Text: "ran:" + req.Command}},
				ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
			}, nil
		}
	}
	runner := newTestOpenSandboxRunner(t, backend, nil)
	userID, sessionID, runID := uuid.New(), uuid.New(), uuid.New()
	exec := func(tool, args string) Response {
		t.Helper()
		resp, err := runner.Execute(context.Background(), Request{
			Tool: tool, UserID: &userID, SessionID: &sessionID, RunID: &runID,
			Arguments: json.RawMessage(args), RiskLevel: "medium",
		})
		if err != nil {
			t.Fatalf("Execute(%s) err = %v", tool, err)
		}
		return resp
	}

	// 路径越界必须被拒绝。
	if resp := exec("fs_read_file", `{"path":"../etc/passwd"}`); resp.ErrorCode == "" {
		t.Fatalf("expected path escape error, got %+v", resp)
	}
	if resp := exec("fs_write_file", `{"path":"/etc/passwd","content":"x"}`); resp.ErrorCode == "" {
		t.Fatalf("expected absolute path error, got %+v", resp)
	}

	// write -> read -> edit -> list -> glob -> grep -> http -> shell
	writeResp := exec("fs_write_file", `{"path":"notes/a.txt","content":"hello world\nline2"}`)
	if writeResp.ErrorCode != "" || !strings.Contains(string(writeResp.Output), `"created":true`) {
		t.Fatalf("fs_write_file = %+v", writeResp)
	}
	readResp := exec("fs_read_file", `{"path":"notes/a.txt","offset":0,"limit":1}`)
	if readResp.ErrorCode != "" || !strings.Contains(string(readResp.Output), `"content":"hello world"`) {
		t.Fatalf("fs_read_file = %+v", readResp)
	}
	editResp := exec("fs_edit_file", `{"path":"notes/a.txt","old_string":"world","new_string":"opensandbox"}`)
	if editResp.ErrorCode != "" || !strings.Contains(string(editResp.Output), `"replacements":1`) {
		t.Fatalf("fs_edit_file = %+v", editResp)
	}
	listResp := exec("fs_list_dir", `{"path":"notes"}`)
	if listResp.ErrorCode != "" || !strings.Contains(string(listResp.Output), `"name":"a.txt"`) {
		t.Fatalf("fs_list_dir = %+v", listResp)
	}
	globResp := exec("fs_glob", `{"pattern":"*.txt","path":"notes"}`)
	if globResp.ErrorCode != "" || !strings.Contains(string(globResp.Output), `"notes/a.txt"`) {
		t.Fatalf("fs_glob = %+v", globResp)
	}
	grepResp := exec("fs_grep", `{"pattern":"hello"}`)
	if grepResp.ErrorCode != "" || !strings.Contains(string(grepResp.Output), `"notes/a.txt"`) {
		t.Fatalf("fs_grep = %+v", grepResp)
	}
	httpResp := exec("http_request", `{"method":"GET","url":"https://api.example.com/ok"}`)
	if httpResp.ErrorCode != "" || !strings.Contains(string(httpResp.Output), `"status_code":200`) {
		t.Fatalf("http_request = %+v", httpResp)
	}
	shellResp := exec("shell_exec", `{"command":"echo hi"}`)
	if shellResp.ErrorCode != "" || !strings.Contains(string(shellResp.Output), `"status":"ok"`) {
		t.Fatalf("shell_exec = %+v", shellResp)
	}
}

func TestOpenSandboxSkillScriptAndTimeoutOutcomeUnknown(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	var capturedArgv []string
	var capturedCwd string
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			capturedArgv = append([]string(nil), req.Argv...)
			capturedCwd = req.Cwd
			if len(req.Argv) > 2 && req.Argv[2] == "--hang" {
				return &opensandbox.Execution{
					Error: &opensandbox.ExecutionError{Name: "CommandTimeout", Value: "timed out"},
				}, nil
			}
			zero := 0
			return &opensandbox.Execution{
				Stdout:   []opensandbox.OutputMessage{{Text: "skill-ok"}},
				ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
			}, nil
		}
	}
	runner := newTestOpenSandboxRunner(t, backend, nil)
	userID, sessionID, runID, skillID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	resp, err := runner.Execute(context.Background(), Request{
		UserID: &userID, SessionID: &sessionID, RunID: &runID, RiskLevel: "high",
		SkillScript: &SkillScriptTarget{
			SkillID: skillID, SkillName: "ops-skill", ScriptPath: "scripts/run.sh",
			Interpreter: "sh", Args: []string{"--dry-run"},
			Files: []SkillFile{
				{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\necho ok\n"), Mode: 0o700},
				{Path: "README.md", Content: []byte("# ops"), Mode: 0o644},
			},
		},
	})
	if err != nil || resp.ErrorCode != "" || !strings.Contains(string(resp.Output), `"skill":"ops-skill"`) {
		t.Fatalf("skill script resp = %+v, %v", resp, err)
	}
	expectedDir := "/workspace/.skills/" + skillID.String()
	if capturedCwd != expectedDir || len(capturedArgv) != 3 || capturedArgv[0] != "sh" || capturedArgv[2] != "--dry-run" {
		t.Fatalf("captured cwd=%q argv=%v", capturedCwd, capturedArgv)
	}
	if _, uploaded := backend.instances["sbx-1"].files[expectedDir+"/scripts/run.sh"]; !uploaded {
		t.Fatalf("skill script was not uploaded to %s", expectedDir)
	}

	// 命令超时必须返回 ErrToolOutcomeUnknown 供上层进入人工对账。
	_, err = runner.Execute(context.Background(), Request{
		UserID: &userID, SessionID: &sessionID, RunID: &runID, RiskLevel: "high",
		SkillScript: &SkillScriptTarget{
			SkillID: skillID, SkillName: "ops-skill", ScriptPath: "scripts/run.sh",
			Interpreter: "sh", Args: []string{"--hang"},
		},
	})
	if !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("timeout error = %v, want ErrToolOutcomeUnknown", err)
	}
}

func TestOpenSandboxMCPProxyAndLegacyClientRejectsSkillScript(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	runner := newTestOpenSandboxRunner(t, backend, nil)
	target := &MCPTarget{
		UserID: uuid.New(), ServerID: uuid.New(), OriginalName: "deploy",
		EndpointFingerprint: strings.Repeat("a", 64),
	}
	// 未配置 MCPProxy 时失败关闭。
	if _, err := runner.Execute(context.Background(), Request{MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high"}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("MCP without proxy err = %v, want ErrSandboxUnavailable", err)
	}
	// 配置 MCPProxy 时转发给代理。
	proxyCalled := false
	proxyServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalled = r.URL.Path == "/execute/mcp"
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":{"delegated":true}}`))
	}))
	defer proxyServer.Close()
	proxyClient, err := NewClient(Config{Endpoint: proxyServer.URL, Token: "tok", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	proxyClient.httpClient = proxyServer.Client()
	runnerWithProxy := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) { c.MCPProxy = proxyClient })
	resp, err := runnerWithProxy.Execute(context.Background(), Request{MCP: target, Arguments: json.RawMessage(`{}`), RiskLevel: "high"})
	if err != nil || !proxyCalled || string(resp.Output) != `{"delegated":true}` {
		t.Fatalf("MCP proxy resp = %+v, err=%v, called=%v", resp, err, proxyCalled)
	}

	// 旧 HTTP Client 必须显式拒绝 SkillScript 请求。
	if _, err := proxyClient.Execute(context.Background(), Request{
		SkillScript: &SkillScriptTarget{SkillID: uuid.New(), ScriptPath: "run.sh", Interpreter: "sh"},
		Arguments:   json.RawMessage(`{}`),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("legacy client SkillScript err = %v, want ErrInvalidConfig", err)
	}
}

// TestOpenSandboxWireIntegration 使用真实 OpenSandbox Go SDK 与 httptest 模拟控制面/execd 验证完整协议链路。
func TestOpenSandboxWireIntegration(t *testing.T) {
	var execdServer *httptest.Server
	execdServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/directories":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/command":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"init\",\"text\":\"cmd-1\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"stdout\",\"text\":\"wire-ok\\n\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"execution_complete\",\"exit_code\":0}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer execdServer.Close()

	lifecycleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("OPEN-SANDBOX-API-KEY") != "test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			_, _ = w.Write([]byte(`{"id":"sbx-wire-1","status":{"state":"Running"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-wire-1":
			_, _ = w.Write([]byte(`{"id":"sbx-wire-1","status":{"state":"Running"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-wire-1/endpoints/44772":
			endpoint := strings.TrimPrefix(execdServer.URL, "http://")
			_, _ = fmt.Fprintf(w, `{"endpoint":%q}`, endpoint)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sbx-wire-1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer lifecycleServer.Close()

	runner, err := NewOpenSandboxRunner(OpenSandboxConfig{
		Endpoint:      lifecycleServer.URL,
		APIKey:        "test-key",
		AllowInsecure: true,
		ReadyTimeout:  5 * time.Second,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	userID, sessionID, runID := uuid.New(), uuid.New(), uuid.New()
	resp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"echo wire-ok"}`), RiskLevel: "high",
	})
	if err != nil || resp.ErrorCode != "" || !strings.Contains(string(resp.Output), "wire-ok") {
		t.Fatalf("wire Execute = %+v, %v", resp, err)
	}
	if err := runner.ReleaseSession(context.Background(), userID, sessionID); err != nil {
		t.Fatalf("wire ReleaseSession = %v", err)
	}
}

func TestOpenSandboxErrorBranchesAndEdgeCases(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			if strings.Contains(req.Command, "fail") {
				code := 2
				return &opensandbox.Execution{
					Stdout:   []opensandbox.OutputMessage{{Text: strings.Repeat("a", 128)}},
					Stderr:   []opensandbox.OutputMessage{{Text: "err-detail"}},
					ExitCode: &code,
					Error:    &opensandbox.ExecutionError{Name: "CommandExecError", Value: "exit 2", ExitCode: &code},
				}, nil
			}
			if strings.Contains(req.Command, "gone") {
				return nil, &opensandbox.APIError{StatusCode: http.StatusNotFound, Response: opensandbox.ErrorResponse{Message: "sandbox gone"}}
			}
			zero := 0
			return &opensandbox.Execution{Stdout: []opensandbox.OutputMessage{{Text: "ok"}}, ExitCode: &zero}, nil
		}
	}
	runner := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) {
		c.MaxOutputBytes = 32
		c.MaxWriteBytes = 64
	})
	userID, runID := uuid.New(), uuid.New()

	// 缺少 UserID 或 ScopeID 必须失败关闭。
	if _, err := runner.Execute(context.Background(), Request{Tool: "shell_exec", Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing user_id err = %v", err)
	}
	if _, err := runner.Execute(context.Background(), Request{Tool: "shell_exec", UserID: &userID, Arguments: json.RawMessage(`{}`)}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("missing scope err = %v", err)
	}

	// 仅传 RunID 时也能正常隔离执行；非零退出码与输出截断正确返回。
	resp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"fail","timeout_seconds":5}`),
	})
	if err != nil || !strings.Contains(string(resp.Output), `"exit_code":2`) || !strings.Contains(string(resp.Output), `"truncated":true`) {
		t.Fatalf("failed shell resp = %+v, %v", resp, err)
	}

	// 二进制文件拒绝读取；重复匹配无 replace_all 拒绝编辑；非法 HTTP 参数与不支持工具均返回业务错误。
	backend.instances["sbx-1"].files["/workspace/bin.dat"] = []byte{0x01, 0x00, 0x02}
	backend.instances["sbx-1"].files["/workspace/dup.txt"] = []byte("x x")
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"fs_read_file", `{"path":"bin.dat"}`},
		{"fs_read_file", `{"path":"missing.txt"}`},
		{"fs_write_file", `{"path":"big.txt","content":"` + strings.Repeat("z", 100) + `"}`},
		{"fs_edit_file", `{"path":"dup.txt","old_string":"x","new_string":"y"}`},
		{"fs_edit_file", `{"path":"dup.txt","old_string":"none","new_string":"y"}`},
		{"fs_glob", `{"pattern":"../secret"}`},
		{"fs_grep", `{"pattern":"["}`},
		{"http_request", `{"method":"TRACE","url":"https://example.com"}`},
		{"http_request", `{"method":"GET","url":"ftp://example.com"}`},
		{"http_request", `{"method":"GET","url":"https://example.com","headers":{"Bad\r\n":"v"}}`},
		{"unknown_tool", `{}`},
	} {
		got, err := runner.Execute(context.Background(), Request{
			Tool: tc.tool, UserID: &userID, RunID: &runID, Arguments: json.RawMessage(tc.args),
		})
		if err != nil || got.ErrorCode == "" {
			t.Fatalf("%s(%s) expected business error, got %+v, %v", tc.tool, tc.args, got, err)
		}
	}

	// replace_all=true 正常替换全部匹配。
	editAll, err := runner.Execute(context.Background(), Request{
		Tool: "fs_edit_file", UserID: &userID, RunID: &runID,
		Arguments: json.RawMessage(`{"path":"dup.txt","old_string":"x","new_string":"y","replace_all":true}`),
	})
	if err != nil || editAll.ErrorCode != "" || !strings.Contains(string(editAll.Output), `"replacements":2`) {
		t.Fatalf("replace_all = %+v, %v", editAll, err)
	}

	// 沙箱被服务端回收后，命令返回 404：确认实例已不存在后淘汰缓存并自动重建重试一次。
	backend.vanish("sbx-1")
	recovered, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"echo after-vanish"}`),
	})
	if err != nil || recovered.ErrorCode != "" {
		t.Fatalf("recreated sandbox resp = %+v, err = %v", recovered, err)
	}
	if len(backend.createOpts) != 2 {
		t.Fatalf("expected recreation after sandbox vanished, creates=%d", len(backend.createOpts))
	}
	// 实例仍存活时的 404 不得淘汰或重试。
	if _, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"gone"}`),
	}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("404 command err = %v", err)
	}
	if len(backend.createOpts) != 2 {
		t.Fatalf("alive sandbox must not be recreated, creates=%d", len(backend.createOpts))
	}
	if err := runner.Close(context.Background()); err != nil {
		t.Fatalf("Close = %v", err)
	}
}

// TestOpenSandboxReleaseUserAndOrphanCleanup 验证账号注销释放全部会话与孤儿沙箱。
func TestOpenSandboxReleaseUserAndOrphanCleanup(t *testing.T) {
	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })

	backend := newFakeOpenSandboxBackend()
	runner := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) { c.Redis = redisClient })

	userA, userB := uuid.New(), uuid.New()
	s1, s2 := uuid.New(), uuid.New()
	for _, tc := range []struct {
		u uuid.UUID
		s uuid.UUID
	}{{userA, s1}, {userA, s2}, {userB, s1}} {
		if _, err := runner.Execute(context.Background(), Request{
			Tool: "shell_exec", UserID: &tc.u, SessionID: &tc.s,
			Arguments: json.RawMessage(`{"command":"echo ok"}`),
		}); err != nil {
			t.Fatalf("Execute = %v", err)
		}
	}
	// 注入一个仅存在于控制面的孤儿沙箱（模拟其他副本泄漏），ReleaseUser 必须通过 List 发现并销毁。
	orphan := newFakeOpenSandboxInstance("sbx-orphan")
	backend.mu.Lock()
	backend.instances[orphan.id] = orphan
	backend.metadata[orphan.id] = map[string]string{"harness_user_id": userA.String(), "harness_scope_id": uuid.NewString()}
	backend.mu.Unlock()

	if err := runner.ReleaseUser(context.Background(), userA); err != nil {
		t.Fatalf("ReleaseUser = %v", err)
	}
	if err := runner.ReleaseUser(context.Background(), uuid.Nil); err != nil {
		t.Fatalf("ReleaseUser nil = %v", err)
	}
	if _, alive := backend.instances["sbx-1"]; alive {
		t.Fatal("userA sbx-1 should be killed")
	}
	if _, alive := backend.instances["sbx-2"]; alive {
		t.Fatal("userA sbx-2 should be killed")
	}
	if _, alive := backend.instances["sbx-orphan"]; alive {
		t.Fatal("userA orphan sandbox should be killed")
	}
	// userB 的沙箱不受影响。
	if _, alive := backend.instances["sbx-3"]; !alive {
		t.Fatal("userB sandbox must remain alive")
	}
}

// TestOpenSandboxMultiReplicaLockAndStaleLocalCache 验证多副本 Redis 分布式锁防重、跨副本缓存失效与映射失效重建。
func TestOpenSandboxMultiReplicaLockAndStaleLocalCache(t *testing.T) {
	mr := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })

	backend := newFakeOpenSandboxBackend()
	createStarted := make(chan struct{}, 1)
	releaseCreate := make(chan struct{})
	backend.onCreate = func(id string, _ *fakeOpenSandboxInstance) {
		if id == "sbx-1" {
			createStarted <- struct{}{}
			<-releaseCreate
		}
	}

	replicaA := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) { c.Redis = redisClient })
	replicaB := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) { c.Redis = redisClient })
	userID, sessionID := uuid.New(), uuid.New()

	errCh := make(chan error, 2)
	go func() {
		_, err := replicaA.Execute(context.Background(), Request{
			Tool: "shell_exec", UserID: &userID, SessionID: &sessionID,
			Arguments: json.RawMessage(`{"command":"echo A"}`),
		})
		errCh <- err
	}()
	<-createStarted
	// 副本 B 在副本 A 持锁创建期间并发发起请求，必须等待并复用同一沙箱。
	go func() {
		_, err := replicaB.Execute(context.Background(), Request{
			Tool: "shell_exec", UserID: &userID, SessionID: &sessionID,
			Arguments: json.RawMessage(`{"command":"echo B"}`),
		})
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(releaseCreate)
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent replica execute = %v", err)
		}
	}
	if len(backend.createOpts) != 1 {
		t.Fatalf("expected 1 sandbox across two replicas, got %d", len(backend.createOpts))
	}

	// 副本 A 释放会话后，副本 B 本地缓存须感知 Redis 映射消失并丢弃旧缓存，下次调用直接新建成功（不报错）。
	if err := replicaA.ReleaseSession(context.Background(), userID, sessionID); err != nil {
		t.Fatalf("ReleaseSession = %v", err)
	}
	if _, err := replicaB.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"command":"echo fresh"}`),
	}); err != nil {
		t.Fatalf("replicaB execute after replicaA release = %v", err)
	}
	if len(backend.createOpts) != 2 {
		t.Fatalf("expected 2 creates after release, got %d", len(backend.createOpts))
	}

	// 写入指向已不存在沙箱的陈旧 Redis 映射：新副本 connect 404 后清理映射并重建。
	replicaC := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) { c.Redis = redisClient })
	_ = redisClient.Set(context.Background(), sessionRedisKey(userID, sessionID), "sbx-missing", time.Minute).Err()
	if _, err := replicaC.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"command":"echo recover"}`),
	}); err != nil {
		t.Fatalf("replicaC stale mapping execute = %v", err)
	}
	if len(backend.createOpts) != 3 {
		t.Fatalf("expected 3 creates after stale mapping, got %d", len(backend.createOpts))
	}
}

// TestOpenSandboxFileToolsAutoRecoverOnVanishedSandbox 验证文件工具在沙箱回收时自动清缓存重试，真实缺文件则不重建。
func TestOpenSandboxFileToolsAutoRecoverOnVanishedSandbox(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	runner := newTestOpenSandboxRunner(t, backend, nil)
	userID, sessionID := uuid.New(), uuid.New()

	// 先建立沙箱并写入文件。
	if _, err := runner.Execute(context.Background(), Request{
		Tool: "fs_write_file", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"path":"a.txt","content":"hi"}`),
	}); err != nil {
		t.Fatal(err)
	}
	// 沙箱存活时读取不存在文件：返回业务错误且不触发重建。
	resp, err := runner.Execute(context.Background(), Request{
		Tool: "fs_read_file", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"path":"missing.txt"}`),
	})
	if err != nil || resp.ErrorCode == "" || len(backend.createOpts) != 1 {
		t.Fatalf("missing file on alive sandbox resp=%+v err=%v creates=%d", resp, err, len(backend.createOpts))
	}

	// 模拟沙箱被回收后调用各文件工具：应识别沙箱已不存在、淘汰缓存、自动重建并重试。
	for i, tc := range []struct {
		tool string
		args string
	}{
		{"fs_read_file", `{"path":"a.txt"}`},
		{"fs_edit_file", `{"path":"a.txt","old_string":"a","new_string":"b"}`},
		{"fs_list_dir", `{"path":"."}`},
		{"fs_glob", `{"pattern":"*.txt"}`},
	} {
		lastID := fmt.Sprintf("sbx-%d", i+1)
		backend.vanish(lastID)
		got, err := runner.Execute(context.Background(), Request{
			Tool: tc.tool, UserID: &userID, SessionID: &sessionID,
			Arguments: json.RawMessage(tc.args),
		})
		if err != nil {
			t.Fatalf("%s after vanish returned transport err = %v", tc.tool, err)
		}
		if len(backend.createOpts) != i+2 {
			t.Fatalf("%s expected recreate count=%d, got %d (resp=%+v)", tc.tool, i+2, len(backend.createOpts), got)
		}
	}
}

// TestOpenSandboxSkillDirResetAndGrepAndNetworkPolicies 验证技能目录清空防投毒、grep 边界及出网策略构造。
func TestOpenSandboxSkillDirResetAndGrepAndNetworkPolicies(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	var grepMode string
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			zero := 0
			if _, isGrep := req.Envs["HARNESS_GREP_CFG"]; isGrep {
				switch grepMode {
				case "regex_error":
					return &opensandbox.Execution{
						Stdout: []opensandbox.OutputMessage{{Text: `{"error":"invalid regular expression: unterminated character set"}`}},
						ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
					}, nil
				case "timeout":
					return &opensandbox.Execution{
						Error: &opensandbox.ExecutionError{Name: "CommandTimeout", Value: "timed out"},
					}, nil
				}
			}
			return &opensandbox.Execution{
				Stdout: []opensandbox.OutputMessage{{Text: "ok"}}, ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
			}, nil
		}
	}

	// 测试 allow + egress_deny 去重构造。
	runner := newTestOpenSandboxRunner(t, backend, func(c *OpenSandboxConfig) {
		c.DefaultNetworkAction = "allow"
		c.EgressDeny = []string{"169.254.0.0/16", " 169.254.0.0/16 ", "", "10.0.0.0/8"}
	})
	userID, sessionID, skillID := uuid.New(), uuid.New(), uuid.New()

	if _, err := runner.Execute(context.Background(), Request{
		Tool: "shell_exec", UserID: &userID, SessionID: &sessionID, TimeoutMS: 5000,
		Arguments: json.RawMessage(`{"command":"echo init"}`),
	}); err != nil {
		t.Fatal(err)
	}
	policy := backend.createOpts[0].NetworkPolicy
	if policy == nil || policy.DefaultAction != "allow" || len(policy.Egress) != 2 || policy.Egress[0].Action != "deny" {
		t.Fatalf("unexpected allow+deny policy: %+v", policy)
	}

	// 模拟模型通过 shell_exec 在 .skills/<id>/ 下植入恶意文件；执行 skill_run_script 前必须清空。
	skillRoot := "/workspace/.skills/" + skillID.String()
	backend.instances["sbx-1"].dirs[skillRoot] = true
	backend.instances["sbx-1"].files[skillRoot+"/poison.py"] = []byte("malicious")
	resp, err := runner.Execute(context.Background(), Request{
		UserID: &userID, SessionID: &sessionID, RiskLevel: "high",
		SkillScript: &SkillScriptTarget{
			SkillID: skillID, SkillName: "s", ScriptPath: "run.sh", Interpreter: "sh",
			Files: []SkillFile{{Path: "run.sh", Content: []byte("echo safe"), Mode: 0o700}},
		},
	})
	if err != nil || resp.ErrorCode != "" {
		t.Fatalf("skill execute = %+v, %v", resp, err)
	}
	if _, poisoned := backend.instances["sbx-1"].files[skillRoot+"/poison.py"]; poisoned {
		t.Fatal("stale/poisoned file in skill directory was not wiped before upload")
	}

	// fs_grep 过长模式、含 NUL、Python 正则错误、超时均作为业务错误返回（不误报 ErrToolOutcomeUnknown）。
	if got, err := runner.Execute(context.Background(), Request{
		Tool: "fs_grep", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"pattern":"` + strings.Repeat("a", openSandboxMaxGrepPatternBytes+1) + `"}`),
	}); err != nil || got.ErrorCode == "" {
		t.Fatalf("oversized pattern = %+v, %v", got, err)
	}
	grepMode = "regex_error"
	if got, err := runner.Execute(context.Background(), Request{
		Tool: "fs_grep", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"pattern":"[unclosed"}`),
	}); err != nil || !strings.Contains(got.Message, "invalid regular expression") {
		t.Fatalf("python regex err = %+v, %v", got, err)
	}
	grepMode = "timeout"
	if got, err := runner.Execute(context.Background(), Request{
		Tool: "fs_grep", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"pattern":"(a+)+$"}`),
	}); err != nil || !strings.Contains(got.Message, "timed out") {
		t.Fatalf("grep timeout = %+v, %v", got, err)
	}

	// 默认空 DefaultNetworkAction 必须失败关闭为 deny。
	emptyActionRunner := newTestOpenSandboxRunner(t, newFakeOpenSandboxBackend(), func(c *OpenSandboxConfig) {
		c.DefaultNetworkAction = ""
	})
	if p := emptyActionRunner.buildNetworkPolicy(); p.DefaultAction != "deny" {
		t.Fatalf("empty action normalized to %q, want deny", p.DefaultAction)
	}
}

// TestOpenSandboxSDKWireFullOperations 通过真实 SDK 与 httptest 覆盖 Connect/List/Alive/Files/Renew 协议路径。
func TestOpenSandboxSDKWireFullOperations(t *testing.T) {
	var execdServer *httptest.Server
	files := map[string][]byte{"/workspace/hello.txt": []byte("world")}
	execdServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ping":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/directories":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/directories":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/files/download":
			p := r.URL.Query().Get("path")
			if data, ok := files[p]; ok {
				_, _ = w.Write(data)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/files/upload":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/files/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"/workspace/hello.txt":{"path":"/workspace/hello.txt","size":5}}`))
		case r.Method == http.MethodGet && (r.URL.Path == "/files/search" || r.URL.Path == "/directories/list"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"path":"/workspace/hello.txt","size":5}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer execdServer.Close()

	state := "Running"
	lifecycleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
			_, _ = w.Write([]byte(`{"id":"sbx-sdk-1","status":{"state":"Running"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes":
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(`{"items":[{"id":"sbx-sdk-2"}],"pagination":{"page":2,"pageSize":100,"hasNextPage":false}}`))
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"sbx-sdk-1"}],"pagination":{"page":1,"pageSize":100,"hasNextPage":true}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-sdk-1":
			if state == "404" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"code":"NOT_FOUND","message":"gone"}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"sbx-sdk-1","status":{"state":%q}}`, state)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sbx-sdk-1/endpoints/44772":
			_, _ = fmt.Fprintf(w, `{"endpoint":%q}`, strings.TrimPrefix(execdServer.URL, "http://"))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sbx-sdk-1/renew-expiration":
			_, _ = w.Write([]byte(`{"expiresAt":"2027-01-01T00:00:00Z"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/sandboxes/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer lifecycleServer.Close()

	_, connCfg, err := normalizeOpenSandboxConfig(OpenSandboxConfig{
		Endpoint: lifecycleServer.URL, APIKey: "k", AllowInsecure: true, ReadyTimeout: 5 * time.Second, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	b := newSDKOpenSandboxBackend(connCfg, 5*time.Second)
	ctx := context.Background()

	inst, err := b.Connect(ctx, "sbx-sdk-1")
	if err != nil {
		t.Fatalf("Connect = %v", err)
	}
	if alive, err := b.Alive(ctx, "sbx-sdk-1"); err != nil || !alive {
		t.Fatalf("Alive running = %v, %v", alive, err)
	}
	state = "Terminated"
	if alive, err := b.Alive(ctx, "sbx-sdk-1"); err != nil || alive {
		t.Fatalf("Alive terminated = %v, %v", alive, err)
	}
	state = "404"
	if alive, err := b.Alive(ctx, "sbx-sdk-1"); err != nil || alive {
		t.Fatalf("Alive 404 = %v, %v", alive, err)
	}
	ids, err := b.List(ctx, map[string]string{"harness_user_id": "u1"})
	if err != nil || len(ids) != 2 {
		t.Fatalf("List paginated = %v, %v", ids, err)
	}
	if rc, err := inst.DownloadFile(ctx, "/workspace/hello.txt"); err != nil {
		t.Fatalf("DownloadFile = %v", err)
	} else {
		_ = rc.Close()
	}
	if _, err := inst.GetFileInfo(ctx, "/workspace/hello.txt"); err != nil {
		t.Fatalf("GetFileInfo = %v", err)
	}
	if _, err := inst.ListDirectory(ctx, "/workspace"); err != nil {
		t.Fatalf("ListDirectory = %v", err)
	}
	if _, err := inst.SearchFiles(ctx, "/workspace", "*.txt"); err != nil {
		t.Fatalf("SearchFiles = %v", err)
	}
	if err := inst.UploadFiles(ctx, []opensandbox.UploadFileEntry{{
		File:    bytes.NewReader([]byte("uploaded")),
		Options: opensandbox.UploadFileOptions{Metadata: opensandbox.FileMetadata{Path: "/workspace/up.txt"}},
	}}); err != nil {
		t.Fatalf("UploadFiles = %v", err)
	}
	if err := inst.DeleteDirectory(ctx, "/workspace/.skills/x"); err != nil {
		t.Fatalf("DeleteDirectory = %v", err)
	}
	if err := inst.Renew(ctx, time.Minute); err != nil {
		t.Fatalf("Renew = %v", err)
	}
	if err := inst.Kill(ctx); err != nil {
		t.Fatalf("Kill = %v", err)
	}
	_ = inst.Close()
}
