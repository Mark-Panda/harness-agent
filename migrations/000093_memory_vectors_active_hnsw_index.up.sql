-- 为未软删除的记忆向量建立部分 HNSW 索引，避免软删行挤占全局近邻候选。
-- 单独拆分迁移文件并使用 CONCURRENTLY，确保在线迁移不阻塞写流量。
CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_vectors_embedding_active_hnsw
  ON memory_vectors USING hnsw (embedding vector_cosine_ops)
  WHERE deleted_at IS NULL;
