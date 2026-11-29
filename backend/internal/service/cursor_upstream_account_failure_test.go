//go:build unit

package service

// 本文件覆盖「cursor 上游对本账号返回非业务码终态错误」的处理：
//  1. 未发布正文 + 未交付工具批 → 换成可换号错误（502 / account scope /
//     CursorUpstreamAccountFailureReason / NextAccountRetry），请求由既有 failover 循环
//     换到本组下一个 cursor 账号，而不是把 502 直接甩给用户；
//  2. 已发布正文 → 不换号，错误原样，保持「禁止 mid-stream 换号」锁定项；
//  3. 业务码（ERROR_ 前缀）不受影响，语义仍由各自专门分支处理；
//  4. isCursorBusinessErrorCode 的边界。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// cursorInternalErrorPayload 复刻 2026-11-03 04:50–04:54 生产实测的上游报文：
// 无 details[].debug.error（业务码空），顶层 code=internal，message 是上游 Node 侧
// 的 TypeError 原文。
const cursorInternalErrorPayload = `{"error":{"code":"internal",` +
	`"message":"Cannot read properties of undefined (reading 'toString')"}}`

// cursorInternalErrorStreamBody 构造以 internal 终态错误收尾的上游流。
// withBody=true 时先发一帧正文，用于验证已发布字节后不得换号。
func cursorInternalErrorStreamBody(t *testing.T, withBody bool) []byte {
	t.Helper()
	var out []byte
	if withBody {
		out = append(out, cursorTextDeltaFrame(t, "Hi")...)
	}
	out = append(out, cursorTestEndStream(t, cursorInternalErrorPayload)...)
	return out
}

func TestCursorInternalErrorNoBodySwitchesAccount(t *testing.T) {
	for _, stream := range []bool{true, false} {
		svc, c := newCursorRLStopService(t, cursorInternalErrorStreamBody(t, false))

		acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
		res, err := executeCursorForTest(t, svc, context.Background(), c, acc,
			cursorRLStopRequestBody(stream), "cursor-sonnet", stream, time.Now())
		require.Error(t, err, "stream=%v", stream)
		require.Nil(t, res)

		var fe *UpstreamFailoverError
		require.ErrorAs(t, err, &fe, "stream=%v：账号级上游故障必须换号", stream)
		require.Equal(t, 502, fe.StatusCode)
		require.Equal(t, CursorUpstreamAccountFailureReason, fe.Reason)
		require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
		require.Equal(t, NextAccountRetry, fe.NextAccountAction)
		require.Equal(t, 502, fe.ClientStatusCode)
		require.True(t, fe.ShouldRetryNextAccount())
		// 不停号回调：停号由 handler 侧的 TempUnscheduleRetryableError 统一做（临时停调，
		// 不是永久摘号），service 层不得重复处理。
		require.False(t, fe.RetryableOnSameAccount, "账号级故障不得走同账号重试，否则用户要再等一整个上游超时")
	}
}

func TestCursorInternalErrorWithBodyKeepsOriginalError(t *testing.T) {
	svc, c := newCursorRLStopService(t, cursorInternalErrorStreamBody(t, true))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, context.Background(), c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())
	require.Error(t, err)
	require.Nil(t, res)

	require.True(t, errors.Is(err, ErrCursorUpstreamStream), "已发布正文必须原样返回上游错误")
	var fe *UpstreamFailoverError
	require.False(t, errors.As(err, &fe), "已发布正文不得 mid-stream 换号")
}

func TestCursorBusinessCodeDoesNotEnterAccountFailureBranch(t *testing.T) {
	// 业务码（ERROR_ 前缀）没有专门处理分支时，仍按原路径返回上游错误，绝不被
	// 账号级换号分支吞掉——否则会把「模型名错」这类请求问题当成账号故障，把整池账号冷却。
	svc, c := newCursorRLStopService(t,
		cursorRLStopStreamBody(t, "ERROR_BAD_MODEL_NAME", false))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	_, err := executeCursorForTest(t, svc, context.Background(), c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)

	var fe *UpstreamFailoverError
	require.False(t, errors.As(err, &fe), "业务码不得走账号级换号分支")
}

func TestIsCursorBusinessErrorCode(t *testing.T) {
	cases := map[string]bool{
		"ERROR_PRO_USER_RATE_LIMIT_EXCEEDED": true,
		"ERROR_UNAUTHORIZED":                 true,
		"ERROR_BAD_MODEL_NAME":               true,
		"error_bad_model_name":               true, // 大小写不敏感
		"internal":                           false,
		"unavailable":                        false,
		"unknown":                            false,
		"deadline_exceeded":                  false,
		"":                                   false,
	}
	for code, want := range cases {
		require.Equal(t, want, isCursorBusinessErrorCode(code), "code=%q", code)
	}
}

// cursorCooldownRepoStub 只记录临时停调写入的 (until, reason)，其余方法不应被调用。
type cursorCooldownRepoStub struct {
	AccountRepository // 嵌入接口：未实现的方法会 panic（不应被调用）
	mode              string

	calls  int
	until  time.Time
	reason string
}

func (r *cursorCooldownRepoStub) SetTransportRecoveryStop(_ context.Context, _ int64, until, _ time.Time, mode, reasonJSON string) (bool, error) {
	r.calls++
	r.until = until
	r.mode = mode
	r.reason = reasonJSON
	return true, nil
}

func (r *cursorCooldownRepoStub) SetTempUnschedulable(_ context.Context, _ int64, until time.Time, reason string) error {
	r.calls++
	r.until = until
	r.reason = reason
	return nil
}

// cursor 账号级上游故障必须一次即停号冷却 5 分钟——且**不依赖** RetryableOnSameAccount，
// 因为这个错误明确不做同账号重试（重试只会让用户再等一整个上游超时）。
func TestTempUnscheduleCursorUpstreamFailure(t *testing.T) {
	t.Run("cursor 账号级故障立即停号 5 分钟", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		svc := &GatewayService{accountRepo: repo}
		before := time.Now()

		svc.TempUnscheduleRetryableError(context.Background(), 362, &UpstreamFailoverError{
			StatusCode:        502,
			Scope:             GatewayFailureScopeAccount,
			Reason:            CursorUpstreamAccountFailureReason,
			NextAccountAction: NextAccountRetry,
		})

		require.Equal(t, 1, repo.calls)
		require.Contains(t, repo.reason, "cursor upstream account failure")
		require.WithinDuration(t, before.Add(cursorUpstreamFailureCooldown), repo.until, 5*time.Second,
			"冷却窗口必须是 5 分钟")
	})

	t.Run("请求级瞬时故障仍然不写账号状态", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		svc := &GatewayService{accountRepo: repo}

		svc.TempUnscheduleRetryableError(context.Background(), 362, &UpstreamFailoverError{
			StatusCode:             502,
			Reason:                 CursorUpstreamAccountFailureReason,
			RequestScopedTransient: true,
		})

		require.Zero(t, repo.calls, "请求级瞬时故障与账号无关，不得停号")
	})

	t.Run("非 cursor 原因的 502 且不做同账号重试时保持原行为", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		svc := &GatewayService{accountRepo: repo}

		svc.TempUnscheduleRetryableError(context.Background(), 362, &UpstreamFailoverError{
			StatusCode:             502,
			Reason:                 GatewayFailureReason("something_else"),
			RetryableOnSameAccount: false,
		})

		require.Zero(t, repo.calls, "不得扩大既有停号条件")
	})
}

// cursorUpstreamAccountFailureLogField 抓出 cursor_upstream_account_failure 阶段日志里
// 指定字段的值（用于断言本次纯观测补点）。
func cursorUpstreamAccountFailureLogField(t *testing.T, logs *observer.ObservedLogs, key string) string {
	t.Helper()
	entries := logs.FilterField(zap.String("phase", "cursor_upstream_account_failure"))
	require.Positive(t, entries.Len(), "必须记 cursor_upstream_account_failure 日志")
	val, _ := entries.All()[0].ContextMap()[key].(string)
	return val
}

// TestCursorUpstreamAccountFailureLogsUpstreamMessage 覆盖本卡核心补点：
// cursor_upstream_account_failure 日志透传上游已脱敏 message（upstream_message 字段），
// 让「上游自身故障」与「我们的请求触发上游 bug」可区分。
func TestCursorUpstreamAccountFailureLogsUpstreamMessage(t *testing.T) {
	svc, c := newCursorRLStopService(t, cursorInternalErrorStreamBody(t, false))

	ctx, logs := cursorPhaseObserverCtx(t, "req-msg-1")
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	_, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)

	got := cursorUpstreamAccountFailureLogField(t, logs, "upstream_message")
	want := "Cannot read properties of undefined (reading 'toString')"
	require.Equal(t, want, got, "upstream_message 必须等于上游脱敏后的 message 原文")
}

// TestCursorUpstreamAccountFailureLogsTruncatedMessage 覆盖超长 message 被截断：
// 上游回吐超长原文时，upstream_message 必须被截断（与既有 upstream_error_preview 同口径
// truncateOpenAIWSLogValue(…, 240)），不得整段落盘。
func TestCursorUpstreamAccountFailureLogsTruncatedMessage(t *testing.T) {
	longMsg := strings.Repeat("X", 400)
	payload := `{"error":{"code":"internal","message":"` + longMsg + `"}}`
	svc, c := newCursorRLStopService(t, cursorTestEndStream(t, payload))

	ctx, logs := cursorPhaseObserverCtx(t, "req-msg-long")
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	_, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)

	got := cursorUpstreamAccountFailureLogField(t, logs, "upstream_message")
	require.NotEqual(t, longMsg, got, "超长 message 不得整段落盘")
	require.True(t, strings.HasSuffix(got, "..."), "截断后应带省略号后缀")
	// truncateOpenAIWSLogValue(value, 240) → 内容 240 + "..." = 243 字符（与既有口径一致）。
	require.LessOrEqual(t, len(got), 240+3, "截断后不得超过 240+省略号长度")
}

// TestCursorUpstreamAccountFailureLogsEmptyMessage 覆盖「取不到 message」边界：
// 上游回吐空 message 时，upstream_message 如实记录，不填 "unknown" 之类占位符 ——
// 「没有」与「有但是空的」要能区分开（纯观测，行为不变）。
func TestCursorUpstreamAccountFailureLogsEmptyMessage(t *testing.T) {
	payload := `{"error":{"code":"internal","message":""}}`
	svc, c := newCursorRLStopService(t, cursorTestEndStream(t, payload))

	ctx, logs := cursorPhaseObserverCtx(t, "req-msg-empty")
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	_, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)

	// 空 message 经 truncateOpenAIWSLogValue 归一为空占位 "-"；核心是**不回填业务占位符**。
	got := cursorUpstreamAccountFailureLogField(t, logs, "upstream_message")
	require.NotContains(t, got, "unknown", "不得回填 unknown 之类占位符")
	require.NotContains(t, got, "N/A", "不得回填 N/A 之类占位符")
}

// TestTempUnscheduleCursorUpstreamFailureFlapCooldown 覆盖「集体抽风」分支：
// 同一请求内已连续失败 >= CursorUpstreamFlapThreshold 个不同账号后，
// 停调时长必须从 5 分钟降到 CursorUpstreamFlapCooldown（30 秒），
// 且 reason 必须逐字节等于 flap 文案——运维要靠它区分「集体抽风」与「单体故障」。
func TestTempUnscheduleCursorUpstreamFailureFlapCooldown(t *testing.T) {
	t.Run("抽风标记为真 → 实际写入 30 秒冷却 + flap reason", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		svc := &GatewayService{accountRepo: repo}
		before := time.Now()

		svc.TempUnscheduleRetryableError(context.Background(), 362, &UpstreamFailoverError{
			StatusCode:                 502,
			Scope:                      GatewayFailureScopeAccount,
			Reason:                     CursorUpstreamAccountFailureReason,
			NextAccountAction:          NextAccountRetry,
			CursorUpstreamFlapDetected: true,
		})

		require.Equal(t, 1, repo.calls)
		require.WithinDuration(t, before.Add(CursorUpstreamFlapCooldown), repo.until, 5*time.Second,
			"集体抽风时的冷却窗口必须是 30 秒")
		require.Contains(t, repo.reason, "cursor upstream account failure (upstream flap, auto temp-unschedule 30s)")
		require.Equal(t, recoveryModeUnavailable, repo.mode)
	})
}

// TestTempUnscheduleCursorUpstreamFailureSingleFailureCooldown 覆盖「单体故障」分支：
// 抽风标记为假时，停调时长仍是 5 分钟，且 reason 必须与既有文案逐字节一致
// （回归保护：文案是运维与数据分析的口径，不得被抽风分支带偏）。
func TestTempUnscheduleCursorUpstreamFailureSingleFailureCooldown(t *testing.T) {
	t.Run("抽风标记为假 → 仍是 5 分钟冷却 + 原 reason 逐字节不变", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		svc := &GatewayService{accountRepo: repo}
		before := time.Now()

		svc.TempUnscheduleRetryableError(context.Background(), 362, &UpstreamFailoverError{
			StatusCode:                 502,
			Scope:                      GatewayFailureScopeAccount,
			Reason:                     CursorUpstreamAccountFailureReason,
			NextAccountAction:          NextAccountRetry,
			CursorUpstreamFlapDetected: false,
		})

		require.Equal(t, 1, repo.calls)
		require.WithinDuration(t, before.Add(cursorUpstreamFailureCooldown), repo.until, 5*time.Second,
			"单体故障的冷却窗口必须是 5 分钟")
		// 统一后写入的是 transport 结构化 reasonJSON，原 reason 文本在 error_message 内。
		require.Contains(t, repo.reason, "cursor upstream account failure (auto temp-unschedule 5m)")
		require.Equal(t, recoveryModeUnavailable, repo.mode)
	})
}

// ---------------------------------------------------------------------------
// 2026-11-28：ERROR_OPENAI 例外（业务码中的基础设施故障）
// ---------------------------------------------------------------------------

// cursorErrorOpenAIErrorPayload 复刻生产实测的 ERROR_OPENAI 报文：业务码放在
// details[].debug.error，文案是上游自身故障（Unable to reach the model provider）。
const cursorErrorOpenAIErrorPayload = `{"error":{"code":"unauthenticated",` +
	`"message":"We encountered an issue when using your API key: Cannot read properties of undefined (reading 'length')",` +
	`"details":[{"type":"aiserver.v1.ErrorDetails","debug":{"error":"ERROR_OPENAI",` +
	`"details":{"title":"","detail":"Unable to reach the model provider"}}}]}}`

func cursorErrorOpenAIStreamBody(t *testing.T, withBody bool) []byte {
	t.Helper()
	var out []byte
	if withBody {
		out = append(out, cursorTextDeltaFrame(t, "Hi")...)
	}
	out = append(out, cursorTestEndStream(t, cursorErrorOpenAIErrorPayload)...)
	return out
}

// TestCursorERROR_OPENAIErrorSwitchesAccount 是本单核心回归：ERROR_OPENAI 虽带 ERROR_
// 前缀，但文案是上游自身故障，必须走既有账号级故障的换号 + 冷却路径，而不是把 502
// 直接甩给用户。流式与非流式两条出口都要覆盖。
func TestCursorERROR_OPENAIErrorSwitchesAccount(t *testing.T) {
	for _, stream := range []bool{true, false} {
		svc, c := newCursorRLStopService(t, cursorErrorOpenAIStreamBody(t, false))
		ctx, logs := cursorPhaseObserverCtx(t, "req-error-openai")

		acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
		res, err := executeCursorForTest(t, svc, ctx, c, acc,
			cursorRLStopRequestBody(stream), "cursor-sonnet", stream, time.Now())
		require.Error(t, err, "stream=%v", stream)
		require.Nil(t, res)

		var fe *UpstreamFailoverError
		require.ErrorAs(t, err, &fe, "ERROR_OPENAI 必须按账号级故障换号，stream=%v", stream)
		require.Equal(t, 502, fe.StatusCode)
		require.Equal(t, CursorUpstreamAccountFailureReason, fe.Reason)
		require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
		require.Equal(t, NextAccountRetry, fe.NextAccountAction)
		require.Equal(t, 502, fe.ClientStatusCode)
		require.True(t, fe.ShouldRetryNextAccount())
		require.False(t, fe.RetryableOnSameAccount, "账号级故障不得走同账号重试")
		require.Equal(t, "ERROR_OPENAI", fe.CursorUpstreamErrorCode)
		require.Equal(t, "Unable to reach the model provider", fe.CursorUpstreamErrorMessage)

		// 诊断日志必须落 cursor_upstream_account_failure，并透传上游原文。
		got := cursorUpstreamAccountFailureLogField(t, logs, "upstream_message")
		require.Equal(t, "Unable to reach the model provider", got, "stream=%v", stream)
	}
}

// TestCursorERROR_OPENAIErrorWithBodyKeepsOriginalError 锁定红线：正文已发布后不得换号，
// 否则会重复输出。ERROR_OPENAI 例外不解除该门禁。
func TestCursorERROR_OPENAIErrorWithBodyKeepsOriginalError(t *testing.T) {
	svc, c := newCursorRLStopService(t, cursorErrorOpenAIStreamBody(t, true))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	_, err := executeCursorForTest(t, svc, context.Background(), c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())
	require.Error(t, err)
	require.True(t, errors.Is(err, ErrCursorUpstreamStream), "已发布正文必须原样返回上游错误")
	var fe *UpstreamFailoverError
	require.False(t, errors.As(err, &fe), "已发布正文不得 mid-stream 换号")
}

// TestCursorERROR_OPENAIOtherBusinessCodesUnchanged 锁定红线：其它 ERROR_ 业务码语义逐字不变。
// 限流仍有自己的 429 + CursorRateLimitedReason 路径，绝不能被 ERROR_OPENAI 例外带到
// CursorUpstreamAccountFailureReason。
func TestCursorERROR_OPENAIOtherBusinessCodesUnchanged(t *testing.T) {
	svc, c := newCursorRLStopService(t,
		cursorRLStopStreamBody(t, "ERROR_PRO_USER_RATE_LIMIT_EXCEEDED", false))
	ctx, logs := cursorPhaseObserverCtx(t, "req-rate-limit")

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	_, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, 429, fe.StatusCode)
	require.Equal(t, CursorRateLimitedReason, fe.Reason)
	require.NotEqual(t, CursorUpstreamAccountFailureReason, fe.Reason)
	require.Empty(t, fe.CursorUpstreamErrorCode, "业务码不得写上游码字段")
	require.Zero(t, logs.FilterField(zap.String("phase", "cursor_upstream_account_failure")).Len(),
		"限流不得写账号级故障诊断日志")
}

// TestCursorResumeERROR_OPENAIRebuildAllowed 覆盖 resume 停号判定分支：续轮场景下
// ERROR_OPENAI 同样命中 CursorUpstreamAccountFailureReason，口径与 Execute 一致。
func TestCursorResumeERROR_OPENAIRebuildAllowed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    string
		wantHit bool
	}{
		{"ERROR_OPENAI 命中账号级故障", "ERROR_OPENAI", true},
		{"其它业务码不命中", "ERROR_BAD_MODEL_NAME", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &CursorExecutionService{sessions: newCursorSessionStore()}
			session := &cursorSessionRecord{
				id:           "resume-error-openai",
				spec:         cursorSessionSpec{accountID: 11, requestedModel: "cursor-sonnet"},
				state:        cursorSessionRunning,
				finalizeDone: make(chan struct{}),
				logCtx:       context.Background(),
			}
			err := &cursorUpstreamStreamError{Code: tc.code, Message: "Unable to reach the model provider"}

			rebuild := svc.cursorResumeRebuildError(session, err, false)
			if tc.wantHit {
				require.NotNil(t, rebuild, "ERROR_OPENAI 续轮必须可换号重建")
				require.Equal(t, CursorUpstreamAccountFailureReason, rebuild.Reason)
				require.Equal(t, int64(11), rebuild.DeadAccountID)
			} else {
				require.Nil(t, rebuild, "其它业务码不得命中账号级故障重建")
			}
		})
	}
}

// TestIsCursorERROR_OPENAICode 覆盖局部例外判据的边界：只认 ERROR_OPENAI，大小写与
// 首尾空白不敏感；其它 ERROR_ 业务码一律不命中。
func TestIsCursorERROR_OPENAICode(t *testing.T) {
	cases := map[string]bool{
		"ERROR_OPENAI":                       true,
		"error_openai":                       true,
		"  ERROR_OPENAI  ":                   true,
		"ERROR_BAD_MODEL_NAME":               false,
		"ERROR_PRO_USER_RATE_LIMIT_EXCEEDED": false,
		"ERROR_UNAUTHORIZED":                 false,
		"internal":                           false,
		"":                                   false,
	}
	for code, want := range cases {
		require.Equal(t, want, isCursorErrorOpenAICode(code), "code=%q", code)
	}
}

// TestTempUnscheduleCursorUpstreamFailureProtocolPollutionCooldown 覆盖协议污染路径：
// 该路径没有上游 code/message，与「上游集体抽风」无关，必须仍是 5 分钟 + 原 reason。
// 这里直接调用既有 helper（未被抽风改动触碰）与协议污染入口各验一次。
func TestTempUnscheduleCursorUpstreamFailureProtocolPollutionCooldown(t *testing.T) {
	t.Run("协议污染路径直接调既有 helper → 仍是 5 分钟 + 原 reason", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		before := time.Now()

		tempUnscheduleCursorUpstreamFailure(context.Background(), repo, 362, "[cursor-exec:inline_tool]")

		require.Equal(t, 1, repo.calls)
		require.WithinDuration(t, before.Add(cursorUpstreamFailureCooldown), repo.until, 5*time.Second,
			"协议污染路径的冷却窗口必须仍是 5 分钟")
		// 统一后写入的是 transport 结构化 reasonJSON，原 reason 文本在 error_message 内。
		require.Contains(t, repo.reason, "cursor upstream account failure (auto temp-unschedule 5m)")
		require.Equal(t, recoveryModeUnavailable, repo.mode)
	})

	t.Run("协议污染入口 → 仍是 5 分钟 + 原 reason", func(t *testing.T) {
		repo := &cursorCooldownRepoStub{}
		svc := &OpenAIGatewayService{accountRepo: repo}
		before := time.Now()

		svc.tempUnscheduleCursorProtocolPollution(context.Background(), 362, "inline_tool")

		require.Equal(t, 1, repo.calls)
		require.WithinDuration(t, before.Add(cursorUpstreamFailureCooldown), repo.until, 5*time.Second,
			"协议污染路径的冷却窗口必须仍是 5 分钟")
		// 统一后写入的是 transport 结构化 reasonJSON，原 reason 文本在 error_message 内。
		require.Contains(t, repo.reason, "cursor upstream account failure (auto temp-unschedule 5m)")
		require.Equal(t, recoveryModeUnavailable, repo.mode)
	})
}

// ---------------------------------------------------------------------------
// 参数拒绝（「该模型参数暂不支持，请切换模型+新开对话」）的换号语义
// ---------------------------------------------------------------------------

// TestCursorParameterUnsupportedNoBodySwitchesAccount 覆盖：上游完整回吐参数拒绝模板、
// 尚未发布正文且未交付工具批时，错误必须变成可换号 failover（502 / account scope /
// cursor_unsupported_model_parameters / NextAccountRetry），且原哨兵链保留。
func TestCursorParameterUnsupportedNoBodySwitchesAccount(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-param-failover")
	svc, c := newCursorRLStopService(t, cursorNoticeBody(t, cursorNoticeWithEvent))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)
	require.Nil(t, res, "参数拒绝不得返回成功结果")

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe, "未发布正文的参数拒绝必须换号")
	require.Equal(t, 502, fe.StatusCode)
	require.Equal(t, GatewayFailureReason("cursor_unsupported_model_parameters"), fe.Reason)
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.Equal(t, 502, fe.ClientStatusCode)
	require.True(t, fe.ShouldRetryNextAccount())
	require.False(t, fe.RetryableOnSameAccount, "概率性参数拒绝应换号，不应让用户再等一次同账号超时")
	// errors.Join 保留原链：终态语义、usage 判定与 CursorUserFacingError 都不丢。
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)

	// 脱敏诊断：phase 名稳定可 grep，只记固定安全字段。
	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_failover"))
	require.Equal(t, "1", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "account_id"))
	require.Equal(t, "false", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "body_published"))
	require.Equal(t, "0", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "delivered_batches"))
	require.Equal(t, "upstream_rejected_model_parameters", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "reason"))
	phaseLogs := logs.FilterField(zap.String("phase", "cursor_unsupported_model_parameters_failover"))
	require.False(t, observedContainsText(phaseLogs, cursorNoticeWithEvent), "模板原文/事件号不得落盘")
	require.False(t, observedContainsText(phaseLogs, "BEARER-ACCOUNT-A"), "凭据不得落盘")

	// 取证链不断：提前判定只扣留正文发布，不动取证，notice 事件仍落盘。
	require.Equal(t, 1, phaseCount(logs, "upstream_parameter_notice"))
	require.Equal(t, "true", frameEvidencePhaseField(logs, "upstream_parameter_notice", "notice_is_entire_reply"))
	require.Equal(t, "11", frameEvidencePhaseField(logs, "upstream_parameter_notice", "usage_input"))
	require.Equal(t, "7", frameEvidencePhaseField(logs, "upstream_parameter_notice", "usage_output"))
}

// TestCursorParameterUnsupportedStreamSuppressesBodyAndSwitchesAccount 覆盖流式路径的新不变量：
// 参数拒绝模板在 emitStreamText 之前被扣留，不作为正文发布（bodyPublished 保持 false，
// 门禁成立），因此流式请求同样能换号；原终态哨兵仍成立，取证事件不丢。
// 这同时守住「禁止 mid-stream 换号」的防线：一旦有人移除提前扣留，文本发布后门禁会拦住换号，
// 本用例的 ErrorAs/body_published 断言会立刻变红。
func TestCursorParameterUnsupportedStreamSuppressesBodyAndSwitchesAccount(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-param-failover-stream")
	svc, c := newCursorRLStopService(t, cursorNoticeBody(t, cursorNoticeWithEvent))

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())
	require.Error(t, err)
	require.Nil(t, res, "参数拒绝不得返回成功结果")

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

// TestCursorParameterUnsupportedFailoverStillSkipsSettlement 覆盖：新增换号分支不得把参数拒绝
// 变成成功回复或伪造 usage —— 沿用「notice 作为整条回复时 usage 不完整/不结算」断言口径。
func TestCursorParameterUnsupportedFailoverStillSkipsSettlement(t *testing.T) {
	ctx, _ := cursorPhaseObserverCtx(t, "req-param-failover-settle")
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
