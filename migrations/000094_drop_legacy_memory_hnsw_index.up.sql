-- 删除旧的无条件全局 HNSW 索引（已被 000093 的 WHERE deleted_at IS NULL 部分索引替代），
-- 避免每次向量写入同时维护两棵 HNSW 图索引造成双倍写放大与内存开销。
DROP INDEX CONCURRENTLY IF EXISTS memory_vectors_embedding_hnsw;
