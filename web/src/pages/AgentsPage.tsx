// 助手列表：用“我的助手”替代“Agent 编排”，突出创建、发布与开始对话。
import { useState } from "react";
import { Link } from "react-router-dom";
import { FormDrawer } from "../components/FormDrawer";
import { useToast } from "../components/Toast";
import { ActionLink, Badge, Button, Callout, Card, ConfirmDialog, CursorPager, EmptyState, ErrorBanner, Field, LoadingState, MenuItem, PageHeader, RowMenu, Select } from "../components/ui";
import { mutate, requestJSON } from "../lib/api";
import { describeError } from "../lib/errors";
import { formatDateTime, statusLabel, statusTone } from "../lib/format";
import { useCursorStack, useRemote } from "../lib/hooks";
import type { Agent, AgentSnapshotRevision, FeishuBotOption, MCP, ModelPolicy, Page, Skill } from "../lib/types";

// AgentSnapshotHistoryDrawer 展示助手发布快照的历史版本并支持恢复。
function AgentSnapshotHistoryDrawer({ agent, onClose, onRestored }: { agent: Agent; onClose: () => void; onRestored: () => void }) {
  const history = useRemote(
    () => requestJSON<{ items: AgentSnapshotRevision[] }>(`/api/v1/agents/${agent.id}/snapshot-revisions?limit=20`),
    [agent.id],
  );
  const toast = useToast();
  const [pending, setPending] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const revisions = history.data?.items ?? [];
  const restore = async (revision: AgentSnapshotRevision) => {
    setBusy(true);
    try {
      await mutate<Agent>(`/api/v1/agents/${agent.id}/snapshot-revisions/${revision.id}/restore`, "POST", undefined, crypto.randomUUID());
      toast.show("已恢复快照历史", "success");
      onRestored();
      onClose();
    } catch (failure) {
      toast.show(describeError(failure), "danger");
    } finally {
      setBusy(false);
    }
  };
  return (
    <FormDrawer
      title={`${agent.name} · 快照历史`}
      description="技能自动绑定或快照恢复前的发布快照，最近的在前。恢复只影响后续新对话。"
      onSubmit={(event) => event.preventDefault()}
      onCancel={onClose}
    >
      <div className="sm:col-span-2 flex flex-col gap-3">
        {history.error ? <ErrorBanner message={history.error} onRetry={history.reload} /> : null}
        {history.loading && !history.data ? (
          <LoadingState />
        ) : revisions.length === 0 ? (
          <EmptyState title="还没有快照历史" description="技能自动绑定或恢复快照后会在这里保留旧快照。" />
        ) : (
          revisions.map((revision) => (
            <article key={revision.id} className="rounded-lg border border-line bg-paper-deep/40 p-3">
              <div className="flex flex-wrap items-center gap-2 text-xs text-muted">
                <Badge tone="neutral">v{revision.agent_version}</Badge>
                <span>{formatDateTime(revision.created_at)}</span>
                <span>{revision.reason || "快照更新"}</span>
                <div className="ml-auto flex items-center gap-2">
                  {pending === revision.id ? (
                    <>
                      <Button size="sm" variant="secondary" disabled={busy} onClick={() => setPending(null)}>取消</Button>
                      <Button size="sm" loading={busy} onClick={() => void restore(revision)}>确认恢复</Button>
                    </>
                  ) : (
                    <Button size="sm" variant="secondary" onClick={() => setPending(revision.id)}>恢复此快照</Button>
                  )}
                </div>
              </div>
              <pre className="mt-2 max-h-40 overflow-auto whitespace-pre-wrap break-all rounded-md bg-paper-raised p-2 text-[11px] leading-5 text-ink-soft">
                {JSON.stringify(revision.config_snapshot, null, 2)}
              </pre>
            </article>
          ))
        )}
      </div>
    </FormDrawer>
  );
}

export default function AgentsPage() {
  const paging = useCursorStack();
  const [showArchived, setShowArchived] = useState(false);
  const agents = useRemote(
    () =>
      requestJSON<Page<Agent>>(
        `/api/v1/agents?limit=12${showArchived ? "&include_archived=true" : ""}${paging.cursor ? `&cursor=${encodeURIComponent(paging.cursor)}` : ""}`,
      ),
    [paging.cursor, showArchived],
  );
  const policies = useRemote(() => requestJSON<Page<ModelPolicy>>("/api/v1/catalog/model-policies"), []);
  const skills = useRemote(() => requestJSON<Page<Skill>>("/api/v1/catalog/skills"), []);
  const mcps = useRemote(() => requestJSON<Page<MCP>>("/api/v1/catalog/mcps"), []);
  const feishuBots = useRemote(() => requestJSON<{ items: FeishuBotOption[] }>("/api/v1/feishu/bots"), []);
  const [publishing, setPublishing] = useState<Agent | null>(null);
  const [deleting, setDeleting] = useState<Agent | null>(null);
  const [unpublishing, setUnpublishing] = useState<Agent | null>(null);
  const [archiving, setArchiving] = useState<Agent | null>(null);
  const [historyAgent, setHistoryAgent] = useState<Agent | null>(null);
  const [bindingAgent, setBindingAgent] = useState<Agent | null>(null);
  const [unbinding, setUnbinding] = useState<Agent | null>(null);
  const [bindingBotID, setBindingBotID] = useState("");
  const [bindingError, setBindingError] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  // 切换归档视图时重置游标，避免沿用旧过滤条件下的分页位置。
  const toggleArchived = () => {
    setShowArchived((current) => !current);
    paging.reset();
  };

  const publishedPolicies = (policies.data?.items ?? []).filter((policy) => policy.status === "published");
  const policyNames = new Map((policies.data?.items ?? []).map((policy) => [policy.id, policy.name]));
  const skillNames = new Map((skills.data?.items ?? []).map((skill) => [skill.id, skill.name]));
  const mcpNames = new Map((mcps.data?.items ?? []).map((mcp) => [mcp.id, mcp.name]));

  const runAction = async (action: () => Promise<unknown>) => {
    setBusy(true);
    setActionError(null);
    try {
      await action();
      agents.reload();
      feishuBots.reload();
    } catch (failure) {
      setActionError(describeError(failure));
    } finally {
      setBusy(false);
    }
  };

  // 已绑定机器人的助手映射，用于在卡片上显示机器人名称。
  const botByAgent = new Map(
    (feishuBots.data?.items ?? [])
      .filter((option) => option.bound_agent_id)
      .map((option) => [option.bound_agent_id as string, option]),
  );

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title="我的助手"
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <Button size="sm" variant="secondary" onClick={toggleArchived}>
              {showArchived ? "只看在用版本" : "显示已归档"}
            </Button>
            <ActionLink to="/agents/new" size="sm">创建助手</ActionLink>
          </div>
        }
      />

      {publishedPolicies.length === 0 ? (
        <Callout tone="warning" title="还差一步：选模规则">
          创建助手需要一套已发布的选模规则。如果你是管理员，请先到“管理后台 → 选模规则”完成配置；否则请联系管理员。
        </Callout>
      ) : null}

      {agents.error ? <ErrorBanner message={agents.error} onRetry={agents.reload} /> : null}
      {feishuBots.error ? <ErrorBanner message={`飞书机器人：${feishuBots.error}`} onRetry={feishuBots.reload} /> : null}
      {actionError ? <ErrorBanner message={actionError} /> : null}

      {bindingAgent ? (
        <Card
          title={`为「${bindingAgent.name}」绑定飞书机器人`}
          actions={<Button size="sm" variant="secondary" onClick={() => setBindingAgent(null)}>关闭</Button>}
        >
          {(feishuBots.data?.items ?? []).length === 0 ? (
            <Callout tone="warning" title="还没有可用的飞书机器人">
              请先到“我的飞书机器人”登记机器人，或联系管理员配置后再绑定。
            </Callout>
          ) : (
            <div className="flex flex-col gap-3">
              <Field label="选择机器人" hint="已被其他助手占用的机器人不可选择。">
                <Select value={bindingBotID} onChange={(event) => setBindingBotID(event.target.value)} aria-label="选择飞书机器人">
                  <option value="">请选择机器人</option>
                  {(feishuBots.data?.items ?? []).map((option) => (
                    <option key={option.id} value={option.id} disabled={!option.available}>
                      {option.name}{option.available ? "" : option.status === "disabled" ? "（已停用）" : option.bound_agent_id ? "（已绑定）" : "（已被占用）"}
                    </option>
                  ))}
                </Select>
              </Field>
              {bindingError ? <p role="alert" className="text-xs text-rust">{bindingError}</p> : null}
              <div className="flex justify-end gap-2">
                <Button size="sm" variant="secondary" onClick={() => setBindingAgent(null)}>取消</Button>
                <Button
                  size="sm"
                  loading={busy}
                  disabled={bindingBotID === ""}
                  onClick={() => {
                    if (!bindingAgent || !bindingBotID) {
                      return;
                    }
                    const target = bindingAgent;
                    const botID = bindingBotID;
                    setBusy(true);
                    setBindingError(null);
                    void (async () => {
                      try {
                        await mutate(`/api/v1/agents/${target.id}/feishu-bot`, "POST", { bot_id: botID }, crypto.randomUUID());
                        setBindingAgent(null);
                        setBindingBotID("");
                        agents.reload();
                        feishuBots.reload();
                      } catch (failure) {
                        setBindingError(describeError(failure));
                      } finally {
                        setBusy(false);
                      }
                    })();
                  }}
                >
                  确认绑定
                </Button>
              </div>
            </div>
          )}
        </Card>
      ) : null}

      {agents.loading && !agents.data ? (
        <LoadingState />
      ) : agents.data && agents.data.items.length > 0 ? (
        <div className="flex flex-col gap-3">
          <div className="grid gap-4 md:grid-cols-2">
            {agents.data.items.map((agent) => (
            <article key={agent.id} className="flex flex-col gap-4 rounded-xl border border-line bg-paper-raised p-5 transition hover:border-line-strong">
              <header className="flex flex-wrap items-start justify-between gap-3">
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <h2 className="text-xl text-ink">{agent.name}</h2>
                    <Badge tone={statusTone(agent.status)}>{statusLabel(agent.status)}</Badge>
                  </div>
                  <p className="mt-1 text-xs leading-5 text-muted">{agent.description || "还没有写描述，编辑时可以补上它擅长什么。"}</p>
                </div>
                <div className="flex shrink-0 items-center gap-2">
                  <Badge tone="info">边做边想</Badge>
                  {agent.execution_profile === "long_running" ? <Badge tone="warning">长程任务</Badge> : null}
                  <Badge tone={agent.approval_mode === "auto" ? "warning" : "neutral"}>
                    {agent.approval_mode === "auto" ? "全自动" : "需审批"}
                  </Badge>
                  <RowMenu name={agent.name}>
                    {agent.status === "draft" ? (
                      <MenuItem danger disabled={busy} onClick={() => setDeleting(agent)}>删除草稿</MenuItem>
                    ) : agent.status === "archived" ? null : (
                      <>
                        <MenuItem icon="plus" disabled={busy} onClick={() => void runAction(() => mutate(`/api/v1/agents/${agent.id}/versions`, "POST", undefined, crypto.randomUUID()))}>
                          创建新版本
                        </MenuItem>
                        {agent.status === "published" ? (
                          <MenuItem disabled={busy} onClick={() => setUnpublishing(agent)}>取消发布</MenuItem>
                        ) : null}
                        {agent.status === "published" ? (
                          <MenuItem disabled={busy} onClick={() => setHistoryAgent(agent)}>快照历史</MenuItem>
                        ) : null}
                        {agent.status === "published" ? (
                          botByAgent.get(agent.id) ? (
                            <MenuItem disabled={busy} onClick={() => setUnbinding(agent)}>解绑飞书机器人</MenuItem>
                          ) : (
                            <MenuItem
                              disabled={busy}
                              onClick={() => {
                                setBindingAgent(agent);
                                setBindingBotID("");
                                setBindingError(null);
                              }}
                            >
                              绑定飞书机器人
                            </MenuItem>
                          )
                        ) : null}
                        <MenuItem disabled={busy} onClick={() => setArchiving(agent)}>归档</MenuItem>
                        {agent.status === "published" ? (
                          <MenuItem danger disabled={busy} onClick={() => setDeleting(agent)}>删除</MenuItem>
                        ) : null}
                      </>
                    )}
                  </RowMenu>
                </div>
              </header>

              <dl className="grid grid-cols-2 gap-2 text-xs">
                <div className="rounded-lg border border-line bg-paper-deep/40 px-3 py-2">
                  <dt className="text-muted">选模规则</dt>
                  <dd className="mt-0.5 truncate text-ink">
                    {agent.model_policy_id ? policyNames.get(agent.model_policy_id) ?? `v${agent.model_policy_version}` : "未绑定"}
                  </dd>
                </div>
                <div className="rounded-lg border border-line bg-paper-deep/40 px-3 py-2">
                  <dt className="text-muted">版本</dt>
                  <dd className="mt-0.5 text-ink">v{agent.version} · {formatDateTime(agent.updated_at)}</dd>
                </div>
                <div className="rounded-lg border border-line bg-paper-deep/40 px-3 py-2">
                  <dt className="text-muted">技能</dt>
                  <dd className="mt-0.5 truncate text-ink">{agent.skill_ids.length > 0 ? agent.skill_ids.map((id) => skillNames.get(id) ?? "技能").join("、") : "未绑定"}</dd>
                </div>
                <div className="rounded-lg border border-line bg-paper-deep/40 px-3 py-2">
                  <dt className="text-muted">外部工具</dt>
                  <dd className="mt-0.5 truncate text-ink">{agent.mcp_ids.length > 0 ? agent.mcp_ids.map((id) => mcpNames.get(id) ?? "工具").join("、") : "未绑定"}</dd>
                </div>
                <div className="col-span-2 rounded-lg border border-line bg-paper-deep/40 px-3 py-2">
                  <dt className="text-muted">飞书机器人</dt>
                  <dd className="mt-0.5 truncate text-ink">
                    {agent.status === "published" ? (botByAgent.get(agent.id)?.name ?? "未绑定") : "—"}
                  </dd>
                </div>
              </dl>

              <div className="mt-auto flex flex-wrap items-center gap-2 pt-1">
                {agent.status === "draft" ? (
                  <>
                    <Link
                      to={`/agents/${agent.id}/edit`}
                      className="inline-flex h-9 items-center rounded-lg border border-line-strong bg-paper-raised px-3 text-xs text-ink transition hover:border-accent hover:text-accent"
                    >
                      继续编辑
                    </Link>
                    <Button size="sm" onClick={() => setPublishing(agent)} disabled={publishedPolicies.length === 0}>发布</Button>
                  </>
                ) : agent.status === "archived" ? (
                  <p className="text-xs leading-5 text-muted">已归档版本仅用于追溯历史对话与运行记录，不再出现在可用助手列表中。</p>
                ) : agent.status === "published" ? (
                  <ActionLink to={`/sessions?agent=${agent.id}`} size="sm">用它开始对话</ActionLink>
                ) : (
                  <p className="text-xs leading-5 text-muted">这个版本已停止使用，可从右上角菜单创建新版本或归档。</p>
                )}
              </div>

              {agent.config_snapshot ? (
                <details className="text-xs text-muted">
                  <summary className="cursor-pointer hover:text-accent">查看发布快照（高级）</summary>
                  <pre className="mt-2 max-h-48 overflow-auto rounded-lg border border-line bg-paper-deep/40 p-3 font-mono text-[11px] text-ink-soft">{JSON.stringify(agent.config_snapshot, null, 2)}</pre>
                </details>
              ) : null}
            </article>
          ))}
          </div>
        </div>
      ) : (
        <Card>
          <EmptyState
            title="还没有助手"
            description="创建一个助手，选择它的工作方式与模型规则，然后发布。整个过程大约两分钟。"
            action={
              <ActionLink to="/agents/new" size="sm">创建第一个助手</ActionLink>
            }
          />
        </Card>
      )}
      {agents.data ? (
        <CursorPager
          page={paging.page}
          count={agents.data.items.length}
          hasNext={Boolean(agents.data.next_cursor)}
          busy={agents.loading}
          onFirst={paging.reset}
          onPrev={paging.prev}
          onNext={() => paging.next(agents.data?.next_cursor ?? null)}
        />
      ) : null}

      {historyAgent ? (
        <AgentSnapshotHistoryDrawer agent={historyAgent} onClose={() => setHistoryAgent(null)} onRestored={agents.reload} />
      ) : null}

      <ConfirmDialog
        open={publishing !== null}
        title={`发布「${publishing?.name ?? ""}」？`}
        description="发布后配置会冻结为快照；技能自动绑定会原位同步快照并保留快照历史，新对话立即生效。"
        confirmLabel="确认发布"
        tone="primary"
        busy={busy}
        onCancel={() => setPublishing(null)}
        onConfirm={() => {
          if (!publishing) {
            return;
          }
          const target = publishing;
          void runAction(async () => {
            await mutate(`/api/v1/agents/${target.id}/publish`, "POST", undefined, crypto.randomUUID());
            setPublishing(null);
          });
        }}
      />
      <ConfirmDialog
        open={deleting !== null}
        title={`删除「${deleting?.name ?? ""}」？`}
        description={
          deleting?.status === "published"
            ? "删除会先取消发布再移除该版本；历史对话与运行记录会保留，但不再关联此助手，飞书机器人绑定也会解除。删除后无法恢复。"
            : "删除后无法恢复；历史对话与运行记录会保留，但不再关联此助手。"
        }
        confirmLabel="确认删除"
        busy={busy}
        onCancel={() => setDeleting(null)}
        onConfirm={() => {
          if (!deleting) {
            return;
          }
          const target = deleting;
          void runAction(async () => {
            // 已发布版本需先回到草稿，后端才允许删除；两步在同一操作内完成。
            if (target.status === "published") {
              await mutate(`/api/v1/agents/${target.id}/unpublish`, "POST", undefined, crypto.randomUUID());
            }
            await mutate<void>(`/api/v1/agents/${target.id}`, "DELETE");
            setDeleting(null);
          });
        }}
      />
      <ConfirmDialog
        open={unpublishing !== null}
        title={`取消发布「${unpublishing?.name ?? ""}」？`}
        description="取消发布后，该版本会回到草稿，可以继续编辑并重新发布；已有对话将不能再用它发起新的回答，历史记录不受影响。"
        confirmLabel="确认取消发布"
        busy={busy}
        onCancel={() => setUnpublishing(null)}
        onConfirm={() => {
          if (!unpublishing) {
            return;
          }
          const target = unpublishing;
          void runAction(async () => {
            await mutate(`/api/v1/agents/${target.id}/unpublish`, "POST", undefined, crypto.randomUUID());
            setUnpublishing(null);
          });
        }}
      />
      <ConfirmDialog
        open={archiving !== null}
        title={`归档「${archiving?.name ?? ""}」？`}
        description="归档后该版本会从我的助手列表隐藏，已有对话与运行记录保留，但不能再用它开始新的对话。"
        confirmLabel="确认归档"
        busy={busy}
        onCancel={() => setArchiving(null)}
        onConfirm={() => {
          if (!archiving) {
            return;
          }
          const target = archiving;
          void runAction(async () => {
            await mutate(`/api/v1/agents/${target.id}/archive`, "POST", undefined, crypto.randomUUID());
            setArchiving(null);
          });
        }}
      />
      <ConfirmDialog
        open={unbinding !== null}
        title={`解绑「${unbinding?.name ?? ""}」的飞书机器人？`}
        description="解绑后该机器人会重新变为可用，可由你的其他助手或管理员重新分配；已有飞书会话记录保留。"
        confirmLabel="确认解绑"
        busy={busy}
        onCancel={() => setUnbinding(null)}
        onConfirm={() => {
          if (!unbinding) {
            return;
          }
          const target = unbinding;
          void runAction(async () => {
            await mutate(`/api/v1/agents/${target.id}/feishu-bot`, "DELETE");
            setUnbinding(null);
          });
        }}
      />
    </div>
  );
}
