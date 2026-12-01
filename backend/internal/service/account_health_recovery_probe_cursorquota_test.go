package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

// cursorQuotaTripAccount 构造一个携带健康熔断 reason 的停调账号，供 isHealthBreakerTrip 判定。
func cursorQuotaTripAccount(id int64, platform, marker string, until *time.Time) *Account {
	state := TempUnschedState{
		StatusCode:     http.StatusOK,
		MatchedKeyword: marker,
		ErrorMessage:   "cursor upstream quota exhausted",
	}
	if until != nil {
		state.UntilUnix = until.Unix()
	}
	reason, _ := json.Marshal(state)
	return &Account{
		ID:                      id,
		Platform:                platform,
		TempUnschedulableUntil:  until,
		TempUnschedulableReason: string(reason),
	}
}

// CQ4 Done when #1：新 marker 已注册进 probeRecoverableMarkers，账号被扫描资格判定识别。
func TestProbeRecoverableCursorQuotaMarkerRegistered(t *testing.T) {
	future := time.Now().Add(time.Hour)
	acc := cursorQuotaTripAccount(2301, PlatformCursor, CursorUpstreamQuotaExhaustedMarker, &future)
	p := &AccountHealthRecoveryProbeService{}
	require.True(t, acc.IsParkedPendingCursorQuotaRecovery(), "CQ1 提供的判定须识别新 marker")
	require.True(t, p.isHealthBreakerTrip(acc, time.Now()), "新 marker 须被 probeRecoverableMarkers 放行")
}

// CQ4 Done when #2：until 到期后仍保留探针扫描资格（与 Devin 同型例外）。
func TestProbeRecoverableCursorQuotaUntilExpiredStillTrips(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	acc := cursorQuotaTripAccount(2302, PlatformCursor, CursorUpstreamQuotaExhaustedMarker, &expired)
	p := &AccountHealthRecoveryProbeService{}
	require.True(t, acc.IsParkedPendingCursorQuotaRecovery(), "until 到期后仍处等待探针恢复态")
	require.True(t, p.isHealthBreakerTrip(acc, time.Now()),
		"Cursor 额度耗尽账号 until 已过期仍须被探针扫描认领")
}

// CQ4 Done when #3：不带新 marker 的账号不受影响（until 到期后按既有逻辑短路 false）。
func TestProbeRecoverableCursorQuotaNonMarkerExpiredDoesNotTrip(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	acc := cursorQuotaTripAccount(2303, PlatformCursor, openAIAPIKeyHealthBreakerReason, &expired)
	p := &AccountHealthRecoveryProbeService{}
	require.False(t, acc.IsParkedPendingCursorQuotaRecovery(), "非新 marker 不应被 CQ1 判定识别")
	require.False(t, p.isHealthBreakerTrip(acc, time.Now()),
		"非新 marker 且 until 已过期仍按既有逻辑短路返回 false")
}

// CQ4 Done when #4：cursor apikey 反代账号带新 marker 仍走既有数据面探测
// （probeCursorUpstream → probeUpstreamDataPlaneWithProtocol），既有断言不被破坏。
func TestProbeRecoverableCursorQuotaAPIKeyUsesDataPlaneProbe(t *testing.T) {
	rlRepo := &probeRateLimitRepo{}
	rl := NewRateLimitService(rlRepo, nil, &config.Config{}, nil, nil)
	until := time.Now().Add(5 * time.Minute)
	state := TempUnschedState{
		UntilUnix:      until.Unix(),
		MatchedKeyword: CursorUpstreamQuotaExhaustedMarker,
		Tier:           HealthBreakerTierTrip,
		Model:          "gpt-6.1-sol",
	}
	reason, _ := json.Marshal(state)
	cand := &Account{
		ID:         2304,
		Platform:   PlatformCursor,
		Type:       AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":       "sk-cursor-quota-probe-test",
			"base_url":      "https://kn-cy.example/v1",
			"model_mapping": map[string]any{"gpt-6.1-sol": "gpt-6.1-sol-out"},
		},
		TempUnschedulableUntil:  &until,
		TempUnschedulableReason: string(reason),
	}
	repo := &probeRepoMock{
		accounts:   map[int64]*Account{cand.ID: cand},
		candidates: []*Account{cand},
	}
	// 成功响应：真实 chat completions 形状。探针连续 2 次成功即恢复。
	upstream := newCodeBuddyProbeUpstreamStub(t, http.StatusOK,
		`{"choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}]}`)
	p := newProbeServiceWithUpstream(t, upstream, rl, repo)
	setFastProbeRetry(p)

	p.RunOnce(context.Background())
	p.wg.Wait()

	// 带新 marker 的 cursor apikey 账号被扫描认领，且落既有数据面探测路径。
	require.Equal(t, 1, repo.clearTempIfReasonCalls, "cursor apikey 探针成功应解除停调")
	rec := upstream.lastRecord(t)
	require.Equal(t, http.MethodPost, rec.Method)
	require.Equal(t, "/v1/chat/completions", rec.Path,
		"cursor apikey 账号仍走既有数据面探测，端点不得是 /v1/responses")
	require.Equal(t, "Bearer sk-cursor-quota-probe-test", rec.Header.Get("Authorization"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body, &body))
	require.Contains(t, body, "messages", "探测体必须是 chat 形状（含 messages）")
	require.NotContains(t, body, "input", "不得构造 /v1/responses 的 input 形状")
}
