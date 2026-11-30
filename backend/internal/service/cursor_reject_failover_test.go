package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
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

	// 脱敏诊断日志：先记 detected（看到拒绝），再记 failover（确实换号），两条都只含固定安全字段。
	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_detected"))
	require.Equal(t, "1", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_detected", "account_id"))
	require.Equal(t, "false", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_detected", "body_published"))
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

	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_detected"))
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
			err := (&CursorExecutionService{}).cursorParameterUnsupportedFailover(baseErr, session, acc, ctx, "cursor-sonnet")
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
	// 三个分支都记 detected（看到拒绝话术）；只有 clean 分支真正叠加换号、记 failover。
	// 正文已发布 / 工具批已交付时若仍记 failover，会被误读成"已换号"（外审 MEDIUM）。
	require.Equal(t, 3, phaseCount(logs, "cursor_unsupported_model_parameters_detected"))
	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_failover"),
		"门禁成立分支才允许出现 failover 日志")
	phaseLogs := logs.FilterField(zap.String("phase", "cursor_unsupported_model_parameters_detected"))
	require.False(t, observedContainsText(phaseLogs, cursorNoticeWithEvent))
	require.False(t, observedContainsText(phaseLogs, "BEARER-ACCOUNT-A"))
	// failover 日志只对应 clean 分支：body_published=false 且 delivered_batches=0。
	failoverLogs := logs.FilterField(zap.String("phase", "cursor_unsupported_model_parameters_failover"))
	require.Equal(t, 1, failoverLogs.Len())
	require.Equal(t, "false", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "body_published"))
	require.Equal(t, "0", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "delivered_batches"))
}

// ---------------------------------------------------------------------------
// 跨帧拒绝：模板被拆成多帧时前缀帧不得泄露，且换号门禁仍成立（外审 HIGH must-fix）
// ---------------------------------------------------------------------------

// cursorSSEContent 从 SSE 响应体中提取所有 delta.content 并拼接。
// 流式文本按帧拆成多个 chunk，不能用连续子串断言"完整放行"，须先还原正文。
func cursorSSEContent(body string) string {
	var out strings.Builder
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: {") {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) != nil {
			continue
		}
		for _, ch := range chunk.Choices {
			out.WriteString(ch.Delta.Content)
		}
	}
	return out.String()
}

// cursorSplitNoticeFrames 把整条文本按 rune 均分成 n 段，复现"上游跨帧下发模板"。
func cursorSplitNoticeFrames(text string, n int) []string {
	runes := []rune(text)
	if n <= 0 || len(runes) == 0 {
		return []string{text}
	}
	if n > len(runes) {
		n = len(runes)
	}
	size := (len(runes) + n - 1) / n
	out := make([]string, 0, n)
	for i := 0; i < len(runes); i += size {
		end := i + size
		if end > len(runes) {
			end = len(runes)
		}
		out = append(out, string(runes[i:end]))
	}
	return out
}

// TestCursorRejectFailoverCrossFrameSuppressesEveryFragment 覆盖跨帧拒绝的核心不变量：
// 上游把拒绝模板拆成 4 帧时，**没有任何一帧**的文案被 emit 给用户（客户端响应体零泄露），
// bodyPublished 保持 false → 门禁成立 → 能换号；取证事件不丢。
func TestCursorRejectFailoverCrossFrameSuppressesEveryFragment(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-failover-crossframe")
	parts := cursorSplitNoticeFrames(cursorNoticeWithEvent, 4)
	require.Len(t, parts, 4, "跨帧测试必须真的拆成 4 帧")

	svc, _ := newCursorRLStopService(t, cursorNoticeBody(t, parts...))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())
	require.Error(t, err)
	require.Nil(t, res)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe, "跨帧拒绝也必须能换号")
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)

	// 零泄露：客户端拿到的响应体正文为空，且不含任何一帧的拒绝文案片段。
	body := rec.Body.String()
	require.Empty(t, cursorSSEContent(body), "拒绝请求不得 emit 任何正文内容")
	for i, part := range parts {
		require.NotContains(t, body, part, "第 %d 帧的拒绝文案泄露给用户", i+1)
	}
	require.NotContains(t, body, "该模型参数暂不支持", "模板前缀不得泄露")
	require.NotContains(t, body, "新开对话", "模板尾部不得泄露")

	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_detected"))
	require.Equal(t, 1, phaseCount(logs, "cursor_unsupported_model_parameters_failover"))
	require.Equal(t, "false", frameEvidencePhaseField(logs, "cursor_unsupported_model_parameters_failover", "body_published"))
	require.Equal(t, 1, phaseCount(logs, "upstream_parameter_notice"), "取证事件不得丢")
}

// TestCursorRejectFailoverPrefixDivergenceReleasesBufferedText 覆盖反向用例：正常回答
// 恰好以模板前缀开头然后分叉时，所有被暂存的文本须完整放行（不丢字、不误判拒绝）。
func TestCursorRejectFailoverPrefixDivergenceReleasesBufferedText(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-prefix-divergence")
	prefix := "该模型参数暂不支持"
	diverged := "，但这只是正常回答：你好世界"
	require.True(t, strings.HasPrefix(cursorParameterNoticeTemplate, prefix), "前缀必须是真实模板前缀")

	svc, _ := newCursorRLStopService(t, cursorNoticeBody(t, prefix, diverged))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())
	require.NoError(t, err, "分叉后应作为正常回答成功返回")
	require.NotNil(t, res)

	body := rec.Body.String()
	require.Equal(t, prefix+diverged, cursorSSEContent(body), "缓冲文本须完整放行，不丢字不多字")
	require.Zero(t, phaseCount(logs, "cursor_unsupported_model_parameters_detected"), "不得误判为拒绝")
	require.Zero(t, phaseCount(logs, "cursor_unsupported_model_parameters_failover"), "不得误判为拒绝而换号")
}

// TestCursorSSEStreamCrossFrameRejectSuppressesAndDivergenceFlushes 直接驱动 SSE 流，
// 与端到端用例互补：不看 bodyPublished，而是直接断言 emit 出的 SSE 字节。
func TestCursorSSEStreamCrossFrameRejectSuppressesAndDivergenceFlushes(t *testing.T) {
	rejectParts := cursorSplitNoticeFrames(cursorNoticeWithEvent, 5)
	var rejectBody []byte
	rejectBody = append(rejectBody, cursorTextDeltaFrame(t, "")...)
	for _, part := range rejectParts {
		rejectBody = append(rejectBody, cursorTextDeltaFrame(t, part)...)
	}
	rejectBody = append(rejectBody, cursorTurnEndedFrame(t, [2]uint64{1, 11}, [2]uint64{2, 7})...)
	rejectBody = append(rejectBody, cursorTestEndStream(t, `{}`)...)

	stream := &cursorSSEStream{
		source: io.NopCloser(bytes.NewReader(rejectBody)),
		parser: cursorNewStreamParser("cursor-sonnet"),
	}
	out, err := io.ReadAll(stream)
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported)
	require.Empty(t, cursorSSEContent(string(out)), "拒绝请求的 SSE 正文必须为空")
	for _, part := range rejectParts {
		require.NotContains(t, string(out), part, "拒绝片段不得进入 SSE 输出")
	}
	require.NotContains(t, string(out), "该模型参数暂不支持")

	// 分叉：模板前缀帧 + 普通正文帧 → SSE 输出须含完整文本，不丢字节。
	prefix := "该模型参数暂不支持"
	diverged := "，正常回答继续"
	var okBody []byte
	okBody = append(okBody, cursorTextDeltaFrame(t, "")...)
	okBody = append(okBody, cursorTextDeltaFrame(t, prefix)...)
	okBody = append(okBody, cursorTextDeltaFrame(t, diverged)...)
	okBody = append(okBody, cursorTurnEndedFrame(t, [2]uint64{1, 11}, [2]uint64{2, 7})...)
	okBody = append(okBody, cursorTestEndStream(t, `{}`)...)

	okStream := &cursorSSEStream{
		source: io.NopCloser(bytes.NewReader(okBody)),
		parser: cursorNewStreamParser("cursor-sonnet"),
	}
	okOut, err := io.ReadAll(okStream)
	require.NoError(t, err)
	require.Equal(t, prefix+diverged, cursorSSEContent(string(okOut)), "分叉缓冲须完整放行，不丢字")
}

// ---------------------------------------------------------------------------
// SSE 正文丢失回归：完整模板（或模板+合法事件号）命中后再追加正常解释时，
// 旧实现的 parameterNoticeConfirmed 永久锁死会让缓冲永不释放，成功结束却无正文。
// ---------------------------------------------------------------------------

// cursorStreamFromFrames 逐帧驱动前的流构造器：source 自带全部帧，可 next() 到任意检查点。
func cursorStreamFromFrames(t *testing.T, frames ...[]byte) *cursorSSEStream {
	t.Helper()
	var body []byte
	for _, f := range frames {
		body = append(body, f...)
	}
	return &cursorSSEStream{source: io.NopCloser(bytes.NewReader(body)), parser: cursorNewStreamParser("cursor-sonnet")}
}

// TestCursorRejectFailoverFullTemplateThenNormalTextReleased 覆盖：第一帧恰好是完整模板、
// 第二帧追加正常解释 → 整条不再严格匹配，须在收到分叉帧后、终态前就放行全部正文。
func TestCursorRejectFailoverFullTemplateThenNormalTextReleased(t *testing.T) {
	template := cursorParameterNoticeTemplate
	extra := "，这是正常回答：你好世界"
	s := cursorStreamFromFrames(t,
		cursorTextDeltaFrame(t, ""),
		cursorTextDeltaFrame(t, template),
		cursorTextDeltaFrame(t, extra),
		cursorTurnEndedFrame(t, [2]uint64{1, 11}, [2]uint64{2, 7}),
		cursorTestEndStream(t, `{}`),
	)

	require.NoError(t, s.next()) // 空起始帧
	require.NoError(t, s.next()) // 完整模板帧：暂扣，不发正文
	require.Empty(t, cursorSSEContent(s.buffer.String()), "完整模板帧应暂扣，不提前泄露")
	require.NoError(t, s.next()) // 追加正常解释：模板后跟其它内容 → 分叉
	require.Equal(t, template+extra, cursorSSEContent(s.buffer.String()),
		"收到分叉帧后、终态前就必须放行完整正文，不能等 s.done")

	require.NoError(t, s.next()) // usage 终态
	require.NoError(t, s.next()) // EndStream
	require.Equal(t, template+extra, cursorSSEContent(s.buffer.String()), "终态不得重复或丢失正文")
}

// TestCursorRejectFailoverTemplateWithEventThenNormalTextReleased 同上，但第一帧是
// 模板 + 合法事件号（仍严格命中）；追加正常解释后必须立即放行，不被 confirmed 锁死。
func TestCursorRejectFailoverTemplateWithEventThenNormalTextReleased(t *testing.T) {
	notice := cursorNoticeWithEvent
	extra := "，这是正常回答：你好世界"
	s := cursorStreamFromFrames(t,
		cursorTextDeltaFrame(t, ""),
		cursorTextDeltaFrame(t, notice),
		cursorTextDeltaFrame(t, extra),
		cursorTurnEndedFrame(t, [2]uint64{1, 11}, [2]uint64{2, 7}),
		cursorTestEndStream(t, `{}`),
	)

	require.NoError(t, s.next())
	require.NoError(t, s.next())
	require.Empty(t, cursorSSEContent(s.buffer.String()), "模板+合法事件号帧应暂扣")
	require.NoError(t, s.next())
	require.Equal(t, notice+extra, cursorSSEContent(s.buffer.String()),
		"合法事件号后追加正常解释须立即放行完整正文")
	require.NoError(t, s.next())
	require.NoError(t, s.next())
	require.Equal(t, notice+extra, cursorSSEContent(s.buffer.String()))
}

// TestCursorRejectFailoverEventIDSplitKeepsErrorAndNoSettlement 覆盖：真拒绝的事件号
// 被拆帧下发（前缀帧停在 13 位数字中间）时，仍不输出任何拒绝片段、保留原错误链、
// 不结算 usage，且仅按原门禁（未发布正文/未交付批）换号、取证事件不丢。
func TestCursorRejectFailoverEventIDSplitKeepsErrorAndNoSettlement(t *testing.T) {
	ctx, logs := cursorPhaseObserverCtx(t, "req-reject-eventid-split")
	settlement := &cursorFullChainSettlement{}
	ctx = WithCursorSessionHandover(ctx, &cursorTestHandover{settlement: settlement.hook})

	prefix := cursorParameterNoticeTemplate + " [8] (179566"
	suffix := "7813078-ac3caa14)"
	require.Equal(t, cursorNoticeWithEvent, prefix+suffix, "拆帧必须完整还原真拒绝")

	svc, _ := newCursorRLStopService(t, cursorNoticeBody(t, prefix, suffix))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	acc := cursorOutboundAccount(1, 11, "BEARER-ACCOUNT-A")
	res, err := executeCursorForTest(t, svc, ctx, c, acc,
		cursorRLStopRequestBody(true), "cursor-sonnet", true, time.Now())

	require.Error(t, err)
	require.Nil(t, res)
	require.ErrorIs(t, err, ErrCursorUpstreamParameterUnsupported, "原拒绝错误链必须保留")
	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe, "未发布正文的拒绝仍须按原门禁换号")
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)

	body := rec.Body.String()
	require.Empty(t, cursorSSEContent(body), "事件号拆帧的拒绝也不得泄露任何正文")
	require.NotContains(t, body, "该模型参数暂不支持")
	require.NotContains(t, body, "179566")
	require.Eventually(t, func() bool {
		calls, complete := settlement.snapshot()
		return calls == 1 && complete == 0
	}, time.Second, time.Millisecond, "拒绝不结算 usage")
	require.Equal(t, 1, phaseCount(logs, "upstream_parameter_notice"), "取证事件不得丢")
}

// TestCursorRejectFailoverIncompletePrefixEndDeliversText 覆盖：普通回复以未完成模板
// 前缀正常结束时，收尾仍须本轮交付全部正文，不丢字、不误判拒绝。
func TestCursorRejectFailoverIncompletePrefixEndDeliversText(t *testing.T) {
	prefix := "该模型参数暂不支持，请切换"
	require.True(t, strings.HasPrefix(cursorParameterNoticeTemplate, prefix), "必须是真模板前缀")

	s := cursorStreamFromFrames(t,
		cursorTextDeltaFrame(t, ""),
		cursorTextDeltaFrame(t, prefix),
		cursorTurnEndedFrame(t, [2]uint64{1, 11}, [2]uint64{2, 7}),
		cursorTestEndStream(t, `{}`),
	)
	out, err := io.ReadAll(s)
	require.NoError(t, err)
	require.Equal(t, prefix, cursorSSEContent(string(out)), "未完成模板前缀正常结束时正文须本轮交付")
}

// TestCursorRejectFailoverToolHandoffFlushesHeldText 覆盖：暂扣正文期间发生工具交接
// （beginHTTPTurn）时，必须在本轮放行，既不滞留也不重播到续轮。
func TestCursorRejectFailoverToolHandoffFlushesHeldText(t *testing.T) {
	held := "该模型参数暂不支持" // 未完成模板前缀，交接前仍被暂扣
	nextTurn := "续轮正文"

	argsA := cursorSDKTransportBuildMcpArgs("call_a", "get_weather", `{"city":"Beijing"}`)
	var frames []byte
	frames = append(frames, cursorTextDeltaFrame(t, held)...)
	frames = append(frames, cursorSealDiagEnvelope(cursorSealDiagStartedFrame(t, "call_a", "mc1"))...)
	frames = append(frames, cursorSealDiagEnvelope(cursorSDKTransportExecFrame(argsA))...)
	frames = append(frames, cursorSealDiagEnvelope(cursorTestToolRequestsListedFrame(t, 1))...)
	frames = append(frames, cursorTextDeltaFrame(t, nextTurn)...)

	s := cursorSealDiagBuildStream(t, frames)
	require.NoError(t, s.next()) // 暂扣前缀
	require.NoError(t, s.next()) // started
	require.NoError(t, s.next()) // exec(mcp_args) 缺 listed
	require.NoError(t, s.next()) // listed 补齐 → 交接 + beginHTTPTurn

	require.True(t, s.delegated, "listed 等齐后必须发生交接")
	require.Equal(t, held, cursorSSEContent(s.buffer.String()),
		"交接前必须放行本轮暂扣正文，不能滞留到续轮")

	before := s.buffer.Len()
	require.NoError(t, s.next()) // 续轮正文
	require.Equal(t, nextTurn, cursorSSEContent(s.buffer.String()[before:]),
		"续轮只交付本轮正文，暂扣正文不得重播")
	require.Equal(t, held+nextTurn, cursorSSEContent(s.buffer.String()), "总正文不得丢字或重复")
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
