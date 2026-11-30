package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// cursorRejectProbeRepoStub 是 accountRecoveryRepository 的最小桩。
// 嵌入 AccountRepository 接口只为满足装配层字段类型；本测试只调用两个窄面方法。
type cursorRejectProbeRepoStub struct {
	AccountRepository

	accountID int64
	until     time.Time
	due       time.Time
	mode      string
	reason    string
	applied   bool
	err       error
	calls     int
}

func (r *cursorRejectProbeRepoStub) SetQuotaProbeSchedule(context.Context, int64, time.Time, string, string) (bool, error) {
	return false, nil
}

func (r *cursorRejectProbeRepoStub) SetTransportRecoveryStop(_ context.Context, accountID int64, until, due time.Time, mode, reasonJSON string) (bool, error) {
	r.calls++
	r.accountID = accountID
	r.until = until
	r.due = due
	r.mode = mode
	r.reason = reasonJSON
	if r.err != nil {
		return false, r.err
	}
	return true, nil
}

// TestCursorRejectProbeScheduledOnlyOnFailover 覆盖门禁一致性：探测排程与 failover 日志
// 同门禁——只有「未发布正文 && 未交付工具批」的确实换号分支才排程；已发布正文/已交付
// 工具批的 mid-stream 状态不排程，避免污染探测通道。回调参数固定且安全（账号 ID +
// 固定 reason），不携带任何上游原文或凭据。
func TestCursorRejectProbeScheduledOnlyOnFailover(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-probe-gated")
	acc := cursorOutboundAccount(42, 11, "")
	baseErr := &CursorParameterUnsupportedError{Template: cursorNoticeWithEvent, EventID: "8"}

	type call struct {
		id     int64
		reason string
	}
	var calls []call
	svc := &CursorExecutionService{}
	svc.SetAccountRejectProbeHandler(func(_ context.Context, id int64, reason string) error {
		calls = append(calls, call{id: id, reason: reason})
		return nil
	})

	cases := []struct {
		name    string
		body    bool
		batches uint64
		want    bool
	}{
		{name: "body_published", body: true, batches: 0, want: false},
		{name: "batch_delivered", body: false, batches: 1, want: false},
		{name: "clean", body: false, batches: 0, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(calls)
			session := &cursorSessionRecord{bodyPublished: tc.body, deliveredBatchSeq: tc.batches}
			err := svc.cursorParameterUnsupportedFailover(baseErr, session, acc, ctx, "cursor-sonnet")
			require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported, "原错误链必须保留")
			var fe *UpstreamFailoverError
			require.Equal(t, tc.want, errors.As(err, &fe), "换号门禁须与探测排程门禁一致")
			if tc.want {
				require.Len(t, calls, before+1, "确实换号时必须排程一次后台探测")
				require.Equal(t, int64(42), calls[before].id)
				require.Equal(t, "upstream_rejected_model_parameters", calls[before].reason)
			} else {
				require.Len(t, calls, before, "mid-stream 不得排程探测")
			}
		})
	}
	require.Len(t, calls, 1)
	require.Equal(t, 3, phaseCount(logs, "cursor_unsupported_model_parameters_detected"))
	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_failover"))
}

// TestCursorRejectProbeNilHandlerNoop 覆盖未注入（生产装配缺失）场景：无 panic、换号
// 语义与原错误链完全不变。
func TestCursorRejectProbeNilHandlerNoop(t *testing.T) {
	ctx, _ := cursorPhaseObserverCtx(t, "req-reject-probe-nil")
	acc := cursorOutboundAccount(1, 42, "")
	session := &cursorSessionRecord{}
	svc := &CursorExecutionService{}

	err := svc.cursorParameterUnsupportedFailover(
		&CursorParameterUnsupportedError{Template: cursorNoticeWithEvent, EventID: "8"},
		session, acc, ctx, "cursor-sonnet")
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)
	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.True(t, fe.ShouldRetryNextAccount())
}

// TestCursorRejectProbeHandlerErrorWarnOnly 覆盖排程失败：回调返回 error 只记 Warn，
// 用户请求的错误链（可换号 failover + 原 sentinel）不受任何影响。
func TestCursorRejectProbeHandlerErrorWarnOnly(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-probe-err")
	acc := cursorOutboundAccount(1, 42, "")
	svc := &CursorExecutionService{}
	svc.SetAccountRejectProbeHandler(func(context.Context, int64, string) error {
		return errors.New("probe schedule failed: repository unavailable")
	})

	err := svc.cursorParameterUnsupportedFailover(
		&CursorParameterUnsupportedError{Template: cursorNoticeWithEvent, EventID: "8"},
		&cursorSessionRecord{}, acc, ctx, "cursor-sonnet")
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)
	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, 1, phaseCount(logs, "cursor_account_reject_probe_schedule_failed"))
}

// TestCursorRejectProbeHandlerPanicWarnOnly 覆盖回调 panic：只记 Warn，不改主流程。
func TestCursorRejectProbeHandlerPanicWarnOnly(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-probe-panic")
	acc := cursorOutboundAccount(1, 42, "")
	svc := &CursorExecutionService{}
	svc.SetAccountRejectProbeHandler(func(context.Context, int64, string) error {
		panic("probe handler exploded")
	})

	err := svc.cursorParameterUnsupportedFailover(
		&CursorParameterUnsupportedError{Template: cursorNoticeWithEvent, EventID: "8"},
		&cursorSessionRecord{}, acc, ctx, "cursor-sonnet")
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)
	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, 1, phaseCount(logs, "cursor_account_reject_probe_handler_panic"))
}

// TestCursorRejectProbeEndToEndOnExecute 覆盖唯一执行入口：用户请求遇到参数拒绝换号时
// 回调确实被触发，账号 ID 与固定 reason 正确；用户请求本身仍返回可换号 failover。
func TestCursorRejectProbeEndToEndOnExecute(t *testing.T) {
	ctx, _ := cursorPhaseObserverCtx(t, "req-reject-probe-e2e")
	svc, c := newCursorRLStopService(t, cursorNoticeBody(t, cursorNoticeWithEvent))
	var calls int
	var gotID int64
	var gotReason string
	svc.cursorExecution.SetAccountRejectProbeHandler(func(_ context.Context, id int64, reason string) error {
		calls++
		gotID = id
		gotReason = reason
		return nil
	})

	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(false), "cursor-sonnet", false, time.Now())
	require.Error(t, err)
	require.Nil(t, res, "参数拒绝不得返回成功结果")
	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, 1, calls, "确实换号时必须排程一次后台探测")
	require.Equal(t, int64(1), gotID)
	require.Equal(t, "upstream_rejected_model_parameters", gotReason)
}

// TestRegisterCursorParameterRejectProbeSchedulesTransientProbe 实证排程走的是既有
// SetTransportRecoveryStop 原语：mode=transient、due/until 同口径=now（下一轮 15s
// RunRecoveryChannel 即捞到，不额外延长停调）、reason 为带 source=recovery_probe 的
// 固定安全结构，不含上游原文或凭据。
func TestRegisterCursorParameterRejectProbeSchedulesTransientProbe(t *testing.T) {
	stub := &cursorRejectProbeRepoStub{}
	before := time.Now()
	err := RegisterCursorParameterRejectProbe(context.Background(), stub, 42, "upstream_rejected_model_parameters")
	after := time.Now()

	require.NoError(t, err)
	require.Equal(t, 1, stub.calls)
	require.Equal(t, int64(42), stub.accountID)
	require.Equal(t, recoveryModeTransient, stub.mode)
	require.False(t, stub.due.Before(before), "due 必须在调用时刻之后，尽快到期")
	require.False(t, stub.due.After(after), "due 必须不晚于调用返回时刻")
	require.True(t, stub.until.Equal(stub.due), "until 与 due 同口径，不额外延长停调")

	var state TempUnschedState
	require.NoError(t, json.Unmarshal([]byte(stub.reason), &state))
	require.Equal(t, accountRecoveryProbeSource, state.Source)
	require.Equal(t, recoveryModeTransient, state.RecoveryMode)
	require.Equal(t, "cursor_parameter_reject", state.MatchedKeyword)
	require.Equal(t, "upstream_rejected_model_parameters", state.ErrorMessage)
}

// TestRegisterCursorParameterRejectProbeRepoError 实证仓储错误被上抛给执行层记 Warn，
// 且不会静默失败。
func TestRegisterCursorParameterRejectProbeRepoError(t *testing.T) {
	stub := &cursorRejectProbeRepoStub{err: errors.New("db write failed")}
	err := RegisterCursorParameterRejectProbe(context.Background(), stub, 42, "upstream_rejected_model_parameters")
	require.Error(t, err)
	require.Equal(t, 1, stub.calls)

	require.NoError(t, RegisterCursorParameterRejectProbe(context.Background(), nil, 42, "x"))
	require.NoError(t, RegisterCursorParameterRejectProbe(context.Background(), stub, 0, "x"))
	require.Equal(t, 1, stub.calls, "无效参数必须零写入")
}

// TestScheduleCursorParameterRejectProbeWiring 覆盖装配层回调：网关把持有的 accountRepo
// 断言为窄面恢复仓储后，实际排程仍走 RegisterCursorParameterRejectProbe 单一实现。
func TestScheduleCursorParameterRejectProbeWiring(t *testing.T) {
	stub := &cursorRejectProbeRepoStub{}
	gw := &OpenAIGatewayService{accountRepo: stub}
	require.NoError(t, gw.scheduleCursorParameterRejectProbe(context.Background(), 43, "upstream_rejected_model_parameters"))
	require.Equal(t, 1, stub.calls)
	require.Equal(t, int64(43), stub.accountID)
	require.Equal(t, recoveryModeTransient, stub.mode)
}
