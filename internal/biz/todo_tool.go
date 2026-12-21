package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/einoext"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
)

const (
	builtinToolTodoWrite = "todo_write"
	maxRunTodoItems      = 50
)

// TodoItem 表示长程任务执行过程中的单条结构化计划项。
type TodoItem struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"`
	Note    string `json:"note,omitempty"`
}

// RunTodoState 保存单次 Run 当前生效的任务清单，供 Compaction 锚点与 SSE/事件落库共享。
type RunTodoState struct {
	mu    sync.RWMutex
	items []TodoItem
}

// NewRunTodoState 构造 Run 级任务清单状态，可选注入恢复时的历史清单。
func NewRunTodoState(initial []TodoItem) *RunTodoState {
	copied := make([]TodoItem, len(initial))
	copy(copied, initial)
	return &RunTodoState{items: copied}
}

// Replace 原子替换当前任务清单并返回副本。
func (s *RunTodoState) Replace(items []TodoItem) []TodoItem {
	if s == nil {
		return nil
	}
	copied := make([]TodoItem, len(items))
	copy(copied, items)
	s.mu.Lock()
	s.items = copied
	s.mu.Unlock()
	return append([]TodoItem(nil), copied...)
}

// Snapshot 返回当前任务清单的只读副本。
func (s *RunTodoState) Snapshot() []TodoItem {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.items) == 0 {
		return nil
	}
	return append([]TodoItem(nil), s.items...)
}

// AnchorMessage 将当前任务清单渲染为置顶系统锚点，确保长程任务经过多次上下文压缩后仍不丢失主线。
func (s *RunTodoState) AnchorMessage() (react.Message, bool) {
	items := s.Snapshot()
	if len(items) == 0 {
		return react.Message{}, false
	}
	var b strings.Builder
	b.WriteString("以下是本任务当前的结构化进度清单（由 todo_write 维护）：\n<task_checklist>\n")
	for _, item := range items {
		b.WriteString(fmt.Sprintf("- [%s] (%s) %s", item.Status, item.ID, item.Content))
		if item.Note != "" {
			b.WriteString(" — " + item.Note)
		}
		b.WriteString("\n")
	}
	b.WriteString("</task_checklist>")
	return react.Message{Role: react.RoleSystem, Content: b.String()}, true
}

// todoWriteTool 允许模型在长程任务中显式维护与更新任务清单，无外部副作用（进程内低风险执行）。
type todoWriteTool struct {
	state *RunTodoState
}

func newTodoWriteTool(state *RunTodoState) react.Tool {
	if state == nil {
		state = NewRunTodoState(nil)
	}
	return &todoWriteTool{state: state}
}

func (t *todoWriteTool) Spec() react.ToolSpec {
	return react.ToolSpec{
		Name:        builtinToolTodoWrite,
		Description: "维护当前长程任务的结构化步骤清单（全量覆盖更新）。清单会在上下文压缩和断点恢复时固定置顶，帮助多步复杂任务保持主线不遗漏。",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"todos": {
					"type": "array",
					"maxItems": 50,
					"description": "完整有序的任务清单项（每次提交全量最新状态）",
					"items": {
						"type": "object",
						"properties": {
							"id": {"type": "string", "description": "步骤编号，如 1、2、3"},
							"content": {"type": "string", "description": "清晰简短的步骤描述"},
							"status": {"type": "string", "enum": ["pending", "in_progress", "completed", "cancelled"]},
							"note": {"type": "string", "description": "可选补充说明或验证结果"}
						},
						"required": ["content", "status"]
					}
				}
			},
			"required": ["todos"]
		}`),
	}
}

func (t *todoWriteTool) RiskLevel() string { return "low" }

func (t *todoWriteTool) MCPIdentity() mcp.ToolIdentity {
	return builtinToolIdentity(builtinToolTodoWrite)
}

func (t *todoWriteTool) Invoke(ctx context.Context, arguments json.RawMessage) (json.RawMessage, error) {
	var req struct {
		Todos []TodoItem `json:"todos"`
	}
	if err := json.Unmarshal(arguments, &req); err != nil {
		return nil, &react.InvalidArgumentsError{Detail: "invalid todo_write arguments: " + err.Error()}
	}
	if len(req.Todos) > maxRunTodoItems {
		return nil, &react.InvalidArgumentsError{Detail: fmt.Sprintf("at most %d todo items are allowed", maxRunTodoItems)}
	}
	normalized := make([]TodoItem, 0, len(req.Todos))
	counts := map[string]int{"pending": 0, "in_progress": 0, "completed": 0, "cancelled": 0}
	for i, item := range req.Todos {
		content := strings.TrimSpace(item.Content)
		if content == "" {
			return nil, &react.InvalidArgumentsError{Detail: fmt.Sprintf("todos[%d].content is required", i)}
		}
		if len([]rune(content)) > 300 {
			content = string([]rune(content)[:300])
		}
		status := strings.ToLower(strings.TrimSpace(item.Status))
		if _, ok := counts[status]; !ok {
			return nil, &react.InvalidArgumentsError{Detail: fmt.Sprintf("todos[%d].status must be pending/in_progress/completed/cancelled", i)}
		}
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = fmt.Sprintf("%d", i+1)
		}
		note := strings.TrimSpace(item.Note)
		if len([]rune(note)) > 300 {
			note = string([]rune(note)[:300])
		}
		counts[status]++
		normalized = append(normalized, TodoItem{ID: id, Content: content, Status: status, Note: note})
	}
	saved := t.state.Replace(normalized)
	if emitter, ok := einoext.EmitterFromContext(ctx); ok && emitter != nil {
		emitter.Emit("run.todo_updated", map[string]any{
			"todos":       saved,
			"total":       len(saved),
			"completed":   counts["completed"],
			"in_progress": counts["in_progress"],
			"pending":     counts["pending"],
		})
	}
	encoded, err := json.Marshal(map[string]any{
		"ok":          true,
		"total":       len(saved),
		"completed":   counts["completed"],
		"in_progress": counts["in_progress"],
		"pending":     counts["pending"],
		"todos":       saved,
	})
	if err != nil {
		return nil, err
	}
	return encoded, nil
}
