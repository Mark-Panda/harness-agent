package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	"github.com/google/uuid"
)

const (
	maxSandboxBackgroundJobs       = 4
	maxSandboxBackgroundPollWaitS  = 25
	maxSandboxBackgroundDeltaBytes = 32 * 1024
	maxSandboxBackgroundLogBytes   = 4 * 1024 * 1024
)

// BackgroundCleaner 允许在 Run 结束或取消时清理该 Run 在沙箱内启动的残留后台进程。
type BackgroundCleaner interface {
	CleanupRunBackgroundCommands(ctx context.Context, userID, sessionID, runID uuid.UUID) error
}

// sandboxBGStartScript 在容器 /tmp/.harness-bg/<id> 下以独立进程组拉起后台命令，
// 并由轻量守护子进程在退出后写入 exit_code 与 finished_at，限制日志体积并回收旧目录，不污染 /workspace。
const sandboxBGStartScript = `import json, os, shutil, signal, subprocess, sys, time, uuid
cfg = json.loads(os.environ["HARNESS_BG_CFG"])
root = "/tmp/.harness-bg"
os.makedirs(root, exist_ok=True)
if not os.path.isdir(cfg["cwd"]):
    print(json.dumps({"error": f"working directory does not exist: {cfg['cwd']}"}))
    sys.exit(2)

def pid_alive(pid):
    if not isinstance(pid, int) or pid <= 1:
        return False
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False

# 统计当前仍在运行的后台任务数，并回收超期/超量的已结束任务目录防止 /tmp tmpfs 膨胀。
active = 0
finished_dirs = []
now_ts = time.time()
for name in os.listdir(root):
    jdir = os.path.join(root, name)
    mp = os.path.join(jdir, "meta.json")
    if not os.path.isfile(mp):
        continue
    try:
        m = json.load(open(mp, "r", encoding="utf-8"))
        if m.get("exit_code") is None and pid_alive(m.get("pid")):
            active += 1
        else:
            fin = float(m.get("finished_at") or m.get("started_at") or 0)
            finished_dirs.append((fin, jdir))
    except Exception:
        pass
finished_dirs.sort(key=lambda item: item[0], reverse=True)
for idx, (fin, jdir) in enumerate(finished_dirs):
    if idx >= 16 or (fin > 0 and now_ts - fin > 1800):
        shutil.rmtree(jdir, ignore_errors=True)
if active >= cfg["max_jobs"]:
    print(json.dumps({"error": f"too many active background jobs ({active}/{cfg['max_jobs']}); kill or wait for one to finish"}))
    sys.exit(2)

job_id = "bg_" + uuid.uuid4().hex[:12]
job_dir = os.path.join(root, job_id)
os.makedirs(job_dir, exist_ok=True)
log_path = os.path.join(job_dir, "output.log")
meta_path = os.path.join(job_dir, "meta.json")
open(log_path, "wb").close()

runner_code = """import json, os, subprocess, sys, time
meta_path, log_path, cwd, cmd, max_log = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], int(sys.argv[5])
extra_env = json.loads(os.environ.get("HARNESS_BG_EXTRA_ENV", "{}"))
env = os.environ.copy()
env.pop("HARNESS_BG_EXTRA_ENV", None)
for k, v in extra_env.items():
    env[str(k)] = str(v)
def save_meta(meta):
    tmp_path = f"{meta_path}.{os.getpid()}.tmp"
    with open(tmp_path, "w", encoding="utf-8") as mf:
        json.dump(meta, mf)
    os.replace(tmp_path, meta_path)
meta = json.load(open(meta_path, "r", encoding="utf-8"))
try:
    proc = subprocess.Popen(
        ["bash", "-lc", cmd],
        cwd=cwd,
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        start_new_session=True,
    )
except Exception as exc:
    meta["exit_code"] = -1
    meta["error"] = str(exc)
    meta["finished_at"] = time.time()
    save_meta(meta)
    sys.exit(1)
meta["pid"] = proc.pid
meta["pgid"] = os.getpgid(proc.pid)
save_meta(meta)
written = 0
with open(log_path, "ab", buffering=0) as logf:
    while True:
        chunk = proc.stdout.read(8192)
        if not chunk:
            break
        if written < max_log:
            allowed = chunk[:max_log - written]
            logf.write(allowed)
            written += len(allowed)
code = proc.wait()
meta["exit_code"] = int(code)
meta["finished_at"] = time.time()
save_meta(meta)
"""

init_meta = {
    "command_id": job_id,
    "run_id": cfg.get("run_id", ""),
    "command": cfg["command"],
    "cwd": cfg["cwd"],
    "pid": 0,
    "pgid": 0,
    "exit_code": None,
    "started_at": time.time(),
    "finished_at": None,
}
with open(meta_path, "w", encoding="utf-8") as mf:
    json.dump(init_meta, mf)

sup_env = os.environ.copy()
sup_env["HARNESS_BG_EXTRA_ENV"] = json.dumps(cfg.get("env") or {})
sup = subprocess.Popen(
    [sys.executable, "-c", runner_code, meta_path, log_path, cfg["cwd"], cfg["command"], str(cfg.get("max_log_bytes", 4194304))],
    stdin=subprocess.DEVNULL,
    stdout=subprocess.DEVNULL,
    stderr=subprocess.DEVNULL,
    env=sup_env,
    start_new_session=True,
    close_fds=True,
)

# 等待守护进程写入真实 pid 或启动错误（最多 2 秒）。
deadline = time.monotonic() + 2.0
meta = init_meta
while time.monotonic() < deadline:
    try:
        meta = json.load(open(meta_path, "r", encoding="utf-8"))
        if meta.get("pid", 0) > 0 or meta.get("exit_code") is not None:
            break
    except Exception:
        pass
    time.sleep(0.05)

if meta.get("pid", 0) <= 0:
    # 启动超时或异常时必须先杀掉已拉起的 supervisor 进程组，防止残留孤儿进程占满容器 pids_limit。
    try:
        os.killpg(sup.pid, signal.SIGKILL)
    except Exception:
        try:
            sup.kill()
        except Exception:
            pass
    err_msg = meta.get("error") or "failed to start background command"
    shutil.rmtree(job_dir, ignore_errors=True)
    print(json.dumps({"error": err_msg}, ensure_ascii=False))
    sys.exit(2)

print(json.dumps({
    "command_id": job_id,
    "status": "running" if meta.get("exit_code") is None else "exited",
    "pid": meta.get("pid", 0),
    "exit_code": meta.get("exit_code"),
    "cwd": cfg["cwd"],
}, ensure_ascii=False))`

const sandboxBGPollScript = `import json, os, sys, time
cfg = json.loads(os.environ["HARNESS_BG_CFG"])
job_id = cfg["command_id"]
cursor = max(0, int(cfg.get("cursor", 0)))
wait_s = max(0.0, min(float(cfg.get("wait_seconds", 0)), float(cfg["max_wait_seconds"])))
max_delta = int(cfg["max_delta_bytes"])

job_dir = os.path.join("/tmp/.harness-bg", job_id)
meta_path = os.path.join(job_dir, "meta.json")
log_path = os.path.join(job_dir, "output.log")
if not os.path.isfile(meta_path):
    print(json.dumps({"error": f"background command {job_id} not found"}))
    sys.exit(2)

def pid_alive(pid):
    if not isinstance(pid, int) or pid <= 1:
        return False
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False

def load_state():
    meta = json.load(open(meta_path, "r", encoding="utf-8"))
    size = os.path.getsize(log_path) if os.path.isfile(log_path) else 0
    exit_code = meta.get("exit_code")
    running = exit_code is None and pid_alive(meta.get("pid"))
    if exit_code is None and not running and meta.get("pid", 0) > 0:
        # 进程已不在但 meta 未写入，视为异常终止。
        exit_code = -1
    return meta, size, running, exit_code

deadline = time.monotonic() + wait_s
meta, size, running, exit_code = load_state()
while running and size <= cursor and time.monotonic() < deadline:
    time.sleep(0.25)
    meta, size, running, exit_code = load_state()

delta = b""
next_cursor = cursor
truncated = False
if os.path.isfile(log_path) and size > cursor:
    with open(log_path, "rb") as f:
        f.seek(cursor)
        delta = f.read(max_delta)
        truncated = size > cursor + len(delta)
        if truncated and len(delta) > 0:
            # 向前回退最多 3 字节，避免把边界处多字节 UTF-8 字符（如中文）劈成两半导致相邻两段乱码。
            cut = len(delta)
            idx = cut - 1
            while idx >= max(0, cut - 4) and (delta[idx] & 0xC0) == 0x80:
                idx -= 1
            if idx >= 0:
                lead = delta[idx]
                need = 1 if lead < 0x80 else (2 if (lead & 0xE0) == 0xC0 else (3 if (lead & 0xF0) == 0xE0 else (4 if (lead & 0xF8) == 0xF0 else 1)))
                if idx + need > cut:
                    delta = delta[:idx]
        next_cursor = cursor + len(delta)
        truncated = size > next_cursor

started = float(meta.get("started_at") or time.time())
end_ts = float(meta.get("finished_at") or time.time())
print(json.dumps({
    "command_id": job_id,
    "running": running,
    "status": "running" if running else "exited",
    "exit_code": exit_code,
    "output_delta": delta.decode("utf-8", errors="replace"),
    "cursor": cursor,
    "next_cursor": next_cursor,
    "total_bytes": size,
    "has_more": truncated,
    "duration_ms": int(max(0.0, end_ts - started) * 1000),
}, ensure_ascii=False))`

const sandboxBGKillScript = `import json, os, signal, sys, time
cfg = json.loads(os.environ["HARNESS_BG_CFG"])
root = "/tmp/.harness-bg"
target_id = (cfg.get("command_id") or "").strip()
target_run = (cfg.get("run_id") or "").strip()

def pid_alive(pid):
    if not isinstance(pid, int) or pid <= 1:
        return False
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False

def kill_job(job_dir):
    meta_path = os.path.join(job_dir, "meta.json")
    if not os.path.isfile(meta_path):
        return None
    meta = json.load(open(meta_path, "r", encoding="utf-8"))
    if target_run and meta.get("run_id") != target_run:
        return None
    # 仅在任务尚未退出且主进程仍存活时发送信号，避免误杀 PID/PGID 复用后的无关进程。
    pid = meta.get("pid") or 0
    pgid = meta.get("pgid") or pid
    killed = False
    if meta.get("exit_code") is None and pid_alive(pid) and isinstance(pgid, int) and pgid > 1:
        try:
            os.killpg(pgid, signal.SIGTERM)
            killed = True
        except OSError:
            pass
        if killed:
            deadline = time.monotonic() + 1.5
            while time.monotonic() < deadline:
                if not pid_alive(pid):
                    break
                time.sleep(0.1)
            if pid_alive(pid):
                try:
                    os.killpg(pgid, signal.SIGKILL)
                except OSError:
                    pass
    if meta.get("exit_code") is None:
        meta["exit_code"] = -15
        meta["finished_at"] = time.time()
        tmp_path = f"{meta_path}.{os.getpid()}.tmp"
        with open(tmp_path, "w", encoding="utf-8") as mf:
            json.dump(meta, mf)
        os.replace(tmp_path, meta_path)
    return {"command_id": meta.get("command_id"), "killed": killed, "exit_code": meta.get("exit_code")}

if target_id:
    res = kill_job(os.path.join(root, target_id))
    if res is None:
        print(json.dumps({"error": f"background command {target_id} not found"}))
        sys.exit(2)
    print(json.dumps(res, ensure_ascii=False))
else:
    results = []
    if os.path.isdir(root):
        for name in sorted(os.listdir(root)):
            r = kill_job(os.path.join(root, name))
            if r is not None:
                results.append(r)
    print(json.dumps({"cleaned": results, "count": len(results)}, ensure_ascii=False))`

func validateBackgroundJobID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 64 || !strings.HasPrefix(id, "bg_") {
		return fmt.Errorf("invalid command_id")
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return fmt.Errorf("invalid command_id")
		}
	}
	return nil
}

func (r *OpenSandboxRunner) execShellBGStart(ctx context.Context, instance openSandboxInstance, runID *uuid.UUID, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	var args struct {
		Command string            `json:"command"`
		Cwd     string            `json:"cwd"`
		Env     map[string]string `json:"env"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	cmdText := strings.TrimSpace(args.Command)
	if cmdText == "" {
		return businessError("command is required"), nil
	}
	cwd := r.config.WorkspaceDir
	if strings.TrimSpace(args.Cwd) != "" {
		resolved, _, err := r.resolveWorkspacePath(args.Cwd)
		if err != nil {
			return businessError("%v", err), nil
		}
		cwd = resolved
	}
	if len(args.Env) > 32 {
		return businessError("too many env variables (max 32)"), nil
	}
	runIDStr := ""
	if runID != nil && *runID != uuid.Nil {
		runIDStr = runID.String()
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"command":       cmdText,
		"cwd":           cwd,
		"env":           args.Env,
		"run_id":        runIDStr,
		"max_jobs":      maxSandboxBackgroundJobs,
		"max_log_bytes": maxSandboxBackgroundLogBytes,
	})
	if err != nil {
		return Response{}, err
	}
	return r.runBackgroundHelper(ctx, instance, sandboxBGStartScript, cfgJSON, capTimeoutSeconds(timeout, 15), false)
}

func (r *OpenSandboxRunner) execShellBGPoll(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	var args struct {
		CommandID   string `json:"command_id"`
		Cursor      int64  `json:"cursor"`
		WaitSeconds int    `json:"wait_seconds"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	if err := validateBackgroundJobID(args.CommandID); err != nil {
		return businessError("%v", err), nil
	}
	waitS := args.WaitSeconds
	if waitS < 0 {
		waitS = 0
	}
	if waitS > maxSandboxBackgroundPollWaitS {
		waitS = maxSandboxBackgroundPollWaitS
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"command_id":       strings.TrimSpace(args.CommandID),
		"cursor":           args.Cursor,
		"wait_seconds":     waitS,
		"max_wait_seconds": maxSandboxBackgroundPollWaitS,
		"max_delta_bytes":  maxSandboxBackgroundDeltaBytes,
	})
	if err != nil {
		return Response{}, err
	}
	effective := timeout
	minBudget := time.Duration(waitS+10) * time.Second
	if effective < minBudget {
		effective = minBudget
	}
	return r.runBackgroundHelper(ctx, instance, sandboxBGPollScript, cfgJSON, effective, true)
}

func (r *OpenSandboxRunner) execShellBGKill(ctx context.Context, instance openSandboxInstance, arguments json.RawMessage, timeout time.Duration) (Response, error) {
	var args struct {
		CommandID string `json:"command_id"`
	}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return businessError("invalid arguments: %v", err), nil
	}
	if err := validateBackgroundJobID(args.CommandID); err != nil {
		return businessError("%v", err), nil
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"command_id": strings.TrimSpace(args.CommandID),
	})
	if err != nil {
		return Response{}, err
	}
	return r.runBackgroundHelper(ctx, instance, sandboxBGKillScript, cfgJSON, capTimeoutSeconds(timeout, 15), false)
}

func (r *OpenSandboxRunner) runBackgroundHelper(ctx context.Context, instance openSandboxInstance, script string, cfgJSON []byte, timeout time.Duration, readOnly bool) (Response, error) {
	execution, err := instance.RunCommand(ctx, opensandbox.RunCommandRequest{
		Argv:    []string{"python3", "-c", script},
		Cwd:     r.config.WorkspaceDir,
		Timeout: timeout.Milliseconds(),
		Envs:    map[string]string{"HARNESS_BG_CFG": string(cfgJSON)},
	})
	if err != nil {
		if isOpenSandboxNotFound(err) {
			return Response{}, fmt.Errorf("%w: background command helper: %w", ErrSandboxUnavailable, err)
		}
		if !readOnly {
			return Response{}, fmt.Errorf("%w: %w: %w", ErrToolOutcomeUnknown, ErrSandboxUnavailable, err)
		}
		return Response{}, fmt.Errorf("%w: %w: background command helper: %w", ErrToolNotDispatched, ErrSandboxUnavailable, err)
	}
	raw := strings.TrimSpace(execution.Text())
	if execution != nil && execution.Error != nil {
		if json.Valid([]byte(raw)) {
			var errObj struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(raw), &errObj) == nil && errObj.Error != "" {
				return businessError("%s", errObj.Error), nil
			}
		}
		return businessError("background command failed: %s", truncateUTF8(collectRawError(execution), 256)), nil
	}
	if !json.Valid([]byte(raw)) {
		return businessError("background command returned invalid output: %s", truncateUTF8(collectRawError(execution), 256)), nil
	}
	return Response{Output: json.RawMessage(raw)}, nil
}

// CleanupRunBackgroundCommands 在 Run 结束或取消时终止该 Run 在沙箱内拉起的全部后台进程。
// 若沙箱尚未创建或已被销毁则静默返回，不拉起新容器。
func (r *OpenSandboxRunner) CleanupRunBackgroundCommands(ctx context.Context, userID, sessionID, runID uuid.UUID) error {
	if r == nil || userID == uuid.Nil || runID == uuid.Nil {
		return nil
	}
	scopeID := sessionID
	if scopeID == uuid.Nil {
		scopeID = runID
	}
	instance, ok := r.lookupExistingInstance(ctx, userID, scopeID)
	if !ok || instance == nil {
		return nil
	}
	cfgJSON, err := json.Marshal(map[string]any{"run_id": runID.String()})
	if err != nil {
		return err
	}
	cleanCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = r.runBackgroundHelper(cleanCtx, instance, sandboxBGKillScript, cfgJSON, 8*time.Second, false)
	return err
}

// RenewSession 为已存在的会话沙箱续期 TTL（带 TTL/3 节流），供审批等待等长暂停期间保活工作区文件。
// 若沙箱不存在或已过期则静默返回 nil，绝不新建容器。
func (r *OpenSandboxRunner) RenewSession(ctx context.Context, userID, sessionID uuid.UUID) error {
	if r == nil || userID == uuid.Nil || sessionID == uuid.Nil {
		return nil
	}
	key := sessionPoolKey(userID, sessionID)
	now := r.clock()
	renewThreshold := r.config.TTL / 3
	if renewThreshold < 15*time.Second {
		renewThreshold = 15 * time.Second
	}
	r.mu.Lock()
	entry := r.entries[key]
	if entry != nil && now.Sub(entry.renewedAt) < renewThreshold {
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()

	instance, ok := r.lookupExistingInstance(ctx, userID, sessionID)
	if !ok || instance == nil {
		return nil
	}
	renewCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := instance.Renew(renewCtx, r.config.TTL); err != nil {
		if isOpenSandboxNotFound(err) {
			r.evict(context.WithoutCancel(ctx), userID, sessionID, instance)
			return nil
		}
		return err
	}
	var replaced openSandboxInstance
	r.mu.Lock()
	if cur := r.entries[key]; cur != nil && cur.instance == instance {
		cur.renewedAt = r.clock()
		cur.lastUsedAt = cur.renewedAt
	} else {
		if cur != nil && cur.instance != nil && cur.instance != instance {
			replaced = cur.instance
		}
		nowTs := r.clock()
		r.entries[key] = &cachedOpenSandbox{instance: instance, renewedAt: nowTs, lastUsedAt: nowTs}
	}
	r.mu.Unlock()
	if replaced != nil {
		_ = replaced.Close()
	}
	r.saveRedisMapping(ctx, userID, sessionID, instance.ID())
	return nil
}

// lookupExistingInstance 仅查找已有活跃沙箱（本地缓存或跨副本 Redis 映射），绝不创建新容器。
func (r *OpenSandboxRunner) lookupExistingInstance(ctx context.Context, userID, scopeID uuid.UUID) (openSandboxInstance, bool) {
	key := sessionPoolKey(userID, scopeID)
	r.mu.Lock()
	entry := r.entries[key]
	r.mu.Unlock()
	if entry != nil && entry.instance != nil {
		// 若配置了 Redis，校对跨副本最新映射，避免本地陈旧句柄漏掉对新实例的清理或续期。
		if mappedID := r.loadRedisMapping(ctx, userID, scopeID); mappedID == "" || mappedID == entry.instance.ID() {
			return entry.instance, true
		}
		r.dropLocal(key, entry)
	}
	sandboxID := r.loadRedisMapping(ctx, userID, scopeID)
	if sandboxID == "" || r.backend == nil {
		return nil, false
	}
	connCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	instance, err := r.backend.Connect(connCtx, sandboxID)
	if err != nil {
		if isOpenSandboxNotFound(err) {
			r.deleteRedisMapping(context.WithoutCancel(ctx), userID, scopeID)
		}
		return nil, false
	}
	var staleClose openSandboxInstance
	r.mu.Lock()
	if cur := r.entries[key]; cur != nil && cur.instance != nil {
		// 并发路径已填充同一或更新的句柄时直接复用，关闭本次重复连接防止 Transport 泄漏。
		if cur.instance.ID() == instance.ID() {
			existing := cur.instance
			r.mu.Unlock()
			_ = instance.Close()
			return existing, true
		}
		staleClose = cur.instance
	}
	r.entries[key] = &cachedOpenSandbox{instance: instance, renewedAt: time.Time{}, lastUsedAt: r.clock()}
	r.mu.Unlock()
	if staleClose != nil {
		_ = staleClose.Close()
	}
	return instance, true
}

var (
	_ BackgroundCleaner = (*OpenSandboxRunner)(nil)
	_ SessionRenewer    = (*OpenSandboxRunner)(nil)
)
