package feishu

import "testing"

func TestNormalizeTextWithMentionsHandlesTenPlusMentionsWithoutPrefixCollision(t *testing.T) {
	mentions := []Mention{
		{Key: "@_user_1", OpenID: "ou_bot", Name: "Bot"},
		{Key: "@_user_2", OpenID: "ou_2", Name: "Alice"},
		{Key: "@_user_10", OpenID: "ou_10", Name: "Bob"},
	}
	got := normalizeTextWithMentions("@_user_1 请帮 @_user_10 和 @_user_2 汇总一下", mentions, "ou_bot", "Bot")
	want := "请帮 @Bob 和 @Alice 汇总一下"
	if got != want {
		t.Fatalf("normalizeTextWithMentions = %q, want %q", got, want)
	}
}
