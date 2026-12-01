package service

import (
	"fmt"
	"testing"
	"time"
)

// cursorQuotaParkReason 按 TempUnschedState 的 JSON 形状构造停调原因。
// until_unix 固定为 1（早已过期），关键字来自同源 marker 常量，
// 因此该字符串的 matched_keyword 字段等于 CursorUpstreamQuotaExhaustedMarker 的值。
func cursorQuotaParkReason(marker string) string {
	return fmt.Sprintf(`{"until_unix":1,"matched_keyword":%q}`, marker)
}

func cursorQuotaParkPastUntil() *time.Time {
	past := time.Now().Add(-time.Hour)
	return &past
}

func cursorQuotaParkAccount(platform, reason string, until *time.Time) *Account {
	return &Account{
		Status:                  StatusActive,
		Schedulable:             true,
		Platform:                platform,
		TempUnschedulableUntil:  until,
		TempUnschedulableReason: reason,
	}
}

func TestIsSchedulableCursorQuotaPark(t *testing.T) {
	past := cursorQuotaParkPastUntil()

	t.Run("quota_exhausted_marker_blocks_after_until_expired", func(t *testing.T) {
		// until 已过期，但 reason 仍带 Cursor 额度耗尽 marker：持续停调。
		a := cursorQuotaParkAccount(PlatformCursor, cursorQuotaParkReason(CursorUpstreamQuotaExhaustedMarker), past)
		if a.IsSchedulable() {
			t.Fatal("Cursor 额度耗尽 marker 未清除时账号应保持停调，即使 until 已过期")
		}
	})

	t.Run("quota_exhausted_marker_blocks_without_until", func(t *testing.T) {
		// until=nil 也不自动回池，唯一解除路径是探针探通后清除停调。
		a := cursorQuotaParkAccount(PlatformCursor, cursorQuotaParkReason(CursorUpstreamQuotaExhaustedMarker), nil)
		if a.IsSchedulable() {
			t.Fatal("带 Cursor 额度耗尽 marker 的账号应为持续停调（until=nil 也不回池）")
		}
	})

	t.Run("cursor_without_marker_unaffected", func(t *testing.T) {
		// 不带 marker 的 cursor 账号不受影响，until 过期即可恢复。
		a := cursorQuotaParkAccount(PlatformCursor, cursorQuotaParkReason("other_marker"), past)
		if !a.IsSchedulable() {
			t.Fatal("不带 Cursor 额度耗尽 marker 的 cursor 账号不受影响，until 已过期应可调度")
		}
	})

	t.Run("non_cursor_platform_with_marker_unaffected", func(t *testing.T) {
		// 非 cursor 平台即使带同款 marker 也不命中。
		a := cursorQuotaParkAccount(PlatformOpenAI, cursorQuotaParkReason(CursorUpstreamQuotaExhaustedMarker), past)
		if !a.IsSchedulable() {
			t.Fatal("非 cursor 平台带 Cursor 额度耗尽 marker 时不应被持续停调")
		}
	})
}

func TestIsParkedPendingCursorQuotaRecovery(t *testing.T) {
	t.Run("nil_account_returns_false", func(t *testing.T) {
		var a *Account
		if a.IsParkedPendingCursorQuotaRecovery() {
			t.Fatal("nil 账号应安全返回 false")
		}
	})

	t.Run("cursor_marker_returns_true", func(t *testing.T) {
		a := cursorQuotaParkAccount(PlatformCursor, cursorQuotaParkReason(CursorUpstreamQuotaExhaustedMarker), cursorQuotaParkPastUntil())
		if !a.IsParkedPendingCursorQuotaRecovery() {
			t.Fatal("带 Cursor 额度耗尽 marker 的 cursor 账号应处于等待探针恢复状态")
		}
	})

	t.Run("other_marker_returns_false", func(t *testing.T) {
		a := cursorQuotaParkAccount(PlatformCursor, cursorQuotaParkReason("other_marker"), cursorQuotaParkPastUntil())
		if a.IsParkedPendingCursorQuotaRecovery() {
			t.Fatal("其他 marker 不应被判为 Cursor 额度耗尽等待恢复")
		}
	})

	t.Run("non_cursor_platform_returns_false", func(t *testing.T) {
		a := cursorQuotaParkAccount(PlatformDevin, cursorQuotaParkReason(CursorUpstreamQuotaExhaustedMarker), cursorQuotaParkPastUntil())
		if a.IsParkedPendingCursorQuotaRecovery() {
			t.Fatal("非 cursor 平台带 marker 时不应命中")
		}
	})

	t.Run("invalid_json_returns_false", func(t *testing.T) {
		a := cursorQuotaParkAccount(PlatformCursor, "not-json", cursorQuotaParkPastUntil())
		if a.IsParkedPendingCursorQuotaRecovery() {
			t.Fatal("非法 JSON reason 应安全返回 false")
		}
	})
}
