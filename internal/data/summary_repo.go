package data

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// uuidArray 是 PostgreSQL uuid[] 的自定义映射，避免把 JSON 数组误写为数组字面量。
type uuidArray []uuid.UUID

// memoryClearedFilter 排除用户主动清理记忆之前的消息，避免摘要与事实在清理后重建旧记忆。
// 使用位置参数传入 user_id，调用方需按顺序追加该参数。
const memoryClearedFilter = `created_at > COALESCE(
  (SELECT state.memory_cleared_at FROM user_memory_state state WHERE state.user_id = ?),
  '-infinity'::timestamptz)`

// memoryClearedFilterAliased 与 memoryClearedFilter 相同，用于 messages 使用 m 别名的查询。
const memoryClearedFilterAliased = `m.created_at > COALESCE(
  (SELECT state.memory_cleared_at FROM user_memory_state state WHERE state.user_id = ?),
  '-infinity'::timestamptz)`

// Value 把 UUID 列表编码为 PostgreSQL 数组字面量。
func (a uuidArray) Value() (driver.Value, error) {
	if len(a) == 0 {
		return "{}", nil
	}
	parts := make([]string, 0, len(a))
	for _, id := range a {
		parts = append(parts, id.String())
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

// Scan 解析 PostgreSQL uuid[] 文本格式。
func (a *uuidArray) Scan(value any) error {
	var raw string
	switch typed := value.(type) {
	case nil:
		*a = nil
		return nil
	case string:
		raw = typed
	case []byte:
		raw = string(typed)
	default:
		return fmt.Errorf("unsupported uuid array type %T", value)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		*a = uuidArray{}
		return nil
	}
	if !strings.HasPrefix(raw, "{") || !strings.HasSuffix(raw, "}") {
		return fmt.Errorf("invalid uuid array literal")
	}
	parts := strings.Split(raw[1:len(raw)-1], ",")
	ids := make(uuidArray, 0, len(parts))
	for _, part := range parts {
		id, err := uuid.Parse(strings.Trim(strings.TrimSpace(part), `"`))
		if err != nil {
			return fmt.Errorf("invalid uuid in array: %w", err)
		}
		ids = append(ids, id)
	}
	*a = ids
	return nil
}

// sessionSummaryModel 对应 session_summaries 表：版本化滚动摘要。
type sessionSummaryModel struct {
	// ID 摘要版本主键。
	ID uuid.UUID `gorm:"type:uuid;primaryKey"`
	// SessionID 所属会话。
	SessionID uuid.UUID `gorm:"type:uuid"`
	// UserID 所属用户，RLS 隔离键。
	UserID uuid.UUID `gorm:"type:uuid"`
	// Version 会话内版本号。
	Version int64
	// SummaryText 摘要正文。
	SummaryText string
	// SourceMessageIDs 本版本新增来源消息 ID 数组。
	SourceMessageIDs uuidArray `gorm:"type:uuid[]"`
	// SourceStartMessageID 来源范围起始消息。
	SourceStartMessageID *uuid.UUID `gorm:"type:uuid"`
	// SourceEndMessageID 来源范围结束消息。
	SourceEndMessageID *uuid.UUID `gorm:"type:uuid"`
	// SourceEndAt 边界消息创建时间。
	SourceEndAt *time.Time
	// SourceFingerprint 来源内容指纹。
	SourceFingerprint string
	// CoveredMessageCount 累计覆盖消息数。
	CoveredMessageCount int
	// ParentSummaryID 上一版本摘要。
	ParentSummaryID *uuid.UUID `gorm:"type:uuid"`
	// Status 版本状态。
	Status string
	// ModelProviderID 摘要模型供应商。
	ModelProviderID *uuid.UUID `gorm:"type:uuid"`
	// ModelID 摘要模型标识。
	ModelID string
	// InputTokens 输入 Token。
	InputTokens int
	// OutputTokens 输出 Token。
	OutputTokens int
	// CreatedAt 创建时间。
	CreatedAt time.Time
	// UpdatedAt 更新时间。
	UpdatedAt time.Time
}

// TableName 指定摘要表名。
func (sessionSummaryModel) TableName() string { return "session_summaries" }

// SummaryRepository 是摘要版本的 GORM + 可选 Redis 缓存实现，所有查询与写入均强制 user_id。
type SummaryRepository struct {
	db       *gorm.DB
	cache    *redis.Client
	cacheTTL time.Duration
}

// NewSummaryRepository 构造摘要版本仓库。
func NewSummaryRepository(db *gorm.DB) *SummaryRepository {
	return &SummaryRepository{db: db}
}

// WithSummaryCache 启用按 (user_id, session_id) 隔离的滚动摘要 Redis 缓存（遵循 AGENTS.md §三.1/§三.2）。
func (r *SummaryRepository) WithSummaryCache(client *redis.Client, ttl time.Duration) *SummaryRepository {
	if r == nil || client == nil {
		return r
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	r.cache = client
	r.cacheTTL = ttl
	return r
}

func summaryCacheKey(userID, sessionID uuid.UUID) string {
	return fmt.Sprintf("session:%s:%s:summary", userID, sessionID)
}

func summaryUserEpochKey(userID uuid.UUID) string {
	return fmt.Sprintf("session:%s:summary_epoch", userID)
}

// summaryLoadScript 原子读取会话摘要缓存载荷、会话 epoch 与用户级清理 epoch。
// 即使缓存未命中也返回当前 epoch，供回源 PG 后的回填执行 CAS 校验。
var summaryLoadScript = redis.NewScript(`
local epoch = tonumber(redis.call('HGET', KEYS[1], 'epoch')) or 0
local userEpoch = tonumber(redis.call('GET', KEYS[2])) or 0
local payload = redis.call('HGET', KEYS[1], 'payload') or ''
return {tostring(epoch), tostring(userEpoch), payload}
`)

// summarySaveScript 仅在 epoch 未被并发失效/清空推进且新版本不旧于缓存版本时写入摘要。
var summarySaveScript = redis.NewScript(`
local expectedEpoch = tonumber(ARGV[1]) or -1
local expectedUserEpoch = tonumber(ARGV[2]) or -1
local newVersion = tonumber(ARGV[3]) or 0
local payload = ARGV[4]
local ttl = tonumber(ARGV[5]) or 1800
local curEpoch = tonumber(redis.call('HGET', KEYS[1], 'epoch')) or 0
local curUserEpoch = tonumber(redis.call('GET', KEYS[2])) or 0
local curVersion = tonumber(redis.call('HGET', KEYS[1], 'version')) or 0
if expectedUserEpoch >= 0 and curUserEpoch ~= expectedUserEpoch then
  return 0
end
if expectedEpoch >= 0 and curEpoch ~= expectedEpoch then
  return 0
end
if curVersion > newVersion then
  return 0
end
redis.call('HSET', KEYS[1], 'epoch', curEpoch + 1, 'version', newVersion, 'payload', payload)
redis.call('EXPIRE', KEYS[1], ttl)
return 1
`)

// summaryInvalidateScript 删除载荷与版本号但递增并保留 epoch 围栏，阻止并发旧快照写回。
var summaryInvalidateScript = redis.NewScript(`
local ttl = tonumber(ARGV[1]) or 1800
local curEpoch = tonumber(redis.call('HGET', KEYS[1], 'epoch')) or 0
redis.call('HDEL', KEYS[1], 'payload', 'version')
redis.call('HSET', KEYS[1], 'epoch', curEpoch + 1)
redis.call('EXPIRE', KEYS[1], ttl)
return 1
`)

func (r *SummaryRepository) summaryCacheTTLSeconds() int64 {
	seconds := int64(r.cacheTTL.Seconds())
	if seconds <= 0 {
		return 1800
	}
	return seconds
}

func (r *SummaryRepository) snapshotSummaryUserEpoch(ctx context.Context, userID uuid.UUID) (int64, bool) {
	if r == nil || r.cache == nil || userID == uuid.Nil {
		return -1, false
	}
	raw, err := r.cache.Get(ctx, summaryUserEpochKey(userID)).Result()
	if errors.Is(err, redis.Nil) {
		return 0, true
	}
	if err != nil {
		return -1, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, true
	}
	return v, true
}

func (r *SummaryRepository) loadSummaryCache(ctx context.Context, userID, sessionID uuid.UUID) (biz.SessionSummary, int64, int64, bool) {
	if r == nil || r.cache == nil {
		return biz.SessionSummary{}, -1, -1, false
	}
	values, err := summaryLoadScript.Run(ctx, r.cache,
		[]string{summaryCacheKey(userID, sessionID), summaryUserEpochKey(userID)}).StringSlice()
	if err != nil || len(values) < 3 {
		return biz.SessionSummary{}, -1, -1, false
	}
	epoch, _ := strconv.ParseInt(values[0], 10, 64)
	userEpoch, _ := strconv.ParseInt(values[1], 10, 64)
	raw := values[2]
	if raw == "" {
		return biz.SessionSummary{}, epoch, userEpoch, false
	}
	var cached biz.SessionSummary
	if err := json.Unmarshal([]byte(raw), &cached); err != nil {
		return biz.SessionSummary{}, epoch, userEpoch, false
	}
	if cached.UserID != userID || cached.SessionID != sessionID || cached.Status != biz.SummaryActive ||
		cached.SourceEndMessageID == nil || cached.SourceEndAt == nil {
		return biz.SessionSummary{}, epoch, userEpoch, false
	}
	return cached, epoch, userEpoch, true
}

func (r *SummaryRepository) saveSummaryCache(ctx context.Context, summary biz.SessionSummary, expectedEpoch, expectedUserEpoch int64) {
	if r == nil || r.cache == nil || summary.UserID == uuid.Nil || summary.SessionID == uuid.Nil {
		return
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return
	}
	_ = summarySaveScript.Run(ctx, r.cache,
		[]string{summaryCacheKey(summary.UserID, summary.SessionID), summaryUserEpochKey(summary.UserID)},
		expectedEpoch, expectedUserEpoch, summary.Version, string(encoded), r.summaryCacheTTLSeconds()).Err()
}

// InvalidateSessionCache 清理单个会话的滚动摘要 Redis 缓存并递增 epoch 围栏，阻止并发旧读回写。
func (r *SummaryRepository) InvalidateSessionCache(ctx context.Context, userID, sessionID uuid.UUID) error {
	if r == nil || r.cache == nil || userID == uuid.Nil || sessionID == uuid.Nil {
		return nil
	}
	return summaryInvalidateScript.Run(ctx, r.cache,
		[]string{summaryCacheKey(userID, sessionID)}, r.summaryCacheTTLSeconds()).Err()
}

// DeleteUserCache 推进用户级摘要清理 epoch 并批量清理该用户全部会话的滚动摘要缓存，
// 确保并发在途的 GetActiveSummary/SaveSummary 绝不能复活已被清空的记忆。
func (r *SummaryRepository) DeleteUserCache(ctx context.Context, userID uuid.UUID) error {
	if r == nil || r.cache == nil || userID == uuid.Nil {
		return nil
	}
	pipe := r.cache.TxPipeline()
	pipe.Incr(ctx, summaryUserEpochKey(userID))
	pipe.Expire(ctx, summaryUserEpochKey(userID), 24*time.Hour)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	pattern := fmt.Sprintf("session:%s:*:summary", userID)
	var cursor uint64
	for {
		keys, next, err := r.cache.Scan(ctx, cursor, pattern, 200).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := r.cache.Unlink(ctx, keys...).Err(); err != nil {
				return err
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}

// verifyCachedSummaryIntegrity 对 Redis 命中的摘要做轻量索引计数核验，
// 确保来源消息未被软删且未晚于用户记忆清理水位，严格维护仓库契约。
func (r *SummaryRepository) verifyCachedSummaryIntegrity(ctx context.Context, cached biz.SessionSummary) (bool, error) {
	if cached.SourceEndMessageID == nil || cached.SourceEndAt == nil {
		return false, nil
	}
	valid := false
	err := WithScope(ctx, r.db, Scope{UserID: cached.UserID}, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&messageModel{}).
			Where("user_id = ? AND session_id = ? AND deleted_at IS NULL AND (created_at < ? OR (created_at = ? AND id <= ?))",
				cached.UserID, cached.SessionID, *cached.SourceEndAt, *cached.SourceEndAt, *cached.SourceEndMessageID).
			Where(memoryClearedFilter, cached.UserID).
			Count(&count).Error; err != nil {
			return err
		}
		if count == int64(cached.CoveredMessageCount) {
			valid = true
			return nil
		}
		return tx.Model(&sessionSummaryModel{}).
			Where("id = ? AND user_id = ? AND status = ?", cached.ID, cached.UserID, biz.SummaryActive).
			Updates(map[string]any{"status": biz.SummaryInvalidated, "updated_at": time.Now().UTC()}).Error
	})
	return valid, catalogError("verify cached summary", err)
}

// GetActiveSummary 读取当前生效摘要；优先命中按用户隔离且带 epoch 围栏的 Redis 缓存并做轻量来源完整性核验，
// 未命中时回源 PG 并按 epoch CAS 回填缓存。
func (r *SummaryRepository) GetActiveSummary(ctx context.Context, userID, sessionID uuid.UUID) (biz.SessionSummary, bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return biz.SessionSummary{}, false, fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	cached, epoch, userEpoch, hit := r.loadSummaryCache(ctx, userID, sessionID)
	if hit {
		intact, verifyErr := r.verifyCachedSummaryIntegrity(ctx, cached)
		if verifyErr != nil {
			return biz.SessionSummary{}, false, verifyErr
		}
		if intact {
			return cached, true, nil
		}
		_ = r.InvalidateSessionCache(ctx, userID, sessionID)
		return biz.SessionSummary{}, false, nil
	}
	var record sessionSummaryModel
	found := false
	invalid := false
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		err := tx.Where("user_id = ? AND session_id = ? AND status = ?", userID, sessionID, biz.SummaryActive).
			Order("version DESC").First(&record).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if record.SourceEndMessageID == nil || record.SourceEndAt == nil {
			invalid = true
			return tx.Model(&sessionSummaryModel{}).Where("id = ? AND user_id = ?", record.ID, userID).
				Updates(map[string]any{"status": biz.SummaryInvalidated, "updated_at": time.Now().UTC()}).Error
		}
		// 边界之前的消息被删除会使摘要失真；计数不一致时立即失效，禁止把陈旧摘要冒充最新状态。
		// 记忆清理前的消息不计入覆盖数，与摘要生成时的统计口径保持一致。
		var count int64
		if err := tx.Model(&messageModel{}).
			Where("user_id = ? AND session_id = ? AND deleted_at IS NULL AND (created_at < ? OR (created_at = ? AND id <= ?))",
				userID, sessionID, *record.SourceEndAt, *record.SourceEndAt, *record.SourceEndMessageID).
			Where(memoryClearedFilter, userID).
			Count(&count).Error; err != nil {
			return err
		}
		if count != int64(record.CoveredMessageCount) {
			invalid = true
			return tx.Model(&sessionSummaryModel{}).Where("id = ? AND user_id = ?", record.ID, userID).
				Updates(map[string]any{"status": biz.SummaryInvalidated, "updated_at": time.Now().UTC()}).Error
		}
		return nil
	})
	if err != nil {
		return biz.SessionSummary{}, false, catalogError("get active summary", err)
	}
	if !found || invalid {
		_ = r.InvalidateSessionCache(ctx, userID, sessionID)
		return biz.SessionSummary{}, false, nil
	}
	summary, err := toBizSummary(record)
	if err != nil {
		return biz.SessionSummary{}, false, err
	}
	r.saveSummaryCache(ctx, summary, epoch, userEpoch)
	return summary, true, nil
}

// LatestSummaryVersion 返回包含失效版本在内的最大版本号。
func (r *SummaryRepository) LatestSummaryVersion(ctx context.Context, userID, sessionID uuid.UUID) (int64, error) {
	var version int64
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Model(&sessionSummaryModel{}).Where("user_id = ? AND session_id = ?", userID, sessionID).
			Select("COALESCE(MAX(version), 0)").Scan(&version).Error
	})
	if err != nil {
		return 0, catalogError("latest summary version", err)
	}
	return version, nil
}

// Legacy Feishu topics can keep a summary within their own session. Shared group
// projections are reconstructed from the transcript and cannot produce summaries.
const summarizableSession = `s.status = 'active' AND NOT s.feishu_group_projection
AND s.memory_policy IN ('private', 'group')`

// SaveSummary 以期望版本、父版本与来源完整性守卫写入新版本，并原子替换旧 active 版本。
// 返回 applied=false 表示任务已过期或被并发版本超越，调用方应视为幂等完成。
func (r *SummaryRepository) SaveSummary(ctx context.Context, summary biz.SessionSummary, expectedVersion int64, event biz.OutboxEvent) (biz.SessionSummary, bool, error) {
	if summary.UserID == uuid.Nil || summary.SessionID == uuid.Nil || summary.ID == uuid.Nil {
		return biz.SessionSummary{}, false, fmt.Errorf("%w: summary identity is required", biz.ErrInvalidConfig)
	}
	if expectedVersion < 0 || summary.Version != expectedVersion+1 {
		return biz.SessionSummary{}, false, fmt.Errorf("%w: summary version must be expected + 1", biz.ErrInvalidConfig)
	}
	if summary.SourceEndMessageID == nil || summary.SourceEndAt == nil {
		return biz.SessionSummary{}, false, fmt.Errorf("%w: summary source boundary is required", biz.ErrInvalidConfig)
	}
	now := time.Now().UTC()
	record := sessionSummaryModel{
		ID: summary.ID, SessionID: summary.SessionID, UserID: summary.UserID, Version: summary.Version,
		SummaryText: summary.SummaryText, SourceMessageIDs: uuidArray(summary.SourceMessageIDs),
		SourceStartMessageID: summary.SourceStartMessageID, SourceEndMessageID: summary.SourceEndMessageID,
		SourceEndAt: summary.SourceEndAt, SourceFingerprint: summary.SourceFingerprint,
		CoveredMessageCount: summary.CoveredMessageCount, ParentSummaryID: summary.ParentSummaryID,
		Status: string(biz.SummaryActive), ModelProviderID: summary.ModelProviderID, ModelID: summary.ModelID,
		InputTokens: summary.InputTokens, OutputTokens: summary.OutputTokens,
		CreatedAt: now, UpdatedAt: now,
	}
	applied := false
	conflict := false
	userEpoch, _ := r.snapshotSummaryUserEpoch(ctx, summary.UserID)
	err := WithScope(ctx, r.db, Scope{UserID: summary.UserID}, func(tx *gorm.DB) error {
		// Hold the policy row through the summary and outbox write.
		var eligible bool
		if err := tx.Raw(`SELECT true FROM sessions s WHERE s.user_id = ? AND s.id = ? AND `+
			summarizableSession+` FOR SHARE OF s`, summary.UserID, summary.SessionID).Scan(&eligible).Error; err != nil {
			return err
		}
		if !eligible {
			return biz.ErrSummarySourceInvalid
		}
		var active sessionSummaryModel
		lockErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("user_id = ? AND session_id = ? AND status = ?", summary.UserID, summary.SessionID, biz.SummaryActive).
			Order("version DESC").First(&active).Error
		if lockErr != nil && !errors.Is(lockErr, gorm.ErrRecordNotFound) {
			return lockErr
		}
		var latest int64
		if err := tx.Model(&sessionSummaryModel{}).Where("user_id = ? AND session_id = ?", summary.UserID, summary.SessionID).
			Select("COALESCE(MAX(version), 0)").Scan(&latest).Error; err != nil {
			return err
		}
		// 期望版本必须仍是最大版本，否则说明已有更新版本写入，旧任务不得覆盖。
		if latest != expectedVersion {
			return nil
		}
		if lockErr == nil {
			if summary.ParentSummaryID == nil || *summary.ParentSummaryID != active.ID {
				return nil
			}
			if active.SourceEndMessageID == nil || active.SourceEndAt == nil {
				return nil
			}
			if !boundaryAfter(summary.SourceEndAt, summary.SourceEndMessageID, active.SourceEndAt, active.SourceEndMessageID) {
				return nil
			}
		} else if summary.ParentSummaryID != nil {
			// 没有生效父版本时不得携带父版本 ID，避免版本链断裂。
			return nil
		}
		// 来源消息必须全部存在且未删除，数量和指纹已在 Worker 侧校验，这里做并发删除的最后守卫。
		if len(summary.SourceMessageIDs) > 0 {
			var sourceCount int64
			if err := tx.Model(&messageModel{}).
				Where("user_id = ? AND session_id = ? AND deleted_at IS NULL AND id IN ?", summary.UserID, summary.SessionID, summary.SourceMessageIDs).
				Count(&sourceCount).Error; err != nil {
				return err
			}
			if sourceCount != int64(len(summary.SourceMessageIDs)) {
				return fmt.Errorf("%w: source messages were deleted before save", biz.ErrSummarySourceInvalid)
			}
		}
		// 累计覆盖数必须与边界前的实际消息数一致，禁止来源范围出现空洞。
		// 记忆清理前的消息已被排除在摘要之外，统计时必须使用同一水位口径。
		var covered int64
		if err := tx.Model(&messageModel{}).
			Where("user_id = ? AND session_id = ? AND deleted_at IS NULL AND (created_at < ? OR (created_at = ? AND id <= ?))",
				summary.UserID, summary.SessionID, *summary.SourceEndAt, *summary.SourceEndAt, *summary.SourceEndMessageID).
			Where(memoryClearedFilter, summary.UserID).
			Count(&covered).Error; err != nil {
			return err
		}
		if covered != int64(summary.CoveredMessageCount) {
			return fmt.Errorf("%w: covered message count mismatch", biz.ErrSummarySourceInvalid)
		}
		// 先替换旧 active 再插入新版本，避免触发“单会话仅一个 active”的唯一索引。
		if lockErr == nil {
			if err := tx.Model(&sessionSummaryModel{}).Where("id = ? AND user_id = ?", active.ID, summary.UserID).
				Updates(map[string]any{"status": biz.SummarySuperseded, "updated_at": now}).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(&record).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				// 并发任务已写入同一版本：回滚事务以恢复旧 active 状态，并视为过期任务。
				conflict = true
				return fmt.Errorf("%w: summary version already exists", biz.ErrResourceConflict)
			}
			return err
		}
		if err := appendOutbox(tx, event); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err != nil {
		if conflict {
			_ = r.InvalidateSessionCache(ctx, summary.UserID, summary.SessionID)
			return biz.SessionSummary{}, false, nil
		}
		return biz.SessionSummary{}, false, catalogError("save summary", err)
	}
	if !applied {
		// PG 已推进到更新版本或活动父版本不匹配：立即失效 Redis 缓存，防止陈旧 v1 阻塞摘要推进 30 分钟。
		_ = r.InvalidateSessionCache(ctx, summary.UserID, summary.SessionID)
		return biz.SessionSummary{}, false, nil
	}
	summary.Status = biz.SummaryActive
	summary.CreatedAt = now
	summary.UpdatedAt = now
	r.saveSummaryCache(ctx, summary, -1, userEpoch)
	return summary, true, nil
}

// boundaryAfter 判断候选边界是否严格晚于当前 active 边界。
func boundaryAfter(at *time.Time, id *uuid.UUID, activeAt *time.Time, activeID *uuid.UUID) bool {
	if at == nil || id == nil || activeAt == nil || activeID == nil {
		return false
	}
	if at.After(*activeAt) {
		return true
	}
	if at.Equal(*activeAt) {
		return id.String() > activeID.String()
	}
	return false
}

// InvalidateActive 显式失效当前摘要，用于消息删除或编辑后的立即失效。
func (r *SummaryRepository) InvalidateActive(ctx context.Context, userID, sessionID uuid.UUID, now time.Time) error {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Model(&sessionSummaryModel{}).
			Where("user_id = ? AND session_id = ? AND status = ?", userID, sessionID, biz.SummaryActive).
			Updates(map[string]any{"status": biz.SummaryInvalidated, "updated_at": now}).Error
	})
	if err == nil {
		_ = r.InvalidateSessionCache(ctx, userID, sessionID)
	}
	return catalogError("invalidate summary", err)
}

// ListSummaries 按版本倒序读取摘要历史，供审计与导出。
func (r *SummaryRepository) ListSummaries(ctx context.Context, userID, sessionID uuid.UUID, limit int) ([]biz.SessionSummary, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return nil, fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	limit = NormalizeLimit(limit)
	var records []sessionSummaryModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Where("user_id = ? AND session_id = ?", userID, sessionID).
			Order("version DESC").Limit(limit).Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list summaries", err)
	}
	summaries := make([]biz.SessionSummary, 0, len(records))
	for _, record := range records {
		summary, err := toBizSummary(record)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// ListUserSummaries 按创建时间倒序列出用户全部摘要版本，供记忆导出。
func (r *SummaryRepository) ListUserSummaries(ctx context.Context, userID uuid.UUID, limit int) ([]biz.SessionSummary, error) {
	if userID == uuid.Nil {
		return nil, fmt.Errorf("%w: user id is required", biz.ErrInvalidConfig)
	}
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	var records []sessionSummaryModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Where("user_id = ?", userID).Order("created_at DESC, id DESC").Limit(limit).Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list user summaries", err)
	}
	summaries := make([]biz.SessionSummary, 0, len(records))
	for _, record := range records {
		summary, err := toBizSummary(record)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// ListRecentMessages 按时间倒序读取最近消息，用于确定摘要边界。
func (r *SessionRepository) ListRecentMessages(ctx context.Context, userID, sessionID uuid.UUID, limit int) ([]biz.Message, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return nil, fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	if limit <= 0 {
		limit = DefaultPageLimit
	} else if limit > 500 {
		limit = 500
	}
	var records []messageModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Where("user_id = ? AND session_id = ? AND deleted_at IS NULL", userID, sessionID).
			Where(memoryClearedFilter, userID).
			Order("created_at DESC, id DESC").Limit(limit).Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list recent messages", err)
	}
	return toBizMessages(records)
}

// ListMessagesAfter 按时间正序读取指定位置之后的消息。
func (r *SessionRepository) ListMessagesAfter(ctx context.Context, userID, sessionID uuid.UUID, after biz.MessagePosition, limit int) ([]biz.Message, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return nil, fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	if limit <= 0 {
		limit = DefaultPageLimit
	} else if limit > 10000 {
		limit = 10000
	}
	var records []messageModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		query := tx.Where("user_id = ? AND session_id = ? AND deleted_at IS NULL", userID, sessionID).
			Where(memoryClearedFilter, userID)
		if !after.IsZero() {
			query = query.Where("(created_at > ? OR (created_at = ? AND id > ?))", after.CreatedAt, after.CreatedAt, after.ID)
		}
		return query.Order("created_at ASC, id ASC").Limit(limit).Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list messages after", err)
	}
	return toBizMessages(records)
}

// ListMessagesByIDs 按 ID 读取消息并按时间正序返回；缺失或已删除的消息不会返回。
func (r *SessionRepository) ListMessagesByIDs(ctx context.Context, userID, sessionID uuid.UUID, messageIDs []uuid.UUID) ([]biz.Message, error) {
	return r.listMessagesByIDs(ctx, userID, sessionID, messageIDs, false)
}

// ListSummarizableMessages filters queued sources using the current session policy.
func (r *SessionRepository) ListSummarizableMessages(ctx context.Context, userID, sessionID uuid.UUID, messageIDs []uuid.UUID) ([]biz.Message, error) {
	return r.listMessagesByIDs(ctx, userID, sessionID, messageIDs, true)
}

func (r *SessionRepository) listMessagesByIDs(ctx context.Context, userID, sessionID uuid.UUID, messageIDs []uuid.UUID, forSummary bool) ([]biz.Message, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil || len(messageIDs) == 0 {
		return nil, fmt.Errorf("%w: user, session and message ids are required", biz.ErrInvalidConfig)
	}
	if len(messageIDs) > 10000 {
		return nil, fmt.Errorf("%w: too many message ids", biz.ErrInvalidConfig)
	}
	var records []messageModel
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		query := tx.Table("messages m").Where("m.user_id = ? AND m.session_id = ? AND m.deleted_at IS NULL AND m.id IN ?", userID, sessionID, messageIDs)
		if forSummary {
			query = query.Where(`m.feishu_group_message_id IS NULL AND EXISTS (
				SELECT 1 FROM sessions s WHERE s.id = m.session_id AND s.user_id = m.user_id AND ` + summarizableSession + `)`)
			query = query.Where(memoryClearedFilterAliased, userID)
		}
		return query.
			Order("created_at ASC, id ASC").Find(&records).Error
	})
	if err != nil {
		return nil, catalogError("list messages by ids", err)
	}
	return toBizMessages(records)
}

// CountMessagesThrough 统计边界位置（含）之前的非删除消息数。
func (r *SessionRepository) CountMessagesThrough(ctx context.Context, userID, sessionID uuid.UUID, boundary biz.MessagePosition) (int64, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil || boundary.IsZero() {
		return 0, fmt.Errorf("%w: user, session and boundary are required", biz.ErrInvalidConfig)
	}
	var count int64
	err := WithScope(ctx, r.db, Scope{UserID: userID}, func(tx *gorm.DB) error {
		return tx.Model(&messageModel{}).
			Where("user_id = ? AND session_id = ? AND deleted_at IS NULL AND (created_at < ? OR (created_at = ? AND id <= ?))",
				userID, sessionID, boundary.CreatedAt, boundary.CreatedAt, boundary.ID).
			Where(memoryClearedFilter, userID).
			Count(&count).Error
	})
	if err != nil {
		return 0, catalogError("count messages through", err)
	}
	return count, nil
}

// ListSummaryCandidateSessions 按最近活跃时间返回需要检查摘要进度的会话。
// 只返回活跃且未禁用记忆的会话；是否真正达到阈值由规划器再次判断。
func (r *SessionRepository) ListSummaryCandidateSessions(ctx context.Context, limit int) ([]biz.SummarySessionRef, error) {
	if limit <= 0 {
		limit = 200
	} else if limit > 500 {
		limit = 500
	}
	var rows []struct {
		UserID    uuid.UUID
		SessionID uuid.UUID
	}
	err := WithScope(ctx, r.db, Scope{System: true}, func(tx *gorm.DB) error {
		return tx.Raw(`
SELECT s.user_id, s.id AS session_id
FROM sessions s
WHERE s.status = ? AND s.memory_policy <> ? AND NOT s.feishu_group_projection
  AND EXISTS (
    SELECT 1 FROM messages m
    WHERE m.session_id = s.id AND m.user_id = s.user_id AND m.deleted_at IS NULL
  )
ORDER BY COALESCE(s.last_message_at, s.updated_at) DESC, s.id
LIMIT ?`, string(biz.SessionActive), string(biz.SessionMemoryDisabled), limit).Scan(&rows).Error
	})
	if err != nil {
		return nil, catalogError("list summary candidate sessions", err)
	}
	sessions := make([]biz.SummarySessionRef, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, biz.SummarySessionRef{UserID: row.UserID, SessionID: row.SessionID})
	}
	return sessions, nil
}

// toBizMessages 把消息行批量转换为领域消息。
func toBizMessages(records []messageModel) ([]biz.Message, error) {
	messages := make([]biz.Message, 0, len(records))
	for _, record := range records {
		message, err := toBizMessage(record)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// toBizSummary 把摘要行转换为领域摘要。
func toBizSummary(record sessionSummaryModel) (biz.SessionSummary, error) {
	parsed := make([]uuid.UUID, 0, len(record.SourceMessageIDs))
	parsed = append(parsed, record.SourceMessageIDs...)
	return biz.SessionSummary{
		ID: record.ID, SessionID: record.SessionID, UserID: record.UserID, Version: record.Version,
		SummaryText: record.SummaryText, SourceMessageIDs: parsed,
		SourceStartMessageID: record.SourceStartMessageID, SourceEndMessageID: record.SourceEndMessageID,
		SourceEndAt: record.SourceEndAt, SourceFingerprint: record.SourceFingerprint,
		CoveredMessageCount: record.CoveredMessageCount, ParentSummaryID: record.ParentSummaryID,
		Status: biz.SummaryStatus(record.Status), ModelProviderID: record.ModelProviderID, ModelID: record.ModelID,
		InputTokens: record.InputTokens, OutputTokens: record.OutputTokens,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}, nil
}

// 编译期断言摘要仓储实现。
var _ biz.SummaryRepository = (*SummaryRepository)(nil)

// 编译期断言摘要消息读取端口实现。
var _ biz.SummaryMessageReader = (*SessionRepository)(nil)
