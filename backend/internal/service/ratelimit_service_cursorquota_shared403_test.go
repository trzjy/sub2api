//go:build unit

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

// TestShared403CursorQuotaCriteriaSameNode 钉住判据收紧：新措辞的两个短语必须在
// 同一文案节点（同一个 error.message / 同一段原文）内；旧「额度不足」措辞保持
// 原有跨字段行为；platform==cursor 门槛与大小写作风不变。
func TestShared403CursorQuotaCriteriaSameNode(t *testing.T) {
	tests := []struct {
		name    string
		account *Account
		msg     string
		body    string
		want    bool
	}{
		{
			name:    "same error.message hits",
			account: &Account{Platform: PlatformCursor},
			body:    `{"error":{"message":"预扣费额度失败, 用户剩余额度: $0.060364, 需要预扣费额度: $0.089806"}}`,
			want:    true,
		},
		{
			name:    "same node with fullwidth currency symbol hits",
			account: &Account{Platform: PlatformCursor},
			body:    `{"error":{"message":"预扣费额度失败, 用户剩余额度: ＄0.060364"}}`,
			want:    true,
		},
		{
			name:    "same plain upstreamMsg node hits",
			account: &Account{Platform: PlatformCursor},
			msg:     "预扣费额度失败, 用户剩余额度: $0.060364",
			want:    true,
		},
		{
			name:    "same plain text body node hits",
			account: &Account{Platform: PlatformCursor},
			body:    "预扣费额度失败, 需要预扣费额度: $0.089806",
			want:    true,
		},
		{
			name:    "uppercase english context does not change verdict",
			account: &Account{Platform: PlatformCursor},
			body:    `{"error":{"message":"PREPAY 预扣费额度失败, 用户剩余额度: $0.06"}}`,
			want:    true,
		},
		{
			name:    "legacy wording keeps its original cross-field behavior",
			account: &Account{Platform: PlatformCursor},
			body:    `{"error":{"message":"用户额度不足","detail":"其它字段"}}`,
			want:    true,
		},
		{
			name:    "non cursor platform misses even on same node",
			account: &Account{Platform: PlatformOpenAI},
			body:    `{"error":{"message":"预扣费额度失败, 用户剩余额度: $0.06"}}`,
			want:    false,
		},
		{
			name:    "nil account misses",
			account: nil,
			body:    `{"error":{"message":"预扣费额度失败, 用户剩余额度: $0.06"}}`,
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

// TestShared403CursorQuotaWritesProbeRecoverableJSONMarker 验证共享 403 分支写入的
// reason 是可解析的 TempUnschedState JSON：marker 正确、状态码 403、5 分钟首轮窗口、
// 上游文案已脱敏，且账号进入探针可恢复范围。
func TestShared403CursorQuotaWritesProbeRecoverableJSONMarker(t *testing.T) {
	repo := &rateLimitAccountRepoStub{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account := &Account{
		ID:          771,
		Platform:    PlatformCursor,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
	}
	body := []byte(`{"error":{"message":"预扣费额度失败, 用户剩余额度: $0.060364?key=supersecret123, 需要预扣费额度: $0.089806"}}`)

	shouldDisable := svc.HandleUpstreamError(context.Background(), account, http.StatusForbidden, http.Header{}, body)

	require.True(t, shouldDisable, "额度耗尽 403 必须换号")
	require.Equal(t, 0, repo.setErrorCalls, "不得永久 SetError")
	require.Equal(t, 1, repo.tempCalls, "共享 403 分支必须写一次临时停调")
	require.Equal(t, account.ID, repo.lastTempID)
	require.NotContains(t, repo.lastTempReason, cursorUpstreamQuotaInsufficientReason,
		"reason 不能再是普通字符串")

	var state TempUnschedState
	require.NoError(t, json.Unmarshal([]byte(repo.lastTempReason), &state),
		"reason 必须是可解析的 TempUnschedState JSON")
	require.Equal(t, CursorUpstreamQuotaExhaustedMarker, state.MatchedKeyword)
	require.Equal(t, http.StatusForbidden, state.StatusCode)
	require.Equal(t, int64(cursorUpstreamQuotaInsufficientCooldown/time.Second),
		state.UntilUnix-state.TriggeredAtUnix, "短冷却作为首轮窗口")
	require.Contains(t, state.ErrorMessage, "预扣费额度失败")
	require.NotContains(t, state.ErrorMessage, "supersecret123", "上游文案必须脱敏")
	require.Contains(t, state.ErrorMessage, "?key=***")

	require.Equal(t, repo.lastTempReason, account.TempUnschedulableReason)
	require.True(t, account.IsParkedPendingCursorQuotaRecovery(),
		"共享 403 分支写入的 marker 必须进入探针可恢复范围")
	require.WithinDuration(t, time.Now().Add(cursorUpstreamQuotaInsufficientCooldown),
		repo.lastTempUntil, 5*time.Second)
}

// TestShared403CursorQuotaLegacyWordingRegression 验证旧「额度不足」措辞在共享 403
// 分支仍命中，并同样写出带 marker 的 JSON reason。
func TestShared403CursorQuotaLegacyWordingRegression(t *testing.T) {
	repo := &rateLimitAccountRepoStub{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	account := &Account{
		ID:          772,
		Platform:    PlatformCursor,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
	}
	const msg = "用户额度不足, 剩余额度: $0.000000"
	body := []byte(`{"error":{"message":"用户额度不足, 剩余额度: $0.000000"}}`)

	require.True(t, isCursorUpstreamQuotaInsufficient403(account, msg, body), "旧措辞必须仍命中")

	shouldDisable := svc.HandleUpstreamError(context.Background(), account, http.StatusForbidden, http.Header{}, body)

	require.True(t, shouldDisable)
	require.Equal(t, 1, repo.tempCalls)
	require.Equal(t, 0, repo.setErrorCalls)
	var state TempUnschedState
	require.NoError(t, json.Unmarshal([]byte(repo.lastTempReason), &state))
	require.Equal(t, CursorUpstreamQuotaExhaustedMarker, state.MatchedKeyword)
	require.Contains(t, state.ErrorMessage, "额度不足")
}

// TestShared403CursorQuotaCrossFieldDoesNotPark 验证两个短语来自不同 JSON 字段时
// 不命中共享 403 分支，不会写出 cursor 额度耗尽的 marker。
func TestShared403CursorQuotaCrossFieldDoesNotPark(t *testing.T) {
	account := &Account{Platform: PlatformCursor}
	cases := []struct {
		name string
		msg  string
		body string
	}{
		{
			name: "prepay failure and remaining quota in different fields",
			body: `{"error":{"message":"预扣费额度失败，请稍后重试","detail":"用户剩余额度: $0.060364"}}`,
		},
		{
			name: "prepay failure and required quota in sibling fields",
			body: `{"error":{"message":"预扣费额度失败","detail":"需要预扣费额度: $0.089806"}}`,
		},
		{
			name: "phrases split between upstreamMsg and body",
			msg:  "预扣费额度失败",
			body: `{"error":{"message":"用户剩余额度: $0.060364"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, isCursorUpstreamQuotaInsufficient403(account, tc.msg, []byte(tc.body)))
		})
	}

	repo := &rateLimitAccountRepoStub{}
	svc := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
	acc := &Account{
		ID:          773,
		Platform:    PlatformCursor,
		Type:        AccountTypeAPIKey,
		Status:      StatusActive,
		Schedulable: true,
	}
	crossBody := []byte(`{"error":{"message":"预扣费额度失败，请稍后重试","detail":"用户剩余额度: $0.060364"}}`)
	svc.HandleUpstreamError(context.Background(), acc, http.StatusForbidden, http.Header{}, crossBody)

	require.NotContains(t, repo.lastTempReason, CursorUpstreamQuotaExhaustedMarker,
		"跨字段不得命中共享 403 分支的 cursor 额度 marker")
	require.False(t, acc.IsParkedPendingCursorQuotaRecovery())
}
