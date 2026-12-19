package feishu

import (
	"encoding/json"
	"testing"
)

// TestParseMessageEventNestedMentionID 验证真实飞书 im.message.receive_v1 嵌套 id.open_id 结构与旧扁平结构均正确解析。
func TestParseMessageEventNestedMentionID(t *testing.T) {
	raw := json.RawMessage(`{
		"sender":{"sender_id":{"open_id":"ou_sender","user_id":"u_sender"},"sender_type":"user"},
		"message":{
			"message_id":"om_nested_1",
			"chat_id":"oc_group_1",
			"chat_type":"group",
			"message_type":"text",
			"content":"{\"text\":\"@_user_1 请总结一下\"}",
			"mentions":[
				{"key":"@_user_1","id":{"open_id":"ou_bot_real","user_id":"u_bot"},"name":"助手机器人"}
			]
		}
	}`)
	event, err := ParseMessageEvent(raw)
	if err != nil {
		t.Fatalf("ParseMessageEvent() error = %v", err)
	}
	if len(event.Mentions) != 1 {
		t.Fatalf("mentions len = %d, want 1", len(event.Mentions))
	}
	if event.Mentions[0].OpenID != "ou_bot_real" || event.Mentions[0].UserID != "u_bot" {
		t.Fatalf("decoded mention = %+v", event.Mentions[0])
	}
	if !event.Triggered("ou_bot_real", "") {
		t.Fatalf("expected Triggered(ou_bot_real) to return true")
	}
	if event.Triggered("ou_other", "") {
		t.Fatalf("expected Triggered(ou_other) to return false")
	}
	// ThreadKey 优先 thread_id -> root_id -> parent_id -> ""。
	if got := (MessageEvent{RootID: "r1", ParentID: "p1"}).ThreadKey(); got != "r1" {
		t.Fatalf("ThreadKey(root) = %q", got)
	}
	if got := (MessageEvent{ParentID: "p1"}).ThreadKey(); got != "p1" {
		t.Fatalf("ThreadKey(parent) = %q", got)
	}
	if got := (MessageEvent{}).ThreadKey(); got != "" {
		t.Fatalf("ThreadKey(empty) = %q", got)
	}
}

// TestParseCardActionEvent 验证飞书 card.action.trigger 载荷解析与异常拦截。
func TestParseCardActionEvent(t *testing.T) {
	raw := json.RawMessage(`{
		"operator":{"tenant_key":"t1","open_id":"ou_approver","user_id":"u_1"},
		"action":{"tag":"button","value":{"action":"tool_approval","run_id":"run-1","approval_id":"app-1","decision":"approve"}},
		"context":{"open_message_id":"om_card_1","open_chat_id":"oc_chat_1"}
	}`)
	ev, err := ParseCardActionEvent(raw)
	if err != nil {
		t.Fatalf("ParseCardActionEvent() = %v", err)
	}
	if ev.OperatorOpenID != "ou_approver" || ev.TenantKey != "t1" || ev.OpenMessageID != "om_card_1" || ev.ActionValue["decision"] != "approve" {
		t.Fatalf("unexpected card event: %+v", ev)
	}
	if _, err := ParseCardActionEvent(json.RawMessage(`{"operator":{}}`)); err == nil {
		t.Fatalf("expected error for missing operator/action")
	}
	if _, err := ParseCardActionEvent(json.RawMessage(`{bad`)); err == nil {
		t.Fatalf("expected decode error")
	}
}

// TestVerifierTokenAndEdgeCases 覆盖 NewVerifier、VerifyToken 与 VerifyAndDecrypt 边界分支。
func TestVerifierTokenAndEdgeCases(t *testing.T) {
	if _, err := NewVerifier(VerifierConfig{EncryptKeys: []EncryptionKey{{ID: "k1", Secret: ""}}}); err == nil {
		t.Fatalf("expected error for empty encrypt key")
	}
	v, err := NewVerifier(VerifierConfig{VerificationToken: "verify-tok"})
	if err != nil {
		t.Fatalf("NewVerifier() = %v", err)
	}
	if err := v.VerifyToken("verify-tok"); err != nil {
		t.Fatalf("VerifyToken(valid) = %v", err)
	}
	if err := v.VerifyToken("wrong-tok"); err == nil {
		t.Fatalf("VerifyToken(wrong) should fail")
	}
	// 无 encrypt_key 时 Decrypt 返回错误，VerifyAndDecrypt 原样透传明文。
	if _, _, err := v.Decrypt("abc"); err == nil {
		t.Fatalf("expected Decrypt error without encrypt key")
	}
	plain := []byte(`{"type":"url_verification","challenge":"ch_1","token":"verify-tok"}`)
	out, err := v.VerifyAndDecrypt(Request{Body: plain})
	if err != nil || string(out) != string(plain) {
		t.Fatalf("VerifyAndDecrypt(plain url_verification) = %q, %v", out, err)
	}
	// 缺少 token 时拒绝。
	if err := v.VerifyToken(""); err == nil {
		t.Fatalf("VerifyToken(empty) should fail")
	}
	// 带加密密钥时签名非法必须被拒绝。
	vEnc, err := NewVerifier(VerifierConfig{
		VerificationToken: "verify-tok",
		EncryptKeys:       []EncryptionKey{{ID: "k1", Secret: "test-encrypt-key-32bytes-secret"}},
	})
	if err != nil {
		t.Fatalf("NewVerifier(encrypted) = %v", err)
	}
	if _, err := vEnc.VerifyAndDecrypt(Request{Body: []byte(`{"encrypt":"bad"}`)}); err == nil {
		t.Fatalf("expected signature rejection for unsigned encrypted request")
	}
	if _, _, err := vEnc.Decrypt("not-base64!!!"); err == nil {
		t.Fatalf("expected Decrypt failure for invalid ciphertext")
	}
	// LongConnection 校验空 handler。
	if _, err := NewLongConnection(LongConnectionConfig{}); err == nil {
		t.Fatalf("expected error when handler is nil")
	}
}

// TestMessageEventTextForBotPreservesOtherMentions 验证移除机器人 @ 占位符的同时保留其他群成员名字。
func TestMessageEventTextForBotPreservesOtherMentions(t *testing.T) {
	ev := MessageEvent{
		MessageType: "text",
		Content:     `{"text":"@_user_1 请让 @_user_2 和 @_user_3 跟进这个需求"}`,
		Mentions: []Mention{
			{Key: "@_user_1", OpenID: "ou_bot", Name: "助手机器人"},
			{Key: "@_user_2", OpenID: "ou_zhangsan", Name: "张三"},
			{Key: "@_user_3", OpenID: "ou_noname", Name: ""},
		},
	}
	if got := ev.TextForBot("ou_bot", "助手机器人"); got != "请让 @张三 和  跟进这个需求" {
		t.Fatalf("TextForBot(openID) = %q", got)
	}
	// 无 open_id 时按机器人名匹配。
	if got := ev.TextForBot("", "助手机器人"); got != "请让 @张三 和  跟进这个需求" {
		t.Fatalf("TextForBot(botName) = %q", got)
	}
	// 纯 @ 机器人消息应返回空串以便触发提示。
	onlyBot := MessageEvent{
		MessageType: "text",
		Content:     `{"text":"@_user_1"}`,
		Mentions:    []Mention{{Key: "@_user_1", OpenID: "ou_bot", Name: "助手机器人"}},
	}
	if got := onlyBot.TextForBot("ou_bot", "助手机器人"); got != "" {
		t.Fatalf("onlyBot TextForBot = %q, want empty", got)
	}
	// 富文本 post 保留非机器人 at 节点成员名。
	postEv := MessageEvent{
		MessageType: "post",
		Content: `{"title":"任务分配","content":[[{"tag":"at","user_id":"ou_bot","user_name":"助手机器人"},{"tag":"text","text":"请"},{"tag":"at","user_id":"ou_zhangsan","user_name":"张三"},{"tag":"text","text":"核对发布清单"}]]}`,
	}
	if got := postEv.TextForBot("ou_bot", "助手机器人"); got != "任务分配\n请@张三 核对发布清单" {
		t.Fatalf("post TextForBot = %q", got)
	}
}

// TestCardActionAckToast 验证审批与通用卡片按钮的即时提示文案。
func TestCardActionAckToast(t *testing.T) {
	if toast := CardActionAckToast(map[string]any{"action": "tool_approval", "decision": "approve"}); toast.Content != "已提交批准请求，正在处理" {
		t.Fatalf("approve toast = %+v", toast)
	}
	if toast := CardActionAckToast(map[string]any{"action": "tool_approval", "decision": "deny"}); toast.Content != "已提交拒绝请求，正在处理" {
		t.Fatalf("deny toast = %+v", toast)
	}
	if toast := CardActionAckToast(map[string]any{"action": "other"}); toast.Content != "操作已收到，正在处理" {
		t.Fatalf("other toast = %+v", toast)
	}
}
