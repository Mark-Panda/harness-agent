-- 为群聊发言人事实提取任务的 payload->>'fact_owner_id' 建立部分表达式索引，
-- 加速 DeleteMemory / DeleteAccount 清理跨会话归属发言人的在途事实任务。
CREATE INDEX CONCURRENTLY IF NOT EXISTS jobs_fact_owner_idx
  ON jobs ((payload->>'fact_owner_id'))
  WHERE job_type = 'memory.fact.extract' AND payload ? 'fact_owner_id';
