// 一次性改密令牌重设密码页：消费管理员签发的 15 分钟有效令牌。
import { useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { AuthFrame } from "../components/AuthFrame";
import { Button, Callout, Field, Input } from "../components/ui";
import { requestJSON } from "../lib/api";
import { describeError } from "../lib/errors";

export default function ResetPasswordPage() {
  const [params] = useSearchParams();
  const [token, setToken] = useState(() => params.get("token") ?? "");
  const [newPassword, setNewPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState(false);

  const submit = async (event: React.FormEvent) => {
    event.preventDefault();
    setError(null);
    if (newPassword.length < 12) {
      setError("新密码至少需要 12 个字符。");
      return;
    }
    if (newPassword !== confirmPassword) {
      setError("两次输入的新密码不一致。");
      return;
    }
    setBusy(true);
    try {
      await requestJSON<void>("/api/v1/auth/password/reset", {
        method: "POST",
        body: JSON.stringify({ token: token.trim(), new_password: newPassword }),
      });
      setDone(true);
    } catch (failure) {
      setError(describeError(failure));
    } finally {
      setBusy(false);
    }
  };

  return (
    <AuthFrame
      title="重设密码"
      description="输入管理员提供的一次性改密令牌，设置新的登录密码。"
      footer={<p className="text-xs text-muted">想起密码了？<Link to="/login" className="text-accent underline">返回登录</Link></p>}
    >
      {done ? (
        <div className="flex flex-col gap-4">
          <Callout tone="success" title="密码已重设">
            新密码已生效，原有登录会话已全部撤销。请使用新密码重新登录。
          </Callout>
          <Link
            to="/login"
            className="inline-flex h-10 w-full items-center justify-center rounded-lg bg-accent px-4 text-sm font-medium text-accent-ink transition hover:opacity-90"
          >
            前往登录
          </Link>
        </div>
      ) : (
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <Field label="重置令牌" hint="一次性有效，过期后需由管理员重新签发。">
            <Input
              value={token}
              onChange={(event) => setToken(event.target.value)}
              required
              autoComplete="one-time-code"
              placeholder="粘贴管理员提供的重置令牌"
            />
          </Field>
          <Field label="新密码" hint="至少 12 个字符，建议包含字母、数字与符号。">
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
          {error ? (
            <p role="alert" className="rounded-lg border border-rust bg-rust-soft px-3 py-2 text-xs text-rust">
              {error}
            </p>
          ) : null}
          <Button type="submit" loading={busy} disabled={!token.trim() || newPassword.length < 12 || !confirmPassword}>
            确认重设密码
          </Button>
        </form>
      )}
    </AuthFrame>
  );
}
