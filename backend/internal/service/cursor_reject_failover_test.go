package service

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// ---------------------------------------------------------------------------
// 参数拒绝 → 换号重试（铁证：同字节请求隔 10 秒一拒一成，拒绝是上游瞬时状态）
// ---------------------------------------------------------------------------

// TestCursorRejectFailoverSwitchesAccount 覆盖：参数拒绝、未发布正文且未交付工具批时，
// 错误叠加为可换号 UpstreamFailoverError（502 / account scope / Max 特定 reason /
// NextAccountRetry），同时原错误链（ErrCursorUpstreamParameterUnsupported）保留。
func TestCursorRejectFailoverSwitchesAccount(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-failover")
	svc, c := newCursorRLStopService(t, cursorNoticeBody(t, cursorNoticeWithEvent))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)
	require.Nil(t, res, "参数拒绝不得返回成功结果")

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe, "未发布正文的参数拒绝必须可换号")
	require.Equal(t, 502, fe.StatusCode)
	require.Equal(t, GatewayFailureReason("cursor_unsupported_model_parameters"), fe.Reason)
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.Equal(t, 502, fe.ClientStatusCode)
	require.True(t, fe.ShouldRetryNextAccount())
	require.False(t, fe.RetryableOnSameAccount, "瞬时拒绝应换号，不应让用户再等一次同账号重试")

	// errors.Join 保留原链：不结算 usage / 不当成功回复 / CursorUserFacingError 语义都在。
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)

	// 脱敏诊断日志：只记固定安全字段，不记模板原文与凭据。
	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_failover"))
	require.Equal(t, "1", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "account_id"))
	require.Equal(t, "false", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "body_published"))
	require.Equal(t, "0", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "delivered_batches"))
	require.Equal(t, "upstream_rejected_model_parameters", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "reason"))
	phaseLogs := logs.FilterField(zap.String("phase", "cursor_unsupported_model_parameters_failover"))
	require.False(t, observedContainsText(phaseLogs, cursorNoticeWithEvent), "模板原文/事件号不得落盘")
	require.False(t, observedContainsText(phaseLogs, "BEARER-ACCOUNT-A"), "凭据不得落盘")

	// 取证链不断：提前扣留正文发布不影响 upstream_parameter_notice 落盘。
	require.Equal(t, 1, phaseCount(logs, "upstream_parameter_notice"))
}

// TestCursorRejectFailoverStreamSuppressesBody 覆盖流式路径的新不变量：拒绝话术在
// emitStreamText 之前被扣留，不作为正文发布（bodyPublished 保持 false，门禁成立），
// 因此流式请求同样能换号；原终态哨兵仍成立。这同时守住「禁止 mid-stream 换号」防线：
// 一旦有人移除提前扣留，文本发布后门禁会拦住换号，本用例的 ErrorAs 断言会立刻变红。
func TestCursorRejectFailoverStreamSuppressesBody(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-failover-stream")
	svc, c := newCursorRLStopService(t, cursorNoticeBody(t, cursorNoticeWithEvent))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())
	require.Error(t, err)
	require.Nil(t, res)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe, "模板被扣留、bodyPublished 保持 false，门禁成立，流式也应换号")
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.True(t, fe.ShouldRetryNextAccount())
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported, "原终态错误链必须保留")

	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_failover"))
	require.Equal(t, "false", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "body_published"))
	require.Equal(t, 1, phaseCount(logs, "upstream_parameter_notice"), "取证事件不得丢")
}

// TestCursorRejectFailoverSkipsSettlement 覆盖：新增换号分支不得把参数拒绝变成成功回复
// 或伪造 usage —— 沿用「notice 作为整条回复时不结算」断言口径。
func TestCursorRejectFailoverSkipsSettlement(t *testing.T) {
	ctx, _ := cursorPhaseObserverCtx(t, "req-reject-failover-settle")
	settlement := &cursorFullChainSettlement{}
	ctx = WithCursorSessionHandover(ctx, &cursorTestHandover{settlement: settlement.hook})

	svc, c := newCursorRLStopService(t, cursorNoticeBody(t, cursorNoticeWithEvent))
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)
	require.Nil(t, res, "参数拒绝不得返回成功结果")
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe, "新分支必须启用换号")

	require.Eventually(t, func() bool {
		calls, complete := settlement.snapshot()
		return calls == 1 && complete == 0
	}, time.Second, time.Millisecond, "parameter rejection must skip normal settlement")
}

// TestCursorRejectFailoverBlockedAfterBodyOrBatch 覆盖换号门禁：已发布正文或已交付工具批时
// 不得叠加换号错误（禁止 mid-stream 换号）；原错误链仍保留。直接调用分类点函数，确保
// 门禁不是靠「参数拒绝整条回复才产生」的 matcher 间接保证，而是真正生效。
func TestCursorRejectFailoverBlockedAfterBodyOrBatch(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-failover-gated")
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	baseErr := &CursorParameterUnsupportedError{Template: cursorNoticeWithEvent, EventID: "8"}

	cases := []struct {
		name     string
		body     bool
		batches  uint64
		wantHold bool
	}{
		{name: "body_published", body: true, batches: 0, wantHold: true},
		{name: "batch_delivered", body: false, batches: 1, wantHold: true},
		{name: "clean", body: false, batches: 0, wantHold: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session := &cursorSessionRecord{}
			session.bodyPublished = tc.body
			session.deliveredBatchSeq = tc.batches
			err := cursorParameterUnsupportedFailover(baseErr, session, acc, ctx, "cursor-sonnet")
			require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported, "原错误链必须保留")
			var fe *UpstreamFailoverError
			got := errors.As(err, &fe)
			require.Equal(t, !tc.wantHold, got, "换号门禁须严格按 body_published / delivered_batches 判定")
			if !tc.wantHold {
				require.Equal(t, NextAccountRetry, fe.NextAccountAction)
				require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
			}
		})
	}
	// 三个分支都留下脱敏诊断日志，但都不含模板原文/事件号/凭据。
	require.Equal(t, 3, phaseCount(logs, "cursor_unsupported_model_parameters_failover"))
	phaseLogs := logs.FilterField(zap.String("phase", "cursor_unsupported_model_parameters_failover"))
	require.False(t, observedContainsText(phaseLogs, cursorNoticeWithEvent))
	require.False(t, observedContainsText(phaseLogs, "BEARER-ACCOUNT-A"))
}

// ---------------------------------------------------------------------------
// 任务1撤销确认：reasoning 参数不再被任何路径降级（high 原样透传）
// ---------------------------------------------------------------------------

func cursorRejectPlanDigest(t *testing.T, model, effort string) string {
	t.Helper()
	req := &apicompat.ChatCompletionsRequest{
		Model:           "deepseek-flash",
		ReasoningEffort: effort,
		Messages: []apicompat.ChatMessage{{
			Role:    "user",
			Content: json.RawMessage(`"hi"`),
		}},
	}
	plan, err := cursorPlanFromChat(req, model)
	require.NoError(t, err)
	return plan.configSampling.HexString()
}

// TestCursorReasoningEffortNoDowngradeForDeepseek 证明 cbe640c06 引入的降级已撤干净：
// deepseek-flash 系上游 + high 在 plan 写入处不再被改成 low；其它模型更不受影响。
func TestCursorReasoningEffortNoDowngradeForDeepseek(t *testing.T) {
	for _, model := range []string{
		"deepseek-v41-flash-1017", "deepseek-flash", "deepseek-v4-pro",
		"claude-opus-5-5", "grok-4.7", "",
	} {
		high := cursorRejectPlanDigest(t, model, "high")
		low := cursorRejectPlanDigest(t, model, "low")
		require.NotEqual(t, low, high, "model=%q: high 不得被降级成 low", model)
		require.Equal(t, high, cursorRejectPlanDigest(t, model, "high"), "model=%q: high 必须稳定", model)
	}
}
