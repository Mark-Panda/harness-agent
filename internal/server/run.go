package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
)

// runRequest 是创建 Run 的请求体。
type runRequest struct {
	// AgentID 可选的 Agent 版本。
	AgentID *uuid.UUID `json:"agent_id"`
	// AgentVersion 可选的 Agent 版本号，与 AgentID 成对出现。
	AgentVersion *int `json:"agent_version"`
	// Mode 编排模式：目前仅支持 react。
	Mode biz.AgentMode `json:"mode"`
	// TriggerMessageID 可选的触发消息 ID；缺省时取会话内最近一条用户消息。
	TriggerMessageID *uuid.UUID `json:"trigger_message_id"`
}

// createRun 处理 POST /api/v1/sessions/{id}/runs：创建排队中的 Run。
func (h *platformHTTPHandler) createRun(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var request runRequest
	if !decodeJSON(w, r, &request) {
		return
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get(idempotencyKeyHeader))
	if strings.HasPrefix(idempotencyKey, "feishu:") || strings.HasPrefix(idempotencyKey, "feishu.group:") {
		writePlatformError(w, fmt.Errorf("%w: reserved Run idempotency key", biz.ErrInvalidConfig))
		return
	}
	// HTTP 幂等键同时作为 Run 的业务幂等键，双重防止重复创建。
	run, err := h.service.Runs.Create(r.Context(), requestPrincipal(r), biz.CreateRunInput{
		SessionID: sessionID, AgentID: request.AgentID, AgentVersion: request.AgentVersion,
		Mode: request.Mode, IdempotencyKey: idempotencyKey,
		TriggerMessageID: request.TriggerMessageID,
	})
	writePlatformResult(w, http.StatusCreated, runResponse(run), err)
}

// getRun 处理 GET /api/v1/runs/{id}：读取 Run 状态与快照。
func (h *platformHTTPHandler) getRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	run, err := h.service.Runs.Get(r.Context(), requestPrincipal(r), runID)
	writePlatformResult(w, http.StatusOK, runResponse(run), err)
}

// listRuns 处理 GET /api/v1/sessions/{id}/runs：游标分页列出会话 Run。
func (h *platformHTTPHandler) listRuns(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageRequest(w, r)
	if !ok {
		return
	}
	page, err := h.service.Runs.List(r.Context(), requestPrincipal(r), sessionID, limit, cursor)
	writePlatformResult(w, http.StatusOK, map[string]any{"items": mapItems(page.Items, runResponse), "next_cursor": page.NextCursor}, err)
}

// listAdminRuns 处理 GET /api/v1/admin/runs：管理员按用户与来源筛选全局运行记录。
func (h *platformHTTPHandler) listAdminRuns(w http.ResponseWriter, r *http.Request) {
	limit, cursor, ok := pageRequest(w, r)
	if !ok {
		return
	}
	filter := biz.AdminRunFilter{Source: biz.SessionSource(r.URL.Query().Get("source"))}
	if raw := r.URL.Query().Get("user_id"); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			writeErrorCode(w, http.StatusBadRequest, "invalid_user_id")
			return
		}
		filter.UserID = &parsed
	}
	page, err := h.service.Runs.ListAll(r.Context(), requestPrincipal(r), filter, limit, cursor)
	if err != nil {
		writePlatformResult(w, http.StatusOK, nil, err)
		return
	}
	items := make([]map[string]any, 0, len(page.Items))
	for _, summary := range page.Items {
		item := runResponse(summary.Run)
		item["source"] = summary.Source
		item["session_title"] = summary.SessionTitle
		item["username"] = summary.Username
		items = append(items, item)
	}
	writePlatformResult(w, http.StatusOK, map[string]any{"items": items, "next_cursor": page.NextCursor}, nil)
}

// cancelRun 处理 POST /api/v1/runs/{id}/cancel：取消非终态 Run。
func (h *platformHTTPHandler) cancelRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	run, err := h.service.Runs.Cancel(r.Context(), requestPrincipal(r), runID)
	writePlatformResult(w, http.StatusOK, runResponse(run), err)
}

// replayRun 处理 POST /api/v1/runs/{id}/replay：人工重放 failed/dead 执行任务。
func (h *platformHTTPHandler) replayRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	err := h.service.Runs.Replay(r.Context(), requestPrincipal(r), runID)
	writePlatformResult(w, http.StatusAccepted, map[string]any{"status": "accepted"}, err)
}

// reconcileRun 处理 POST /api/v1/runs/{id}/reconciliation：人工结案未知副作用。
func (h *platformHTTPHandler) reconcileRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var request reconcileRequest
	if !decodeJSON(w, r, &request) {
		return
	}
	run, err := h.service.Runs.ResolveReconciliation(r.Context(), requestPrincipal(r), runID, request.Outcome, request.Reason)
	writePlatformResult(w, http.StatusOK, runResponse(run), err)
}

// steerRequest 是运行中追加人工引导指令的请求体。
type steerRequest struct {
	Instruction string `json:"instruction"`
}

// steerRun 处理 POST /api/v1/runs/{id}/steer：向活跃 Run 注入用户追加指令。
func (h *platformHTTPHandler) steerRun(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	var req steerRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	event, err := h.service.Runs.Steer(r.Context(), requestPrincipal(r), runID, req.Instruction)
	if err != nil {
		writePlatformError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"seq":         event.Seq,
		"event_type":  event.EventType,
		"payload":     event.Payload,
		"occurred_at": event.OccurredAt,
	})
}

// reconcileRequest 是人工对账结案请求体。
type reconcileRequest struct {
	// Outcome 结案结论：completed 或 failed。
	Outcome string `json:"outcome"`
	// Reason 书面理由，必填并写入审计事件。
	Reason string `json:"reason"`
}

// runEvents 处理 GET /api/v1/runs/{id}/events：按 seq 游标回放并持续推送事件。
// 客户端通过 Last-Event-ID 或 ?after 指定已收到的最新序号，重连不会重复执行 Run。
func (h *platformHTTPHandler) runEvents(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErrorCode(w, http.StatusInternalServerError, "streaming_unsupported")
		return
	}
	after := int64(0)
	if header := r.Header.Get("Last-Event-ID"); header != "" {
		parsed, err := strconv.ParseInt(header, 10, 64)
		if err != nil || parsed < 0 {
			writeErrorCode(w, http.StatusBadRequest, "invalid_event_cursor")
			return
		}
		after = parsed
	} else if raw := r.URL.Query().Get("after"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeErrorCode(w, http.StatusBadRequest, "invalid_event_cursor")
			return
		}
		after = parsed
	}
	runRecord, err := h.service.Runs.Get(r.Context(), requestPrincipal(r), runID)
	if err != nil {
		writePlatformError(w, err)
		return
	}
	// format=json 供运行详情页与对话页一次性拉取控制面事件摘要（任务清单、压缩记录、停滞、子代理与纠偏），
	// 支持通过 ?types=run.todo_updated,run.compacted,... 直接在数据库层过滤，避免海量流式增量事件截断。
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("format")), "json") {
		var eventTypes []string
		if rawTypes := strings.TrimSpace(r.URL.Query().Get("types")); rawTypes != "" {
			for _, part := range strings.Split(rawTypes, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" && len(eventTypes) < 20 {
					eventTypes = append(eventTypes, trimmed)
				}
			}
		}
		items := make([]map[string]any, 0, 32)
		cursor := after
		maxPages := 5
		if len(eventTypes) > 0 {
			maxPages = 10
		}
		for page := 0; page < maxPages; page++ {
			var (
				batch   []biz.RunEvent
				listErr error
			)
			if len(eventTypes) > 0 {
				batch, listErr = h.service.Runs.ListEventsByTypes(r.Context(), requestPrincipal(r), runID, cursor, 200, eventTypes)
			} else {
				batch, listErr = h.service.Runs.ListEvents(r.Context(), requestPrincipal(r), runID, cursor, 200)
			}
			if listErr != nil {
				writePlatformError(w, listErr)
				return
			}
			for _, ev := range batch {
				if ev.Seq > cursor {
					cursor = ev.Seq
				}
				items = append(items, map[string]any{
					"seq":         ev.Seq,
					"event_type":  ev.EventType,
					"payload":     ev.Payload,
					"occurred_at": ev.OccurredAt,
				})
			}
			if len(batch) < 200 {
				break
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	// 连接槽位必须在写入 200 之前占用，超限时返回 503 而不是建立后立刻断开。
	release, acquired := acquireSSEConnection()
	if !acquired {
		writeErrorCode(w, http.StatusServiceUnavailable, "sse_capacity_exceeded")
		return
	}
	defer release()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flushOrFail := func() bool {
		err := http.NewResponseController(w).Flush()
		if err == nil {
			return true
		}
		if errors.Is(err, http.ErrNotSupported) {
			flusher.Flush()
			return true
		}
		return false
	}
	// 首包无事件时也立即刷出 200 响应头，避免反向代理或浏览器长时间等待首字节才进入已连接状态。
	if !flushOrFail() {
		return
	}

	// Kratos 的全局 HTTP Timeout（15s）会给请求 Context 加截止时间；
	// SSE 需要跨越多分钟执行，因此这里脱离该 Deadline，改用每轮查询超时 + 写失败检测。
	streamCtx := context.WithoutCancel(r.Context())
	// 长任务的执行可能远超默认流超时；连接上限自动覆盖 Run 的 DeadlineAt（上限 6 小时），
	// 而不是在长程任务仍活跃时提前截断事件流。终态检测仍会立即关闭连接。
	now := time.Now()
	deadline := now.Add(currentSSEStreamTimeout())
	if runRecord.DeadlineAt != nil {
		runEnd := runRecord.DeadlineAt.Add(2 * time.Minute)
		if maxCap := now.Add(6 * time.Hour); runEnd.After(maxCap) {
			runEnd = maxCap
		}
		if runEnd.After(deadline) {
			deadline = runEnd
		}
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	// 事件写入会经 Redis 通知立即唤醒；3 秒兜底轮询覆盖 Redis 故障与漏通知。
	failover := time.NewTicker(3 * time.Second)
	defer failover.Stop()
	// 监听 Kratos 超时包装之前的原始 net/http 请求上下文，避免 15s 全局 Timeout 提前终止断开监听协程；
	// 同时穿透 ResponseWriter 包装层获取底层 CloseNotifier 兜底 HTTP/1.1 场景。
	var clientGone <-chan bool
	if notifier, ok := unwrapCloseNotifier(w); ok {
		clientGone = notifier.CloseNotify()
	}
	clientCtx := rawClientContext(r)
	clientCanceled := make(chan struct{})
	stopCancelWatch := make(chan struct{})
	defer close(stopCancelWatch)
	go func() {
		select {
		case <-clientCtx.Done():
			if errors.Is(clientCtx.Err(), context.Canceled) {
				close(clientCanceled)
			}
		case <-stopCancelWatch:
		}
	}()
	shutdownCh := sseShutdownChannel()

	// 进入循环前订阅，避免首轮查询与订阅之间的事件通知丢失（漏通知仍由兜底轮询覆盖）。
	var notify <-chan struct{}
	if stream := currentRunEventStream(); stream != nil {
		channel, unsubscribe := stream.Subscribe(runID)
		defer unsubscribe()
		notify = channel
	}

	// writeBatch 写出一批事件并推进游标；返回 false 表示客户端已断开。
	writeBatch := func(events []biz.RunEvent) bool {
		for _, event := range events {
			after = event.Seq
			if !writeSSE(w, event.Seq, event.EventType, event.Payload) {
				return false
			}
		}
		if len(events) > 0 {
			return flushOrFail()
		}
		return true
	}
	// writeStreamError 发送可重试的流错误。使用独立事件名，避免客户端把事件读取故障误判为 Run 失败。
	// seq 传 0 不写 id，防止污染客户端 Last-Event-ID 游标。
	writeStreamError := func(reason string) {
		writeSSE(w, 0, "stream.error", map[string]any{
			"reason": reason, "retryable": true, "last_seq": after,
		})
		flusher.Flush()
	}
	for {
		// 每轮数据库查询使用独立短超时，避免全局请求超时或慢查询无限占用连接。
		queryCtx, cancelQuery := context.WithTimeout(streamCtx, 10*time.Second)
		events, listErr := h.service.Runs.ListEvents(queryCtx, requestPrincipal(r), runID, after, 200)
		cancelQuery()
		if listErr != nil {
			// 流已开始，只能以事件流错误结束，避免写入非法 JSON 错误体。
			writeStreamError("event_read_failed")
			return
		}
		if !writeBatch(events) {
			return
		}
		// 兜底轮询只读状态列，避免每轮反序列化完整 Run 快照。
		statusCtx, cancelStatus := context.WithTimeout(streamCtx, 10*time.Second)
		current, statusErr := h.service.Runs.Status(statusCtx, requestPrincipal(r), runID)
		cancelStatus()
		if statusErr != nil {
			writeStreamError("status_read_failed")
			return
		}
		// 终态或人工对账状态且事件已全部输出后关闭连接，客户端无需猜测结束时间。
		// 状态与终态事件在同一事务提交，但上面的 ListEvents 发生在提交之前：
		// 必须再补读一次，否则会在两次查询之间漏掉 run.completed 等终态事件。
		if biz.RunSettled(current) {
			for drained := 0; drained < 20; drained++ {
				drainCtx, cancelDrain := context.WithTimeout(streamCtx, 10*time.Second)
				remaining, drainErr := h.service.Runs.ListEvents(drainCtx, requestPrincipal(r), runID, after, 200)
				cancelDrain()
				if drainErr != nil {
					writeStreamError("event_read_failed")
					return
				}
				if len(remaining) == 0 {
					return
				}
				if !writeBatch(remaining) {
					return
				}
			}
			// 终态后仍有大量事件（异常写入循环）：主动截断，客户端可凭最后游标续订。
			writeSSE(w, 0, "stream.truncated", map[string]any{"last_seq": after, "reason": "terminal_drain_limit"})
			flusher.Flush()
			return
		}
		if time.Now().After(deadline) {
			// 主动告知客户端流被截断及最后游标，避免前端误判 Run 已结束而停止刷新。
			writeSSE(w, 0, "stream.truncated", map[string]any{"last_seq": after, "reason": "stream_deadline"})
			_ = flushOrFail()
			return
		}
		// 拉满单页（200 条）说明可能还有更多历史回放事件，立即续拉避免每页干等 3s。
		if len(events) == 200 {
			select {
			case <-clientGone:
				return
			case <-clientCanceled:
				return
			case <-shutdownCh:
				writeSSE(w, 0, "stream.truncated", map[string]any{"last_seq": after, "reason": "server_shutdown"})
				_ = flushOrFail()
				return
			default:
				continue
			}
		}
		select {
		case <-clientGone:
			return
		case <-clientCanceled:
			return
		case <-shutdownCh:
			writeSSE(w, 0, "stream.truncated", map[string]any{"last_seq": after, "reason": "server_shutdown"})
			_ = flushOrFail()
			return
		case <-heartbeat.C:
			// 写入或刷新失败说明客户端已断开；作为 CloseNotifier 不可用时的兜底检测。
			if !writeSSE(w, 0, "heartbeat", map[string]any{"status": "ok"}) || !flushOrFail() {
				return
			}
		case <-notify:
			// 新事件通知：立即回到查询，跨实例通知经 Redis 扇出到达。
		case <-failover.C:
		}
	}
}

// unwrapCloseNotifier 穿透 ResponseWriter 包装层查找底层 http.CloseNotifier。
func unwrapCloseNotifier(w http.ResponseWriter) (http.CloseNotifier, bool) {
	for w != nil {
		if notifier, ok := w.(http.CloseNotifier); ok {
			return notifier, true
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil, false
		}
		w = unwrapper.Unwrap()
	}
	return nil, false
}

// runSteps 处理 GET /api/v1/runs/{id}/steps：返回执行树步骤，可选附带脱敏载荷。
func (h *platformHTTPHandler) runSteps(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	steps, err := h.service.Runs.ListSteps(r.Context(), requestPrincipal(r), runID, 500)
	if err != nil {
		writePlatformError(w, err)
		return
	}
	response := map[string]any{"steps": mapItems(steps, stepResponse)}
	include := r.URL.Query().Get("include_payloads")
	if include == "1" || strings.EqualFold(include, "true") {
		var stepID *uuid.UUID
		if raw := r.URL.Query().Get("step_id"); raw != "" {
			parsed, parseErr := uuid.Parse(raw)
			if parseErr != nil {
				writeErrorCode(w, http.StatusBadRequest, "invalid_step_id")
				return
			}
			stepID = &parsed
		}
		// 载荷查阅必须填写理由并写入 Run 事件流，形成可查询的审计记录。
		reason := strings.TrimSpace(r.URL.Query().Get("reason"))
		if reason == "" {
			writeErrorCode(w, http.StatusBadRequest, "payload_reason_required")
			return
		}
		if err := h.service.Runs.RecordPayloadAccess(r.Context(), requestPrincipal(r), runID, stepID, reason); err != nil {
			writePlatformError(w, err)
			return
		}
		payloads, listErr := h.service.Runs.ListPayloads(r.Context(), requestPrincipal(r), runID, stepID, 200)
		if listErr != nil {
			writePlatformError(w, listErr)
			return
		}
		response["payloads"] = mapItems(payloads, payloadResponse)
	}
	writeJSON(w, http.StatusOK, response)
}

// runAttempts 处理 GET /api/v1/runs/{id}/attempts：返回模型 Attempt 与切换事实。
func (h *platformHTTPHandler) runAttempts(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	attempts, err := h.service.Runs.ListModelCalls(r.Context(), requestPrincipal(r), runID)
	if err != nil {
		writePlatformError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": mapItems(attempts, attemptResponse)})
}

// breakGlassRequest 是管理员特权读取执行记录的请求体。
type breakGlassRequest struct {
	// UserID 目标用户 ID。
	UserID uuid.UUID `json:"user_id"`
	// RunID 目标 Run ID。
	RunID uuid.UUID `json:"run_id"`
	// Reason 书面理由，必填并写入审计事件。
	Reason string `json:"reason"`
}

// breakGlass 处理 POST /api/v1/admin/break-glass：管理员凭书面理由读取目标用户执行记录。
// 读取动作强制写入 Run 审计事件，审计失败时拒绝返回数据。
func (h *platformHTTPHandler) breakGlass(w http.ResponseWriter, r *http.Request) {
	var request breakGlassRequest
	if !decodeJSON(w, r, &request, 64*1024) {
		return
	}
	result, err := h.service.Runs.BreakGlassRead(r.Context(), requestPrincipal(r), request.UserID, request.RunID, request.Reason)
	response := map[string]any{
		"run":         runResponse(result.Run),
		"steps":       mapItems(result.Steps, stepResponse),
		"payloads":    mapItems(result.Payloads, payloadResponse),
		"model_calls": mapItems(result.ModelCalls, attemptResponse),
	}
	writePlatformResult(w, http.StatusOK, response, err)
}

// attemptResponse 构造模型 Attempt 出参，包含切换原因与费用，不包含请求正文与密钥。
func attemptResponse(call biz.ModelCall) map[string]any {
	return map[string]any{
		"id": call.ID, "run_id": call.RunID, "step_id": call.StepID, "attempt_no": call.AttemptNo,
		"provider_id": call.ProviderID, "model_id": call.ModelID, "policy_version": call.PolicyVersion,
		"status": call.Status, "provider_request_id": call.ProviderRequestID, "request_manifest": call.RequestManifest,
		"input_tokens": call.InputTokens, "output_tokens": call.OutputTokens, "estimated_cost": call.EstimatedCost,
		"duration_ms": call.DurationMS, "finish_reason": call.FinishReason, "switch_reason": call.SwitchReason,
		"error_class": call.ErrorClass, "error_message": call.ErrorMessage,
		"created_at": call.CreatedAt, "completed_at": call.CompletedAt,
	}
}

// approvalDecisionRequest 是人工审批决策请求体。
type approvalDecisionRequest struct {
	// Decision 决策取值：approve 或 deny。
	Decision string `json:"decision"`
}

// runApprovals 处理 GET /api/v1/runs/{id}/approvals：列出当前用户 Run 的工具审批。
func (h *platformHTTPHandler) runApprovals(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	approvals, err := h.service.Runs.ListApprovals(r.Context(), requestPrincipal(r), runID)
	if err != nil {
		writePlatformError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": mapItems(approvals, approvalResponse)})
}

// decideApproval 处理 POST /api/v1/runs/{id}/approvals/{approval_id}：批准或拒绝工具调用。
func (h *platformHTTPHandler) decideApproval(w http.ResponseWriter, r *http.Request) {
	runID, ok := pathUUID(w, r)
	if !ok {
		return
	}
	approvalID, err := uuid.Parse(r.PathValue("approval_id"))
	if err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_approval_id")
		return
	}
	var request approvalDecisionRequest
	if !decodeJSON(w, r, &request) {
		return
	}
	approval, err := h.service.Runs.DecideApproval(r.Context(), requestPrincipal(r), runID, approvalID, request.Decision)
	if err != nil {
		writePlatformError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, approvalResponse(approval))
}

// approvalResponse 构造工具审批出参；参数与结果均经脱敏与体积封顶，禁止向前端或日志泄露凭证。
func approvalResponse(approval biz.ToolApproval) map[string]any {
	return map[string]any{
		"id": approval.ID, "run_id": approval.RunID, "step_id": approval.StepID,
		"tool_call_id": approval.ToolCallID, "tool_name": approval.ToolName, "risk_level": approval.RiskLevel,
		"status": approval.Status, "arguments": biz.RedactApprovalJSON(approval.Arguments, 64*1024),
		"idempotency_key": approval.IdempotencyKey,
		"result":          biz.RedactApprovalJSON(approval.ResultJSON, 64*1024),
		"error_code":      approval.ErrorCode, "error_message": approval.ErrorMessage,
		"decided_by": approval.DecidedBy, "decided_at": approval.DecidedAt, "delivered_at": approval.DeliveredAt,
		"created_at": approval.CreatedAt, "updated_at": approval.UpdatedAt,
	}
}

// stepResponse 构造执行步骤出参。
func stepResponse(step biz.ExecutionStep) map[string]any {
	return map[string]any{
		"id": step.ID, "run_id": step.RunID, "step_seq": step.StepSeq, "parent_step_id": step.ParentStepID,
		"kind": step.Kind, "name": step.Name, "status": step.Status, "tool_name": step.ToolName,
		"attempt_no": step.AttemptNo, "risk_level": step.RiskLevel, "idempotency_key": step.IdempotencyKey,
		"error_code": step.ErrorCode, "started_at": step.StartedAt, "finished_at": step.FinishedAt,
	}
}

// payloadResponse 构造脱敏执行载荷出参。
func payloadResponse(payload biz.ExecutionPayload) map[string]any {
	return map[string]any{
		"id": payload.ID, "run_id": payload.RunID, "step_id": payload.StepID, "type": payload.Type,
		"content_json": payload.ContentJSON, "content_text": payload.ContentText,
		"capture_mode": payload.CaptureMode, "truncated": payload.Truncated, "partial": payload.Partial,
		"original_size_bytes": payload.OriginalSizeBytes, "saved_size_bytes": payload.SavedSizeBytes,
		"created_at": payload.CreatedAt,
	}
}

// sseEventTypePattern 限制 SSE event 名称为安全字符，防止 CRLF 注入与非法协议字段。
var sseEventTypePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// safeSSEEventType 返回合法事件名；非法值统一降级为 message，避免污染 SSE 帧。
func safeSSEEventType(eventType string) string {
	if sseEventTypePattern.MatchString(eventType) {
		return eventType
	}
	return "message"
}

// writeSSE 写出单条 SSE 帧；seq 为 0 表示心跳，不带 id 避免污染客户端游标。
// 返回 false 表示慢消费者写入超时或连接已断开，调用方必须停止推送并释放槽位。
func writeSSE(w http.ResponseWriter, seq int64, eventType string, payload map[string]any) bool {
	eventType = safeSSEEventType(eventType)
	setSSEWriteDeadline(w)
	if seq > 0 {
		if _, err := fmt.Fprintf(w, "id: %d\n", seq); err != nil {
			return false
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		encoded = []byte(`{}`)
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType, encoded)
	return err == nil
}

// runResponse 构造 Run 出参。
func runResponse(run biz.Run) map[string]any {
	return map[string]any{
		"id": run.ID, "session_id": run.SessionID, "user_id": run.UserID, "agent_id": run.AgentID, "agent_version": run.AgentVersion,
		"mode": run.Mode, "status": run.Status, "current_step_seq": run.CurrentStepSeq, "attempt_no": run.AttemptNo,
		"config_snapshot": run.ConfigSnapshot, "model_policy_snapshot": run.ModelPolicySnapshot,
		"error_code": run.ErrorCode, "error_message": run.ErrorMessage,
		"deadline_at": run.DeadlineAt, "started_at": run.StartedAt, "finished_at": run.FinishedAt,
		"created_at": run.CreatedAt, "updated_at": run.UpdatedAt,
	}
}
