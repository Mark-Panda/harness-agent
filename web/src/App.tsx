// 应用路由：公开认证页 + 受保护工作台与管理后台（按路由懒加载拆包）。
import { Suspense, lazy, type ReactNode } from "react";
import { createBrowserRouter, createRoutesFromElements, Route, RouterProvider } from "react-router-dom";
import { AdminRoute, AppShell, ProtectedRoute } from "./components/AppShell";
import { EmptyState, LoadingState } from "./components/ui";
import { ToastProvider } from "./components/Toast";
import { AuthProvider } from "./lib/auth";
import { ThemeProvider } from "./lib/theme";

const AgentWizardPage = lazy(() => import("./pages/AgentWizardPage"));
const AgentsPage = lazy(() => import("./pages/AgentsPage"));
const AuditPage = lazy(() => import("./pages/AuditPage"));
const ChatPage = lazy(() => import("./pages/ChatPage"));
const TenantFeishuBotsPage = lazy(() => import("./pages/FeishuBotsPage"));
const HomePage = lazy(() => import("./pages/HomePage"));
const LoginPage = lazy(() => import("./pages/LoginPage"));
const MemoryGraphPage = lazy(() => import("./pages/MemoryGraphPage"));
const RegisterPage = lazy(() => import("./pages/RegisterPage"));
const ResetPasswordPage = lazy(() => import("./pages/ResetPasswordPage"));
const RunPage = lazy(() => import("./pages/RunPage"));
const SessionsPage = lazy(() => import("./pages/SessionsPage"));
const UserSkillsPage = lazy(() => import("./pages/UserSkillsPage"));
const AdminAgentsPage = lazy(() => import("./pages/admin/AdminAgentsPage"));
const AdminOverviewPage = lazy(() => import("./pages/admin/AdminOverviewPage"));
const MCPsPage = lazy(() => import("./pages/admin/MCPsPage"));
const ModelsPage = lazy(() => import("./pages/admin/ModelsPage"));
const PoliciesPage = lazy(() => import("./pages/admin/PoliciesPage"));
const ProvidersPage = lazy(() => import("./pages/admin/ProvidersPage"));
const SkillsPage = lazy(() => import("./pages/admin/SkillsPage"));
const UsersPage = lazy(() => import("./pages/admin/UsersPage"));
const FeishuBotsPage = lazy(() => import("./pages/admin/FeishuBotsPage"));

function lazyPage(node: ReactNode) {
  return <Suspense fallback={<LoadingState label="正在加载页面" />}>{node}</Suspense>;
}

export const appRoutes = createRoutesFromElements(
  <>
    <Route path="/login" element={lazyPage(<LoginPage />)} />
    <Route path="/register" element={lazyPage(<RegisterPage />)} />
    <Route path="/reset-password" element={lazyPage(<ResetPasswordPage />)} />
    <Route
      element={
        <ProtectedRoute>
          <AppShell />
        </ProtectedRoute>
      }
    >
      <Route path="/" element={lazyPage(<HomePage />)} />
      <Route path="/agents" element={lazyPage(<AgentsPage />)} />
      <Route path="/skills" element={lazyPage(<UserSkillsPage />)} />
      <Route path="/agents/new" element={lazyPage(<AgentWizardPage />)} />
      <Route path="/feishu-bots" element={lazyPage(<TenantFeishuBotsPage />)} />
      <Route path="/agents/:agentId/edit" element={lazyPage(<AgentWizardPage />)} />
      <Route path="/sessions" element={lazyPage(<SessionsPage />)} />
      <Route path="/memory" element={lazyPage(<MemoryGraphPage />)} />
      <Route path="/sessions/:sessionId" element={lazyPage(<ChatPage />)} />
      <Route path="/audit" element={lazyPage(<AuditPage />)} />
      <Route path="/runs/:runId" element={lazyPage(<RunPage />)} />
      <Route path="/admin" element={<AdminRoute>{lazyPage(<AdminOverviewPage />)}</AdminRoute>} />
      <Route path="/admin/providers" element={<AdminRoute>{lazyPage(<ProvidersPage />)}</AdminRoute>} />
      <Route path="/admin/models" element={<AdminRoute>{lazyPage(<ModelsPage />)}</AdminRoute>} />
      <Route path="/admin/policies" element={<AdminRoute>{lazyPage(<PoliciesPage />)}</AdminRoute>} />
      <Route path="/admin/skills" element={<AdminRoute>{lazyPage(<SkillsPage />)}</AdminRoute>} />
      <Route path="/admin/mcps" element={<AdminRoute>{lazyPage(<MCPsPage />)}</AdminRoute>} />
      <Route path="/admin/feishu-bots" element={<AdminRoute>{lazyPage(<FeishuBotsPage />)}</AdminRoute>} />
      <Route path="/admin/users" element={<AdminRoute>{lazyPage(<UsersPage />)}</AdminRoute>} />
      <Route path="/admin/agents" element={<AdminRoute>{lazyPage(<AdminAgentsPage />)}</AdminRoute>} />
      <Route path="*" element={<EmptyState title="页面不存在" description="请从工作区导航重新进入所需功能。" />} />
    </Route>
  </>,
);

const browserRouter = createBrowserRouter(appRoutes);

export default function App({ router = browserRouter }: { router?: typeof browserRouter } = {}) {
  return (
    <ThemeProvider>
      <AuthProvider>
        <ToastProvider>
          <RouterProvider router={router} />
        </ToastProvider>
      </AuthProvider>
    </ThemeProvider>
  );
}
