package service

import "testing"

// TestIsCursorUpstreamQuotaInsufficient403Recognize 钉死额度不足 403 的文案判据：
// 旧「额度不足」措辞保持命中；2026-12-01 kn-cy「预扣费额度失败 + 剩余额度/需要预扣费额度」
// 新措辞命中；普通 403 与非 cursor 平台不命中。
func TestIsCursorUpstreamQuotaInsufficient403Recognize(t *testing.T) {
	const (
		realMsg  = "预扣费额度失败, 用户剩余额度: ＄0.060364, 需要预扣费额度: ＄0.089806 (request id: 0123456789abcdef)"
		legacyMsg = "用户额度不足, 剩余额度: ＄0.000000"
	)
	cursor := &Account{Platform: PlatformCursor}

	cases := []struct {
		name string
		acc  *Account
		msg  string
		want bool
	}{
		{"kncy 预扣费失败新文案", cursor, realMsg, true},
		{"旧额度不足文案", cursor, legacyMsg, true},
		{"预扣费失败但无额度短语", cursor, "预扣费额度失败, 请稍后重试", false},
		{"仅普通权限拒绝", cursor, `{"error":{"message":"permission denied"}}`, false},
		{"账号封禁", cursor, `{"error":{"message":"account suspended"}}`, false},
		{"非 cursor 平台即使命中文案也不停调", &Account{Platform: PlatformOpenAI}, realMsg, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCursorUpstreamQuotaInsufficient403(tc.acc, tc.msg, []byte(tc.msg)); got != tc.want {
				t.Fatalf("isCursorUpstreamQuotaInsufficient403() = %v, want %v (msg=%s)", got, tc.want, tc.msg)
			}
		})
	}

	// 全角/半角货币符号与英文大小写不影响中文片段匹配。
	variant := "预扣费额度失败, 用户剩余额度: $0.060364, 需要预扣费额度: $0.089806"
	if !isCursorUpstreamQuotaInsufficient403(cursor, variant, []byte(variant)) {
		t.Fatal("半角货币符号的新文案应命中")
	}
}
