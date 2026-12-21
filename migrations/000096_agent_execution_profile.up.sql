-- 助手执行档位：standard（默认标准预算）或 long_running（长程任务扩展预算）。
ALTER TABLE agents
  ADD COLUMN IF NOT EXISTS execution_profile text NOT NULL DEFAULT 'standard'
  CHECK (execution_profile IN ('standard', 'long_running'));
COMMENT ON COLUMN agents.execution_profile IS '执行档位：standard（标准预算，默认）或 long_running（长程任务扩展预算）';
