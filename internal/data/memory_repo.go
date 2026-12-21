package data

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// embeddingIndexModel 对应 embedding_indexes 表：平台级向量索引版本。
type embeddingIndexModel struct {
	// ID 索引主键。
	ID uuid.UUID `gorm:"type:uuid;primaryKey"`
	// Name 索引名称。
	Name string
	// ProviderID 供应商 ID。
	ProviderID uuid.UUID `gorm:"type:uuid"`
	// EmbeddingModel embedding 模型名。
	EmbeddingModel string
	// Dimension 向量维度。
	Dimension int
	// Version 索引版本。
	Version string
	// Status 索引状态。
	Status string
	// DualWrite 双写开关。
	DualWrite bool
	// Metadata 索引元数据 JSON。
	Metadata datatypes.JSON
	// CreatedAt 创建时间。
	CreatedAt time.Time
	// UpdatedAt 更新时间。
	UpdatedAt time.Time
}

// TableName 指定索引表名。
func (embeddingIndexModel) TableName() string { return "embedding_indexes" }

// memoryVectorModel 对应 memory_vectors 表：用户长期记忆向量。
type memoryVectorModel struct {
	// ID 向量主键。
	ID uuid.UUID `gorm:"type:uuid;primaryKey"`
	// UserID 所属用户。
	UserID uuid.UUID `gorm:"type:uuid"`
	// SessionID 来源会话。
	SessionID *uuid.UUID `gorm:"type:uuid"`
	// Content 来源文本。
	Content string
	// Embedding 向量文本，仅用于读取。
	EmbeddingText string
	// Metadata 来源元数据。
	Metadata datatypes.JSON
	// EmbeddingProvider 供应商 ID。
	EmbeddingProvider uuid.UUID `gorm:"type:uuid"`
	// EmbeddingModel 模型名。
	EmbeddingModel string
	// EmbeddingDimension 维度。
	EmbeddingDimension int
	// EmbeddingVersion 索引版本。
	EmbeddingVersion string
	// SourceType 来源类型。
	SourceType string
	// SourceID 来源 ID。
	SourceID *uuid.UUID `gorm:"type:uuid"`
	// ContentHash 内容哈希。
	ContentHash string
	// CreatedAt 创建时间。
	CreatedAt time.Time
}

// TableName 指定向量表名。
func (memoryVectorModel) TableName() string { return "memory_vectors" }

// memorySearchRow 是向量检索的投影行。
type memorySearchRow struct {
	// ID 向量主键。
	ID uuid.UUID
	// SessionID 来源会话。
	SessionID *uuid.UUID
	// SourceType 来源类型。
	SourceType string
	// SourceID 来源 ID。
	SourceID *uuid.UUID
	// Content 记忆文本。
	Content string
	// Metadata 来源元数据。
	Metadata datatypes.JSON
	// Score 余弦相似度。
	Score float64
	// EmbeddingText 向量文本。
	EmbeddingText string
}

// MemoryRepository 是长期记忆索引与向量的 GORM 实现。
type MemoryRepository struct {
	db *gorm.DB
}

// NewMemoryRepository 构造长期记忆仓库。
func NewMemoryRepository(db *gorm.DB) *MemoryRepository {
	return &MemoryRepository{db: db}
}

// ListIndexes 按创建时间列出全部索引版本。
func (r *MemoryRepository) ListIndexes(ctx context.Context) ([]biz.EmbeddingIndex, error) {
	var records []embeddingIndexModel
	if err := r.db.WithContext(ctx).Order("created_at ASC, id ASC").Find(&records).Error; err != nil {
		return nil, catalogError("list embedding indexes", err)
	}
	indexes := make([]biz.EmbeddingIndex, 0, len(records))
	for _, record := range records {
		index, err := toBizIndex(record)
		if err != nil {
			return nil, err
		}
		indexes = append(indexes, index)
	}
	return indexes, nil
}

// GetIndex 按版本读取索引。
func (r *MemoryRepository) GetIndex(ctx context.Context, version string) (biz.EmbeddingIndex, error) {
	if strings.TrimSpace(version) == "" {
		return biz.EmbeddingIndex{}, fmt.Errorf("%w: index version is required", biz.ErrInvalidConfig)
	}
	var record embeddingIndexModel
	err := r.db.WithContext(ctx).Where("version = ?", version).First(&record).Error
	if err != nil {
		return biz.EmbeddingIndex{}, catalogError("get embedding index", err)
	}
	return toBizIndex(record)
}

// CreateIndex 创建索引版本；版本或模型组合冲突时返回资源冲突。
func (r *MemoryRepository) CreateIndex(ctx context.Context, index biz.EmbeddingIndex) (biz.EmbeddingIndex, error) {
	if index.ID == uuid.Nil || index.Version == "" || index.ProviderID == uuid.Nil || index.Model == "" {
		return biz.EmbeddingIndex{}, fmt.Errorf("%w: index identity is required", biz.ErrInvalidConfig)
	}
	if index.Dimension != biz.EmbeddingDimension {
		return biz.EmbeddingIndex{}, fmt.Errorf("%w: embedding dimension must be %d", biz.ErrInvalidConfig, biz.EmbeddingDimension)
	}
	if index.Status == "" {
		index.Status = biz.EmbeddingIndexStaging
	}
	metadata, err := json.Marshal(nonNilMap(index.Metadata))
	if err != nil {
		return biz.EmbeddingIndex{}, err
	}
	now := time.Now().UTC()
	record := embeddingIndexModel{
		ID: index.ID, Name: index.Name, ProviderID: index.ProviderID, EmbeddingModel: index.Model,
		Dimension: index.Dimension, Version: index.Version, Status: string(index.Status),
		DualWrite: index.DualWrite, Metadata: metadata, CreatedAt: now, UpdatedAt: now,
	}
	err = WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Create(&record).Error
	})
	if err != nil {
		return biz.EmbeddingIndex{}, catalogError("create embedding index", err)
	}
	return toBizIndex(record)
}

// ActivateIndex 原子切换 active 索引，旧 active 变为 retired。
func (r *MemoryRepository) ActivateIndex(ctx context.Context, version string) (biz.EmbeddingIndex, error) {
	var target embeddingIndexModel
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		if err := tx.Where("version = ?", version).First(&target).Error; err != nil {
			return err
		}
		if biz.EmbeddingIndexStatus(target.Status) == biz.EmbeddingIndexRetired {
			return fmt.Errorf("%w: retired index cannot be activated", biz.ErrResourceConflict)
		}
		if biz.EmbeddingIndexStatus(target.Status) == biz.EmbeddingIndexActive {
			return nil
		}
		// 先退役旧 active 再激活目标，避免触发单维度唯一 active 索引。
		if err := tx.Model(&embeddingIndexModel{}).
			Where("dimension = ? AND status = ? AND id <> ?", target.Dimension, biz.EmbeddingIndexActive, target.ID).
			Updates(map[string]any{"status": biz.EmbeddingIndexRetired, "updated_at": time.Now().UTC()}).Error; err != nil {
			return err
		}
		if err := tx.Model(&embeddingIndexModel{}).Where("id = ?", target.ID).
			Updates(map[string]any{"status": biz.EmbeddingIndexActive, "updated_at": time.Now().UTC()}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", target.ID).First(&target).Error
	})
	if err != nil {
		return biz.EmbeddingIndex{}, catalogError("activate embedding index", err)
	}
	return toBizIndex(target)
}

// RetireIndex 把已失效或被新模型取代的 staging 索引标记为 retired 并关闭双写，解除二次切模型死锁。
func (r *MemoryRepository) RetireIndex(ctx context.Context, version string) error {
	if strings.TrimSpace(version) == "" {
		return fmt.Errorf("%w: index version is required", biz.ErrInvalidConfig)
	}
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Model(&embeddingIndexModel{}).
			Where("version = ? AND status = ?", version, biz.EmbeddingIndexStaging).
			Updates(map[string]any{
				"status":     string(biz.EmbeddingIndexRetired),
				"dual_write": false,
				"updated_at": time.Now().UTC(),
			}).Error
	})
	return catalogError("retire embedding index", err)
}

// SetDualWrite 设置索引双写开关。
func (r *MemoryRepository) SetDualWrite(ctx context.Context, version string, enabled bool) error {
	var rowsAffected int64
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		result := tx.Model(&embeddingIndexModel{}).Where("version = ?", version).
			Updates(map[string]any{"dual_write": enabled, "updated_at": time.Now().UTC()})
		rowsAffected = result.RowsAffected
		return result.Error
	})
	if err != nil {
		return catalogError("set index dual write", err)
	}
	if rowsAffected == 0 {
		return fmt.Errorf("%w: embedding index not found", biz.ErrResourceNotFound)
	}
	return nil
}

// CountVectors 统计指定版本的向量总数；维护任务使用系统作用域跨用户读取。
func (r *MemoryRepository) CountVectors(ctx context.Context, version string) (int64, error) {
	var count int64
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Model(&memoryVectorModel{}).
			Where("embedding_version = ? AND deleted_at IS NULL", version).Count(&count).Error
	})
	if err != nil {
		return 0, catalogError("count memory vectors", err)
	}
	return count, nil
}

// CountUserVectors 统计指定用户在某索引版本下的向量总数，严格按 user_id 隔离。
func (r *MemoryRepository) CountUserVectors(ctx context.Context, userID uuid.UUID, version string) (int64, error) {
	if userID == uuid.Nil {
		return 0, fmt.Errorf("%w: user id is required", biz.ErrInvalidConfig)
	}
	var count int64
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Model(&memoryVectorModel{}).
			Where("user_id = ? AND embedding_version = ? AND deleted_at IS NULL", userID, version).
			Count(&count).Error
	})
	if err != nil {
		return 0, catalogError("count user memory vectors", err)
	}
	return count, nil
}

// This predicate is shared by backfill, the live worker and retrieval of old vectors.
// Archived private history remains eligible. A historical Feishu group binding is
// authoritative even when the stored session policy was previously set to private.
const privateMemorySession = `
s.memory_policy = 'private' AND s.status <> 'deleted' AND NOT s.feishu_group_projection
AND NOT EXISTS (
  SELECT 1 FROM external_conversation_bindings b
  WHERE b.session_id = s.id AND b.user_id = s.user_id AND b.thread_id <> 'p2p'
)`

// memoryClearedWatermark 过滤用户主动清理记忆之前的消息；
// 否则清理后回填与增量索引会把历史会话重新写入向量，导致已删除记忆复活。
const memoryClearedWatermark = `
m.created_at > COALESCE(
  (SELECT state.memory_cleared_at FROM user_memory_state state WHERE state.user_id = m.user_id),
  '-infinity'::timestamptz
)`

const embeddableMessage = `
m.deleted_at IS NULL AND m.role = 'user' AND m.content ~ '[^[:space:]]'
AND m.feishu_group_message_id IS NULL
AND ` + memoryClearedWatermark + `
AND EXISTS (
  SELECT 1 FROM sessions s WHERE s.id = m.session_id AND s.user_id = m.user_id
  AND ` + privateMemorySession + `
)`

const indexedMessage = `
v.user_id = m.user_id AND v.source_type = 'message' AND v.source_id = m.id
AND (v.session_id IS NULL OR v.session_id = m.session_id)
AND v.embedding_version = ? AND v.deleted_at IS NULL`

// CountIndexedMessages 统计指定版本中仍符合回填条件的已索引消息。
func (r *MemoryRepository) CountIndexedMessages(ctx context.Context, version string) (int64, error) {
	var count int64
	query := `SELECT count(*) FROM messages m WHERE ` + embeddableMessage + `
AND EXISTS (SELECT 1 FROM memory_vectors v WHERE ` + indexedMessage + `)`
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Raw(query, version).Scan(&count).Error
	})
	if err != nil {
		return 0, catalogError("count indexed messages", err)
	}
	return count, nil
}

// CountEligibleMessages 统计可向量化消息总数。
func (r *MemoryRepository) CountEligibleMessages(ctx context.Context) (int64, error) {
	var count int64
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Table("messages m").Where(embeddableMessage).Count(&count).Error
	})
	if err != nil {
		return 0, catalogError("count eligible messages", err)
	}
	return count, nil
}

// MemoryClearedAt 读取用户最近一次清理记忆的时间；从未清理时返回零值。
func (r *MemoryRepository) MemoryClearedAt(ctx context.Context, userID uuid.UUID) (time.Time, error) {
	if userID == uuid.Nil {
		return time.Time{}, fmt.Errorf("%w: user id is required", biz.ErrInvalidConfig)
	}
	var clearedAt *time.Time
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		row := tx.Raw(`SELECT memory_cleared_at FROM user_memory_state WHERE user_id = ?`, userID).Row()
		if scanErr := row.Scan(&clearedAt); scanErr != nil {
			// 表为空表示用户从未清理过记忆，按零值处理而不是报错。
			if errors.Is(scanErr, sql.ErrNoRows) {
				return nil
			}
			return scanErr
		}
		return nil
	})
	if err != nil {
		return time.Time{}, catalogError("get memory cleared at", err)
	}
	if clearedAt == nil {
		return time.Time{}, nil
	}
	return *clearedAt, nil
}

// ListUnembeddedMessages 读取尚未写入指定版本的候选消息。
func (r *MemoryRepository) ListUnembeddedMessages(ctx context.Context, version string, limit int) ([]biz.Message, error) {
	if strings.TrimSpace(version) == "" || limit <= 0 {
		return nil, fmt.Errorf("%w: version and limit are required", biz.ErrInvalidConfig)
	}
	if limit > 1000 {
		limit = 1000
	}
	var records []messageModel
	query := `SELECT m.* FROM messages m WHERE ` + embeddableMessage + `
AND NOT EXISTS (SELECT 1 FROM memory_vectors v WHERE ` + indexedMessage + `)
ORDER BY m.created_at ASC, m.id ASC
LIMIT ?`
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Raw(query, version, limit).Scan(&records).Error
	})
	if err != nil {
		return nil, catalogError("list unembedded messages", err)
	}
	return toBizMessages(records)
}

// ListEmbeddableMessages rechecks the current session policy for queued message IDs.
func (r *MemoryRepository) ListEmbeddableMessages(ctx context.Context, userID, sessionID uuid.UUID, ids []uuid.UUID) ([]biz.Message, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil || len(ids) == 0 || len(ids) > 64 {
		return nil, fmt.Errorf("%w: user, session and up to 64 message ids are required", biz.ErrInvalidConfig)
	}
	var records []messageModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Table("messages m").
			Where("m.user_id = ? AND m.session_id = ? AND m.id IN ?", userID, sessionID, ids).
			Where(embeddableMessage).
			Order("m.created_at ASC, m.id ASC").Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list embeddable messages", err)
	}
	return toBizMessages(records)
}

// UpsertVectors 幂等写入或更新向量，同一来源与版本只保留一条有效记录。
func (r *MemoryRepository) UpsertVectors(ctx context.Context, userID uuid.UUID, vectors []biz.MemoryVector) error {
	return r.upsertVectors(ctx, userID, vectors, nil)
}

// UpsertVectorsForJob 在向量与来源策略写事务内复核 Job 租约。
func (r *MemoryRepository) UpsertVectorsForJob(ctx context.Context, userID uuid.UUID, vectors []biz.MemoryVector, fence biz.JobWriteFence) error {
	return r.upsertVectors(ctx, userID, vectors, &fence)
}

func (r *MemoryRepository) upsertVectors(ctx context.Context, userID uuid.UUID, vectors []biz.MemoryVector, fence *biz.JobWriteFence) error {
	if userID == uuid.Nil || len(vectors) == 0 {
		return fmt.Errorf("%w: user and vectors are required", biz.ErrInvalidConfig)
	}
	const statement = `
INSERT INTO memory_vectors (id, user_id, session_id, content, embedding, metadata, embedding_provider,
  embedding_model, embedding_dimension, embedding_version, source_type, source_id, content_hash, created_at)
VALUES (?, ?, ?, ?, ?::vector, ?::jsonb, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, source_type, source_id, embedding_version)
  WHERE deleted_at IS NULL AND source_id IS NOT NULL
DO UPDATE SET session_id = EXCLUDED.session_id, content = EXCLUDED.content, embedding = EXCLUDED.embedding, metadata = EXCLUDED.metadata,
  content_hash = EXCLUDED.content_hash`
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		if fence != nil {
			if err := lockJobForWrite(tx, *fence); err != nil {
				return err
			}
		}
		eligibleSessions := make(map[uuid.UUID]bool)
		for _, vector := range vectors {
			if vector.Dimension != biz.EmbeddingDimension || len(vector.Embedding) != vector.Dimension {
				return fmt.Errorf("%w: invalid vector dimension", biz.ErrInvalidConfig)
			}
			if vector.SessionID != nil {
				sessionID := *vector.SessionID
				eligible, checked := eligibleSessions[sessionID]
				if !checked {
					// Serialize persistence with memory-policy changes during the provider request.
					result := tx.Raw(`SELECT true FROM sessions s WHERE s.id = ? AND s.user_id = ? AND `+
						privateMemorySession+` FOR SHARE OF s`, sessionID, userID).Scan(&eligible)
					if result.Error != nil {
						return result.Error
					}
					eligibleSessions[sessionID] = eligible
				}
				if !eligible {
					continue
				}
			}
			metadata, err := json.Marshal(nonNilMap(vector.Metadata))
			if err != nil {
				return err
			}
			if err := tx.Exec(statement, vector.ID, userID, vector.SessionID, vector.Content,
				formatVector(vector.Embedding), metadata, vector.ProviderID, vector.Model,
				vector.Dimension, vector.Version, vector.SourceType, vector.SourceID,
				vector.ContentHash, vector.CreatedAt).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return catalogError("upsert memory vectors", err)
	}
	return nil
}

// SearchVectors 在指定用户与索引版本内按 cosine 距离取 Top-K。
func (r *MemoryRepository) SearchVectors(ctx context.Context, userID uuid.UUID, query []float32, version string, limit int) ([]biz.MemoryMatch, error) {
	if userID == uuid.Nil || len(query) != biz.EmbeddingDimension || strings.TrimSpace(version) == "" {
		return nil, fmt.Errorf("%w: user, 1536-dim query and version are required", biz.ErrInvalidConfig)
	}
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	text := formatVector(query)
	var rows []memorySearchRow
	sql := `
SELECT v.id, v.session_id, v.source_type, v.source_id, v.content, v.metadata,
  1 - (embedding <=> ?::vector) AS score, embedding::text AS embedding_text
FROM memory_vectors v
WHERE v.user_id = ? AND v.embedding_version = ? AND v.deleted_at IS NULL
AND (v.session_id IS NULL OR EXISTS (
  SELECT 1 FROM sessions s WHERE s.id = v.session_id AND s.user_id = v.user_id
  AND ` + privateMemorySession + `
))
AND NOT EXISTS (
  SELECT 1 FROM (
    SELECT m.session_id, (m.deleted_at IS NOT NULL OR m.feishu_group_message_id IS NOT NULL) AS restricted
    FROM messages m WHERE v.source_type = 'message' AND m.id = v.source_id AND m.user_id = v.user_id
    UNION ALL
    SELECT ss.session_id, false FROM session_summaries ss
    WHERE v.source_type = 'summary' AND ss.id = v.source_id AND ss.user_id = v.user_id
    UNION ALL
    SELECT f.session_id, false FROM memory_facts f
    WHERE v.source_type = 'fact' AND f.id = v.source_id AND f.user_id = v.user_id
  ) AS source
  WHERE source.restricted OR (source.session_id IS NOT NULL AND source.session_id IS DISTINCT FROM v.session_id AND NOT EXISTS (
    SELECT 1 FROM sessions s WHERE s.id = source.session_id AND s.user_id = v.user_id
    AND ` + privateMemorySession + `
  ))
)
ORDER BY embedding <=> ?::vector
LIMIT ?`
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		// pgvector 0.8+ 在多租户 WHERE user_id = ? 后置过滤下必须开启 iterative_scan，
		// 避免全局 HNSW 仅检查默认 40 个近邻就被其他用户或已删除/旧版本向量占满导致召回塌陷。
		if err := tx.Exec(`SET LOCAL hnsw.iterative_scan = relaxed_order`).Error; err != nil {
			return err
		}
		return tx.Raw(sql, text, userID, version, text, limit).Scan(&rows).Error
	})
	if err != nil {
		return nil, catalogError("search memory vectors", err)
	}
	matches := make([]biz.MemoryMatch, 0, len(rows))
	for _, row := range rows {
		vector, err := parseVectorText(row.EmbeddingText)
		if err != nil {
			return nil, err
		}
		var metadata map[string]any
		if len(row.Metadata) > 0 {
			if err := json.Unmarshal(row.Metadata, &metadata); err != nil {
				return nil, err
			}
		}
		matches = append(matches, biz.MemoryMatch{
			VectorID: row.ID, SourceType: row.SourceType, SourceID: row.SourceID, SessionID: row.SessionID,
			Content: row.Content, Metadata: metadata, Score: row.Score, Vector: vector,
		})
	}
	return matches, nil
}

// ListSourceHashes 读取指定来源在目标版本已写入的内容哈希。
func (r *MemoryRepository) ListSourceHashes(ctx context.Context, userID uuid.UUID, version string, sourceIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	if userID == uuid.Nil || len(sourceIDs) == 0 {
		return nil, fmt.Errorf("%w: user and source ids are required", biz.ErrInvalidConfig)
	}
	type hashRow struct {
		SourceID    uuid.UUID
		ContentHash string
	}
	var rows []hashRow
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Table("memory_vectors v").
			Select("v.source_id, v.content_hash").
			Joins("JOIN messages m ON m.id = v.source_id AND m.user_id = v.user_id AND (v.session_id IS NULL OR v.session_id = m.session_id)").
			Where("v.user_id = ? AND v.embedding_version = ? AND v.source_type = ? AND v.deleted_at IS NULL AND v.source_id IN ?",
				userID, version, biz.MemorySourceMessage, sourceIDs).
			Scan(&rows).Error
	})
	if err != nil {
		return nil, catalogError("list source hashes", err)
	}
	hashes := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		hashes[row.SourceID] = row.ContentHash
	}
	return hashes, nil
}

// DeleteVectorsForSources 软删除来源对应的向量。
func (r *MemoryRepository) DeleteVectorsForSources(ctx context.Context, userID uuid.UUID, sourceIDs []uuid.UUID, now time.Time) error {
	if userID == uuid.Nil || len(sourceIDs) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Model(&memoryVectorModel{}).
			Where("user_id = ? AND source_type = ? AND source_id IN ? AND deleted_at IS NULL",
				userID, biz.MemorySourceMessage, sourceIDs).
			Updates(map[string]any{"deleted_at": now}).Error
	})
	return catalogError("delete memory vectors", err)
}

// ListVectors 按创建时间倒序列出用户当前生效索引版本的私有会话向量内容与元数据，供导出与审计；
// 自动过滤已退役/staging 重复版本以及禁用记忆或群聊会话的向量，不返回向量数值。
func (r *MemoryRepository) ListVectors(ctx context.Context, userID uuid.UUID, sessionID *uuid.UUID, limit int) ([]biz.MemoryVector, error) {
	if userID == uuid.Nil {
		return nil, fmt.Errorf("%w: user id is required", biz.ErrInvalidConfig)
	}
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	var records []memoryVectorModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		var activeVersion string
		_ = tx.Model(&embeddingIndexModel{}).
			Select("version").
			Where("status = ?", biz.EmbeddingIndexActive).
			Order("updated_at DESC").
			Limit(1).
			Scan(&activeVersion).Error

		query := tx.Table("memory_vectors mv").
			Select("mv.*").
			Joins("LEFT JOIN sessions s ON s.id = mv.session_id AND s.user_id = mv.user_id").
			Where("mv.user_id = ? AND mv.deleted_at IS NULL", userID).
			Where("(mv.session_id IS NULL OR (" + privateMemorySession + "))")
		if activeVersion != "" {
			query = query.Where("mv.embedding_version = ?", activeVersion)
		}
		if sessionID != nil {
			query = query.Where("mv.session_id = ?", *sessionID)
		}
		return query.Order("mv.created_at DESC, mv.id DESC").Limit(limit).Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list memory vectors", err)
	}
	vectors := make([]biz.MemoryVector, 0, len(records))
	for _, record := range records {
		var metadata map[string]any
		if len(record.Metadata) > 0 {
			if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
				return nil, err
			}
		}
		vectors = append(vectors, biz.MemoryVector{
			ID: record.ID, UserID: record.UserID, SessionID: record.SessionID,
			SourceType: record.SourceType, SourceID: record.SourceID, Content: record.Content,
			ContentHash: record.ContentHash, Metadata: metadata, ProviderID: record.EmbeddingProvider,
			Model: record.EmbeddingModel, Dimension: record.EmbeddingDimension, Version: record.EmbeddingVersion,
			CreatedAt: record.CreatedAt,
		})
	}
	return vectors, nil
}

// GetEnabledEmbeddingModel 返回第一个启用供应商下的 embedding 模型。
func (r *MemoryRepository) GetEnabledEmbeddingModel(ctx context.Context) (uuid.UUID, string, int, error) {
	var record struct {
		ProviderID      uuid.UUID
		RemoteModelName string
	}
	err := r.db.WithContext(ctx).Raw(`
SELECT m.provider_id, m.remote_model_name
FROM llm_models m
JOIN llm_providers p ON p.id = m.provider_id
WHERE m.model_kind = 'embedding' AND m.status = 'enabled' AND p.status = 'enabled'
ORDER BY m.created_at ASC, m.id ASC
LIMIT 1`).Scan(&record).Error
	if err != nil {
		return uuid.Nil, "", 0, catalogError("get embedding model", err)
	}
	if record.ProviderID == uuid.Nil || record.RemoteModelName == "" {
		return uuid.Nil, "", 0, fmt.Errorf("%w: no enabled embedding model", biz.ErrResourceNotFound)
	}
	return record.ProviderID, record.RemoteModelName, biz.EmbeddingDimension, nil
}

// GetEnabledRerankModel 返回第一个启用供应商下的 rerank 模型。
func (r *MemoryRepository) GetEnabledRerankModel(ctx context.Context) (uuid.UUID, string, error) {
	var record struct {
		ProviderID      uuid.UUID
		RemoteModelName string
	}
	err := r.db.WithContext(ctx).Raw(`
SELECT m.provider_id, m.remote_model_name
FROM llm_models m
JOIN llm_providers p ON p.id = m.provider_id
WHERE m.model_kind = 'rerank' AND m.status = 'enabled' AND p.status = 'enabled'
ORDER BY m.created_at ASC, m.id ASC
LIMIT 1`).Scan(&record).Error
	if err != nil {
		return uuid.Nil, "", catalogError("get rerank model", err)
	}
	if record.ProviderID == uuid.Nil || record.RemoteModelName == "" {
		return uuid.Nil, "", fmt.Errorf("%w: no enabled rerank model", biz.ErrResourceNotFound)
	}
	return record.ProviderID, record.RemoteModelName, nil
}

// toBizIndex 把索引行转换为领域对象。
func toBizIndex(record embeddingIndexModel) (biz.EmbeddingIndex, error) {
	var metadata map[string]any
	if len(record.Metadata) > 0 {
		if err := json.Unmarshal(record.Metadata, &metadata); err != nil {
			return biz.EmbeddingIndex{}, err
		}
	}
	return biz.EmbeddingIndex{
		ID: record.ID, Name: record.Name, ProviderID: record.ProviderID, Model: record.EmbeddingModel,
		Dimension: record.Dimension, Version: record.Version, Status: biz.EmbeddingIndexStatus(record.Status),
		DualWrite: record.DualWrite, Metadata: metadata, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}, nil
}

// formatVector 把向量编码为 pgvector 文本字面量。
func formatVector(vector []float32) string {
	var builder strings.Builder
	builder.WriteByte('[')
	for index, value := range vector {
		if index > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(strconv.FormatFloat(float64(value), 'g', -1, 32))
	}
	builder.WriteByte(']')
	return builder.String()
}

// parseVectorText 解析 pgvector 的文本输出。
func parseVectorText(text string) ([]float32, error) {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, fmt.Errorf("invalid vector text")
	}
	parts := strings.Split(trimmed[1:len(trimmed)-1], ",")
	values := make([]float32, 0, len(parts))
	for _, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 32)
		if err != nil {
			return nil, fmt.Errorf("invalid vector value: %w", err)
		}
		values = append(values, float32(value))
	}
	if len(values) != biz.EmbeddingDimension {
		return nil, fmt.Errorf("vector dimension %d does not match %d", len(values), biz.EmbeddingDimension)
	}
	return values, nil
}

// 编译期断言长期记忆仓储实现。
var (
	_ biz.EmbeddingIndexRepository  = (*MemoryRepository)(nil)
	_ biz.MemoryVectorRepository    = (*MemoryRepository)(nil)
	_ biz.MemoryJobVectorRepository = (*MemoryRepository)(nil)
	_ biz.EmbeddingModelSource      = (*MemoryRepository)(nil)
)
