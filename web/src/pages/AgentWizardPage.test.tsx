import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { createMemoryRouter } from "react-router-dom";
import App, { appRoutes } from "../App";

beforeEach(() => {
  const NativeRequest = Request;
  vi.stubGlobal("Request", class extends NativeRequest {
    constructor(input: RequestInfo | URL, init?: RequestInit) {
      super(input, { ...init, signal: undefined });
    }
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
  document.cookie = "harness_csrf=; Max-Age=0; path=/";
});

function jsonResponse(body: unknown, status = 200) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ "Content-Type": "application/json" }),
    json: () => Promise.resolve(body),
    text: () => Promise.resolve(JSON.stringify(body)),
  };
}

const sessionPayload = {
  user: { id: "u-1", username: "alice", role: "user", status: "active" },
  access_token: "access",
  token_type: "Bearer",
  access_expires_at: "2026-12-31T12:15:00Z",
  refresh_expires_at: "2026-12-31T12:00:00Z",
  csrf_token: "csrf",
};

const policyPayload = {
  items: [{
    id: "pol-1",
    name: "默认策略",
    version: 1,
    min_context_tokens: 1000000,
    rules: {},
    status: "published",
    candidates: [{ model_id: "m-1", priority: 1 }],
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
  }],
  next_cursor: null,
};

const builtinToolsPayload = {
  items: [
    { name: "shell_exec", label: "命令执行", description: "执行命令", risk_level: "high", enabled: true },
    { name: "fs_read_file", label: "读取文件", description: "读取文件", risk_level: "low", enabled: true },
  ],
};

describe("AgentWizardPage approval_mode", () => {
  it("defaults to require_approval and submits auto when selected during creation", async () => {
    const submittedBodies: Array<Record<string, unknown>> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url.endsWith("/api/v1/auth/csrf")) return Promise.resolve(jsonResponse({ csrf_token: "csrf" }));
        if (url.endsWith("/api/v1/auth/refresh")) return Promise.resolve(jsonResponse(sessionPayload));
        if (url.endsWith("/api/v1/catalog/model-policies")) return Promise.resolve(jsonResponse(policyPayload));
        if (url.endsWith("/api/v1/builtin-tools")) return Promise.resolve(jsonResponse(builtinToolsPayload));
        if (url.endsWith("/api/v1/agents") && method === "POST") {
          const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
          submittedBodies.push(body);
          return Promise.resolve(jsonResponse({ id: "agent-new", ...body, status: "draft" }, 201));
        }
        return Promise.resolve(jsonResponse({ items: [], next_cursor: null }));
      }),
    );

    render(<App router={createMemoryRouter(appRoutes, { initialEntries: ["/agents/new"] })} />);

    const nameInput = await screen.findByPlaceholderText(/需求整理助手/);
    fireEvent.change(nameInput, { target: { value: "全自动研发助手" } });
    fireEvent.click(screen.getByRole("button", { name: /下一步/ }));

    const requireApprovalRadio = await screen.findByRole("radio", { name: "需要审批" });
    const autoRadio = screen.getByRole("radio", { name: "全自动（无需任何审批）" });
    expect(requireApprovalRadio).toBeChecked();
    expect(autoRadio).not.toBeChecked();

    fireEvent.click(autoRadio);
    expect(autoRadio).toBeChecked();

    const standardProfileRadio = screen.getByRole("radio", { name: "标准对话档位" });
    const longRunningRadio = screen.getByRole("radio", { name: "长程工程任务档位" });
    expect(standardProfileRadio).toBeChecked();
    fireEvent.click(longRunningRadio);
    expect(longRunningRadio).toBeChecked();

    fireEvent.click(screen.getByRole("button", { name: "保存草稿" }));
    await waitFor(() => expect(submittedBodies.length).toBe(1));
    expect(submittedBodies[0].approval_mode).toBe("auto");
    expect(submittedBodies[0].execution_profile).toBe("long_running");
  });

  it("loads existing auto approval_mode when editing and allows switching back to require_approval", async () => {
    const updatedBodies: Array<Record<string, unknown>> = [];
    const existingDraft = {
      id: "agent-1",
      user_id: "u-1",
      name: "已有草稿",
      description: "测试",
      mode: "react",
      approval_mode: "auto",
      model_policy_id: "pol-1",
      model_policy_version: 1,
      version: 1,
      config_snapshot: null,
      skill_ids: [],
      user_skill_ids: [],
      mcp_ids: [],
      builtin_tools: ["shell_exec", "fs_read_file"],
      status: "draft",
      created_at: "2026-12-01T00:00:00Z",
      updated_at: "2026-12-01T00:00:00Z",
    };

    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation((input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url.endsWith("/api/v1/auth/csrf")) return Promise.resolve(jsonResponse({ csrf_token: "csrf" }));
        if (url.endsWith("/api/v1/auth/refresh")) return Promise.resolve(jsonResponse(sessionPayload));
        if (url.endsWith("/api/v1/catalog/model-policies")) return Promise.resolve(jsonResponse(policyPayload));
        if (url.endsWith("/api/v1/builtin-tools")) return Promise.resolve(jsonResponse(builtinToolsPayload));
        if (url.endsWith("/api/v1/agents/agent-1") && method === "GET") return Promise.resolve(jsonResponse(existingDraft));
        if (url.endsWith("/api/v1/agents/agent-1") && method === "PUT") {
          const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
          updatedBodies.push(body);
          return Promise.resolve(jsonResponse({ ...existingDraft, ...body }));
        }
        return Promise.resolve(jsonResponse({ items: [], next_cursor: null }));
      }),
    );

    render(<App router={createMemoryRouter(appRoutes, { initialEntries: ["/agents/agent-1/edit"] })} />);

    await screen.findByDisplayValue("已有草稿");
    fireEvent.click(screen.getByRole("button", { name: /下一步/ }));

    const requireApprovalRadio = await screen.findByRole("radio", { name: "需要审批" });
    const autoRadio = screen.getByRole("radio", { name: "全自动（无需任何审批）" });
    expect(autoRadio).toBeChecked();

    fireEvent.click(requireApprovalRadio);
    expect(requireApprovalRadio).toBeChecked();

    fireEvent.click(screen.getByRole("button", { name: "保存草稿" }));
    await waitFor(() => expect(updatedBodies.length).toBe(1));
    expect(updatedBodies[0].approval_mode).toBe("require_approval");
  });
});
