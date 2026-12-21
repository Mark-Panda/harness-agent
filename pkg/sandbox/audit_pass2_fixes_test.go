package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/google/uuid"
)

type uploadFailInstance struct {
	*fakeOpenSandboxInstance
	uploadErr   error
	infoErr     error
	symlinkDir  string
	runErr      error
	runDelay    time.Duration
	activeSkill atomic.Int32
	maxParallel atomic.Int32
}

func (u *uploadFailInstance) UploadFiles(ctx context.Context, entries []opensandbox.UploadFileEntry) error {
	if u.uploadErr != nil {
		return u.uploadErr
	}
	return u.fakeOpenSandboxInstance.UploadFiles(ctx, entries)
}

func (u *uploadFailInstance) GetFileInfo(ctx context.Context, remotePath string) (map[string]opensandbox.FileInfo, error) {
	if u.infoErr != nil {
		return nil, u.infoErr
	}
	if u.symlinkDir != "" && remotePath == u.symlinkDir {
		return map[string]opensandbox.FileInfo{
			remotePath: {Path: remotePath, Type: "symlink"},
		}, nil
	}
	return u.fakeOpenSandboxInstance.GetFileInfo(ctx, remotePath)
}

func (u *uploadFailInstance) RunCommand(ctx context.Context, req opensandbox.RunCommandRequest) (*opensandbox.Execution, error) {
	if u.runErr != nil {
		return nil, u.runErr
	}
	cur := u.activeSkill.Add(1)
	for {
		prev := u.maxParallel.Load()
		if cur <= prev || u.maxParallel.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer u.activeSkill.Add(-1)
	if u.runDelay > 0 {
		time.Sleep(u.runDelay)
	}
	return u.fakeOpenSandboxInstance.RunCommand(ctx, req)
}

func TestOpenSandboxPass2OutcomeUnknownSymlinkAndSkillLock(t *testing.T) {
	backend := newFakeOpenSandboxBackend()
	userID, sessionID := uuid.New(), uuid.New()
	runner := newTestOpenSandboxRunner(t, backend, nil)

	// 1. 预热实例并替换为包装实例。
	_, err := runner.Execute(context.Background(), Request{
		Tool: "fs_list_dir", UserID: &userID, SessionID: &sessionID, Arguments: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	baseInst := backend.instances["sbx-1"]
	wrapped := &uploadFailInstance{fakeOpenSandboxInstance: baseInst}
	runner.mu.Lock()
	runner.entries[sessionPoolKey(userID, sessionID)].instance = wrapped
	runner.mu.Unlock()

	// 2. UploadFiles 非 404 错误（如 500）必须返回 ErrToolOutcomeUnknown，防止被误判为无副作用。
	wrapped.uploadErr = &opensandbox.APIError{StatusCode: http.StatusInternalServerError, Response: opensandbox.ErrorResponse{Message: "io timeout"}}
	_, err = runner.Execute(context.Background(), Request{
		Tool: "fs_write_file", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"path":"a.txt","content":"hello"}`),
	})
	if !errors.Is(err, ErrToolOutcomeUnknown) {
		t.Fatalf("fs_write_file 500 err = %v, want ErrToolOutcomeUnknown", err)
	}
	wrapped.uploadErr = nil

	// 3. 父目录为符号链接必须被拒绝；GetFileInfo 500 必须失败关闭。
	wrapped.symlinkDir = "/workspace/escape"
	resp, err := runner.Execute(context.Background(), Request{
		Tool: "fs_read_file", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"path":"escape/secret.txt"}`),
	})
	if err != nil || resp.ErrorCode == "" || !strings.Contains(resp.Message, "symlink") {
		t.Fatalf("symlink parent resp = %+v, err = %v, want symlink rejection", resp, err)
	}
	wrapped.symlinkDir = ""
	wrapped.infoErr = &opensandbox.APIError{StatusCode: http.StatusInternalServerError, Response: opensandbox.ErrorResponse{Message: "stat failed"}}
	_, err = runner.Execute(context.Background(), Request{
		Tool: "fs_read_file", UserID: &userID, SessionID: &sessionID,
		Arguments: json.RawMessage(`{"path":"a.txt"}`),
	})
	if !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("GetFileInfo 500 must fail closed, got %v", err)
	}
	wrapped.infoErr = nil

	// 4. 同一 Skill 并发调用必须串行化，不互相 DeleteDirectory 破坏目录，且解锁后 refCount 清理归零。
	wrapped.runDelay = 20 * time.Millisecond
	skillID := uuid.New()
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, execErr := runner.Execute(context.Background(), Request{
				UserID: &userID, SessionID: &sessionID, RiskLevel: "high",
				SkillScript: &SkillScriptTarget{
					SkillID: skillID, SkillName: "s", ScriptPath: "run.sh", Interpreter: "sh",
					Files: []SkillFile{{Path: "run.sh", Content: []byte("echo ok"), Mode: 0o700}},
				},
			})
			if execErr != nil || r.ErrorCode != "" {
				t.Errorf("concurrent skill exec = %+v, %v", r, execErr)
			}
		}()
	}
	wg.Wait()
	if wrapped.maxParallel.Load() > 1 {
		t.Fatalf("same-skill maxParallel = %d, want 1", wrapped.maxParallel.Load())
	}
	runner.mu.Lock()
	remainingLocks := len(runner.fileLocks)
	runner.mu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("ref-counted fileLocks leaked %d entries", remainingLocks)
	}
}

func TestSDKBoundedUTF8BoundaryDoesNotLoopOrReorder(t *testing.T) {
	// 复现剩余 1~2 字节遇 3 字节中文字符的边界：必须立即封顶且不再追加空帧或后续 ASCII。
	limit := 5
	var (
		out  []opensandbox.OutputMessage
		used int
	)
	appendBounded := func(dst *[]opensandbox.OutputMessage, u *int, lim int, msg opensandbox.OutputMessage) {
		if *u >= lim || len(msg.Text) == 0 {
			return
		}
		remaining := lim - *u
		if len(msg.Text) > remaining {
			truncated := truncateUTF8(msg.Text, remaining)
			if len(truncated) == 0 {
				*u = lim
				return
			}
			msg.Text = truncated
			*u = lim
			*dst = append(*dst, msg)
			return
		}
		*u += len(msg.Text)
		*dst = append(*dst, msg)
	}
	appendBounded(&out, &used, limit, opensandbox.OutputMessage{Text: "你"}) // 3 bytes, remaining=2
	appendBounded(&out, &used, limit, opensandbox.OutputMessage{Text: "好"}) // 3 bytes > 2 -> truncateUTF8="" -> seal!
	appendBounded(&out, &used, limit, opensandbox.OutputMessage{Text: "A"}) // must NOT sneak in!
	if len(out) != 1 || out[0].Text != "你" || !utf8.ValidString(out[0].Text) || used != limit {
		t.Fatalf("unexpected bounded output: out=%+v used=%d", out, used)
	}
}
