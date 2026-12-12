// 模型接入三步联动步骤条：串联 模型服务 → 可用模型 → 选模规则，减少跨页查找成本。
import { Link } from "react-router-dom";
import { Icon } from "./Icon";
import { cn } from "./ui";

const steps = [
  { step: 1 as const, to: "/admin/providers", label: "模型服务" },
  { step: 2 as const, to: "/admin/models", label: "可用模型" },
  { step: 3 as const, to: "/admin/policies", label: "选模规则" },
];

export function AdminSetupStepper({ current }: { current: 1 | 2 | 3 }) {
  return (
    <nav aria-label="模型接入步骤" className="grid gap-2 rounded-xl border border-line bg-paper-raised p-1.5 sm:grid-cols-3">
      {steps.map((item) => {
        const active = item.step === current;
        const passed = item.step < current;
        return (
          <Link
            key={item.to}
            to={item.to}
            aria-current={active ? "step" : undefined}
            className={cn(
              "flex items-center gap-2.5 rounded-lg px-3 py-2 text-xs font-semibold transition-colors",
              active
                ? "bg-accent-soft text-accent ring-1 ring-accent/25"
                : "text-ink-soft hover:bg-paper-deep hover:text-ink",
            )}
          >
            <span
              aria-hidden="true"
              className={cn(
                "grid size-5 shrink-0 place-items-center rounded-full border text-[11px] font-semibold tabular-nums",
                active
                  ? "border-accent bg-accent text-accent-ink"
                  : passed
                    ? "border-accent/40 bg-accent-soft text-accent"
                    : "border-line-strong text-muted",
              )}
            >
              {passed ? <Icon name="check" className="size-3" /> : item.step}
            </span>
            <span className="truncate">{item.label}</span>
          </Link>
        );
      })}
    </nav>
  );
}
