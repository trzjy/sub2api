package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCursorQuotaRecognize 钉住 isCursorUpstreamQuotaInsufficient403 的文案判据：
// 旧「额度不足」措辞保持命中；kn-cy 的「预扣费额度失败 + 剩余额度/需要预扣费额度」
// 新措辞命中；仅含"额度"的普通 403 与非 cursor 平台一律不命中。
func TestCursorQuotaRecognize(t *testing.T) {
	const (
		realMsg = "预扣费额度失败, 用户剩余额度: ＄0.060364, " +
			"需要预扣费额度: ＄0.089806 (request id: 0123456789abcdef)"
		legacyMsg = "用户额度不足, 剩余额度: ＄0.000000"
	)

	tests := []struct {
		name    string
		account *Account
		msg     string
		body    string
		want    bool
	}{
		{
			name:    "real kn-cy prepay failure text",
			account: &Account{Platform: PlatformCursor},
			msg:     realMsg,
			want:    true,
		},
		{
			name:    "real text in response body",
			account: &Account{Platform: PlatformCursor},
			body:    realMsg,
			want:    true,
		},
		{
			name:    "halfwidth currency symbol insensitive",
			account: &Account{Platform: PlatformCursor},
			msg:     "预扣费额度失败, 用户剩余额度: $0.060364",
			want:    true,
		},
		{
			name:    "legacy quota insufficient wording still hits",
			account: &Account{Platform: PlatformCursor},
			msg:     legacyMsg,
			want:    true,
		},
		{
			name:    "permission denied 403 misses",
			account: &Account{Platform: PlatformCursor},
			msg:     "权限不足，无法访问该资源",
			want:    false,
		},
		{
			name:    "banned account 403 misses",
			account: &Account{Platform: PlatformCursor},
			msg:     "账号已被封禁",
			want:    false,
		},
		{
			name:    "plain quota adjustment 403 misses",
			account: &Account{Platform: PlatformCursor},
			msg:     "您的额度调整申请已提交，请稍后再试",
			want:    false,
		},
		{
			name:    "prepay failure alone without remaining or required misses",
			account: &Account{Platform: PlatformCursor},
			msg:     "预扣费额度失败，请稍后重试",
			want:    false,
		},
		{
			name:    "remaining quota alone without prepay failure misses",
			account: &Account{Platform: PlatformCursor},
			msg:     "用户剩余额度: ＄0.060364",
			want:    false,
		},
		{
			name:    "non cursor platform misses on real text",
			account: &Account{Platform: PlatformOpenAI},
			msg:     realMsg,
			want:    false,
		},
		{
			name:    "non cursor platform misses on legacy text",
			account: &Account{Platform: PlatformGemini},
			msg:     legacyMsg,
			want:    false,
		},
		{
			name:    "nil account misses",
			account: nil,
			msg:     realMsg,
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isCursorUpstreamQuotaInsufficient403(tc.account, tc.msg, []byte(tc.body))
			require.Equal(t, tc.want, got)
		})
	}
}
