-- 助手工具审批模式：require_approval（默认，按工具风险等级人工审批）或 auto（全自动，所有工具免审批）。
ALTER TABLE agents
  ADD COLUMN IF NOT EXISTS approval_mode text NOT NULL DEFAULT 'require_approval'
  CHECK (approval_mode IN ('require_approval', 'auto'));
COMMENT ON COLUMN agents.approval_mode IS '工具审批模式：require_approval（需要审批，默认）或 auto（全自动，无需审批）';
