package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/google/uuid"
)

func TestOpenSandboxBackgroundCommandsStartPollKillAndCleanup(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	var seenScripts []string
	var seenCfgs []map[string]any
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			if len(req.Argv) >= 3 && req.Argv[0] == "python3" && req.Argv[1] == "-c" {
				seenScripts = append(seenScripts, req.Argv[2])
			}
			var cfg map[string]any
			if raw := req.Envs["HARNESS_BG_CFG"]; raw != "" {
				_ = json.Unmarshal([]byte(raw), &cfg)
				seenCfgs = append(seenCfgs, cfg)
			}
			zero := 0
			switch {
			case strings.Contains(req.Argv[2], "HARNESS_BG_EXTRA_ENV"):
				return &opensandbox.Execution{
					Stdout:   []opensandbox.OutputMessage{{Text: `{"command_id":"bg_1234567890ab","status":"running","pid":42,"cwd":"/workspace"}`}},
					ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
				}, nil
			case strings.Contains(req.Argv[2], "max_delta_bytes"):
				return &opensandbox.Execution{
					Stdout:   []opensandbox.OutputMessage{{Text: `{"command_id":"bg_1234567890ab","running":false,"status":"exited","exit_code":0,"output_delta":"ok\n","cursor":0,"next_cursor":3,"total_bytes":3,"has_more":false,"duration_ms":120}`}},
					ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
				}, nil
			default:
				if cfg["command_id"] != nil {
					return &opensandbox.Execution{
						Stdout:   []opensandbox.OutputMessage{{Text: `{"command_id":"bg_1234567890ab","killed":true,"exit_code":-15}`}},
						ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
					}, nil
				}
				return &opensandbox.Execution{
					Stdout:   []opensandbox.OutputMessage{{Text: `{"cleaned":[],"count":0}`}},
					ExitCode: &zero, Complete: &opensandbox.ExecutionComplete{ExitCode: &zero},
				}, nil
			}
		}
	}

	normalized, _, err := normalizeOpenSandboxConfig(OpenSandboxConfig{
		Endpoint:      "http://opensandbox.test",
		AllowInsecure: true,
	})
	if err != nil {
		t.Fatalf("normalize config: %v", err)
	}
	runner := newOpenSandboxRunnerWithBackend(normalized, backend)
	userID := uuid.New()
	sessionID := uuid.New()
	runID := uuid.New()

	// 1. Start background command
	startResp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_start", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"sleep 1 && echo ok","cwd":"sub"}`),
	})
	if err != nil || startResp.ErrorCode != "" {
		t.Fatalf("shell_bg_start = %+v, err=%v", startResp, err)
	}
	if !strings.Contains(string(startResp.Output), "bg_1234567890ab") {
		t.Fatalf("unexpected start output: %s", startResp.Output)
	}
	if seenCfgs[0]["run_id"] != runID.String() || seenCfgs[0]["cwd"] != "/workspace/sub" {
		t.Fatalf("unexpected start cfg: %+v", seenCfgs[0])
	}

	// 2. Reject path traversal in cwd
	badCwdResp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_start", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command":"echo hi","cwd":"../etc"}`),
	})
	if err != nil || badCwdResp.ErrorCode == "" {
		t.Fatalf("expected business error for bad cwd, got %+v err=%v", badCwdResp, err)
	}

	// 3. Poll background command (caps wait_seconds to 25)
	pollResp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_poll", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command_id":"bg_1234567890ab","cursor":0,"wait_seconds":99}`),
	})
	if err != nil || pollResp.ErrorCode != "" {
		t.Fatalf("shell_bg_poll = %+v, err=%v", pollResp, err)
	}
	if seenCfgs[1]["wait_seconds"] != float64(maxSandboxBackgroundPollWaitS) {
		t.Fatalf("expected capped wait_seconds=%d, got %v", maxSandboxBackgroundPollWaitS, seenCfgs[1]["wait_seconds"])
	}

	// 4. Reject invalid command_id
	badIDResp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_kill", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command_id":"../etc/passwd"}`),
	})
	if err != nil || badIDResp.ErrorCode == "" {
		t.Fatalf("expected business error for invalid command_id, got %+v err=%v", badIDResp, err)
	}

	// 5. Kill background command
	killResp, err := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_kill", UserID: &userID, SessionID: &sessionID, RunID: &runID,
		Arguments: json.RawMessage(`{"command_id":"bg_1234567890ab"}`),
	})
	if err != nil || killResp.ErrorCode != "" || !strings.Contains(string(killResp.Output), `"killed":true`) {
		t.Fatalf("shell_bg_kill = %+v, err=%v", killResp, err)
	}

	// 6. CleanupRunBackgroundCommands invokes run_id-scoped kill
	if err := runner.CleanupRunBackgroundCommands(context.Background(), userID, sessionID, runID); err != nil {
		t.Fatalf("CleanupRunBackgroundCommands: %v", err)
	}
	lastCfg := seenCfgs[len(seenCfgs)-1]
	if lastCfg["run_id"] != runID.String() {
		t.Fatalf("expected cleanup run_id=%s, got %+v", runID, lastCfg)
	}

	// 7. RenewSession respects TTL/3 throttle and never creates a new sandbox for unknown sessions
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	runner.clock = func() time.Time { return now }
	unknownSession := uuid.New()
	if err := runner.RenewSession(context.Background(), userID, unknownSession); err != nil {
		t.Fatalf("RenewSession unknown = %v", err)
	}
	if len(backend.createOpts) != 1 {
		t.Fatalf("RenewSession must not create sandbox for unknown session, creates=%d", len(backend.createOpts))
	}
	// Advance clock past TTL/3 -> RenewSession refreshes existing sandbox.
	now = now.Add(runner.config.TTL)
	if err := runner.RenewSession(context.Background(), userID, sessionID); err != nil {
		t.Fatalf("RenewSession active = %v", err)
	}
}

func TestHTTPClientCleanupBGAndRenewSession(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/renew" {
			w.WriteHeader(http.StatusNotFound) // 兼容旧版 Runner 返回 404 时静默忽略
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"cleaned":true}`))
	}))
	defer srv.Close()

	client, err := NewClient(Config{
		Endpoint: srv.URL, Token: "tok", AllowInsecure: true, SkillScripts: true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	uid, sid, rid := uuid.New(), uuid.New(), uuid.New()
	if err := client.CleanupRunBackgroundCommands(context.Background(), uid, sid, rid); err != nil {
		t.Fatalf("CleanupRunBackgroundCommands: %v", err)
	}
	if err := client.RenewSession(context.Background(), uid, sid); err != nil {
		t.Fatalf("RenewSession (404 fallback): %v", err)
	}
	if len(paths) != 2 || paths[0] != "/cleanup-bg" || paths[1] != "/renew" {
		t.Fatalf("unexpected paths: %v", paths)
	}
}

// TestOpenSandboxBGPollTimeoutIsNotOutcomeUnknown 验证只读 shell_bg_poll 超时不返回 ErrToolOutcomeUnknown，
// 同时验证后台脚本使用每进程唯一 tmp 文件名与 UTF-8 边界回退切片。
func TestOpenSandboxBGPollTimeoutIsNotOutcomeUnknown(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	backend.onCreate = func(_ string, inst *fakeOpenSandboxInstance) {
		inst.onCommand = func(_ context.Context, _ opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
			return nil, context.DeadlineExceeded
		}
	}
	runner := newOpenSandboxRunnerWithBackend(OpenSandboxConfig{
		WorkspaceDir: "/workspace",
		TTL:          15 * time.Minute,
		Timeout:      30 * time.Second,
	}, backend)

	uid, sid, rid := uuid.New(), uuid.New(), uuid.New()
	_, err := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_poll", UserID: &uid, SessionID: &sid, RunID: &rid,
		Arguments: json.RawMessage(`{"command_id":"bg_abc123456789","cursor":0,"wait_seconds":5}`),
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("read-only shell_bg_poll timeout must NOT return ErrToolOutcomeUnknown, got %v", err)
	}
	// 写操作 shell_bg_start 超时仍必须标记 ErrToolOutcomeUnknown。
	_, startErr := runner.Execute(context.Background(), Request{
		Tool: "shell_bg_start", UserID: &uid, SessionID: &sid, RunID: &rid,
		Arguments: json.RawMessage(`{"command":"sleep 10"}`),
	})
	if !errors.Is(startErr, ErrToolOutcomeUnknown) {
		t.Fatalf("mutating shell_bg_start timeout must return ErrToolOutcomeUnknown, got %v", startErr)
	}
	if !strings.Contains(sandboxBGStartScript, "os.getpid()") || !strings.Contains(sandboxBGKillScript, "os.getpid()") {
		t.Fatal("background meta tmp file must include pid to avoid concurrent replace race")
	}
	if !strings.Contains(sandboxBGPollScript, "0xC0") {
		t.Fatal("poll script must guard UTF-8 multibyte boundaries")
	}
}
