# Sandbox Runner 部署基线

高风险工具（`high` / `critical`）与全部内置工具在生产环境禁止在应用进程内执行。应用通过
`pkg/sandbox` 支持两种 Provider：

1. **`opensandbox`（推荐）**：原生集成 [OpenSandbox](https://github.com/opensandbox-group/OpenSandbox) Go SDK，本地可用 Docker 后端（支持 macOS / Linux），生产可无缝切换 Kubernetes（gVisor / Kata / Firecracker），并支持按 `(user_id, session_id)` 复用与回收会话级隔离环境，同时原生支持 `skill_run_script` 技能包脚本上传执行。
2. **`http`（兼容默认）**：调用自托管 HTTP Sandbox Runner。

---

## 一、OpenSandbox 集成（推荐）

### 本地开发一键启用（macOS / Linux）

```bash
docker compose -f docker-compose.yml -f docker-compose.opensandbox.yml up --build
```

本地组合配置同时启动：
- `opensandbox`：Docker 后端 OpenSandbox Server（沙箱容器运行在默认 `bridge` 网络，与 `postgres` / `redis` / `app` 所在的 Compose `default` 网络隔离，并通过 egress sidecar 执行网络策略）。
- `sandbox-runner`：仓库内置独立 Runner 与高风险 MCP 代理服务（`cmd/sandbox-runner`，监听 `:8081`），自动作为 `app` 的 `mcp_proxy_endpoint`。

本地网络与安全说明：
- **本地默认允许公网出站**：`docker-compose.opensandbox.yml` 将 `OPENSANDBOX_NETWORK_DEFAULT` 设为 `allow`，沙箱容器运行在默认 `bridge` 网络，方便本地测试 `http_request`、`pip install` 等公网访问；同时默认通过 `OPENSANDBOX_EGRESS_DENY` 屏蔽私网与云元数据地址（`169.254.0.0/16`、`100.100.100.200/32`、RFC1918 等），按需可通过环境变量调整。
- **生产强制出网限制**：`APP_ENV=production` 下配置校验强制要求 `agent.sandbox.opensandbox.default_network_action=deny`（留空或 `allow` 均会拒绝启动），仅允许通过 `egress_allow` 白名单放行必要域名/IP。
- **`docker.sock` 仅限本地开发**：`opensandbox` 挂载 `/var/run/docker.sock` 仅用于本地 Docker Desktop/Linux 开发调试，生产环境严禁挂载宿主 `docker.sock`，请切换 Kubernetes 后端（gVisor / Kata / Firecracker）。

### 生产配置示例

```yaml
agent:
  sandbox:
    provider: opensandbox
    require_for_high_risk: true
    endpoint: https://opensandbox.internal:8443
    token: ${SANDBOX_TOKEN}
    allow_insecure: false
    timeout: 60s
    max_response_bytes: 1048576
    opensandbox:
      image: opensandbox/code-interpreter:v1.0.1
      workspace_dir: /workspace
      ttl: 15m
      ready_timeout: 30s
      cpu_limit: "1"
      memory_limit: "512Mi"
      use_server_proxy: false
      default_network_action: deny
      egress_allow: []
      # 可选：高风险 MCP 独立代理端点（与代码沙箱职责分离）
      mcp_proxy_endpoint: https://mcp-proxy.internal:8443
      mcp_proxy_token: ${OPENSANDBOX_MCP_PROXY_TOKEN}
```

关键特性：
- **多用户会话隔离与长任务保活**：按 `(user_id, session_id)` 分配独立沙箱实例，通过 Redis 映射与分布式创建锁确保多副本下同一会话只创建一个实例；审批等待期自动按 `TTL/3` 节流续期防止工作区丢失；会话归档、删除会话与注销账号时均主动销毁关联沙箱，空闲后按 TTL 自动回收。
- **内置工具全覆盖**：`shell_exec`、`shell_bg_start`、`shell_bg_poll`、`shell_bg_kill`、`http_request`、`fs_read_file`、`fs_write_file`、`fs_edit_file`、`fs_list_dir`、`fs_glob`、`fs_grep` 全部路由到沙箱内 `/workspace` 执行；Run 结束或取消时自动清理该 Run 在容器 `/tmp/.harness-bg/` 启动的残留后台进程组。
- **长程任务档位与护栏**：Agent 支持 `execution_profile`（`standard` 默认 15m/30 步，`long_running` 默认 2h/200 步并走独立并发舱壁，可通过 `agent.worker.long_running.admin_only` 控制权限），配套 Run 内两级自动压缩（`InRunCompactor`）、结构化任务清单（`todo_write`）、只读研究子代理（`subagent_research`）及持久化停滞守卫（`StallGuard`）。
- **技能脚本沙箱执行**：`skill_run_script` 每次执行前先清空 `/workspace/.skills/<skill_id>/` 再上传完整技能包，以 `Argv` 方式隔离执行（无 Shell 拼接注入），同时继续受助手的 `approval_mode`（需要审批 / 全自动）约束。
- **高风险 MCP 职责分离**：高风险 MCP 走独立 `opensandbox.mcp_proxy_endpoint`（仓库内置 `cmd/sandbox-runner` 实现 `/execute/mcp` 契约）；未配置时失败关闭，绝不回退到应用进程内执行。

---

## 二、仓库内置 HTTP Sandbox Runner / MCP 代理（`cmd/sandbox-runner`）

仓库内置 `cmd/sandbox-runner`（镜像内路径 `/app/harness-sandbox-runner`），既可作为 `provider: opensandbox` 的高风险 MCP 代理（`mcp_proxy_endpoint`），也可直接作为 `provider: http` 的完整 HTTP Runner（需配置 `agent.sandbox.skill_scripts: true` 以启用技能脚本与 `/release` 生命周期管理）。

支持接口：
- `GET /health`：存活检查，返回 `{"status":"ok"}`。
- `POST /execute`：执行内置工具（含 `shell_bg_start` / `shell_bg_poll` / `shell_bg_kill`）与技能包脚本（后端连接 OpenSandbox）。
- `POST /execute/mcp`：按 `server_id` 读取实时 MCP 记录与加密凭据，核验 `status=enabled` 与端点 SHA-256 指纹后通过安全 MCP 客户端执行 `original_name`。
- `POST /release`：按 `{user_id, session_id}` 销毁会话沙箱，或省略 `session_id` 销毁该用户全部沙箱。
- `POST /cleanup-bg`：按 `{user_id, session_id, run_id}` 清理指定 Run 在沙箱内拉起的残留后台进程组。
- `POST /renew`：按 `{user_id, session_id}` 为等待审批中的已有会话沙箱续期 TTL（绝不新建容器）。

应用通过 `pkg/sandbox` 客户端调用独立 Sandbox Runner，契约如下：

```http
POST /execute
Authorization: Bearer <token>
Content-Type: application/json

{"tool":"<tool>","arguments":{...},"risk_level":"high","timeout_ms":30000}
```

经审批的 MCP 工具使用独立接口，鉴权与响应格式相同。

```http
POST /execute/mcp
Authorization: Bearer <token>
Content-Type: application/json

{"mcp":{"user_id":"<uuid>","server_id":"<uuid>","original_name":"<tool>","endpoint_fingerprint":"<sha256-hex>"},"arguments":{...},"risk_level":"high","timeout_ms":30000}
```

内置高风险工具同样走 `/execute`，按 `tool` 名路由；`user_id` 与 `run_id`
为必填维度，Runner 必须按用户隔离工作区，禁止跨用户读取或复用文件：

```json
{"tool":"shell_exec","user_id":"<uuid>","run_id":"<uuid>","arguments":{"command":"ls -la","timeout_seconds":30},"risk_level":"high","timeout_ms":30000}
{"tool":"http_request","user_id":"<uuid>","run_id":"<uuid>","arguments":{"method":"GET","url":"https://example.com","headers":{"Accept":"application/json"}},"risk_level":"high","timeout_ms":30000}
{"tool":"fs_read_file","user_id":"<uuid>","run_id":"<uuid>","arguments":{"path":"README.md"},"risk_level":"low","timeout_ms":30000}
{"tool":"fs_write_file","user_id":"<uuid>","run_id":"<uuid>","arguments":{"path":"notes/a.txt","content":"hello"},"risk_level":"medium","timeout_ms":30000}
```

文件与检索工具固定为 `fs_read_file`、`fs_write_file`、`fs_edit_file`、
`fs_list_dir`、`fs_glob`、`fs_grep`；Runner 必须把它们限制在按 `user_id`
划分的工作目录内，并拒绝绝对路径与 `..` 越界。低风险工具（读取、列举、
glob、grep）不带审批，但同样不得在应用进程内执行。

Runner 对未注册的工具名必须返回 4xx，禁止回退到进程内执行。`shell_exec`
在 Runner 内以非 root、只读根文件系统执行，默认无网络；`http_request` 仅在
白名单出站策略下放行目标域名与端口，并限制重定向次数与响应大小。

Runner 必须在该用户可用的 MCP 注册中查找 `server_id`，校验配置端点的 SHA-256 指纹，并仅调用匹配的 `original_name`。目标无法核验时返回 4xx。部署新版应用前需为 Runner 提供此接口，应用收到接口错误时会停止调用。

成功响应：

```json
{"output":{...}}
```

业务失败：

```json
{"output":{...},"error_code":"tool_business_error","message":"脱敏摘要"}
```

Runner 必须使用独立容器执行，并至少满足以下隔离约束：

```bash
docker run --rm \
  --user 65534:65534 \
  --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  --cap-drop ALL \
  --security-opt no-new-privileges:true \
  --security-opt seccomp=deploy/sandbox/seccomp.json \
  --pids-limit 64 \
  --memory 256m --memory-swap 256m \
  --cpus 1 \
  --network none \
  --mount type=bind,src=/tmp/sandbox-work,dst=/work,readonly \
  sandbox-runner:latest
```

关键要求：

1. 非 root（固定 UID/GID 65534），禁止 privileged。
2. 根文件系统只读，只允许临时工作目录且 `noexec,nosuid`。
3. `cap-drop ALL` 与 `no-new-privileges`，禁止提权。
4. 使用最小 seccomp allowlist；不加载 Docker Socket，不挂载宿主敏感目录。
5. 默认 `--network none`；仅对明确需要网络的白名单工具开放出站，并限制目标域名与端口。
6. 强制 CPU、内存、PID 与墙钟时长限制，超时后由 Runner 杀死进程。
7. Runner 响应大小受应用侧 `max_response_bytes` 限制，错误只返回脱敏摘要。

应用配置：

```yaml
agent:
  sandbox:
    require_for_high_risk: true
    endpoint: https://sandbox.internal:8443
    token: ${SANDBOX_TOKEN}
    allow_insecure: false
    timeout: 30s
    max_response_bytes: 1048576
```

`require_for_high_risk=true` 且未配置 Runner 时，高风险工具调用会以
`ErrSandboxRequired` 失败关闭，绝不会回退到进程内执行。
