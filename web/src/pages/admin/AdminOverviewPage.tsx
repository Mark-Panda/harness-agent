// 管理后台总览：集中呈现模型接入进度、平台能力目录与用户治理入口。
import { Link } from "react-router-dom";
import { Icon } from "../../components/Icon";
import type { IconName } from "../../components/Icon";
import { ActionLink, Badge, Callout, Card, ErrorBanner, LoadingState, PageHeader, cn } from "../../components/ui";
import { requestJSON } from "../../lib/api";
import { useRemote } from "../../lib/hooks";
import type { AdminAgent, AdminUser, FeishuBot, MCP, Model, ModelPolicy, Page, Provider, Skill, VectorStatus } from "../../lib/types";

interface ConsoleCardItem {
  to: string;
  label: string;
  icon: IconName;
  metric: string;
  tone?: "success" | "warning" | "info" | "neutral";
  step?: number;
}

export default function AdminOverviewPage() {
  const providers = useRemote(() => requestJSON<Page<Provider>>("/api/v1/providers"), []);
  const models = useRemote(() => requestJSON<Page<Model>>("/api/v1/models"), []);
  const policies = useRemote(() => requestJSON<Page<ModelPolicy>>("/api/v1/model-policies"), []);
  const skills = useRemote(() => requestJSON<Page<Skill>>("/api/v1/skills"), []);
  const mcps = useRemote(() => requestJSON<Page<MCP>>("/api/v1/mcps"), []);
  const feishuBots = useRemote(() => requestJSON<Page<FeishuBot>>("/api/v1/admin/feishu-bots"), []);
  const users = useRemote(() => requestJSON<Page<AdminUser>>("/api/v1/admin/users?limit=100"), []);
  const agents = useRemote(() => requestJSON<Page<AdminAgent>>("/api/v1/admin/agents?limit=100"), []);
  const vector = useRemote(() => requestJSON<VectorStatus>("/api/v1/memory/vector-status"), []);

  const providerList = providers.data?.items ?? [];
  const modelList = models.data?.items ?? [];
  const policyList = policies.data?.items ?? [];
  const skillList = skills.data?.items ?? [];
  const mcpList = mcps.data?.items ?? [];
  const botList = feishuBots.data?.items ?? [];
  const userList = users.data?.items ?? [];
  const agentList = agents.data?.items ?? [];

  const enabledProviders = providerList.filter((item) => item.status === "enabled").length;
  const verifiedChatModels = modelList.filter((item) => item.kind === "chat" && item.status === "enabled" && Boolean(item.verified_at)).length;
  const publishedPolicies = policyList.filter((item) => item.status === "published").length;
  const publishedSkills = skillList.filter((item) => item.status === "published").length;
  const enabledMCPs = mcpList.filter((item) => item.status === "enabled").length;
  const activeUsers = userList.filter((item) => item.status === "active").length;
  const adminUsers = userList.filter((item) => item.role === "admin" && item.status === "active").length;
  const publishedAgents = agentList.filter((item) => item.status === "published").length;

  const coreLoading = providers.loading || models.loading || policies.loading;
  const firstError = providers.error || models.error || policies.error || users.error;

  const setupSteps = [
    { step: 1, title: "接入模型服务", to: "/admin/providers", done: enabledProviders > 0, detail: enabledProviders > 0 ? `已启用 ${enabledProviders} 个` : "未配置" },
    { step: 2, title: "登记并验证模型", to: "/admin/models", done: verifiedChatModels > 0, detail: verifiedChatModels > 0 ? `已核验 ${verifiedChatModels} 个` : "未核验" },
    { step: 3, title: "发布选模规则", to: "/admin/policies", done: publishedPolicies > 0, detail: publishedPolicies > 0 ? `已发布 ${publishedPolicies} 条` : "未发布" },
  ];
  const nextStep = setupSteps.find((item) => !item.done);

  const sections: Array<{ title: string; items: ConsoleCardItem[] }> = [
    {
      title: "模型接入",
      items: [
        {
          to: "/admin/providers",
          label: "模型服务",
          icon: "server",
          step: 1,
          metric: `${enabledProviders} / ${providerList.length} 启用`,
          tone: enabledProviders > 0 ? "success" : "warning",
        },
        {
          to: "/admin/models",
          label: "可用模型",
          icon: "cpu",
          step: 2,
          metric: `${verifiedChatModels} 个已核验对话模型`,
          tone: verifiedChatModels > 0 ? "success" : "warning",
        },
        {
          to: "/admin/policies",
          label: "选模规则",
          icon: "sliders",
          step: 3,
          metric: `${publishedPolicies} 条已发布`,
          tone: publishedPolicies > 0 ? "success" : "warning",
        },
      ],
    },
    {
      title: "平台能力",
      items: [
        {
          to: "/admin/skills",
          label: "平台技能",
          icon: "skill",
          metric: `${publishedSkills} / ${skillList.length} 已发布`,
          tone: publishedSkills > 0 ? "info" : "neutral",
        },
        {
          to: "/admin/mcps",
          label: "外部工具 (MCP)",
          icon: "plug",
          metric: `${enabledMCPs} / ${mcpList.length} 启用`,
          tone: enabledMCPs > 0 ? "info" : "neutral",
        },
        {
          to: "/admin/feishu-bots",
          label: "全平台飞书机器人",
          icon: "link",
          metric: `${botList.length} 个机器人`,
          tone: "neutral",
        },
      ],
    },
    {
      title: "用户与审计",
      items: [
        {
          to: "/admin/users",
          label: "用户管理",
          icon: "users",
          metric: `${activeUsers} 活跃 · ${adminUsers} 管理员`,
          tone: "info",
        },
        {
          to: "/admin/agents",
          label: "全部助手",
          icon: "agent",
          metric: `${publishedAgents} / ${agentList.length} 已发布`,
          tone: "neutral",
        },
        {
          to: "/audit",
          label: "全局运行审计",
          icon: "shield",
          metric: "进入审计台",
          tone: "info",
        },
      ],
    },
  ];

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title="平台管理中心"
        actions={
          <>
            {nextStep ? (
              <ActionLink to={nextStep.to}>
                继续第 {nextStep.step} 步：{nextStep.title}
                <Icon name="arrow" className="size-4" />
              </ActionLink>
            ) : null}
            <ActionLink to="/" variant="secondary">返回工作区</ActionLink>
          </>
        }
      />

      {firstError ? (
        <ErrorBanner
          message={firstError}
          onRetry={() => {
            providers.reload();
            models.reload();
            policies.reload();
            users.reload();
          }}
        />
      ) : null}

      <Card title="模型接入链路">
        {coreLoading && !providers.data ? (
          <LoadingState label="检查模型接入状态" />
        ) : (
          <div className="grid gap-3 md:grid-cols-3">
            {setupSteps.map((item) => {
              const isNext = nextStep?.step === item.step;
              return (
                <Link
                  key={item.to}
                  to={item.to}
                  className={cn(
                    "group flex items-start gap-3 rounded-xl border p-4 transition-colors",
                    isNext
                      ? "border-accent/50 bg-accent-soft/50 hover:border-accent"
                      : "border-line bg-paper hover:border-accent/40 hover:bg-paper-deep/60",
                  )}
                >
                  <span
                    className={cn(
                      "grid size-7 shrink-0 place-items-center rounded-full border text-xs font-semibold tabular-nums",
                      item.done
                        ? "border-accent/35 bg-accent-soft text-accent"
                        : isNext
                          ? "border-accent bg-accent text-accent-ink"
                          : "border-line-strong text-muted",
                    )}
                  >
                    {item.done ? <Icon name="check" className="size-3.5" /> : item.step}
                  </span>
                  <span className="min-w-0 flex-1">
                    <span className="flex items-center justify-between gap-2">
                      <span className="text-sm font-semibold text-ink">{item.title}</span>
                      <Badge tone={item.done ? "success" : isNext ? "info" : "neutral"}>
                        {item.done ? "已就绪" : isNext ? "下一步" : "待完成"}
                      </Badge>
                    </span>
                    <span className="mt-1 block text-xs leading-5 text-muted">{item.detail}</span>
                  </span>
                </Link>
              );
            })}
          </div>
        )}
        {vector.data && !vector.data.healthy ? (
          <div className="mt-4">
            <Callout tone="warning" title="长期向量记忆未启用">
              {vector.data.warning ?? "尚未配置并启用向量（embedding）模型，长期记忆召回将自动降级。"}
              <Link to="/admin/models" className="ml-1.5 text-ochre underline underline-offset-2">前往配置向量模型</Link>
            </Callout>
          </div>
        ) : null}
      </Card>

      {sections.map((section) => (
        <section key={section.title} className="flex flex-col gap-3">
          <h2 className="text-base font-semibold tracking-tight text-ink">{section.title}</h2>
          <div className="grid gap-3 md:grid-cols-3">
            {section.items.map((item) => (
              <Link
                key={item.to}
                to={item.to}
                className="group flex flex-col justify-between gap-3 rounded-xl border border-line bg-paper-raised p-4 transition-colors hover:border-accent/45 hover:bg-paper-deep/50"
              >
                <div className="flex items-center gap-3">
                  <span className="grid size-9 shrink-0 place-items-center rounded-lg border border-line bg-paper text-ink-soft transition-colors group-hover:border-accent/30 group-hover:bg-accent-soft group-hover:text-accent">
                    <Icon name={item.icon} />
                  </span>
                  <div className="flex min-w-0 items-center gap-2">
                    {item.step ? (
                      <span className="inline-flex size-5 shrink-0 items-center justify-center rounded-full bg-paper-deep text-[11px] font-semibold text-muted tabular-nums">
                        {item.step}
                      </span>
                    ) : null}
                    <span className="truncate text-sm font-semibold text-ink">{item.label}</span>
                  </div>
                </div>
                <div className="flex items-center justify-between gap-2 border-t border-line/70 pt-3">
                  <Badge tone={item.tone ?? "neutral"}>{item.metric}</Badge>
                  <span className="inline-flex items-center gap-1 text-xs font-medium text-muted transition-colors group-hover:text-accent">
                    进入
                    <Icon name="arrow" className="size-3.5" />
                  </span>
                </div>
              </Link>
            ))}
          </div>
        </section>
      ))}
    </div>
  );
}
