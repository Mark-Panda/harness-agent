// Run 执行详情：步骤树、Attempt 切换、脱敏载荷、审批结果与受控导出。
import { useEffect, useMemo, useState } from "react";
import { Link, useParams, useSearchParams } from "react-router-dom";
import { Badge, Button, Callout, Card, EmptyState, ErrorBanner, Field, LoadingState, PageHeader, Textarea, cn } from "../components/ui";
import { mutate, requestJSON } from "../lib/api";
import { useAuth } from "../lib/auth";
import { describeError } from "../lib/errors";
import { formatCost, formatDateTime, formatDuration, formatNumber, statusLabel, statusTone } from "../lib/format";
import { useRemote } from "../lib/hooks";
import type { ExecutionPayload, ExecutionStep, ModelAttempt, Run, ToolApproval } from "../lib/types";

// candidateNames 从 Run 策略快照提取模型 ID 到远程模型名的映射。
function candidateNames(snapshot: Record<string, unknown> | null | undefined): Map<string, string> {
  const names = new Map<string, string>();
  const candidates = snapshot?.["candidates"];
  if (!Array.isArray(candidates)) {
    return names;
  }
  for (const candidate of candidates) {
    if (candidate && typeof candidate === "object") {
      const item = candidate as Record<string, unknown>;
      if (typeof item.model_id === "string" && typeof item.remote_model_name === "string") {
        names.set(item.model_id, item.remote_model_name);
      }
    }
  }
  return names;
}

// downloadText 在浏览器本地生成审计导出文件，避免把敏感内容放入 URL。
function downloadText(filename: string, content: string) {
  const blob = new Blob([content], { type: "application/json" });
  const url = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = filename;
  document.body.append(anchor);
  anchor.click();
  anchor.remove();
  URL.revokeObjectURL(url);
}

interface RunEventItem {
  seq: number;
  event_type: string;
  payload: Record<string, unknown> | null;
  occurred_at: string;
}

interface RunTodoItem {
  id: string;
  content: string;
  status: string;
  note?: string;
}

interface RunCompactionRecord {
  seq: number;
  compaction_no: number;
  covered_messages: number;
  before_tokens: number;
  after_tokens: number;
  occurred_at: string;
}

function runExecutionProfileFromRun(run: Run | null): "standard" | "long_running" {
  const snap = run?.config_snapshot;
  if (!snap || typeof snap !== "object") return "standard";
  const nested = snap["published_snapshot"];
  const roots = nested && typeof nested === "object" ? [nested as Record<string, unknown>, snap] : [snap];
  for (const root of roots) {
    if (root["execution_profile"] === "long_running") return "long_running";
    const agent = root["agent"];
    if (agent && typeof agent === "object" && (agent as Record<string, unknown>)["execution_profile"] === "long_running") {
      return "long_running";
    }
  }
  return "standard";
}

interface BreakGlassResponse {
  run: Run;
  steps: ExecutionStep[];
  payloads: ExecutionPayload[];
  model_calls: ModelAttempt[];
}

export default function RunPage() {
  const { runId = "" } = useParams();
  const [searchParams] = useSearchParams();
  const { user } = useAuth();
  const breakGlassUserID = searchParams.get("break_glass_user") ?? "";
  const breakGlassUsername = searchParams.get("target_user") ?? "";
  const isBreakGlass = Boolean(breakGlassUserID && user?.role === "admin" && breakGlassUserID !== user?.id);

  const [breakGlassData, setBreakGlassData] = useState<BreakGlassResponse | null>(null);
  const [breakGlassReason, setBreakGlassReason] = useState("");
  const [breakGlassBusy, setBreakGlassBusy] = useState(false);
  const [breakGlassError, setBreakGlassError] = useState<string | null>(null);

  const run = useRemote(
    () => (isBreakGlass ? Promise.resolve(null) : requestJSON<Run>(`/api/v1/runs/${runId}`)),
    [runId, isBreakGlass],
  );
  const steps = useRemote(
    () => (isBreakGlass ? Promise.resolve(null) : requestJSON<{ steps: ExecutionStep[] }>(`/api/v1/runs/${runId}/steps`)),
    [runId, isBreakGlass],
  );
  const approvals = useRemote(
    () => (isBreakGlass ? Promise.resolve(null) : requestJSON<{ items: ToolApproval[] }>(`/api/v1/runs/${runId}/approvals`)),
    [runId, isBreakGlass],
  );
  const attempts = useRemote(
    () => (isBreakGlass ? Promise.resolve(null) : requestJSON<{ items: ModelAttempt[] }>(`/api/v1/runs/${runId}/attempts`)),
    [runId, isBreakGlass],
  );
  const runEvents = useRemote(
    () => (
      isBreakGlass
        ? Promise.resolve(null)
        : requestJSON<{ items: RunEventItem[] }>(
          `/api/v1/runs/${runId}/events?format=json&types=run.todo_updated,run.compacted,run.stall_warning,run.stall_stopped,run.deadline_wrapup,run.steered,run.steer_applied,subagent.started,subagent.completed`,
        )
    ),
    [runId, isBreakGlass],
  );

  const activeRun = isBreakGlass ? breakGlassData?.run ?? null : run.data ?? null;
  const activeSteps = isBreakGlass ? breakGlassData?.steps ?? [] : steps.data?.steps ?? [];
  const activeAttempts = isBreakGlass ? breakGlassData?.model_calls ?? [] : attempts.data?.items ?? [];
  const executionProfile = runExecutionProfileFromRun(activeRun);

  const longRunInsights = useMemo(() => {
    const items = runEvents.data?.items ?? [];
    let todos: RunTodoItem[] = [];
    const compactions: RunCompactionRecord[] = [];
    let stallWarnings = 0;
    let stallStopped = false;
    let deadlineWrapup = false;
    let subagentRuns = 0;
    let steerCount = 0;
    for (const ev of items) {
      const payload = ev.payload ?? {};
      if (ev.event_type === "run.todo_updated" && Array.isArray(payload.todos)) {
        todos = payload.todos
          .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === "object"))
          .map((item, idx) => ({
            id: typeof item.id === "string" && item.id ? item.id : String(idx + 1),
            content: typeof item.content === "string" ? item.content : "",
            status: typeof item.status === "string" ? item.status : "pending",
            note: typeof item.note === "string" ? item.note : undefined,
          }));
      } else if (ev.event_type === "run.compacted") {
        compactions.push({
          seq: ev.seq,
          compaction_no: Number(payload.compaction_no ?? compactions.length + 1),
          covered_messages: Number(payload.covered_messages ?? 0),
          before_tokens: Number(payload.before_tokens ?? 0),
          after_tokens: Number(payload.after_tokens ?? 0),
          occurred_at: ev.occurred_at,
        });
      } else if (ev.event_type === "run.stall_warning") {
        stallWarnings += 1;
      } else if (ev.event_type === "run.stall_stopped") {
        stallStopped = true;
      } else if (ev.event_type === "run.deadline_wrapup") {
        deadlineWrapup = true;
      } else if (ev.event_type === "run.steered") {
        steerCount += 1;
      } else if (ev.event_type === "subagent.completed") {
        subagentRuns += 1;
      }
    }
    return { todos, compactions, stallWarnings, stallStopped, deadlineWrapup, subagentRuns, steerCount };
  }, [runEvents.data]);

  const [payloads, setPayloads] = useState<ExecutionPayload[]>([]);
  const [payloadStepID, setPayloadStepID] = useState<string | null>(null);
  const [payloadOpen, setPayloadOpen] = useState(false);
  const [reason, setReason] = useState("");
  const [reasonError, setReasonError] = useState<string | null>(null);
  const [payloadBusy, setPayloadBusy] = useState(false);
  const [reconcileReason, setReconcileReason] = useState("");
  const [reconcileError, setReconcileError] = useState<string | null>(null);
  const [reconcileBusy, setReconcileBusy] = useState(false);
  const [replayBusy, setReplayBusy] = useState(false);
  const [replayError, setReplayError] = useState<string | null>(null);
  const [approvalBusyID, setApprovalBusyID] = useState<string | null>(null);
  const [approvalError, setApprovalError] = useState<string | null>(null);
  const [approvalsOpen, setApprovalsOpen] = useState(false);

  const pendingApprovalsCount = useMemo(
    () => (approvals.data?.items ?? []).filter((item) => item.status === "pending").length,
    [approvals.data],
  );

  // 切换 runId 或 break-glass 目标时重置本地态，避免旧 Run 的审批、载荷或 break-glass 审计数据串入新页面。
  useEffect(() => {
    setBreakGlassData(null);
    setBreakGlassReason("");
    setBreakGlassError(null);
    setPayloads([]);
    setPayloadStepID(null);
    setPayloadOpen(false);
    setReason("");
    setReasonError(null);
    setReconcileReason("");
    setReconcileError(null);
    setReplayError(null);
    setApprovalBusyID(null);
    setApprovalError(null);
    setApprovalsOpen(false);
  }, [runId, breakGlassUserID]);

  // 审批列表异步晚于 Run 详情到达时，若存在待审批项自动展开审批卡片。
  useEffect(() => {
    if (pendingApprovalsCount > 0) {
      setApprovalsOpen(true);
    }
  }, [pendingApprovalsCount]);

  const decideRunApproval = async (approval: ToolApproval, decision: "approve" | "deny") => {
    if (!runId || approvalBusyID) return;
    setApprovalBusyID(approval.id);
    setApprovalError(null);
    try {
      await mutate<ToolApproval>(
        `/api/v1/runs/${runId}/approvals/${approval.id}`,
        "POST",
        { decision },
        crypto.randomUUID(),
      );
      approvals.reload();
      run.reload();
      steps.reload();
    } catch (failure) {
      setApprovalError(describeError(failure));
    } finally {
      setApprovalBusyID(null);
    }
  };

  const activePayloads = isBreakGlass ? breakGlassData?.payloads ?? [] : payloads;

  const submitBreakGlass = async (event: React.FormEvent) => {
    event.preventDefault();
    const trimmed = breakGlassReason.trim();
    if (trimmed.length < 4 || trimmed.length > 500) {
      setBreakGlassError("请填写 4–500 字的书面审计理由，该理由会永久写入目标 Run 审计事件。");
      return;
    }
    setBreakGlassBusy(true);
    setBreakGlassError(null);
    try {
      const response = await requestJSON<BreakGlassResponse>("/api/v1/admin/break-glass", {
        method: "POST",
        body: JSON.stringify({
          user_id: breakGlassUserID,
          run_id: runId,
          reason: trimmed,
        }),
      });
      setBreakGlassData(response);
      setPayloadOpen(true);
    } catch (failure) {
      setBreakGlassError(describeError(failure));
    } finally {
      setBreakGlassBusy(false);
    }
  };

  const orderedSteps = [...activeSteps].sort((left, right) => left.step_seq - right.step_seq);
  // 按 parent_step_id 还原执行树：父步骤作为节点，模型与工具步骤挂在其下。
  const stepRows = useMemo(() => {
    const byID = new Map(orderedSteps.map((step) => [step.id, step]));
    const children = new Map<string, ExecutionStep[]>();
    const roots: ExecutionStep[] = [];
    for (const step of orderedSteps) {
      if (step.parent_step_id && byID.has(step.parent_step_id)) {
        const list = children.get(step.parent_step_id) ?? [];
        list.push(step);
        children.set(step.parent_step_id, list);
      } else {
        roots.push(step);
      }
    }
    const rows: Array<{ step: ExecutionStep; depth: number }> = [];
    const visit = (step: ExecutionStep, depth: number) => {
      rows.push({ step, depth });
      for (const child of children.get(step.id) ?? []) {
        visit(child, depth + 1);
      }
    };
    for (const root of roots) {
      visit(root, 0);
    }
    return rows;
  }, [orderedSteps]);
  const modelNames = useMemo(() => candidateNames(activeRun?.model_policy_snapshot), [activeRun?.model_policy_snapshot]);

  // openPayloadPanel 展开输入输出区域并滚动定位；需要填写理由时同时聚焦输入框。
  const openPayloadPanel = (focusReason: boolean) => {
    setPayloadOpen(true);
    window.requestAnimationFrame(() => {
      document.getElementById("payloads")?.scrollIntoView({ behavior: "smooth", block: "start" });
      if (focusReason) {
        document.getElementById("payload-reason")?.focus();
      }
    });
  };

  const loadPayloads = async (stepID: string) => {
    if (reason.trim().length < 4) {
      setReasonError("请先在下方的“查看输入与输出”区域填写至少 4 个字符的查看理由，理由会进入审计记录。");
      // 面板默认折叠，必须展开并定位，否则用户点击按钮后看不到任何反馈。
      openPayloadPanel(true);
      return;
    }
    setPayloadBusy(true);
    setReasonError(null);
    try {
      const response = await requestJSON<{ steps: ExecutionStep[]; payloads?: ExecutionPayload[] }>(
        `/api/v1/runs/${runId}/steps?include_payloads=1&step_id=${encodeURIComponent(stepID)}&reason=${encodeURIComponent(reason.trim())}`,
      );
      setPayloads(response.payloads ?? []);
      setPayloadStepID(stepID);
      openPayloadPanel(false);
    } catch (failure) {
      setReasonError(describeError(failure));
      openPayloadPanel(false);
    } finally {
      setPayloadBusy(false);
    }
  };

  const exportAudit = () => {
    const bundle = {
      exported_at: new Date().toISOString(),
      break_glass: isBreakGlass,
      run: activeRun,
      steps: activeSteps,
      model_calls: activeAttempts,
      approvals: approvals.data?.items ?? [],
      payloads: activePayloads,
      payload_access_reason: (isBreakGlass ? breakGlassReason : reason).trim() || null,
    };
    downloadText(`run-${runId}.json`, JSON.stringify(bundle, null, 2));
  };

  // resolveReconciliation 由所有者对未知副作用做出书面结案，避免 Run 永久停留在对账状态。
  const resolveReconciliation = async (outcome: "completed" | "failed") => {
    if (reconcileReason.trim().length < 4) {
      setReconcileError("请填写至少 4 个字符的对账说明。");
      return;
    }
    setReconcileBusy(true);
    setReconcileError(null);
    try {
      await mutate<Run>(`/api/v1/runs/${runId}/reconciliation`, "POST", {
        outcome,
        reason: reconcileReason.trim(),
      }, crypto.randomUUID());
      setReconcileReason("");
      run.reload();
      steps.reload();
      attempts.reload();
    } catch (failure) {
      setReconcileError(describeError(failure));
    } finally {
      setReconcileBusy(false);
    }
  };

  // replayRun 人工重新投递卡在队列/执行中的 Run 任务。
  const replayRun = async () => {
    setReplayBusy(true);
    setReplayError(null);
    try {
      await mutate(`/api/v1/runs/${runId}/replay`, "POST", undefined, crypto.randomUUID());
      run.reload();
    } catch (failure) {
      setReplayError(describeError(failure));
    } finally {
      setReplayBusy(false);
    }
  };

  if (isBreakGlass && !breakGlassData) {
    return (
      <div className="mx-auto flex max-w-2xl flex-col gap-6">
        <PageHeader
          eyebrow="管理员特权审计 · Break-Glass"
          title="跨用户读取执行记录"
          description={`目标用户：${breakGlassUsername || breakGlassUserID.slice(0, 8)} · Run ${runId.slice(0, 12)}`}
          actions={
            <Link to="/audit" className="inline-flex h-10 items-center rounded-lg border border-line-strong bg-paper-raised px-4 text-sm text-ink hover:border-accent">
              返回运行记录
            </Link>
          }
        />
        <Callout tone="warning" title="强制审计声明">
          此操作仅返回脱敏后的步骤树、模型尝试与脱敏载荷（不包含凭证或原始会话），本次查阅的管理员身份与书面理由将强制写入目标 Run 的审计事件流。
        </Callout>
        <Card title="填写查阅理由">
          <form className="flex flex-col gap-4" onSubmit={submitBreakGlass}>
            <Field label="书面理由（必填）" hint="4–500 字，例如：排查用户反馈的工具调用超时故障（工单 #1024）。" error={breakGlassError}>
              <Textarea
                rows={4}
                value={breakGlassReason}
                onChange={(event) => setBreakGlassReason(event.target.value)}
                maxLength={500}
                required
                placeholder="请写明排查工单号或具体运维原因"
              />
            </Field>
            <div className="flex gap-2">
              <Button type="submit" loading={breakGlassBusy} disabled={breakGlassReason.trim().length < 4}>
                记录审计并读取记录
              </Button>
              <Link to="/audit" className="inline-flex h-10 items-center rounded-lg border border-line-strong px-4 text-sm text-muted hover:text-ink">
                取消
              </Link>
            </div>
          </form>
        </Card>
      </div>
    );
  }

  if (!isBreakGlass && run.loading) {
    return <LoadingState label="正在加载处理记录" />;
  }
  if (!activeRun) {
    return (
      <div className="flex flex-col gap-4">
        <ErrorBanner message={run.error ?? "处理记录不存在"} onRetry={isBreakGlass ? undefined : run.reload} />
        {user?.role === "admin" && !isBreakGlass ? (
          <p className="text-xs text-muted">
            如果这是其他用户的运行记录，请从<Link to="/audit" className="mx-1 text-accent underline">运行记录</Link>点击对应行的「特权审计」进入 Break-Glass 流程。
          </p>
        ) : null}
      </div>
    );
  }

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        eyebrow={isBreakGlass ? "管理员特权审计 · 只读" : "运行记录"}
        title={isBreakGlass ? `跨用户审计：${breakGlassUsername || breakGlassUserID.slice(0, 8)}` : "这一次处理"}
        description={`边做边想 · 创建于 ${formatDateTime(activeRun.created_at)} · 对话 ${activeRun.session_id.slice(0, 8)}`}
        actions={
          <>
            {isBreakGlass ? (
              <Link to="/audit" className="inline-flex h-10 items-center rounded-lg border border-line-strong bg-paper-raised px-4 text-sm text-ink hover:border-accent">
                返回运行记录
              </Link>
            ) : (
              <>
                <Link to={`/sessions/${activeRun.session_id}`} className="inline-flex h-10 items-center rounded-lg border border-line-strong bg-paper-raised px-4 text-sm text-ink hover:border-accent">
                  返回对话
                </Link>
                {(activeRun.status === "queued" || activeRun.status === "running") ? (
                  <Button variant="secondary" loading={replayBusy} onClick={() => void replayRun()}>重新投递</Button>
                ) : null}
              </>
            )}
            <Button variant="secondary" onClick={exportAudit}>导出详情 JSON</Button>
          </>
        }
      />
      {!isBreakGlass && steps.error ? <ErrorBanner message={steps.error} onRetry={steps.reload} /> : null}
      {!isBreakGlass && attempts.error ? <ErrorBanner message={attempts.error} onRetry={attempts.reload} /> : null}

      <div className="grid gap-4 md:grid-cols-5">
        {[
          ["状态", <Badge key="status" tone={statusTone(activeRun.status)}>{statusLabel(activeRun.status)}</Badge>],
          ["执行档位", <Badge key="profile" tone={executionProfile === "long_running" ? "warning" : "neutral"}>{executionProfile === "long_running" ? "长程任务" : "标准对话"}</Badge>],
          ["尝试次数", String(activeRun.attempt_no)],
          ["当前步骤", String(activeRun.current_step_seq)],
          ["耗时", formatDuration(activeRun.started_at, activeRun.finished_at)],
        ].map(([label, value]) => (
          <div key={label as string} className="rounded-xl border border-line bg-paper-raised px-4 py-3">
            <p className="text-[11px] uppercase tracking-wider text-muted">{label}</p>
            <div className="mt-1 text-sm text-ink">{value}</div>
          </div>
        ))}
      </div>
      {!isBreakGlass && (longRunInsights.todos.length > 0 || longRunInsights.compactions.length > 0 || longRunInsights.stallWarnings > 0 || longRunInsights.subagentRuns > 0 || longRunInsights.deadlineWrapup || longRunInsights.steerCount > 0) ? (
        <div className="grid gap-4 lg:grid-cols-2">
          {longRunInsights.todos.length > 0 ? (
            <Card
              title="任务清单进度"
              description={`已完成 ${longRunInsights.todos.filter((t) => t.status === "completed").length} / ${longRunInsights.todos.length}`}
            >
              <ul className="flex flex-col gap-2 text-xs">
                {longRunInsights.todos.map((item) => (
                  <li key={`${item.id}-${item.content}`} className="flex items-start justify-between gap-2 rounded-lg border border-line bg-paper px-3 py-2">
                    <div className="min-w-0">
                      <span className="font-mono text-muted">#{item.id}</span>{" "}
                      <span className="text-ink">{item.content}</span>
                      {item.note ? <p className="mt-0.5 text-[11px] text-muted">{item.note}</p> : null}
                    </div>
                    <Badge tone={item.status === "completed" ? "success" : item.status === "in_progress" ? "info" : item.status === "cancelled" ? "warning" : "neutral"}>
                      {item.status === "completed" ? "已完成" : item.status === "in_progress" ? "进行中" : item.status === "cancelled" ? "已取消" : "待开始"}
                    </Badge>
                  </li>
                ))}
              </ul>
            </Card>
          ) : null}
          {longRunInsights.compactions.length > 0 || longRunInsights.stallWarnings > 0 || longRunInsights.subagentRuns > 0 || longRunInsights.deadlineWrapup || longRunInsights.steerCount > 0 ? (
            <Card
              title="长程上下文与护栏"
              description={`自动压缩 ${longRunInsights.compactions.length} 次 · 只读子代理 ${longRunInsights.subagentRuns} 次 · 停滞反思 ${longRunInsights.stallWarnings} 次${longRunInsights.steerCount > 0 ? ` · 运行中引导 ${longRunInsights.steerCount} 次` : ""}${longRunInsights.deadlineWrapup ? " · 临近超时优雅收尾" : ""}${longRunInsights.stallStopped ? "（已自动收尾）" : ""}`}
            >
              {longRunInsights.compactions.length > 0 ? (
                <ul className="flex flex-col gap-2 text-xs">
                  {longRunInsights.compactions.map((item) => (
                    <li key={item.seq} className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-line bg-paper px-3 py-2">
                      <span className="font-medium text-ink">第 {item.compaction_no} 次压缩</span>
                      <span className="font-mono text-muted">
                        Token {formatNumber(item.before_tokens)} → {formatNumber(item.after_tokens)} · 折叠 {item.covered_messages} 条
                      </span>
                      <span className="text-[11px] text-muted">{formatDateTime(item.occurred_at)}</span>
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="text-xs text-muted">本次执行尚未触发 L2 自动上下文压缩。</p>
              )}
            </Card>
          ) : null}
        </div>
      ) : null}
      {activeRun.error_message ? (
        <ErrorBanner message={`${activeRun.error_code ?? "error"}：${activeRun.error_message}`} />
      ) : null}
      <nav aria-label="本页分区" className="flex flex-wrap gap-2 text-xs">
        {[
          ["#steps", "步骤明细"],
          ["#models", "模型使用记录"],
          ["#payloads", "输入与输出"],
          ...(!isBreakGlass ? [["#approvals", "工具审批"]] : []),
          ["#snapshot", "配置快照"],
        ].map(([href, label]) => (
          <a
            key={href}
            href={href}
            className="rounded-full border border-line bg-paper-raised px-3 py-1.5 text-muted transition-colors hover:border-accent/50 hover:text-accent"
          >
            {label}
          </a>
        ))}
      </nav>
      {replayError ? <ErrorBanner message={`重新投递失败：${replayError}`} /> : null}

      {!isBreakGlass && activeRun.status === "reconciliation_required" ? (
        <Card
          title="需要人工对账"
          description="工具副作用结果未知，系统不会自动重试。请核对下游结果后填写说明并结案。"
        >
          <Field label="对账说明" hint="至少 4 个字符，会写入审计事件。">
            <Textarea
              rows={3}
              value={reconcileReason}
              onChange={(event) => setReconcileReason(event.target.value)}
              placeholder="例如：已在邮件系统中确认邮件实际发送成功。"
            />
          </Field>
          {reconcileError ? <p className="mt-2 text-xs text-rust">{reconcileError}</p> : null}
          <div className="mt-3 flex flex-wrap gap-2">
            <Button loading={reconcileBusy} onClick={() => void resolveReconciliation("completed")}>确认为已完成</Button>
            <Button variant="danger" loading={reconcileBusy} onClick={() => void resolveReconciliation("failed")}>确认为失败</Button>
          </div>
        </Card>
      ) : null}

      <Card id="steps" title="步骤明细">
        {steps.loading ? (
          <LoadingState />
        ) : stepRows.length === 0 ? (
          <EmptyState title="还没有步骤" description="助手可能仍在排队，或还没有开始执行。" />
        ) : (
          <div className="flex flex-col gap-3">
            {stepRows.map(({ step, depth }) => (
              <article
                key={step.id}
                className="rounded-lg border border-line bg-paper-deep/40 p-3"
                style={depth > 0 ? { marginLeft: depth * 18 } : undefined}
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <Badge tone="neutral">#{step.step_seq}</Badge>
                    <Badge tone={statusTone(step.status)}>{statusLabel(step.status)}</Badge>
                    <span className="text-sm text-ink">{step.kind}</span>
                    <span className="text-xs text-muted">{step.name}</span>
                    {step.tool_name ? <span className="font-mono text-[11px] text-jade">{step.tool_name}</span> : null}
                    {step.parent_step_id ? <span className="text-[11px] text-muted">子步骤</span> : null}
                    {step.risk_level ? <Badge tone={step.risk_level === "high" ? "danger" : step.risk_level === "medium" ? "warning" : "neutral"}>{step.risk_level === "high" ? "高风险" : step.risk_level === "medium" ? "需留意" : "低风险"}</Badge> : null}
                  </div>
                  <div className="flex items-center gap-2 text-xs text-muted">
                    <span>调用 #{step.attempt_no}</span>
                    <span>{formatDuration(step.started_at, step.finished_at)}</span>
                    {!isBreakGlass ? (
                      <Button
                        size="sm"
                        variant="secondary"
                        loading={payloadBusy && payloadStepID === step.id}
                        title="点击后会在下方展开输入输出；首次查看需要填写查看理由"
                        onClick={() => void loadPayloads(step.id)}
                      >
                        查看输入输出
                      </Button>
                    ) : null}
                  </div>
                </div>
                {step.error_code ? <p className="mt-2 text-xs text-rust">错误码：{step.error_code}</p> : null}
                {step.idempotency_key ? <p className="mt-1 font-mono text-[11px] text-muted">幂等键：{step.idempotency_key}</p> : null}
              </article>
            ))}
          </div>
        )}
      </Card>

      <Card id="models" collapsible defaultOpen={isBreakGlass} title="模型使用记录">
        {!isBreakGlass && attempts.loading ? (
          <LoadingState />
        ) : activeAttempts.length > 0 ? (
          <div className="admin-table-container overflow-x-auto">
            <table role="table" className="admin-table w-full min-w-[900px] text-left text-sm">
              <thead className="text-xs uppercase tracking-wide text-muted">
                <tr>
                  <th className="pb-3 pr-4 font-medium">尝试</th>
                  <th className="pb-3 pr-4 font-medium">模型</th>
                  <th className="pb-3 pr-4 font-medium">状态</th>
                  <th className="pb-3 pr-4 font-medium">耗时</th>
                  <th className="pb-3 pr-4 font-medium">Token / 费用</th>
                  <th className="pb-3 pr-4 font-medium">切换 / 错误</th>
                </tr>
              </thead>
              <tbody role="rowgroup" className="divide-y divide-line">
                {activeAttempts.map((attempt) => (
                  <tr role="row" key={attempt.id}>
                    <td role="cell" data-row="main" className="py-3 pr-4">
                      <p className="text-ink">#{attempt.attempt_no}</p>
                      <p className="text-[11px] text-muted">策略 v{attempt.policy_version ?? "—"}</p>
                    </td>
                    <td role="cell" data-column="模型" className="py-3 pr-4 text-ink-soft">
                      {attempt.model_id ? modelNames.get(attempt.model_id) ?? attempt.model_id.slice(0, 8) : "—"}
                    </td>
                    <td role="cell" data-column="状态" className="py-3 pr-4"><Badge tone={statusTone(attempt.status)}>{statusLabel(attempt.status)}</Badge></td>
                    <td role="cell" data-column="耗时" className="py-3 pr-4 text-xs text-muted">{attempt.duration_ms === null ? "—" : `${attempt.duration_ms} ms`}</td>
                    <td role="cell" data-column="Token / 费用" className="py-3 pr-4 text-xs text-ink-soft">
                      {formatNumber(attempt.input_tokens)} / {formatNumber(attempt.output_tokens)} · {formatCost(attempt.estimated_cost)}
                    </td>
                    <td role="cell" data-column="切换 / 错误" className="py-3 pr-4 text-xs">
                      {attempt.switch_reason ? <p className="text-ochre">切换：{attempt.switch_reason}</p> : null}
                      {attempt.error_message ? <p className="max-w-[260px] truncate text-rust" title={attempt.error_message}>{attempt.error_class || "error"}：{attempt.error_message}</p> : null}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <EmptyState title="还没有模型调用记录" description="助手可能仍在排队，或还没有进入模型调用阶段。" />
        )}
      </Card>

      <Card
        id="payloads"
        collapsible
        open={payloadOpen}
        onOpenChange={setPayloadOpen}
        title="查看输入与输出"
        description="这里保存模型请求、响应与工具读写的脱敏副本。查看需要填写理由，并会记入审计记录。"
      >
        <div className={cn("grid gap-4", !isBreakGlass && "md:grid-cols-[320px_1fr]")}>
          {!isBreakGlass ? (
            <div className="flex flex-col gap-3">
              <Field label="查看理由" error={reasonError}>
                <Textarea
                  id="payload-reason"
                  className="min-h-20"
                  value={reason}
                  onChange={(event) => setReason(event.target.value)}
                  placeholder="例如：核对失败步骤的错误响应"
                />
              </Field>
              <p className="text-xs leading-5 text-muted">先填写查看理由，再点击任意步骤的“查看输入输出”；点击后会自动定位到这里。敏感内容会按脱敏策略展示。</p>
            </div>
          ) : null}
          <div className="min-w-0">
            {activePayloads.length === 0 ? (
              <p className="text-xs text-muted">{isBreakGlass ? "本次处理没有已落库的脱敏载荷。" : "还没有加载输入输出。"}</p>
            ) : (
              <div className="flex flex-col gap-3">
                {activePayloads.map((payload) => (
                  <article key={payload.id} className="rounded-lg border border-line bg-paper-deep/40 p-3">
                    <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
                      <Badge tone="info">{payload.type}</Badge>
                      <span>{payload.capture_mode}</span>
                      {payload.truncated ? <Badge tone="warning">已截断</Badge> : null}
                      {payload.partial ? <Badge tone="warning">部分响应</Badge> : null}
                      <span>{payload.saved_size_bytes} / {payload.original_size_bytes} 字节</span>
                    </div>
                    <pre className="mt-2 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded bg-paper-raised p-2 font-mono text-[11px] text-ink-soft">
                      {payload.content_json ? JSON.stringify(payload.content_json, null, 2) : payload.content_text ?? ""}
                    </pre>
                  </article>
                ))}
              </div>
            )}
          </div>
        </div>
      </Card>

      {!isBreakGlass ? (
        <Card
          id="approvals"
          collapsible
          open={approvalsOpen}
          onOpenChange={setApprovalsOpen}
          title={pendingApprovalsCount > 0 ? `工具审批（待处理 ${pendingApprovalsCount}）` : "工具审批"}
        >
          {approvalError ? <div className="mb-3"><ErrorBanner message={approvalError} /></div> : null}
          {approvals.data && approvals.data.items.length > 0 ? (
            <div className="flex flex-col gap-3">
              {approvals.data.items.map((approval) => (
                <article key={approval.id} className="rounded-lg border border-line bg-paper-deep/40 p-3 text-xs">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-sm text-ink">{approval.tool_name}</span>
                      <Badge tone={approval.risk_level === "high" ? "danger" : approval.risk_level === "medium" ? "warning" : "neutral"}>{approval.risk_level === "high" ? "高风险" : approval.risk_level === "medium" ? "需留意" : "低风险"}</Badge>
                      <Badge tone={statusTone(approval.status)}>{statusLabel(approval.status)}</Badge>
                    </div>
                    <div className="flex items-center gap-2">
                      {approval.status === "pending" ? (
                        <>
                          <Button
                            size="sm"
                            loading={approvalBusyID === approval.id}
                            disabled={approvalBusyID !== null}
                            onClick={() => void decideRunApproval(approval, "approve")}
                          >
                            批准执行
                          </Button>
                          <Button
                            size="sm"
                            variant="danger"
                            disabled={approvalBusyID !== null}
                            onClick={() => void decideRunApproval(approval, "deny")}
                          >
                            拒绝
                          </Button>
                        </>
                      ) : null}
                      <span className="text-muted">{formatDateTime(approval.created_at)}</span>
                    </div>
                  </div>
                  {approval.arguments ? (
                    <pre className="mt-2 max-h-40 overflow-auto whitespace-pre-wrap rounded bg-paper-raised p-2 font-mono text-[11px] text-muted">{JSON.stringify(approval.arguments, null, 2)}</pre>
                  ) : null}
                  {approval.error_message ? <p className={cn("mt-1", "text-rust")}>{approval.error_code}: {approval.error_message}</p> : null}
                </article>
              ))}
            </div>
          ) : (
            <p className="text-xs text-muted">这次处理没有需要审批的工具调用。</p>
          )}
        </Card>
      ) : null}

      <Card id="snapshot" collapsible defaultOpen={false} title="配置快照">
        <div className="grid gap-3 md:grid-cols-2">
          <div>
            <p className="mb-1 text-xs font-medium text-ink-soft">助手配置</p>
            <pre className="max-h-64 overflow-auto rounded border border-line bg-paper-raised p-3 font-mono text-[11px] text-muted">{JSON.stringify(activeRun.config_snapshot, null, 2)}</pre>
          </div>
          <div>
            <p className="mb-1 text-xs font-medium text-ink-soft">选模规则</p>
            <pre className="max-h-64 overflow-auto rounded border border-line bg-paper-raised p-3 font-mono text-[11px] text-muted">{JSON.stringify(activeRun.model_policy_snapshot, null, 2)}</pre>
          </div>
        </div>
      </Card>
    </div>
  );
}
