package service

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// Devin GetUserStatus 不返回 weekly 剩余百分比，窗口归因必须来自真实对话流错误。
func TestDevinQuotaExhaustedWindow(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "weekly",
			body: `{"error":{"code":"failed_precondition","message":"Your weekly usage quota has been exhausted. Visit https://app.devin.ai/settings/usage"}}`,
			want: "weekly",
		},
		{
			name: "daily",
			body: `{"error":{"code":"failed_precondition","message":"Your daily usage quota has been exhausted."}}`,
			want: "daily",
		},
		{
			name: "unqualified",
			body: `{"error":{"code":"failed_precondition","message":"Your usage quota has been exhausted."}}`,
			want: "",
		},
		{
			name: "non quota error",
			body: `{"error":{"code":"other","message":"weekly maintenance"}}`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, devinQuotaExhaustedWindow([]byte(tc.body)))
		})
	}
}

// 恢复探针拿到的是拼接后的 trailer 文案；存量 marker 的归因补写依赖此口径一致。
func TestDevinQuotaExhaustedWindowFromMessage(t *testing.T) {
	require.Equal(t, "weekly", devinQuotaExhaustedWindowFromMessage(
		"devin probe upstream trailer error: failed_precondition: Your weekly usage quota has been exhausted."))
	require.Equal(t, "daily", devinQuotaExhaustedWindowFromMessage(
		"devin probe upstream trailer error: failed_precondition: Your daily usage quota has been exhausted."))
	require.Empty(t, devinQuotaExhaustedWindowFromMessage("devin probe upstream trailer error: weekly maintenance"))
}

func TestBackfillDevinQuotaWindow(t *testing.T) {
	trailerErr := fmt.Errorf("devin probe upstream trailer error: failed_precondition: Your weekly usage quota has been exhausted.")

	legacy := &TempUnschedState{
		MatchedKeyword:  devinUpstreamQuotaExhaustedMarker,
		ErrorMessage:    "devin upstream daily usage quota exhausted",
		TriggeredAtUnix: 1,
	}
	backfillDevinQuotaWindow(legacy, trailerErr)
	require.Equal(t, "weekly", legacy.QuotaWindow)
	require.Contains(t, legacy.ErrorMessage, "weekly usage quota has been exhausted")
	require.Greater(t, legacy.TriggeredAtUnix, int64(1))

	// 已有归因不被覆盖。
	existing := &TempUnschedState{MatchedKeyword: devinUpstreamQuotaExhaustedMarker, QuotaWindow: "daily"}
	backfillDevinQuotaWindow(existing, trailerErr)
	require.Equal(t, "daily", existing.QuotaWindow)

	// 非 Devin marker 不补写。
	other := &TempUnschedState{MatchedKeyword: "429", QuotaWindow: ""}
	backfillDevinQuotaWindow(other, trailerErr)
	require.Empty(t, other.QuotaWindow)
}

func TestAccountDevinQuotaExhaustedInfo(t *testing.T) {
	account := &Account{
		Platform: PlatformDevin,
		TempUnschedulableReason: `{"until_unix":1,"triggered_at_unix":1700000000,` +
			`"matched_keyword":"devin_upstream_quota_exhausted",` +
			`"error_message":"Your weekly usage quota has been exhausted.","quota_window":"weekly"}`,
	}
	window, at, message := account.DevinQuotaExhaustedInfo()
	require.Equal(t, "weekly", window)
	require.Equal(t, int64(1700000000), at)
	require.Contains(t, message, "weekly usage quota has been exhausted")

	// 非 Devin 或无 marker 时不得返回任何归因。
	other := *account
	other.Platform = PlatformOpenAI
	window, at, message = other.DevinQuotaExhaustedInfo()
	require.Empty(t, window)
	require.Zero(t, at)
	require.Empty(t, message)
}
