package biz

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
)

const (
	builtinToolShellBGStart = "shell_bg_start"
	builtinToolShellBGPoll  = "shell_bg_poll"
	builtinToolShellBGKill  = "shell_bg_kill"
)

// shellBGTool 定义沙箱异步后台命令管理三件套（启动 / 增量轮询 / 终止）。
// 仅在独立沙箱（OpenSandbox / Sandbox Runner）内执行，绝不允许在应用宿主机进程内拉起后台进程。
type shellBGTool struct {
	name string
}

func (t *shellBGTool) Spec() react.ToolSpec {
	switch t.name {
	case builtinToolShellBGStart:
		return react.ToolSpec{
			Name:        builtinToolShellBGStart,
			Description: "在沙箱容器内以独立进程组异步启动长时间运行的 Shell 命令（如编译、全量单测、启动测试服务），立即返回 command_id，后续通过 shell_bg_poll 增量读取输出与退出码。",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"command": {"type": "string", "description": "要在沙箱后台执行的 bash 命令"},
					"cwd": {"type": "string", "description": "可选，工作区内的相对子目录"},
					"env": {"type": "object", "additionalProperties": {"type": "string"}, "description": "可选，附加环境变量"}
				},
				"required": ["command"]
			}`),
		}
	case builtinToolShellBGPoll:
		return react.ToolSpec{
			Name:        builtinToolShellBGPoll,
			Description: "查询沙箱内后台命令的运行状态、退出码及从 cursor 起的新增 stdout/stderr 输出；支持短时等待（最多 25 秒）以减少轮询步数。",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"command_id": {"type": "string", "description": "shell_bg_start 返回的 command_id"},
					"cursor": {"type": "integer", "minimum": 0, "description": "上次返回的 next_cursor 字节偏移，首次填 0"},
					"wait_seconds": {"type": "integer", "minimum": 0, "maximum": 25, "description": "最多等待新输出或退出的秒数（0~25）"}
				},
				"required": ["command_id"]
			}`),
		}
	default:
		return react.ToolSpec{
			Name:        builtinToolShellBGKill,
			Description: "终止沙箱内指定的后台命令及其整个进程组，释放容器资源。",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"command_id": {"type": "string", "description": "shell_bg_start 返回的 command_id"}
				},
				"required": ["command_id"]
			}`),
		}
	}
}

func (t *shellBGTool) RiskLevel() string {
	switch t.name {
	case builtinToolShellBGStart:
		return "high"
	case builtinToolShellBGKill:
		return "medium"
	default:
		return "low"
	}
}

func (t *shellBGTool) MCPIdentity() mcp.ToolIdentity {
	return builtinToolIdentity(t.name)
}

func (t *shellBGTool) Invoke(context.Context, json.RawMessage) (json.RawMessage, error) {
	return nil, fmt.Errorf("%w: %s requires sandbox runner", ErrBuiltinToolUnavailable, t.name)
}
