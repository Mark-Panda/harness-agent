package data

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Mark-Panda/harness-agent/internal/biz"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// hotMessageKey 生成包含用户与会话维度的 Redis Key，防止跨用户复用上下文。
func hotMessageKey(userID, sessionID uuid.UUID) string {
	return fmt.Sprintf("session:%s:%s:messages", userID, sessionID)
}

// hotMessageMetadataKey 保存缓存版本与最新持久化消息 ID，独立于列表以覆盖缓存未命中期间的 Append。
func hotMessageMetadataKey(userID, sessionID uuid.UUID) string {
	return hotMessageKey(userID, sessionID) + ":metadata"
}

// hotMessage 是热缓存中的消息 DTO；只保存上下文回放所需字段。
type hotMessage struct {
	// ID 消息 ID。
	ID uuid.UUID `json:"id"`
	// Role 消息角色。
	Role biz.MessageRole `json:"role"`
	// Content 消息正文。
	Content string `json:"content"`
	// ToolCalls 工具调用元数据。
	ToolCalls []map[string]any `json:"tool_calls,omitempty"`
	// ToolCallID 工具结果对应的调用 ID。
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ToolName 工具名称。
	ToolName string `json:"tool_name,omitempty"`
	// TokenCount Token 估算。
	TokenCount int `json:"token_count,omitempty"`
	// SpeakerOpenID 飞书群聊发言人 open_id，单聊为空。
	SpeakerOpenID string `json:"speaker_open_id,omitempty"`
	// RunID 产生该消息的 Run ID；用户消息为空。
	RunID *uuid.UUID `json:"run_id,omitempty"`
	// CreatedAt 创建时间。
	CreatedAt time.Time `json:"created_at"`
}

// loadHotMessageScript 原子读取列表和版本元数据，避免把不同时间点的列表与高水位拼在一起。
var loadHotMessageScript = redis.NewScript(`
local payloads = redis.call('LRANGE', KEYS[1], 0, -1)
if #payloads == 0 then
  return {}
end
local version = redis.call('HGET', KEYS[2], 'version') or ''
local newest = redis.call('HGET', KEYS[2], 'newest') or ''
return {version, newest, unpack(payloads)}
`)

// invalidateHotMessageScript 只清理仍为本次读取版本的残窗，清空可能指向已软删消息的 newest 并刷新元数据 TTL，
// 同时推进 version 拒绝并发旧快照写回。
var invalidateHotMessageScript = redis.NewScript(`
local version = redis.call('HGET', KEYS[2], 'version') or ''
local newest = redis.call('HGET', KEYS[2], 'newest') or ''
if version ~= ARGV[1] or newest ~= ARGV[2] then
  return 0
end
redis.call('DEL', KEYS[1])
local numVersion = tonumber(version) or 0
redis.call('HDEL', KEYS[2], 'newest', 'newest_order')
redis.call('HSET', KEYS[2], 'version', numVersion + 1)
local ttl = tonumber(ARGV[3]) or 0
if ttl > 0 then
  redis.call('EXPIRE', KEYS[2], ttl)
end
return 1
`)

// explicitInvalidateHotMessageScript 删除热消息列表、清除可能失效的 newest（避免软删导致 24h 缓存穿透），
// 同时推进 :metadata 版本栅栏，确保并发中的旧 PG 快照（持有旧 version）被 saveHotMessageScript 拒绝。
var explicitInvalidateHotMessageScript = redis.NewScript(`
local key = KEYS[1]
local metadata = KEYS[2]
local ttl = tonumber(ARGV[1])
redis.call('DEL', key)
local version = tonumber(redis.call('HGET', metadata, 'version')) or 0
redis.call('HDEL', metadata, 'newest', 'newest_order')
redis.call('HSET', metadata, 'version', version + 1)
redis.call('EXPIRE', metadata, ttl)
return 1
`)

// saveHotMessageScript 使用 version CAS（当 expectedVersion >= 0）与高水位覆盖校验重建热消息窗口。
// 任何并发 Append 或 Invalidate 都会递增 version，从而可靠阻止旧 PG 快照覆盖新消息或复活已删除会话。
var saveHotMessageScript = redis.NewScript(`
local key = KEYS[1]
local metadata = KEYS[2]
local max = tonumber(ARGV[1])
local ttl = tonumber(ARGV[2])
local count = tonumber(ARGV[3])
local newestOrder = ARGV[4] or ''
local expectedVersion = tonumber(ARGV[5]) or -1
local currentNewest = redis.call('HGET', metadata, 'newest')
local currentVersion = tonumber(redis.call('HGET', metadata, 'version')) or 0
if expectedVersion >= 0 and currentVersion ~= expectedVersion then
  return 0
end
if count == 0 then
  redis.call('DEL', key)
  if expectedVersion >= 0 then
    redis.call('HDEL', metadata, 'newest', 'newest_order')
    redis.call('HSET', metadata, 'version', currentVersion + 1)
    redis.call('EXPIRE', metadata, ttl)
  elseif not currentNewest or currentNewest == '' then
    redis.call('DEL', metadata)
  end
  return 1
end
if currentNewest and currentNewest ~= '' then
  local covered = false
  for index = 1, count do
    if ARGV[5 + index] == currentNewest then
      covered = true
      break
    end
  end
  if not covered then
    return 0
  end
elseif redis.call('EXISTS', key) == 1 then
  return -1
end
local payloadStart = 6 + count
redis.call('DEL', key)
redis.call('RPUSH', key, unpack(ARGV, payloadStart, payloadStart + count - 1))
redis.call('LTRIM', key, -max, -1)
redis.call('EXPIRE', key, ttl)
if currentVersion < 0 then
  currentVersion = 0
end
redis.call('HSET', metadata, 'version', currentVersion + 1, 'newest', ARGV[5 + count], 'newest_order', newestOrder)
redis.call('EXPIRE', metadata, ttl)
return 1
`)

// appendHotMessageScript 幂等追加消息并原子推进版本；缓存不存在时只单调推进高水位，
// 不用单条消息伪造完整窗口，也不允许并发乱序的旧消息回退 newest。
var appendHotMessageScript = redis.NewScript(`
local key = KEYS[1]
local metadata = KEYS[2]
local payload = ARGV[1]
local messageID = ARGV[2]
local max = tonumber(ARGV[3])
local ttl = tonumber(ARGV[4])
local orderKey = ARGV[5] or ''
local version = tonumber(redis.call('HGET', metadata, 'version')) or 0
local newest = redis.call('HGET', metadata, 'newest')
local currentOrder = redis.call('HGET', metadata, 'newest_order')
if redis.call('EXISTS', key) == 0 then
  if not newest or newest == '' or not currentOrder or currentOrder == '' or orderKey == '' or orderKey > currentOrder then
    redis.call('HSET', metadata, 'version', version + 1, 'newest', messageID, 'newest_order', orderKey)
  else
    redis.call('HSET', metadata, 'version', version + 1)
  end
  redis.call('EXPIRE', metadata, ttl)
  return -1
end
if not newest or newest == '' or version <= 0 then
  return -2
end
if redis.call('LPOS', key, payload) then
  redis.call('EXPIRE', key, ttl)
  redis.call('EXPIRE', metadata, ttl)
  return 0
end
if currentOrder and currentOrder ~= '' and orderKey ~= '' and orderKey <= currentOrder then
  -- 乱序到达的旧消息不能直接 RPUSH 到热窗口末尾，更不能回退 newest 高水位；
  -- 删除热列表强制下次 Load 回源 PG 重建有序窗口，同时保留当前更高水位防陈旧快照污染。
  redis.call('DEL', key)
  redis.call('HSET', metadata, 'version', version + 1)
  redis.call('EXPIRE', metadata, ttl)
  return -3
end
redis.call('RPUSH', key, payload)
redis.call('LTRIM', key, -max, -1)
redis.call('HSET', metadata, 'version', version + 1, 'newest', messageID, 'newest_order', orderKey)
redis.call('EXPIRE', key, ttl)
redis.call('EXPIRE', metadata, ttl)
return 1
`)

// HotMessageRepository 是会话热消息的 Redis 实现，使用列表保存时间正序消息。
type HotMessageRepository struct {
	client *redis.Client
	// ttl 缓存过期时间，避免长期占用内存。
	ttl time.Duration
	// maxMessages 单个会话保留的最大消息数。
	maxMessages int
}

// NewHotMessageStore 构造热消息缓存；maxMessages 与 ttl 非正时使用安全默认值。
func NewHotMessageStore(client *redis.Client, maxMessages int, ttl time.Duration) (*HotMessageRepository, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: redis client is required", biz.ErrInvalidConfig)
	}
	if maxMessages <= 0 {
		maxMessages = 100
	}
	if maxMessages > 500 {
		maxMessages = 500
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &HotMessageRepository{client: client, ttl: ttl, maxMessages: maxMessages}, nil
}

// Load 按时间正序读取热消息；缺少版本、高水位不一致或消息残窗均回源 PostgreSQL。
func (r *HotMessageRepository) Load(ctx context.Context, userID, sessionID uuid.UUID) ([]biz.Message, bool, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return nil, false, fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	values, err := loadHotMessageScript.Run(ctx, r.client,
		[]string{hotMessageKey(userID, sessionID), hotMessageMetadataKey(userID, sessionID)}).StringSlice()
	if err != nil {
		return nil, false, fmt.Errorf("load hot messages: %w", err)
	}
	// 空列表不视为命中；独立高水位必须保留，用于拒绝尚未包含并发 Append 的旧快照。
	if len(values) == 0 {
		return nil, false, nil
	}
	loadedVersion, loadedNewest := "", ""
	if len(values) >= 2 {
		loadedVersion, loadedNewest = values[0], values[1]
	}
	invalidateLoaded := func() {
		_ = invalidateHotMessageScript.Run(ctx, r.client,
			[]string{hotMessageKey(userID, sessionID), hotMessageMetadataKey(userID, sessionID)},
			loadedVersion, loadedNewest, hotMessageTTLSeconds(r.ttl)).Err()
	}
	invalidWindow := func() ([]biz.Message, bool, error) {
		invalidateLoaded()
		return nil, false, nil
	}
	if len(values) < 3 {
		return invalidWindow()
	}
	version, versionErr := strconv.ParseInt(values[0], 10, 64)
	newest, newestErr := uuid.Parse(values[1])
	if versionErr != nil || version <= 0 || newestErr != nil || newest == uuid.Nil {
		return invalidWindow()
	}
	payloads := values[2:]
	messages := make([]biz.Message, 0, len(payloads))
	for _, payload := range payloads {
		var record hotMessage
		if err := json.Unmarshal([]byte(payload), &record); err != nil {
			invalidateLoaded()
			return nil, false, fmt.Errorf("decode hot message: %w", err)
		}
		messages = append(messages, biz.Message{
			ID: record.ID, SessionID: sessionID, UserID: userID, Role: record.Role, Content: record.Content,
			ToolCalls: record.ToolCalls, ToolCallID: record.ToolCallID, ToolName: record.ToolName,
			TokenCount: record.TokenCount, SpeakerOpenID: record.SpeakerOpenID, RunID: record.RunID,
			CreatedAt: record.CreatedAt,
		})
	}
	if err := validateHotMessageOrder(messages); err != nil || messages[len(messages)-1].ID != newest {
		return invalidWindow()
	}
	if !hasUserMessage(messages) {
		// 长工具链超过 maxMessages 条时，尾部自然不含 user 消息；直接回源 PG 读取完整历史而不反复删建缓存，
		// 仅在窗口未满却缺少 user 消息（真实残窗）时执行清理。
		if len(messages) < r.maxMessages {
			return invalidWindow()
		}
		return nil, false, nil
	}
	return messages, true, nil
}

// validateHotMessageOrder 校验 PostgreSQL 使用的 created_at + id 正序，并拒绝空 ID 与重复消息。
func validateHotMessageOrder(messages []biz.Message) error {
	seen := make(map[uuid.UUID]struct{}, len(messages))
	for index, message := range messages {
		if message.ID == uuid.Nil {
			return fmt.Errorf("hot message id is missing")
		}
		if _, exists := seen[message.ID]; exists {
			return fmt.Errorf("hot message %s is duplicated", message.ID)
		}
		seen[message.ID] = struct{}{}
		if index == 0 {
			continue
		}
		previous := messages[index-1]
		if message.CreatedAt.Before(previous.CreatedAt) ||
			(message.CreatedAt.Equal(previous.CreatedAt) && message.ID.String() <= previous.ID.String()) {
			return fmt.Errorf("hot messages are out of order at %s", message.ID)
		}
	}
	return nil
}

// hasUserMessage 判断窗口内是否存在用户输入。
func hasUserMessage(messages []biz.Message) bool {
	for _, message := range messages {
		if message.Role == biz.MessageUser {
			return true
		}
	}
	return false
}

// SnapshotVersion 读取当前会话热消息元数据版本号，供回源 PG 前捕获栅栏并在 SaveIfVersion 中执行 CAS 校验。
func (r *HotMessageRepository) SnapshotVersion(ctx context.Context, userID, sessionID uuid.UUID) (int64, error) {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return 0, fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	raw, err := r.client.HGet(ctx, hotMessageMetadataKey(userID, sessionID), "version").Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("snapshot hot message version: %w", err)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, nil
	}
	return v, nil
}

// Save 用 PG 快照重建缓存；快照未覆盖当前高水位时保留现有窗口，绝不回退并发 Append。
func (r *HotMessageRepository) Save(ctx context.Context, userID, sessionID uuid.UUID, messages []biz.Message) error {
	return r.SaveIfVersion(ctx, userID, sessionID, -1, messages)
}

// SaveIfVersion 在期望版本匹配时（expectedVersion >= 0）原子写回 PG 快照，
// 并发期间若发生 Append 或 Invalidate 推进版本则静默放弃旧快照，绝不丢失新消息或复活已删会话。
func (r *HotMessageRepository) SaveIfVersion(ctx context.Context, userID, sessionID uuid.UUID, expectedVersion int64, messages []biz.Message) error {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	if err := validateHotMessageOrder(messages); err != nil {
		return fmt.Errorf("save hot messages: %w", err)
	}
	// 若截断后的最后 maxMessages 条全为工具调用链（无 user 消息），跳过写入不可用的列表窗口；
	// 持有 expectedVersion 时通过 count=0 的 CAS 路径清理旧列表，避免误删并发新写入的窗口。
	if len(messages) > r.maxMessages && !hasUserMessage(messages[len(messages)-r.maxMessages:]) {
		if expectedVersion >= 0 {
			messages = nil
		} else {
			return r.Invalidate(ctx, userID, sessionID)
		}
	}
	newestOrder := ""
	if len(messages) > 0 {
		newestOrder = hotMessageOrderKey(messages[len(messages)-1])
	}
	arguments := make([]any, 0, 5+2*len(messages))
	arguments = append(arguments, r.maxMessages, hotMessageTTLSeconds(r.ttl), len(messages), newestOrder, expectedVersion)
	for _, message := range messages {
		arguments = append(arguments, message.ID.String())
	}
	for _, message := range messages {
		encoded, err := json.Marshal(messageToHot(message, sessionID, userID))
		if err != nil {
			return fmt.Errorf("encode hot message: %w", err)
		}
		arguments = append(arguments, encoded)
	}
	if err := saveHotMessageScript.Run(ctx, r.client,
		[]string{hotMessageKey(userID, sessionID), hotMessageMetadataKey(userID, sessionID)}, arguments...).Err(); err != nil {
		return fmt.Errorf("save hot messages: %w", err)
	}
	return nil
}

// Append 幂等追加单条消息、推进高水位并裁剪长度；缓存缺失时仅记录版本，等待 PG 快照重建。
func (r *HotMessageRepository) Append(ctx context.Context, userID, sessionID uuid.UUID, message biz.Message) error {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	if message.ID == uuid.Nil {
		return fmt.Errorf("%w: hot message id is required", biz.ErrInvalidConfig)
	}
	encoded, err := json.Marshal(messageToHot(message, sessionID, userID))
	if err != nil {
		return fmt.Errorf("encode hot message: %w", err)
	}
	_, err = appendHotMessageScript.Run(ctx, r.client,
		[]string{hotMessageKey(userID, sessionID), hotMessageMetadataKey(userID, sessionID)},
		encoded, message.ID.String(), r.maxMessages, hotMessageTTLSeconds(r.ttl), hotMessageOrderKey(message)).Result()
	if err != nil {
		return fmt.Errorf("append hot message: %w", err)
	}
	return nil
}

// hotMessageOrderKey 生成与 PostgreSQL (created_at, id) 排序一致的字典序高水位键，
// 防止冷缓存并发写入时旧消息覆盖新消息的 newest 高水位。
func hotMessageOrderKey(message biz.Message) string {
	if message.CreatedAt.IsZero() {
		return ""
	}
	return fmt.Sprintf("%020d:%s", message.CreatedAt.UTC().UnixNano(), message.ID.String())
}

func hotMessageTTLSeconds(ttl time.Duration) int64 {
	seconds := int64(ttl.Seconds())
	if seconds <= 0 {
		return 1
	}
	return seconds
}

// Invalidate 删除会话热消息列表并递增元数据版本栅栏，避免并发中的陈旧 PG 快照覆盖缓存。
func (r *HotMessageRepository) Invalidate(ctx context.Context, userID, sessionID uuid.UUID) error {
	if userID == uuid.Nil || sessionID == uuid.Nil {
		return fmt.Errorf("%w: user and session ids are required", biz.ErrInvalidConfig)
	}
	if err := explicitInvalidateHotMessageScript.Run(ctx, r.client,
		[]string{hotMessageKey(userID, sessionID), hotMessageMetadataKey(userID, sessionID)},
		hotMessageTTLSeconds(r.ttl)).Err(); err != nil {
		return fmt.Errorf("invalidate hot messages: %w", err)
	}
	return nil
}

// DeleteUser 按用户维度批量清理该用户全部会话的热消息与元数据键，避免账号/记忆清理执行 N 次循环。
func (r *HotMessageRepository) DeleteUser(ctx context.Context, userID uuid.UUID) error {
	if r == nil || r.client == nil || userID == uuid.Nil {
		return nil
	}
	pattern := fmt.Sprintf("session:%s:*:messages*", userID)
	var cursor uint64
	for {
		keys, next, err := r.client.Scan(ctx, cursor, pattern, 200).Result()
		if err != nil {
			return fmt.Errorf("scan user hot messages: %w", err)
		}
		if len(keys) > 0 {
			if err := r.client.Unlink(ctx, keys...).Err(); err != nil {
				return fmt.Errorf("unlink user hot messages: %w", err)
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}

// messageToHot 把领域消息转换为缓存 DTO。
func messageToHot(message biz.Message, sessionID, userID uuid.UUID) hotMessage {
	return hotMessage{
		ID: message.ID, Role: message.Role, Content: message.Content, ToolCalls: message.ToolCalls,
		ToolCallID: message.ToolCallID, ToolName: message.ToolName, TokenCount: message.TokenCount,
		SpeakerOpenID: message.SpeakerOpenID, RunID: message.RunID, CreatedAt: message.CreatedAt,
	}
}

// 编译期断言接口实现。
var _ biz.HotMessageStore = (*HotMessageRepository)(nil)
