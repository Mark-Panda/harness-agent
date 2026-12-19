-- 为 embedding_indexes 启用行级安全（与平台目录表一致，仅允许系统/管理员写入）。

ALTER TABLE embedding_indexes ENABLE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS platform_read ON embedding_indexes;
CREATE POLICY platform_read ON embedding_indexes
  FOR SELECT TO harness_app USING (true);

DROP POLICY IF EXISTS platform_admin_write ON embedding_indexes;
CREATE POLICY platform_admin_write ON embedding_indexes
  FOR ALL TO harness_app
  USING (current_setting('app.system', true) = 'on')
  WITH CHECK (current_setting('app.system', true) = 'on');

DROP POLICY IF EXISTS platform_admin_all ON embedding_indexes;
CREATE POLICY platform_admin_all ON embedding_indexes
  FOR ALL TO harness_admin USING (true) WITH CHECK (true);

GRANT SELECT, INSERT, UPDATE, DELETE ON embedding_indexes TO harness_app;
