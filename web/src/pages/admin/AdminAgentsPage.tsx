// 管理员全局助手视图：跨用户审计与运维处置，不展示会话内容与配置快照。
import { useState } from "react";
import { Badge, Button, Card, ConfirmDialog, CursorPager, EmptyState, ErrorBanner, Field, LoadingState, PageHeader, Select, Textarea } from "../../components/ui";
import { mutate, requestJSON } from "../../lib/api";
import { describeError } from "../../lib/errors";
import { formatDateTime, statusLabel, statusTone } from "../../lib/format";
import { useCursorStack, useRemote } from "../../lib/hooks";
import type { AdminAgent, AdminUser, ModelPolicy, Page } from "../../lib/types";

// modeLabel 把技术模式翻译成用户能理解的工作方式。
function modeLabel(mode: string): string {
  return mode === "react" ? "边做边想" : mode;
}

// approvalModeLabel 把审批模式翻译成中文标签。
function approvalModeLabel(mode?: string): string {
  return mode === "auto" ? "全自动" : "需审批";
}

export default function AdminAgentsPage() {
  const paging = useCursorStack();
  const [userID, setUserID] = useState("");
  const [status, setStatus] = useState("");
  const [deleting, setDeleting] = useState<AdminAgent | null>(null);
  const [deleteReason, setDeleteReason] = useState("");
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const users = useRemote(() => requestJSON<Page<AdminUser>>("/api/v1/admin/users?limit=100"), []);
  const policies = useRemote(() => requestJSON<Page<ModelPolicy>>("/api/v1/model-policies"), []);
  const agents = useRemote(() => {
    const query = new URLSearchParams({ limit: "20" });
    if (userID) {
      query.set("user_id", userID);
    }
    if (status) {
      query.set("status", status);
    }
    if (paging.cursor) {
      query.set("cursor", paging.cursor);
    }
    return requestJSON<Page<AdminAgent>>(`/api/v1/admin/agents?${query.toString()}`);
  }, [paging.cursor, userID, status]);
  const policyNames = new Map(
    (policies.data?.items ?? []).map((policy) => [policy.id, `${policy.name} v${policy.version}`]),
  );
  const items = agents.data?.items ?? [];

  // 筛选条件变化时重置游标，避免沿用旧条件下的分页位置。
  const changeUser = (value: string) => {
    setUserID(value);
    paging.reset();
  };
  const changeStatus = (value: string) => {
    setStatus(value);
    paging.reset();
  };

  // 管理员跨用户删除助手版本；历史会话与运行记录保留，删除理由写入审计。
  const remove = async () => {
    if (!deleting) {
      return;
    }
    setBusy(true);
    setDeleteError(null);
    try {
      await mutate<void>(`/api/v1/admin/agents/${deleting.id}`, "DELETE", {
        reason: deleteReason.trim(),
      });
      setDeleting(null);
      setDeleteReason("");
      agents.reload();
    } catch (failure) {
      setDeleteError(describeError(failure));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title="全部助手"
      />
      {agents.error ? <ErrorBanner message={agents.error} onRetry={agents.reload} /> : null}
      {users.error ? <ErrorBanner message={`用户筛选不可用：${users.error}`} onRetry={users.reload} /> : null}
      <Card
        title="助手列表"
        description={`本页 ${items.length} 条`}
        actions={
          <div className="flex flex-nowrap items-center gap-2">
            <div className="w-36 shrink-0 sm:w-40">
              <Select className="w-full" value={userID} onChange={(event) => changeUser(event.target.value)} aria-label="按用户筛选">
                <option value="">全部用户</option>
                {(users.data?.items ?? []).map((item) => (
                  <option key={item.id} value={item.id}>{item.username}</option>
                ))}
              </Select>
            </div>
            <div className="w-28 shrink-0 sm:w-32">
              <Select className="w-full" value={status} onChange={(event) => changeStatus(event.target.value)} aria-label="按状态筛选">
                <option value="">全部状态</option>
                <option value="draft">草稿</option>
                <option value="published">已发布</option>
                <option value="disabled">已停用</option>
                <option value="archived">已归档</option>
              </Select>
            </div>
          </div>
        }
      >
        {agents.loading && !agents.data ? (
          <LoadingState />
        ) : items.length > 0 ? (
          <>
            <div className="admin-table-container overflow-x-auto">
              <table role="table" className="admin-table w-full min-w-[900px] text-left text-sm">
                <thead className="text-xs uppercase tracking-wide text-muted">
                  <tr>
                    <th className="pb-3 pr-4 font-medium">助手</th>
                    <th className="pb-3 pr-4 font-medium">用户</th>
                    <th className="pb-3 pr-4 font-medium">工作方式</th>
                    <th className="pb-3 pr-4 font-medium">状态</th>
                    <th className="pb-3 pr-4 font-medium">选模规则</th>
                    <th className="pb-3 pr-4 font-medium">版本</th>
                    <th className="pb-3 pr-4 font-medium">更新时间</th>
                    <th className="pb-3 font-medium">操作</th>
                  </tr>
                </thead>
                <tbody role="rowgroup" className="divide-y divide-line">
                  {items.map((agent) => (
                    <tr role="row" key={agent.id}>
                      <td role="cell" data-row="main" className="py-3 pr-4">
                        <p className="font-medium text-ink">{agent.name}</p>
                        <p className="mt-0.5 max-w-[320px] truncate text-[11px] text-muted">{agent.description || "—"}</p>
                      </td>
                      <td role="cell" data-column="用户" className="py-3 pr-4 font-mono text-xs text-ink-soft">{agent.username || "—"}</td>
                      <td role="cell" data-column="工作方式" className="py-3 pr-4 text-xs text-ink-soft">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span>{modeLabel(agent.mode)}</span>
                          {agent.execution_profile === "long_running" ? <Badge tone="warning">长程任务</Badge> : null}
                          <Badge tone={agent.approval_mode === "auto" ? "warning" : "neutral"}>
                            {approvalModeLabel(agent.approval_mode)}
                          </Badge>
                        </div>
                      </td>
                      <td role="cell" data-column="状态" className="py-3 pr-4"><Badge tone={statusTone(agent.status)}>{statusLabel(agent.status)}</Badge></td>
                      <td role="cell" data-column="选模规则" className="py-3 pr-4 text-xs text-ink-soft">
                        {agent.model_policy_id
                          ? policyNames.get(agent.model_policy_id) ?? `策略 v${agent.model_policy_version}`
                          : "未绑定"}
                      </td>
                      <td role="cell" data-column="版本" className="py-3 pr-4 text-xs text-muted">v{agent.version}</td>
                      <td role="cell" data-column="更新时间" className="py-3 pr-4 text-xs text-muted">{formatDateTime(agent.updated_at)}</td>
                      <td role="cell" data-row="actions" className="py-3">
                        <Button size="sm" variant="danger" onClick={() => { setDeleting(agent); setDeleteReason(""); setDeleteError(null); }}>删除</Button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        ) : (
          <EmptyState title="没有符合条件的助手" description="调整用户或状态筛选后重试。" />
        )}
        {agents.data ? (
          <CursorPager
            page={paging.page}
            count={items.length}
            hasNext={Boolean(agents.data.next_cursor)}
            busy={agents.loading}
            onFirst={paging.reset}
            onPrev={paging.prev}
            onNext={() => paging.next(agents.data?.next_cursor ?? null)}
          />
        ) : null}
      </Card>
      <ConfirmDialog
        open={deleting !== null}
        title={`删除助手「${deleting?.name ?? ""}」？`}
        description="将以管理员身份删除该助手版本；历史会话与运行记录保留，但不再关联此助手。删除后无法恢复。"
        confirmLabel="确认删除"
        busy={busy}
        onCancel={() => { setDeleting(null); setDeleteReason(""); setDeleteError(null); }}
        onConfirm={() => void remove()}
      >
        <Field label="删除理由（建议填写）" hint="理由将写入管理员审计记录。">
          <Textarea className="min-h-20" value={deleteReason} onChange={(event) => setDeleteReason(event.target.value)} maxLength={512} placeholder="例如：合规处置或清理已停用测试版本" />
        </Field>
        {deleteError ? <p role="alert" className="mt-2 text-xs text-rust">{deleteError}</p> : null}
      </ConfirmDialog>
    </div>
  );
}
