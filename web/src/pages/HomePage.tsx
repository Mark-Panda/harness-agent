import { Link } from "react-router-dom";
import { Icon } from "../components/Icon";
import type { IconName } from "../components/Icon";
import { WorkflowArt } from "../components/WorkflowArt";
import { ActionLink, Badge, Card, EmptyState, ErrorBanner, LoadingState, cn } from "../components/ui";
import { requestJSON } from "../lib/api";
import { useAuth } from "../lib/auth";
import { formatRelative, formatSessionSource } from "../lib/format";
import { useRemote } from "../lib/hooks";
import type { Agent, Model, ModelPolicy, Page, Provider, Session, VectorStatus } from "../lib/types";

const shortcuts: Array<{ to: string; label: string; icon: IconName }> = [
  { to: "/sessions", label: "我的对话", icon: "chat" },
  { to: "/agents", label: "我的助手", icon: "agent" },
  { to: "/audit", label: "运行记录", icon: "activity" },
];

export default function HomePage() {
  const { user } = useAuth();
  const isAdmin = user?.role === "admin";
  const providers = useRemote(
    () => isAdmin ? requestJSON<Page<Provider>>("/api/v1/providers") : Promise.resolve(null),
    [isAdmin],
  );
  const models = useRemote(
    () => isAdmin ? requestJSON<Page<Model>>("/api/v1/models") : Promise.resolve(null),
    [isAdmin],
  );
  const policies = useRemote(
    () => isAdmin ? requestJSON<Page<ModelPolicy>>("/api/v1/model-policies") : Promise.resolve(null),
    [isAdmin],
  );
  const agents = useRemote(() => requestJSON<Page<Agent>>("/api/v1/agents?limit=50"), []);
  const sessions = useRemote(() => requestJSON<Page<Session>>("/api/v1/sessions?limit=5"), []);
  const vector = useRemote(
    () => isAdmin ? requestJSON<VectorStatus>("/api/v1/memory/vector-status") : Promise.resolve(null),
    [isAdmin],
  );

  const hasAssistant = agents.data?.items.some((agent) => agent.status === "published") ?? false;
  const adminSetupSteps = [
    { title: "接入模型服务", to: "/admin/providers", done: Boolean(providers.data?.items.length) },
    { title: "登记并验证聊天模型", to: "/admin/models", done: models.data?.items.some((model) => model.kind === "chat" && model.verified_at) ?? false },
    { title: "发布选模规则", to: "/admin/policies", done: policies.data?.items.some((policy) => policy.status === "published") ?? false },
  ];
  const pendingAdminSteps = adminSetupSteps.filter((step) => !step.done);
  const nextAdminStep = pendingAdminSteps[0];
  const setupRequests = isAdmin ? [providers, models, policies, agents] : [agents];
  const setupLoading = setupRequests.some((request) => request.loading);
  const setupError = setupRequests.find((request) => request.error)?.error;
  const recentSessions = sessions.data?.items ?? [];
  const showSideCard = isAdmin || !hasAssistant;
  const primaryAction = hasAssistant || setupLoading || setupError
    ? { label: "新建对话", to: "/sessions?new=1", icon: "plus" as const }
    : isAdmin && nextAdminStep
      ? { label: nextAdminStep.title, to: nextAdminStep.to, icon: "arrow" as const }
      : { label: "创建助手", to: "/agents/new", icon: "plus" as const };

  return (
    <div className="flex flex-col gap-5 sm:gap-6">
      <section className="workspace-grid relative isolate overflow-hidden rounded-2xl border border-accent/20 px-5 py-7 sm:px-8 sm:py-9">
        <WorkflowArt />
        <div className="relative max-w-xl lg:max-w-[55%]">
          <h1 className="text-3xl leading-tight tracking-tight sm:text-4xl">工作台</h1>
          <div className="mt-5 flex flex-wrap gap-2.5">
            <ActionLink to={primaryAction.to}>
              <Icon name={primaryAction.icon} />
              {primaryAction.label}
            </ActionLink>
            {primaryAction.to !== "/agents/new" ? (
              <ActionLink to="/agents" variant="secondary">查看助手</ActionLink>
            ) : null}
          </div>
        </div>
      </section>

      <div className="grid gap-3 sm:grid-cols-3">
        {shortcuts.map(({ to, label, icon }) => (
          <Link key={to} to={to} className="group flex min-w-0 items-center gap-3 rounded-xl border border-line bg-paper-raised p-4 transition-colors hover:border-accent/45 hover:bg-paper-deep">
            <span className="grid size-9 shrink-0 place-items-center rounded-lg border border-accent/20 bg-accent-soft text-accent">
              <Icon name={icon} />
            </span>
            <span className="min-w-0 flex-1 text-sm font-semibold">{label}</span>
            <Icon name="arrow" className="size-4 shrink-0 text-muted group-hover:text-accent" />
          </Link>
        ))}
      </div>

      <div className={cn("grid items-start gap-5 sm:gap-6", showSideCard && "xl:grid-cols-[minmax(0,1.65fr)_minmax(0,1fr)]")}>
        <Card
          title="最近对话"
          actions={<ActionLink to="/sessions" size="sm" variant="ghost">全部对话 <Icon name="arrow" className="size-4" /></ActionLink>}
        >
          {sessions.error ? <ErrorBanner message={sessions.error} onRetry={sessions.reload} /> : sessions.loading ? (
            <LoadingState label="加载最近对话" />
          ) : recentSessions.length > 0 ? (
            <ul className="divide-y divide-line">
              {recentSessions.map((session) => (
                <li key={session.id}>
                  <Link to={`/sessions/${session.id}`} className="group flex items-center gap-3 rounded-lg px-2 py-3 transition-colors hover:bg-paper-deep">
                    <span className="grid size-9 shrink-0 place-items-center rounded-lg border border-line bg-paper text-muted group-hover:text-accent">
                      <Icon name="chat" className="size-4" />
                    </span>
                    <span className="min-w-0 flex-1">
                      <span className="block truncate text-sm font-medium">{session.title}</span>
                      <span className="mt-0.5 block text-xs text-muted">{formatSessionSource(session.source)} · {formatRelative(session.last_message_at ?? session.created_at)}</span>
                    </span>
                    <Icon name="chevron" className="size-4 shrink-0 text-muted group-hover:text-accent" />
                  </Link>
                </li>
              ))}
            </ul>
          ) : (
            <EmptyState title="还没有对话" description={hasAssistant ? "选择一个已发布的助手，开始第一次对话。" : "发布助手后，你可以在这里继续最近的对话。"} />
          )}
        </Card>

        {showSideCard ? (
          isAdmin ? (
            <Card
              title="平台管理中心"
              actions={
                !setupLoading && !setupError ? (
                  <Badge tone={pendingAdminSteps.length === 0 ? "success" : "warning"}>
                    {pendingAdminSteps.length === 0 ? "模型已就绪" : `待完成 ${pendingAdminSteps.length} 项`}
                  </Badge>
                ) : undefined
              }
            >
              {setupLoading ? <LoadingState label="读取平台状态" rows={2} /> : setupError ? (
                <ErrorBanner message={setupError} onRetry={() => setupRequests.filter((request) => request.error).forEach((request) => request.reload())} />
              ) : (
                <div className="flex flex-col gap-3">
                  <div className="rounded-lg border border-line bg-paper p-3 text-xs leading-5 text-ink-soft">
                    {nextAdminStep ? (
                      <p>下一步建议：<Link to={nextAdminStep.to} className="font-semibold text-accent underline underline-offset-2">{nextAdminStep.title}</Link></p>
                    ) : (
                      <p>模型服务、聊天模型与选模规则均已就绪{vector.data && !vector.data.healthy ? "；向量记忆模型尚未启用。" : "。"}</p>
                    )}
                    {!hasAssistant ? (
                      <p className="mt-1 text-muted">你还没有发布个人助手，可前往「我的助手」创建一个。</p>
                    ) : null}
                  </div>
                  <div className="flex flex-wrap gap-2">
                    <ActionLink to="/admin" size="sm">
                      <Icon name="shield" className="size-4" />
                      进入管理中心
                    </ActionLink>
                    {!hasAssistant ? (
                      <ActionLink to="/agents/new" size="sm" variant="secondary">创建助手</ActionLink>
                    ) : null}
                  </div>
                </div>
              )}
            </Card>
          ) : (
            <Card title="开始使用">
              {setupLoading ? <LoadingState label="检查助手状态" rows={1} /> : setupError ? (
                <ErrorBanner message={setupError} onRetry={agents.reload} />
              ) : (
                <div className="flex flex-col gap-3">
                  <p className="text-xs leading-5 text-muted">创建并发布你的第一个 ReAct 助手，选择平台已发布的选模规则即可开始对话。</p>
                  <ActionLink to="/agents/new" size="sm">
                    <Icon name="plus" className="size-4" />
                    创建并发布助手
                  </ActionLink>
                </div>
              )}
            </Card>
          )
        ) : null}
      </div>
    </div>
  );
}
