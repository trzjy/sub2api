package service

import "testing"

// Devin 批量用量中的降级对象必须按错误类型分流：
// 上游查询失败归入 errors（不得覆盖前端旧快照）；本站费用折算失败留在 usage（额度窗口仍有效）。
func TestDevinErrorOnlyUsageMessage(t *testing.T) {
	cases := []struct {
		name    string
		account *Account
		usage   *UsageInfo
		want    string
	}{
		{
			name:    "upstream failure routes to errors",
			account: &Account{Platform: PlatformDevin},
			usage:   &UsageInfo{Error: "devin status http: timeout", ErrorKind: usageErrorKindUpstream},
			want:    "devin status http: timeout",
		},
		{
			name:    "local cost failure keeps valid snapshot",
			account: &Account{Platform: PlatformDevin},
			usage: &UsageInfo{
				Error:      "devin local cost: boom",
				ErrorKind:  usageErrorKindLocalCost,
				DevinUsage: &DevinAccountStatus{},
			},
			want: "",
		},
		{
			name:    "legacy error-with-snapshot stays in usage",
			account: &Account{Platform: PlatformDevin},
			usage:   &UsageInfo{Error: "degraded", DevinUsage: &DevinAccountStatus{}},
			want:    "",
		},
		{
			name:    "non-devin unaffected",
			account: &Account{Platform: PlatformOpenAI},
			usage:   &UsageInfo{Error: "boom", ErrorKind: usageErrorKindUpstream},
			want:    "",
		},
		{
			name:    "no error text",
			account: &Account{Platform: PlatformDevin},
			usage:   &UsageInfo{ErrorKind: usageErrorKindUpstream},
			want:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := devinErrorOnlyUsageMessage(tc.account, tc.usage); got != tc.want {
				t.Fatalf("devinErrorOnlyUsageMessage() = %q, want %q", got, tc.want)
			}
		})
	}
}
