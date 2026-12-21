package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Mark-Panda/harness-agent/pkg/agent/model"
	"github.com/Mark-Panda/harness-agent/pkg/agent/react"
	"github.com/Mark-Panda/harness-agent/pkg/einoext"
	"github.com/Mark-Panda/harness-agent/pkg/mcp"
)

const (
	defaultSubagentResearchSteps = 8
	maxSubagentResearchSteps     = 12
	maxSubagentResearchTokens    = 120_000
	maxSubagentSummaryRunes      = 4000
)

const researchSubagentSystemPrompt = `你是一个只读工作区研究子代理（Read-Only Research Subagent）。
你运行在独立的隔离上下文中，只能使用只读文件工具（fs_list_dir、fs_glob、fs_grep、fs_read_file）检索与阅读用户工作区内的代码或文档。
要求：
1. 只回答主代理交给你的具体研究问题，不要偏题。
2. 严禁编造不存在的文件路径、符号名或内容，只基于实际读取到的证据作答。
3. 最终回复必须精炼、结构化，直接给出关键文件路径、核心发现和证据摘要，方便主代理继续推进任务。`

// researchSubagentTool 在独立隔离上下文中运行有界只读 ReAct 调研循环，
// 只向主 Agent 返回精炼结论，防止大量文件扫描噪音撑爆主上下文。
type researchSubagentTool struct {
	worker        *ExecutionWorker
	run           Run
	routerGetter  func() *model.Router
	contextBudget func() int
	readOnlyTools func() react.Registry
	onUsage       func(inputTokens, outputTokens int, estimatedCost float64)
}

func newResearchSubagentTool(
	worker *ExecutionWorker,
	run Run,
	routerGetter func() *model.Router,
	contextBudget func() int,
	readOnlyTools func() react.Registry,
	onUsage ...func(inputTokens, outputTokens int, estimatedCost float64),
) react.Tool {
	var usageFn func(int, int, float64)
	if len(onUsage) > 0 {
		usageFn = onUsage[0]
	}
	return &researchSubagentTool{
		worker:        worker,
		run:           run,
		routerGetter:  routerGetter,
		contextBudget: contextBudget,
		readOnlyTools: readOnlyTools,
		onUsage:       usageFn,
	}
}

func (t *researchSubagentTool) Spec() react.ToolSpec {
	return react.ToolSpec{
		Name:        builtinToolSubagentResearch,
		Description: "在独立隔离上下文中启动只读研究子代理，利用 fs_list_dir/fs_glob/fs_grep/fs_read_file 调研工作区代码或文档并仅返回精炼结论，避免大量探索过程撑爆主对话上下文。",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"question": {"type": "string", "description": "需要子代理查明并汇总的具体研究问题"},
				"focus_paths": {
					"type": "array",
					"items": {"type": "string"},
					"maxItems": 10,
					"description": "可选，优先关注的工作区相对目录或文件路径列表"
				},
				"max_steps": {"type": "integer", "minimum": 1, "maximum": 12, "description": "可选，子代理最大推理步数（默认 8，上限 12）"}
			},
			"required": ["question"]
		}`),
	}
}

func (t *researchSubagentTool) RiskLevel() string { return "low" }

func (t *researchSubagentTool) MCPIdentity() mcp.ToolIdentity {
	return builtinToolIdentity(builtinToolSubagentResearch)
}

func (t *researchSubagentTool) Invoke(ctx context.Context, arguments json.RawMessage) (json.RawMessage, error) {
	var req struct {
		Question   string   `json:"question"`
		FocusPaths []string `json:"focus_paths"`
		MaxSteps   int      `json:"max_steps"`
	}
	if err := json.Unmarshal(arguments, &req); err != nil {
		return nil, &react.InvalidArgumentsError{Detail: "invalid subagent_research arguments: " + err.Error()}
	}
	question := strings.TrimSpace(req.Question)
	if question == "" {
		return nil, &react.InvalidArgumentsError{Detail: "question is required"}
	}
	var router *model.Router
	if t.routerGetter != nil {
		router = t.routerGetter()
	}
	if router == nil {
		return nil, fmt.Errorf("research subagent router is not initialized")
	}
	var subTools react.Registry
	if t.readOnlyTools != nil {
		subTools = t.readOnlyTools()
	}
	if subTools == nil || len(subTools.List()) == 0 {
		return nil, fmt.Errorf("read-only workspace tools are not available for subagent_research")
	}
	maxSteps := req.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultSubagentResearchSteps
	}
	if maxSteps > maxSubagentResearchSteps {
		maxSteps = maxSubagentResearchSteps
	}
	// 子代理使用独立静默上下文与隔离的子 Router，绝不复用父 Run 的 runnerRegistry 写 ExecutionStep，
	// 避免只读子工具在崩溃恢复时被 recoverInterruptedReactTools 误判为父 Run 的 reconciliation_required，
	// 也避免并发子代理耗尽父 Run 的 MaxAttemptsPerRun 或在 SetRunAttempt 上竞态。
	subCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	subCtx = einoext.WithoutEmitter(subCtx)
	subCtx = withRunToolIdentity(subCtx, t.run)

	subRouter := router.CloneForSubagent(maxSteps + 6)
	budget := 64000
	if t.contextBudget != nil {
		if b := t.contextBudget(); b > 0 && b < budget {
			budget = b
		}
	}
	subAgent, err := einoext.NewReactAgent(subCtx, einoext.ReactConfig{
		Router:         subRouter,
		Registry:       subTools,
		MaxSteps:       maxSteps,
		MaxTotalTokens: maxSubagentResearchTokens,
		LoopThreshold:  3,
		ContextBudget:  budget,
		Trim:           trimRunnerContext,
		StallGuard:     einoext.StallGuardConfig{Enabled: true, WarnSteps: 4, StopSteps: 2},
	})
	if err != nil {
		return nil, fmt.Errorf("build research subagent: %w", err)
	}
	if emitter, ok := einoext.EmitterFromContext(ctx); ok && emitter != nil {
		emitter.Emit("subagent.started", map[string]any{"role": "research", "question": truncateRunes(question, 200)})
	}
	var userPrompt strings.Builder
	userPrompt.WriteString("研究任务：\n")
	userPrompt.WriteString(question)
	if len(req.FocusPaths) > 0 {
		userPrompt.WriteString("\n\n建议优先关注的相对路径：\n")
		for _, p := range req.FocusPaths {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				userPrompt.WriteString("- " + trimmed + "\n")
			}
		}
	}
	res, runErr := subAgent.Run(subCtx, []react.Message{
		{Role: react.RoleSystem, Content: researchSubagentSystemPrompt},
		{Role: react.RoleUser, Content: userPrompt.String()},
	})
	// 将子代理真实消耗的 Token 与费用实时计入主 Run 预算与最终账单，防止子代理绕过成本上限。
	if t.onUsage != nil && (res.InputTokens > 0 || res.OutputTokens > 0 || res.EstimatedCost > 0) {
		t.onUsage(res.InputTokens, res.OutputTokens, res.EstimatedCost)
	}
	if emitter, ok := einoext.EmitterFromContext(ctx); ok && emitter != nil {
		status := "completed"
		if runErr != nil {
			status = "failed"
		}
		emitter.Emit("subagent.completed", map[string]any{
			"role": "research", "status": status, "steps": res.Steps,
			"input_tokens": res.InputTokens, "output_tokens": res.OutputTokens,
			"total_tokens": res.TotalTokens, "estimated_cost": res.EstimatedCost,
		})
	}
	partial := false
	if runErr != nil {
		// 仅允许步数软上限在已有结论时降级返回部分摘要；取消、超时、预算耗尽或其他硬错误严禁静默吞掉。
		allowPartial := strings.TrimSpace(res.Content) != "" && errors.Is(runErr, react.ErrStepLimit)
		if !allowPartial {
			return nil, fmt.Errorf("research subagent failed: %w", runErr)
		}
		partial = true
	}
	summary := truncateRunes(strings.TrimSpace(res.Content), maxSubagentSummaryRunes)
	payload := map[string]any{
		"role":         "research",
		"summary":      summary,
		"steps":        res.Steps,
		"total_tokens": res.TotalTokens,
	}
	if partial {
		payload["partial"] = true
	}
	return json.Marshal(payload)
}

func filterReadOnlyFileTools(registry react.Registry) react.Registry {
	return filterBuiltinRegistry(registry, []string{
		builtinToolReadFile, builtinToolListDir, builtinToolGlob, builtinToolGrep,
	})
}
