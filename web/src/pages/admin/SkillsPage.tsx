// Skill 模板管理：提示词模板与参数 Schema，管理员维护平台级能力。
import { useRef, useState } from "react";
import { FormDrawer } from "../../components/FormDrawer";
import { Icon } from "../../components/Icon";
import { SkillBundlePanel } from "../../components/SkillBundlePanel";
import { useToast } from "../../components/Toast";
import { Badge, Button, Callout, Card, ConfirmDialog, EmptyState, ErrorBanner, Field, Input, LoadingState, MenuItem, PageHeader, Pager, RowMenu, Select, Textarea } from "../../components/ui";
import { mutate, requestJSON, uploadSkillPackage } from "../../lib/api";
import { describeError } from "../../lib/errors";
import { parseSkillPackage } from "../../lib/skillPackage";
import { formatDateTime, statusLabel, statusTone } from "../../lib/format";
import { useClientPage, useRemote } from "../../lib/hooks";
import type { Page, Skill, SkillStatus } from "../../lib/types";

interface SkillFormState {
  name: string;
  description: string;
  promptTemplate: string;
  parameters: string;
  status: SkillStatus;
}

const emptySkill: SkillFormState = { name: "", description: "", promptTemplate: "", parameters: "{}", status: "draft" };

function SkillForm({ initial, onSaved, onCancel }: { initial: Skill | null; onSaved: () => void; onCancel: () => void }) {
  const initialForm: SkillFormState =
    initial
      ? { name: initial.name, description: initial.description, promptTemplate: initial.prompt_template, parameters: JSON.stringify(initial.parameters ?? {}, null, 2), status: initial.status }
      : emptySkill;
  const [form, setForm] = useState(initialForm);
  const toast = useToast();
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (event: React.FormEvent) => {
    event.preventDefault();
    setBusy(true);
    setError(null);
    try {
      let parameters: Record<string, unknown>;
      try {
        parameters = JSON.parse(form.parameters || "{}") as Record<string, unknown>;
      } catch {
        throw new Error("参数 JSON 格式错误");
      }
      const body = {
        name: form.name.trim(),
        description: form.description.trim(),
        prompt_template: form.promptTemplate,
        parameters,
        status: form.status,
      };
      if (initial) {
        await mutate<Skill>(`/api/v1/skills/${initial.id}`, "PUT", body, crypto.randomUUID());
      } else {
        await mutate<Skill>("/api/v1/skills", "POST", body, crypto.randomUUID());
      }
      toast.show(initial ? "修改已保存" : "已创建技能", "success");
      onSaved();
    } catch (submitError) {
      setError(submitError instanceof Error && submitError.message === "参数 JSON 格式错误" ? submitError.message : describeError(submitError));
    } finally {
      setBusy(false);
    }
  };

  return (
    <FormDrawer
      title={initial ? `编辑技能：${initial.name}` : "新建技能"}
      submitLabel={initial ? "保存修改" : "创建技能"}
      busy={busy}
      dirty={JSON.stringify(form) !== JSON.stringify(initialForm)}
      error={error}
      onSubmit={submit}
      onCancel={onCancel}
    >
      <Field label="技能名称">
        <Input value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} required maxLength={128} placeholder="例如：需求结构化、代码审查清单" />
      </Field>
      <Field label="状态">
        <Select value={form.status} onChange={(event) => setForm({ ...form, status: event.target.value as SkillStatus })}>
          <option value="draft">草稿</option>
          <option value="published">发布</option>
          <option value="disabled">停用</option>
        </Select>
      </Field>
      <div className="sm:col-span-2">
        <Field label="一句话说明">
          <Input value={form.description} onChange={(event) => setForm({ ...form, description: event.target.value })} maxLength={512} placeholder="例如：把零散需求整理成带优先级的清单" />
        </Field>
      </div>
      <div className="sm:col-span-2">
        <Field label="技能说明">
          <Textarea className="min-h-40 text-xs" value={form.promptTemplate} onChange={(event) => setForm({ ...form, promptTemplate: event.target.value })} required spellCheck={false} />
        </Field>
      </div>
      <div className="sm:col-span-2">
        <Field label="参数定义（JSON Schema，可选）">
          <Textarea className="min-h-28 font-mono text-xs" value={form.parameters} onChange={(event) => setForm({ ...form, parameters: event.target.value })} spellCheck={false} />
        </Field>
      </div>
    </FormDrawer>
  );
}

export default function SkillsPage() {
  const skills = useRemote(() => requestJSON<Page<Skill>>("/api/v1/skills"), []);
  const [editing, setEditing] = useState<Skill | null | "new">(null);
  const [deleting, setDeleting] = useState<Skill | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [importing, setImporting] = useState(false);
  const [importError, setImportError] = useState<string | null>(null);
  const [importNote, setImportNote] = useState<string | null>(null);
  const [bundleSkill, setBundleSkill] = useState<Skill | null>(null);
  const [search, setSearch] = useState("");
  const [statusFilter, setStatusFilter] = useState<"" | SkillStatus>("");
  const importRef = useRef<HTMLInputElement | null>(null);
  const skillItems = skills.data?.items ?? [];
  const normalizedSearch = search.trim().toLowerCase();
  const filteredSkills = skillItems.filter((skill) => {
    if (statusFilter && skill.status !== statusFilter) return false;
    if (!normalizedSearch) return true;
    return `${skill.name} ${skill.description}`.toLowerCase().includes(normalizedSearch);
  });
  const paging = useClientPage(filteredSkills, 10);

  // importPackage 解析 SKILL 包后直接创建草稿并打开编辑器，用户确认后再发布。
  const importPackage = async (file: File) => {
    setImporting(true);
    setImportError(null);
    setImportNote(null);
    try {
      // zip 交由后端整包解析，完整保留多文件夹与脚本；其余格式沿用前端解析。
      if (file.name.toLowerCase().endsWith(".zip")) {
        const created = await uploadSkillPackage<Skill>("/api/v1/skills/import", file);
        skills.reload();
        // 同名技能按覆盖导入：已发布技能保持发布状态，新导入的草稿才提示发布。
        setImportNote(`已导入「${created.name}」，文件与脚本已保存${created.status === "published" ? "" : "；请检查后发布"}。`);
        return;
      }
      const parsed = await parseSkillPackage(file);
      const created = await mutate<Skill>("/api/v1/skills", "POST", {
        name: parsed.name,
        description: parsed.description,
        prompt_template: parsed.promptTemplate,
        parameters: parsed.parameters,
        status: "draft",
      }, crypto.randomUUID());
      skills.reload();
      setEditing(created);
      setImportNote(parsed.notes.length > 0 ? parsed.notes.join(" ") : `已导入「${created.name}」，请检查内容后发布。`);
    } catch (failure) {
      setImportError(failure instanceof Error && failure.message ? failure.message : describeError(failure));
    } finally {
      setImporting(false);
      if (importRef.current) {
        importRef.current.value = "";
      }
    }
  };

  const remove = async () => {
    if (!deleting) {
      return;
    }
    setBusy(true);
    setDeleteError(null);
    try {
      await mutate<void>(`/api/v1/skills/${deleting.id}`, "DELETE");
      setDeleting(null);
      skills.reload();
    } catch (failure) {
      setDeleteError(describeError(failure));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title="平台技能"
        actions={
          <>
            <input
              ref={importRef}
              type="file"
              accept=".zip,.md,.markdown,.txt,.json"
              className="hidden"
              onChange={(event) => {
                const file = event.target.files?.[0];
                if (file) {
                  void importPackage(file);
                }
              }}
            />
            <Button variant="secondary" loading={importing} onClick={() => importRef.current?.click()}>
              导入 SKILL 包
            </Button>
            <Button onClick={() => setEditing("new")}>新建技能</Button>
          </>
        }
      />
      {skills.error ? <ErrorBanner message={skills.error} onRetry={skills.reload} /> : null}
      {importError ? <ErrorBanner message={importError} /> : null}
      {importNote ? <Callout tone="success">{importNote}</Callout> : null}
      {editing ? <SkillForm initial={editing === "new" ? null : editing} onCancel={() => setEditing(null)} onSaved={() => { setEditing(null); skills.reload(); }} /> : null}
      <Card
        title="已有技能"
        description={normalizedSearch || statusFilter ? `筛选命中 ${filteredSkills.length} / 共 ${skillItems.length} 个技能` : `共 ${skillItems.length} 个技能`}
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <div className="relative w-44">
              <Icon name="search" className="pointer-events-none absolute left-3 top-1/2 size-3.5 -translate-y-1/2 text-muted" />
              <Input
                value={search}
                onChange={(event) => { setSearch(event.target.value); paging.setPage(1); }}
                placeholder="搜索技能名称/说明"
                aria-label="搜索平台技能"
                className="pl-8"
              />
            </div>
            <div className="w-28">
              <Select
                value={statusFilter}
                onChange={(event) => { setStatusFilter(event.target.value as "" | SkillStatus); paging.setPage(1); }}
                aria-label="按状态筛选技能"
              >
                <option value="">全部状态</option>
                <option value="published">已发布</option>
                <option value="draft">草稿</option>
                <option value="disabled">已停用</option>
              </Select>
            </div>
          </div>
        }
      >
        {skills.loading && !skills.data ? (
          <LoadingState />
        ) : filteredSkills.length > 0 ? (
          <div className="flex flex-col gap-3">
            {paging.pageItems.map((skill) => (
              <article key={skill.id} className="rounded-lg border border-line bg-paper-deep/40 p-4">
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-ink">{skill.name}</h3>
                      <Badge tone="neutral">v{skill.version}</Badge>
                      <Badge tone={statusTone(skill.status)}>{statusLabel(skill.status)}</Badge>
                      {skill.bundle ? <Badge tone="info">技能包 · {skill.bundle.file_count} 文件</Badge> : null}
                      {skill.bundle?.has_scripts ? <Badge tone={skill.bundle.execution_enabled ? "warning" : "neutral"}>{skill.bundle.execution_enabled ? "脚本可执行" : "含脚本"}</Badge> : null}
                    </div>
                    <p className="mt-1 text-xs text-muted">{skill.description || "无描述"}</p>
                    <p className="mt-1 text-[11px] text-muted">更新于 {formatDateTime(skill.updated_at)}</p>
                  </div>
                  <div className="flex items-center gap-2">
                    <Button size="sm" variant="ghost" onClick={() => setEditing(skill)}>编辑</Button>
                    {skill.bundle ? (
                      <Button size="sm" variant="secondary" onClick={() => setBundleSkill(skill)}>文件</Button>
                    ) : null}
                    <RowMenu name={skill.name}>
                      <MenuItem icon="edit" onClick={() => setEditing(skill)}>编辑</MenuItem>
                      <MenuItem icon="trash" danger onClick={() => { setDeleting(skill); setDeleteError(null); }}>删除</MenuItem>
                    </RowMenu>
                  </div>
                </div>
                <details className="mt-3 text-xs text-muted">
                  <summary className="cursor-pointer text-muted">查看提示词模板</summary>
                  <pre className="mt-2 overflow-x-auto whitespace-pre-wrap rounded border border-line bg-paper-raised p-3 font-mono text-[11px] text-ink-soft">{skill.prompt_template}</pre>
                </details>
                {skill.bundle && bundleSkill?.id === skill.id ? (
                  <div className="mt-3">
                    <SkillBundlePanel
                      basePath="/api/v1/skills"
                      skillId={skill.id}
                      skillName={skill.name}
                      bundle={skill.bundle}
                      onClose={() => setBundleSkill(null)}
                      onExecutionChanged={() => skills.reload()}
                    />
                  </div>
                ) : null}
              </article>
            ))}
          </div>
        ) : (
          <EmptyState title="还没有技能" description="创建一段做事说明，之后可以在助手中勾选使用。" action={<Button size="sm" onClick={() => setEditing("new")}>新建技能</Button>} />
        )}
        <Pager page={paging.page} totalPages={paging.totalPages} total={filteredSkills.length} busy={skills.loading} onChange={paging.setPage} />
      </Card>
      <ConfirmDialog
        open={deleting !== null}
        title={`删除 Skill ${deleting?.name ?? ""}？`}
        description="被已发布 Agent 引用的 Skill 无法删除。"
        confirmLabel="确认删除"
        busy={busy}
        onCancel={() => setDeleting(null)}
        onConfirm={() => void remove()}
      >
        {deleteError ? <p role="alert" className="text-xs text-rust">{deleteError}</p> : null}
      </ConfirmDialog>
    </div>
  );
}
