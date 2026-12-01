//go:build unit

// FIX-3 外审 should_fix #5：Cursor 额度耗尽停调（StatusCode=403 + cursor marker）
// 原走默认 5s 快速补探，持续失败时高频消耗上游额度。本文件锁定 cursor marker
// 纳入 5min 慢补探，并保护 429 / Devin marker 的既有慢类行为与普通 403 快类回归。

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

// parkedCursorQuotaAccount 构造带指定 StatusCode / marker 的停调账号；平台设为
// PlatformCursor 以匹配 IsParkedPendingCursorQuotaRecovery 的持续停调判定。
func parkedCursorQuotaAccount(id int64, statusCode int, marker string) *Account {
	until := time.Now().Add(5 * time.Minute)
	state := TempUnschedState{
		UntilUnix:      until.Unix(),
		MatchedKeyword: marker,
		Tier:           HealthBreakerTierTrip,
		StatusCode:     statusCode,
	}
	reason, _ := json.Marshal(state)
	return &Account{
		ID:                      id,
		Platform:                domain.PlatformCursor,
		Type:                    AccountTypeAPIKey,
		TempUnschedulableUntil:  &until,
		TempUnschedulableReason: string(reason),
	}
}

// TestQuotaExhaustedTripSlowProbeClassification 表驱动锁定慢类分类：
// 429、Devin marker、Cursor marker 归慢类；普通 403 非额度 marker、500、401 保持快类。
func TestQuotaExhaustedTripSlowProbeClassification(t *testing.T) {
	p := &AccountHealthRecoveryProbeService{}
	tests := []struct {
		name       string
		statusCode int
		marker     string
		want       bool
	}{
		{"429仍慢类", http.StatusTooManyRequests, "some_other_keyword", true},
		{"Devin marker仍慢类", http.StatusOK, devinUpstreamQuotaExhaustedMarker, true},
		{"Cursor marker慢类", http.StatusForbidden, CursorUpstreamQuotaExhaustedMarker, true},
		{"普通403非额度marker仍快类", http.StatusForbidden, openAIAPIKeyHealthBreakerReason, false},
		{"500非慢类", http.StatusInternalServerError, openAIAPIKeyHealthBreakerReason, false},
		{"401非慢类", http.StatusUnauthorized, oauth401RecoverableMarker, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			acc := parkedCursorQuotaAccount(1, tc.statusCode, tc.marker)
			require.Equal(t, tc.want, p.isQuotaExhaustedTrip(acc))
		})
	}
}

// TestCursorQuotaMarkerSlowProbeInterval 端到端锁定：Cursor 403 + marker 停调账号
// 补探间隔取 5min（accountHealthProbeQuotaRetryInterval），而非默认 5s 快速补探。
func TestCursorQuotaMarkerSlowProbeInterval(t *testing.T) {
	const acct int64 = 11
	acc := parkedCursorQuotaAccount(acct, http.StatusForbidden, CursorUpstreamQuotaExhaustedMarker)
	repo := &probeRepoMock{
		accounts:   map[int64]*Account{acct: acc},
		candidates: []*Account{acc},
	}
	rl := NewRateLimitService(&probeRateLimitRepo{}, nil, &config.Config{}, nil, nil)
	p := newProbeService(t, true, rl, repo)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int32
	// 首探失败入补探；补探失败后取消 ctx 使循环在 sleep 前强退——本轮 interval 已记录。
	p.SetProbeOverride(func(_ context.Context, _ *Account) (bool, error) {
		if atomic.AddInt32(&calls, 1) >= 2 {
			cancel()
		}
		return false, nil
	})

	sink, stop := captureStructuredLog(t)
	defer stop()

	p.RunOnce(ctx)
	p.wg.Wait()

	intervals := probeRetryLogIntervals(t, sink)
	require.NotEmpty(t, intervals, "补探必须产出 interval 日志")
	require.Equal(t, 5*time.Minute, intervals[0], "Cursor 额度耗尽 marker 补探间隔必须为 5min")
}
