// 应用外壳：工作区侧栏、移动导航、平台设置和账户操作。
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import type { ReactNode } from "react";
import { Link, Navigate, Outlet, useLocation, useNavigate, useNavigationType } from "react-router-dom";
import { useAuth } from "../lib/auth";
import { mutate, requestJSON } from "../lib/api";
import { describeError } from "../lib/errors";
import { useTheme } from "../lib/theme";
import type { ThemePreference } from "../lib/theme";
import { CommandPalette } from "./CommandPalette";
import { FormDrawer } from "./FormDrawer";
import { HelpSheet } from "./HelpSheet";
import { Icon } from "./Icon";
import type { IconName } from "./Icon";
import { useToast } from "./Toast";
import { Badge, Button, ConfirmDialog, DropdownMenu, EmptyState, Field, Input, MenuItem, cn } from "./ui";

const workItems: Array<{ to: string; label: string; icon: IconName }> = [
  { to: "/", label: "工作台", icon: "dashboard" },
  { to: "/sessions", label: "对话", icon: "chat" },
  { to: "/agents", label: "我的助手", icon: "agent" },
  { to: "/skills", label: "我的技能", icon: "skill" },
  { to: "/feishu-bots", label: "我的飞书机器人", icon: "link" },
  { to: "/memory", label: "记忆", icon: "memory" },
  { to: "/audit", label: "运行记录", icon: "activity" },
];

interface AdminNavItem {
  to: string;
  label: string;
  detail: string;
  icon: IconName;
  step?: number;
}

// 管理后台导航统一收纳至左侧栏，按配置与治理链路分组，消除右上角多层下拉操作。
const adminGroups: Array<{ title: string; items: AdminNavItem[] }> = [
  {
    title: "总览",
    items: [
      { to: "/admin", label: "管理概览", detail: "接入进度与平台状态", icon: "dashboard" },
    ],
  },
  {
    title: "模型接入",
    items: [
      { to: "/admin/providers", label: "模型服务", detail: "接入厂商与密钥", icon: "server", step: 1 },
      { to: "/admin/models", label: "可用模型", detail: "登记与核验模型", icon: "cpu", step: 2 },
      { to: "/admin/policies", label: "选模规则", detail: "主选与替补顺序", icon: "sliders", step: 3 },
    ],
  },
  {
    title: "平台能力",
    items: [
      { to: "/admin/skills", label: "平台技能", detail: "全局复用提示与技能包", icon: "skill" },
      { to: "/admin/mcps", label: "外部工具", detail: "MCP 服务与风险控制", icon: "plug" },
      { to: "/admin/feishu-bots", label: "全平台机器人", detail: "跨租户飞书机器人", icon: "link" },
    ],
  },
  {
    title: "用户与审计",
    items: [
      { to: "/admin/users", label: "用户管理", detail: "账号、禁用与改密令牌", icon: "users" },
      { to: "/admin/agents", label: "全部助手", detail: "跨用户审计与处置", icon: "agent" },
      { to: "/audit", label: "全局运行审计", detail: "跨用户 Run 与特权审计", icon: "shield" },
    ],
  },
];

function WorkspaceNav({ activePath, pathname, isAdmin, navMode, collapsed = false, onModeChange, onNavigate, onHelp, onClose }: {
  activePath?: string;
  pathname: string;
  isAdmin: boolean;
  navMode: "workspace" | "admin";
  collapsed?: boolean;
  onModeChange: (mode: "workspace" | "admin") => void;
  onNavigate?: () => void;
  onHelp: () => void;
  onClose?: () => void;
}) {
  const inAdminNav = isAdmin && navMode === "admin";
  return (
    <div className={cn("flex min-h-full flex-col py-4", collapsed ? "items-center px-2" : "px-3")}>
      <div className={cn("flex items-center gap-2", collapsed ? "justify-center" : "justify-between px-2")}>
        <Link to={inAdminNav ? "/admin" : "/"} onClick={onNavigate} title={inAdminNav ? "Harness 管理后台" : "Harness 工作区"} className="flex min-w-0 items-center gap-3 rounded-lg">
          <span className={cn("grid size-10 shrink-0 place-items-center rounded-xl", inAdminNav ? "bg-ink text-paper" : "bg-accent text-accent-ink")}>
            <Icon name={inAdminNav ? "shield" : "logo"} className="size-6" />
          </span>
          {!collapsed ? (
            <span className="min-w-0">
              <span className="block text-base font-semibold leading-tight tracking-tight">Harness</span>
              <span className="block text-xs text-muted">{inAdminNav ? "平台管理后台" : "智能体工作区"}</span>
            </span>
          ) : null}
        </Link>
        {onClose ? <Button size="sm" variant="ghost" aria-label="关闭导航" onClick={onClose}><Icon name="close" /></Button> : null}
      </div>

      {isAdmin ? (
        collapsed ? (
          <button
            type="button"
            onClick={() => onModeChange(inAdminNav ? "workspace" : "admin")}
            title={inAdminNav ? "切换到工作区" : "切换到管理后台"}
            aria-label={inAdminNav ? "切换到工作区" : "切换到管理后台"}
            className="mt-4 grid size-10 place-items-center rounded-xl border border-line bg-paper text-ink-soft transition-colors hover:border-accent hover:text-accent"
          >
            <Icon name={inAdminNav ? "dashboard" : "shield"} className="size-[18px]" />
          </button>
        ) : (
          <div role="tablist" aria-label="视图切换" className="mx-1 mt-5 grid grid-cols-2 gap-1 rounded-xl border border-line bg-paper p-1">
            <button
              type="button"
              role="tab"
              aria-selected={!inAdminNav}
              onClick={() => onModeChange("workspace")}
              className={cn(
                "min-h-8 rounded-lg px-2 text-xs font-semibold transition-colors",
                !inAdminNav ? "bg-paper-raised text-accent shadow-xs ring-1 ring-line" : "text-muted hover:text-ink",
              )}
            >
              工作区
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={inAdminNav}
              onClick={() => onModeChange("admin")}
              className={cn(
                "min-h-8 rounded-lg px-2 text-xs font-semibold transition-colors",
                inAdminNav ? "bg-paper-raised text-ink shadow-xs ring-1 ring-line" : "text-muted hover:text-ink",
              )}
            >
              管理后台
            </button>
          </div>
        )
      ) : null}

      {!inAdminNav ? (
        <>
          <Link
            to="/sessions?new=1"
            onClick={onNavigate}
            title="新建对话"
            aria-label="新建对话"
            className={cn(
              "mt-5 flex min-h-10 items-center rounded-lg border border-accent/25 bg-accent-soft/55 text-sm font-semibold text-accent transition-colors hover:border-accent/50 hover:bg-accent-soft",
              collapsed ? "size-10 justify-center px-0" : "mx-1 gap-2 px-3",
            )}
          >
            <Icon name="plus" />
            {!collapsed ? "新建对话" : null}
          </Link>

          <nav aria-label="主导航" className={cn("mt-5 flex flex-col gap-1", collapsed && "w-full items-center")}>
            {workItems.map(({ to, label, icon }) => (
              <Link
                key={to}
                to={to}
                aria-current={activePath === to ? "page" : undefined}
                aria-label={collapsed ? label : undefined}
                title={label}
                onClick={onNavigate}
                className={cn(
                  "relative flex min-h-10 items-center rounded-lg text-sm font-medium transition-colors",
                  collapsed ? "size-10 justify-center px-0" : "gap-3 px-3",
                  activePath === to ? "bg-accent-soft text-accent" : "text-ink-soft hover:bg-paper-deep hover:text-ink",
                )}
              >
                <Icon name={icon} />
                {!collapsed ? label : null}
              </Link>
            ))}
          </nav>
        </>
      ) : (
        <nav aria-label="管理后台导航" className={cn("mt-5 flex flex-col", collapsed ? "w-full items-center gap-1.5" : "gap-4")}>
          {adminGroups.map((group) => (
            <div key={group.title} role="group" aria-label={group.title} className={cn("flex flex-col gap-1", collapsed && "w-full items-center")}>
              {!collapsed ? (
                <p className="px-3 text-[11px] font-semibold uppercase tracking-wider text-muted">{group.title}</p>
              ) : null}
              {group.items.map((item) => {
                const isActive = item.to === "/admin"
                  ? pathname === "/admin"
                  : item.to === "/audit"
                    ? pathname === "/audit" || pathname.startsWith("/runs/")
                    : pathname === item.to;
                return (
                  <Link
                    key={item.to}
                    to={item.to}
                    aria-current={isActive ? "page" : undefined}
                    aria-label={collapsed ? item.label : undefined}
                    onClick={onNavigate}
                    title={collapsed ? `${item.label} · ${item.detail}` : item.detail}
                    className={cn(
                      "group relative flex min-h-10 items-center rounded-lg text-sm font-medium transition-colors",
                      collapsed ? "size-10 justify-center px-0" : "gap-2.5 px-3",
                      isActive ? "bg-accent-soft text-accent" : "text-ink-soft hover:bg-paper-deep hover:text-ink",
                    )}
                  >
                    <Icon name={item.icon} className="size-[17px] shrink-0" />
                    {!collapsed ? (
                      <>
                        <span className="min-w-0 flex-1 truncate">{item.label}</span>
                        {item.step ? (
                          <span
                            aria-hidden="true"
                            className={cn(
                              "grid size-5 shrink-0 place-items-center rounded-full text-[11px] font-semibold tabular-nums",
                              isActive ? "bg-accent/15 text-accent" : "bg-paper-deep text-muted group-hover:text-ink",
                            )}
                          >
                            {item.step}
                          </span>
                        ) : null}
                      </>
                    ) : null}
                  </Link>
                );
              })}
            </div>
          ))}
        </nav>
      )}

      <div className={cn("mt-auto pt-6", collapsed ? "w-full" : "")}>
        <div className={cn("flex flex-col gap-1 border-t border-line pt-3", collapsed && "items-center")}>
          {isAdmin && !collapsed ? (
            <Link
              to={inAdminNav ? "/" : "/admin"}
              onClick={onNavigate}
              className="flex min-h-9 items-center gap-2 rounded-lg px-3 text-xs font-medium text-muted transition-colors hover:bg-paper-deep hover:text-ink"
            >
              <Icon name={inAdminNav ? "back" : "settings"} className="size-4" />
              {inAdminNav ? "返回个人工作区" : "前往平台管理中心"}
            </Link>
          ) : null}
          <Button
            size="sm"
            variant="ghost"
            onClick={onHelp}
            title="使用指南"
            aria-label={collapsed ? "使用指南" : undefined}
            className={collapsed ? "size-10 justify-center p-0" : "w-full justify-start text-sm"}
          >
            <Icon name="help" />
            {!collapsed ? "使用指南" : null}
          </Button>
        </div>
      </div>
    </div>
  );
}

export function AppShell() {
  const { user, logout, logoutAll } = useAuth();
  const { preference: themePref, resolved: resolvedTheme, setPreference: setThemePref, toggle: toggleTheme } = useTheme();
  const toast = useToast();
  const navigate = useNavigate();
  const { pathname, search } = useLocation();
  const navigationType = useNavigationType();
  const chatLayout = /^\/sessions\/[^/]+\/?$/.test(pathname);
  const lastPath = useRef(pathname);
  const mainRef = useRef<HTMLElement>(null);
  const shellRef = useRef<HTMLDivElement>(null);
  const [sidebarCollapsed, setSidebarCollapsed] = useState<boolean>(() => {
    try {
      return window.localStorage.getItem("harness.sidebar.collapsed") === "1";
    } catch {
      return false;
    }
  });
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [confirmLogoutAll, setConfirmLogoutAll] = useState(false);
  const [accountOpen, setAccountOpen] = useState(false);
  const [currentPassword, setCurrentPassword] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [passwordBusy, setPasswordBusy] = useState(false);
  const [passwordError, setPasswordError] = useState<string | null>(null);
  const [exportBusy, setExportBusy] = useState(false);
  const [confirmDeleteAccount, setConfirmDeleteAccount] = useState(false);
  const [deleteBusy, setDeleteBusy] = useState(false);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [helpOpen, setHelpOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const navigationRef = useRef<HTMLDialogElement>(null);
  const isAdmin = user?.role === "admin";
  const isAdminRoute = pathname === "/admin" || pathname.startsWith("/admin/");
  const [navMode, setNavMode] = useState<"workspace" | "admin">(isAdminRoute ? "admin" : "workspace");
  const lastAdminPath = useRef<string>("/admin");
  const lastWorkPath = useRef<string>("/");

  useEffect(() => {
    if (isAdminRoute) {
      lastAdminPath.current = pathname;
      setNavMode("admin");
    } else if (pathname !== "/audit" && !pathname.startsWith("/runs/")) {
      lastWorkPath.current = pathname;
      setNavMode("workspace");
    }
  }, [isAdminRoute, pathname]);

  const switchNavMode = (mode: "workspace" | "admin") => {
    setNavMode(mode);
    if (mode === "admin" && !isAdminRoute) {
      navigate(lastAdminPath.current);
    } else if (mode === "workspace" && isAdminRoute) {
      navigate(lastWorkPath.current);
    }
  };

  const toggleSidebar = () => {
    setSidebarCollapsed((current) => {
      const next = !current;
      try {
        window.localStorage.setItem("harness.sidebar.collapsed", next ? "1" : "0");
      } catch {
        // 忽略存储不可用错误。
      }
      return next;
    });
  };

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        setPaletteOpen((open) => !open);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);

  const sectionPath = pathname.startsWith("/runs/") ? "/audit" : pathname;
  const navItem = workItems.find(({ to }) => (to === "/" ? sectionPath === "/" : sectionPath === to || sectionPath.startsWith(to + "/")));
  const matchedAdminGroup = adminGroups.find((group) => group.items.some((item) => item.to === pathname));
  const adminItem = matchedAdminGroup?.items.find((item) => item.to === pathname);
  const currentLabel = adminItem?.label ?? navItem?.label ?? "工作区";

  useLayoutEffect(() => {
    const changed = lastPath.current !== pathname;
    lastPath.current = pathname;
    if (!changed || navigationType === "POP") return;
    if (typeof window.scrollTo === "function") {
      try {
        window.scrollTo({ top: 0, behavior: "instant" });
      } catch {
        // jsdom 测试环境未实现 window.scrollTo，忽略即可。
      }
    }
    const main = mainRef.current;
    if (!document.querySelector("dialog:modal") && !main?.contains(document.activeElement)) {
      main?.focus({ preventScroll: true });
    }
  }, [pathname, navigationType]);

  useLayoutEffect(() => {
    const viewport = window.visualViewport;
    const shell = shellRef.current;
    if (!chatLayout || !viewport || !shell) return;
    const resize = () => {
      // 放大页面时保留正常文档缩放；软键盘弹出时缩短工作区高度。
      if (viewport.scale === 1) shell.style.setProperty("--chat-viewport", `${viewport.height}px`);
      else shell.style.removeProperty("--chat-viewport");
    };
    resize();
    viewport.addEventListener("resize", resize);
    window.addEventListener("resize", resize);
    return () => {
      viewport.removeEventListener("resize", resize);
      window.removeEventListener("resize", resize);
      shell.style.removeProperty("--chat-viewport");
    };
  }, [chatLayout]);

  useEffect(() => {
    if (navigationRef.current?.open) navigationRef.current.close();
  }, [pathname, search]);

  useEffect(() => {
    const desktop = window.matchMedia?.("(min-width: 1024px)");
    if (!desktop) return;
    const closeOnDesktop = () => {
      if (desktop.matches && navigationRef.current?.open) {
        navigationRef.current?.close();
      }
    };
    desktop.addEventListener("change", closeOnDesktop);
    return () => desktop.removeEventListener("change", closeOnDesktop);
  }, []);

  const closeNav = () => navigationRef.current?.close();
  const openHelp = () => {
    closeNav();
    setHelpOpen(true);
  };
  const closeAccountDrawer = () => {
    setAccountOpen(false);
    setCurrentPassword("");
    setNewPassword("");
    setConfirmPassword("");
    setPasswordError(null);
    setDeleteError(null);
  };
  const submitPasswordChange = async (event: React.FormEvent) => {
    event.preventDefault();
    setPasswordError(null);
    if (newPassword.length < 12) {
      setPasswordError("新密码至少需要 12 个字符。");
      return;
    }
    if (newPassword !== confirmPassword) {
      setPasswordError("两次输入的新密码不一致。");
      return;
    }
    setPasswordBusy(true);
    try {
      await requestJSON<void>("/api/v1/auth/password", {
        method: "POST",
        body: JSON.stringify({ current_password: currentPassword, new_password: newPassword }),
      });
      toast.show("密码已修改，请使用新密码重新登录", "success");
      closeAccountDrawer();
      await logout();
    } catch (failure) {
      setPasswordError(describeError(failure));
    } finally {
      setPasswordBusy(false);
    }
  };
  const exportAccountData = async () => {
    setExportBusy(true);
    try {
      const data = await requestJSON<unknown>("/api/v1/account/export");
      const blob = new Blob([JSON.stringify(data, null, 2)], { type: "application/json" });
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = `account-export-${user?.username ?? "me"}.json`;
      document.body.append(anchor);
      anchor.click();
      anchor.remove();
      URL.revokeObjectURL(url);
      toast.show("个人数据已导出", "success");
    } catch (failure) {
      toast.show(describeError(failure), "danger");
    } finally {
      setExportBusy(false);
    }
  };
  const requestAccountDeletion = async () => {
    setDeleteBusy(true);
    setDeleteError(null);
    try {
      await mutate<unknown>("/api/v1/account/deletion", "POST", {}, crypto.randomUUID());
      toast.show("账号注销请求已提交，即将退出登录", "success");
      setConfirmDeleteAccount(false);
      closeAccountDrawer();
      await logout();
    } catch (failure) {
      setDeleteError(describeError(failure));
    } finally {
      setDeleteBusy(false);
    }
  };

  return (
    <div
      ref={shellRef}
      className={cn(
        "text-ink lg:grid",
        sidebarCollapsed ? "lg:grid-cols-[68px_minmax(0,1fr)]" : "lg:grid-cols-[228px_minmax(0,1fr)]",
        chatLayout ? "h-[var(--chat-viewport,100dvh)] overflow-hidden" : "min-h-screen",
      )}
    >
      <a
        href="#main-content"
        className="sr-only focus:not-sr-only focus:fixed focus:left-4 focus:top-4 focus:z-50 focus:rounded-lg focus:bg-accent focus:px-3 focus:py-2 focus:text-accent-ink"
      >
        跳到主内容
      </a>

      <aside className="sticky top-0 hidden h-dvh overflow-y-auto border-r border-line bg-paper-raised lg:block">
        <WorkspaceNav
          activePath={navItem?.to}
          pathname={pathname}
          isAdmin={isAdmin}
          navMode={navMode}
          collapsed={sidebarCollapsed}
          onModeChange={switchNavMode}
          onHelp={openHelp}
        />
      </aside>
      <dialog
        ref={navigationRef}
        aria-label="工作区导航"
        className="fixed inset-y-0 left-0 m-0 h-dvh max-h-none w-[min(18rem,85vw)] max-w-none overflow-y-auto border-r border-line bg-paper-raised text-ink"
        onClick={(event) => {
          if (event.target === event.currentTarget) {
            closeNav();
          }
        }}
      >
        <WorkspaceNav
          activePath={navItem?.to}
          pathname={pathname}
          isAdmin={isAdmin}
          navMode={navMode}
          onModeChange={(mode) => {
            switchNavMode(mode);
            closeNav();
          }}
          onNavigate={closeNav}
          onClose={closeNav}
          onHelp={openHelp}
        />
      </dialog>

      <div className={cn("min-w-0", chatLayout && "flex h-full min-h-0 flex-col")}>
        <header className={cn("sticky top-0 z-30 flex shrink-0 items-center gap-2 border-b border-line bg-paper/95 px-3 backdrop-blur-sm sm:gap-3 sm:px-6 lg:px-8", chatLayout ? "min-h-12" : "min-h-16")}>
          <Button size="sm" variant="ghost" className="size-10 shrink-0 p-0 lg:hidden" aria-label="打开导航" aria-haspopup="dialog" onClick={() => navigationRef.current?.showModal()}>
            <Icon name="menu" />
          </Button>
          <Button
            size="sm"
            variant="ghost"
            className="hidden size-9 shrink-0 p-0 lg:inline-flex"
            aria-label={sidebarCollapsed ? "展开侧栏" : "收起侧栏"}
            aria-pressed={sidebarCollapsed}
            title={sidebarCollapsed ? "展开侧栏" : "收起侧栏"}
            onClick={toggleSidebar}
          >
            <Icon name="sidebarLeft" className="size-4" />
          </Button>
          <div className="flex min-w-0 items-center gap-2 text-sm">
            {isAdminRoute ? (
              <>
                <Link to="/admin" className="hidden text-muted transition-colors hover:text-accent sm:inline">管理后台</Link>
                {matchedAdminGroup && matchedAdminGroup.title !== "总览" ? (
                  <>
                    <Icon name="chevron" className="hidden size-3.5 shrink-0 text-muted sm:block" />
                    <span className="hidden text-muted md:inline">{matchedAdminGroup.title}</span>
                  </>
                ) : null}
                <Icon name="chevron" className="hidden size-3.5 shrink-0 text-muted sm:block" />
                <span className="truncate font-medium">{currentLabel}</span>
              </>
            ) : (
              <>
                <span className="hidden text-muted sm:inline">工作区</span>
                <Icon name="chevron" className="hidden size-3.5 shrink-0 text-muted sm:block" />
                <span className="truncate font-medium">{currentLabel}</span>
              </>
            )}
          </div>
          <div className="ml-auto flex shrink-0 items-center gap-1.5 sm:gap-2">
            <button
              type="button"
              onClick={() => setPaletteOpen(true)}
              aria-label="打开快捷命令面板"
              title="搜索或跳转 (⌘K / Ctrl+K)"
              className="inline-flex min-h-9 items-center gap-2 rounded-lg border border-line bg-paper-raised px-2.5 text-xs text-muted transition-colors hover:border-line-strong hover:text-ink"
            >
              <Icon name="search" className="size-3.5" />
              <span className="hidden md:inline">搜索或跳转…</span>
              <kbd className="hidden rounded border border-line bg-paper px-1 py-0.5 font-mono text-[10px] sm:inline">⌘K</kbd>
            </button>
            {isAdmin ? (
              isAdminRoute ? (
                <Link
                  to="/"
                  className="inline-flex min-h-9 items-center gap-1.5 rounded-lg border border-line-strong bg-paper-raised px-3 text-xs font-medium text-ink-soft transition-colors hover:border-accent hover:text-accent"
                >
                  <Icon name="back" className="size-3.5" />
                  <span className="hidden sm:inline">返回工作区</span>
                </Link>
              ) : (
                <Link
                  to={lastAdminPath.current}
                  className="inline-flex min-h-9 items-center gap-1.5 rounded-lg border border-line-strong bg-paper-raised px-3 text-xs font-medium text-ink-soft transition-colors hover:border-accent hover:text-accent"
                >
                  <Icon name="shield" className="size-3.5" />
                  <span className="hidden sm:inline">管理后台</span>
                </Link>
              )
            ) : null}
            <DropdownMenu
              label="账户菜单"
              indicator
              panelClassName="w-60 p-3"
              triggerClassName="min-h-10 px-2 text-ink-soft hover:bg-paper-deep hover:text-ink"
              trigger={
                <>
                  <span aria-hidden className="grid size-7 place-items-center rounded-full border border-accent/25 bg-accent-soft text-xs text-accent">
                    {(user?.username ?? "?").slice(0, 1).toUpperCase()}
                  </span>
                  <span className="sr-only max-w-28 truncate sm:not-sr-only">{user?.username ?? "账户"}</span>
                </>
              }
            >
              <div className="flex items-center justify-between gap-2">
                <div className="min-w-0">
                  <p className="truncate text-sm font-medium text-ink">{user?.username ?? "未登录"}</p>
                  <p className="text-[11px] text-muted">{user?.role === "admin" ? "管理员" : "普通用户"}</p>
                </div>
                <Badge tone={user?.status === "disabled" ? "danger" : "success"}>{user?.status === "disabled" ? "已禁用" : "在线"}</Badge>
              </div>
              <div className="mt-3 border-t border-line pt-2.5">
                <p className="mb-1.5 px-1 text-[11px] font-medium text-muted">外观主题</p>
                <div role="radiogroup" aria-label="外观主题" className="grid grid-cols-3 gap-1 rounded-lg bg-paper p-0.5">
                  {([
                    { value: "light", label: "浅色", icon: "sun" },
                    { value: "dark", label: "深色", icon: "moon" },
                    { value: "system", label: "系统", icon: "monitor" },
                  ] as Array<{ value: ThemePreference; label: string; icon: IconName }>).map((option) => (
                    <button
                      key={option.value}
                      type="button"
                      role="radio"
                      aria-checked={themePref === option.value}
                      onClick={() => setThemePref(option.value)}
                      className={cn(
                        "flex min-h-8 items-center justify-center gap-1 rounded-md px-1.5 text-xs font-medium transition-colors",
                        themePref === option.value ? "bg-paper-raised text-accent ring-1 ring-line" : "text-muted hover:text-ink",
                      )}
                    >
                      <Icon name={option.icon} className="size-3.5" />
                      {option.label}
                    </button>
                  ))}
                </div>
              </div>
              <div className="mt-2.5 flex flex-col gap-0.5 border-t border-line pt-2">
                <MenuItem icon="settings" onClick={() => setAccountOpen(true)}>账户安全与数据</MenuItem>
                <MenuItem icon="logout" onClick={() => void logout()}>注销当前设备</MenuItem>
                <MenuItem icon="logout" danger onClick={() => setConfirmLogoutAll(true)}>注销全部设备</MenuItem>
              </div>
            </DropdownMenu>
          </div>
        </header>

        <main id="main-content" ref={mainRef} tabIndex={-1} className={cn("w-full focus:outline-none", chatLayout ? "flex min-h-0 min-w-0 flex-1 flex-col" : "mx-auto max-w-[1520px] px-4 py-6 sm:px-6 sm:py-8 lg:px-8")}>
          <Outlet />
        </main>
      </div>

      <CommandPalette
        open={paletteOpen}
        onClose={() => setPaletteOpen(false)}
        isAdmin={isAdmin}
        onToggleTheme={toggleTheme}
        resolvedTheme={resolvedTheme}
        onOpenAccount={() => setAccountOpen(true)}
        onOpenHelp={openHelp}
      />
      <HelpSheet open={helpOpen} onClose={() => setHelpOpen(false)} />
      {accountOpen ? (
        <FormDrawer
          title="账户安全与数据"
          submitLabel="修改密码"
          busy={passwordBusy}
          dirty={Boolean(currentPassword || newPassword || confirmPassword)}
          error={passwordError}
          onSubmit={submitPasswordChange}
          onCancel={closeAccountDrawer}
        >
          <div className="sm:col-span-2">
            <Field label="当前密码">
              <Input
                type="password"
                autoComplete="current-password"
                value={currentPassword}
                onChange={(event) => setCurrentPassword(event.target.value)}
                required
              />
            </Field>
          </div>
          <Field label="新密码" hint="至少 12 个字符；修改后所有设备需重新登录。">
            <Input
              type="password"
              autoComplete="new-password"
              value={newPassword}
              onChange={(event) => setNewPassword(event.target.value)}
              required
              minLength={12}
            />
          </Field>
          <Field label="确认新密码">
            <Input
              type="password"
              autoComplete="new-password"
              value={confirmPassword}
              onChange={(event) => setConfirmPassword(event.target.value)}
              required
              minLength={12}
            />
          </Field>
          <div className="mt-2 flex flex-col gap-3 border-t border-line pt-4 sm:col-span-2">
            <p className="text-xs font-medium text-ink">个人数据与账号注销</p>
            <p className="text-xs leading-5 text-muted">
              你可以随时导出脱敏后的会话、摘要、事实、记忆与助手配置 JSON；注销账号会异步清理全部个人业务数据并匿名化账号记录。
            </p>
            <div className="flex flex-wrap gap-2">
              <Button type="button" size="sm" variant="secondary" loading={exportBusy} onClick={() => void exportAccountData()}>
                导出个人数据 JSON
              </Button>
              <Button
                type="button"
                size="sm"
                variant="danger"
                onClick={() => {
                  setDeleteError(null);
                  setConfirmDeleteAccount(true);
                }}
              >
                申请注销账号
              </Button>
            </div>
          </div>
        </FormDrawer>
      ) : null}
      <ConfirmDialog
        open={confirmDeleteAccount}
        title="确认注销当前账号？"
        description="提交后系统会异步删除你的全部会话、助手、个人技能与记忆，并将账号匿名化，操作不可恢复。系统最后一位活跃管理员无法直接注销。"
        confirmLabel="确认注销账号"
        busy={deleteBusy}
        onCancel={() => {
          setConfirmDeleteAccount(false);
          setDeleteError(null);
        }}
        onConfirm={() => void requestAccountDeletion()}
      >
        {deleteError ? <p role="alert" className="text-xs text-rust">{deleteError}</p> : null}
      </ConfirmDialog>
      <ConfirmDialog
        open={confirmLogoutAll}
        title="注销全部设备？"
        description="所有设备的刷新令牌都会被撤销，其他标签页需要重新登录。"
        confirmLabel="确认注销全部"
        busy={busy}
        onCancel={() => setConfirmLogoutAll(false)}
        onConfirm={async () => {
          setBusy(true);
          try {
            await logoutAll();
          } finally {
            setBusy(false);
            setConfirmLogoutAll(false);
          }
        }}
      />
    </div>
  );
}

// ProtectedRoute 在会话恢复完成后决定放行或跳转登录。
export function ProtectedRoute({ children }: { children: ReactNode }) {
  const { status } = useAuth();
  if (status === "loading") {
    return (
      <div className="flex min-h-screen items-center justify-center bg-paper text-sm text-muted" role="status">
        正在恢复会话…
      </div>
    );
  }
  if (status === "anonymous") {
    return <Navigate to="/login" replace />;
  }
  return <>{children}</>;
}

// AdminRoute 在非管理员访问管理页面时给出明确拒绝。
export function AdminRoute({ children }: { children: ReactNode }) {
  const { user } = useAuth();
  if (user?.role !== "admin") {
    return (
      <EmptyState title="需要管理员权限" description="当前账号无权访问管理后台。" />
    );
  }
  return <>{children}</>;
}
