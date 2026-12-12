// 全局快捷命令面板（⌘K / Ctrl+K）：快速跳转工作区、管理后台与常用操作。
import { useEffect, useMemo, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import { Icon } from "./Icon";
import type { IconName } from "./Icon";
import { cn } from "./ui";

export interface CommandItem {
  id: string;
  group: string;
  label: string;
  detail: string;
  keywords?: string;
  icon: IconName;
  to?: string;
  onSelect?: () => void;
}

export function CommandPalette({
  open,
  onClose,
  isAdmin,
  onToggleTheme,
  resolvedTheme,
  onOpenAccount,
  onOpenHelp,
}: {
  open: boolean;
  onClose: () => void;
  isAdmin: boolean;
  onToggleTheme: () => void;
  resolvedTheme: "light" | "dark";
  onOpenAccount: () => void;
  onOpenHelp: () => void;
}) {
  const navigate = useNavigate();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  const [query, setQuery] = useState("");
  const [activeIndex, setActiveIndex] = useState(0);

  const items = useMemo<CommandItem[]>(() => {
    const base: CommandItem[] = [
      { id: "new-chat", group: "快捷操作", label: "新建对话", detail: "选择已发布助手立即开始新对话", keywords: "chat new session", icon: "plus", to: "/sessions?new=1" },
      { id: "new-agent", group: "快捷操作", label: "创建助手", detail: "打开助手创建向导", keywords: "agent wizard create", icon: "agent", to: "/agents/new" },
      { id: "toggle-theme", group: "快捷操作", label: resolvedTheme === "dark" ? "切换为浅色外观" : "切换为深色外观", detail: "在浅色与深色界面主题间切换", keywords: "theme dark light mode 主题 深色 浅色", icon: resolvedTheme === "dark" ? "sun" : "moon", onSelect: onToggleTheme },
      { id: "account", group: "快捷操作", label: "账户安全与数据", detail: "修改密码、导出个人数据或注销账号", keywords: "password export delete 密码 导出 注销", icon: "settings", onSelect: onOpenAccount },
      { id: "help", group: "快捷操作", label: "使用指南", detail: "查看系统使用说明与快捷键", keywords: "help docs 帮助", icon: "help", onSelect: onOpenHelp },
      { id: "home", group: "工作区", label: "工作台", detail: "最近对话与快捷入口", keywords: "home dashboard", icon: "dashboard", to: "/" },
      { id: "sessions", group: "工作区", label: "对话列表", detail: "搜索、归档与导出对话", keywords: "sessions chat", icon: "chat", to: "/sessions" },
      { id: "agents", group: "工作区", label: "我的助手", detail: "查看、发布与绑定飞书机器人", keywords: "agents", icon: "agent", to: "/agents" },
      { id: "skills", group: "工作区", label: "我的技能", detail: "管理个人技能与每日自动提炼", keywords: "user skills synthesis", icon: "skill", to: "/skills" },
      { id: "feishu-bots", group: "工作区", label: "我的飞书机器人", detail: "自助登记与维护本人飞书机器人", keywords: "feishu bot", icon: "link", to: "/feishu-bots" },
      { id: "memory", group: "工作区", label: "记忆图谱", detail: "查看事实、摘要与长期记忆", keywords: "memory graph", icon: "memory", to: "/memory" },
      { id: "audit", group: "工作区", label: "运行记录", detail: "查看执行步骤、模型费用与审批", keywords: "audit runs logs", icon: "activity", to: "/audit" },
    ];
    if (isAdmin) {
      base.push(
        { id: "admin-home", group: "管理后台", label: "平台管理中心", detail: "查看模型接入进度与全局概览", keywords: "admin console overview", icon: "dashboard", to: "/admin" },
        { id: "admin-providers", group: "管理后台", label: "模型服务 (步骤 1)", detail: "接入 OpenAI 兼容厂商与密钥", keywords: "providers llm api key", icon: "server", to: "/admin/providers" },
        { id: "admin-models", group: "管理后台", label: "可用模型 (步骤 2)", detail: "登记对话、向量与重排模型", keywords: "models embedding rerank", icon: "cpu", to: "/admin/models" },
        { id: "admin-policies", group: "管理后台", label: "选模规则 (步骤 3)", detail: "配置主选与容灾替补策略", keywords: "policies routing", icon: "sliders", to: "/admin/policies" },
        { id: "admin-skills", group: "管理后台", label: "平台技能", detail: "管理公共提示模板与技能包", keywords: "platform skills bundle", icon: "skill", to: "/admin/skills" },
        { id: "admin-mcps", group: "管理后台", label: "外部工具 (MCP)", detail: "接入与测试 MCP 服务", keywords: "mcp tools", icon: "plug", to: "/admin/mcps" },
        { id: "admin-feishu", group: "管理后台", label: "全平台飞书机器人", detail: "跨租户查看与管理全部飞书机器人", keywords: "admin feishu bots", icon: "link", to: "/admin/feishu-bots" },
        { id: "admin-users", group: "管理后台", label: "用户管理", detail: "邀请用户、角色权限、禁用与改密令牌", keywords: "users roles password reset", icon: "users", to: "/admin/users" },
        { id: "admin-agents", group: "管理后台", label: "全部助手", detail: "跨用户审计与运维处置助手", keywords: "admin agents", icon: "agent", to: "/admin/agents" },
      );
    }
    return base;
  }, [isAdmin, onOpenAccount, onOpenHelp, onToggleTheme, resolvedTheme]);

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return items;
    return items.filter((item) =>
      `${item.label} ${item.detail} ${item.group} ${item.keywords ?? ""}`.toLowerCase().includes(q),
    );
  }, [items, query]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    if (open) {
      setQuery("");
      setActiveIndex(0);
      if (!dialog.open) {
        if (typeof dialog.showModal === "function") {
          dialog.showModal();
        } else {
          dialog.setAttribute("open", "");
        }
      }
      window.requestAnimationFrame(() => inputRef.current?.focus());
    } else if (dialog.open) {
      if (typeof dialog.close === "function") {
        dialog.close();
      } else {
        dialog.removeAttribute("open");
      }
    }
  }, [open]);

  useEffect(() => {
    setActiveIndex(0);
  }, [query]);

  const runItem = (item: CommandItem) => {
    onClose();
    if (item.onSelect) {
      item.onSelect();
    } else if (item.to) {
      navigate(item.to);
    }
  };

  if (!open) {
    return null;
  }

  return (
    <dialog
      ref={dialogRef}
      aria-label="快捷命令面板"
      onCancel={(event) => {
        event.preventDefault();
        onClose();
      }}
      onClick={(event) => {
        if (event.target === event.currentTarget) {
          onClose();
        }
      }}
      className="fixed inset-0 m-auto max-h-[min(34rem,82vh)] w-[min(36rem,calc(100vw-2rem))] overflow-hidden rounded-2xl border border-line-strong bg-paper-raised p-0 text-ink shadow-2xl"
    >
      <div className="flex flex-col">
        <div className="flex items-center gap-2.5 border-b border-line px-4 py-3">
          <Icon name="search" className="size-4 shrink-0 text-muted" />
          <input
            ref={inputRef}
            type="search"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === "ArrowDown") {
                event.preventDefault();
                setActiveIndex((index) => (filtered.length ? (index + 1) % filtered.length : 0));
              } else if (event.key === "ArrowUp") {
                event.preventDefault();
                setActiveIndex((index) => (filtered.length ? (index - 1 + filtered.length) % filtered.length : 0));
              } else if (event.key === "Enter" && filtered[activeIndex]) {
                event.preventDefault();
                runItem(filtered[activeIndex]);
              } else if (event.key === "Escape") {
                event.preventDefault();
                onClose();
              }
            }}
            placeholder="搜索页面、配置或快捷操作…"
            aria-label="搜索页面或命令"
            className="min-w-0 flex-1 bg-transparent text-sm text-ink placeholder:text-muted focus:outline-none"
          />
          <kbd className="rounded border border-line px-1.5 py-0.5 font-mono text-[11px] text-muted">ESC</kbd>
        </div>

        <div className="max-h-[min(26rem,62vh)] overflow-y-auto p-2" role="listbox" aria-label="匹配结果">
          {filtered.length === 0 ? (
            <p className="px-3 py-8 text-center text-xs text-muted">没有匹配的页面或命令，试试换个关键词。</p>
          ) : (
            filtered.map((item, index) => {
              const showGroup = index === 0 || filtered[index - 1].group !== item.group;
              const selected = index === activeIndex;
              return (
                <div key={item.id}>
                  {showGroup ? (
                    <p className={cn("px-2.5 pb-1 text-[11px] font-semibold uppercase tracking-wider text-muted", index > 0 && "mt-2 pt-2 border-t border-line/70")}>
                      {item.group}
                    </p>
                  ) : null}
                  <button
                    type="button"
                    role="option"
                    aria-selected={selected}
                    onMouseEnter={() => setActiveIndex(index)}
                    onClick={() => runItem(item)}
                    className={cn(
                      "flex w-full items-center gap-3 rounded-lg px-2.5 py-2 text-left transition-colors",
                      selected ? "bg-accent-soft text-accent" : "text-ink hover:bg-paper-deep",
                    )}
                  >
                    <Icon name={item.icon} className="size-4 shrink-0" />
                    <span className="min-w-0 flex-1">
                      <span className="block truncate text-sm font-medium">{item.label}</span>
                      <span className={cn("block truncate text-xs", selected ? "text-accent/80" : "text-muted")}>{item.detail}</span>
                    </span>
                    {selected ? <kbd className="rounded border border-accent/30 px-1.5 py-0.5 font-mono text-[10px]">↵</kbd> : null}
                  </button>
                </div>
              );
            })
          )}
        </div>
      </div>
    </dialog>
  );
}
