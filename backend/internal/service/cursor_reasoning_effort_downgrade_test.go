package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

// cursorChatPlanConfigDigest 用给定 effort 构造 Chat 请求并返回 plan.config 摘要，
// 用于证明 config.reasoning_effort 确实按传入值写入了出站计划。
func cursorChatPlanConfigDigest(t *testing.T, effort string) string {
	t.Helper()
	req := &apicompat.ChatCompletionsRequest{
		Model:           "cursor-test-model",
		ReasoningEffort: effort,
		Messages: []apicompat.ChatMessage{{
			Role:    "user",
			Content: json.RawMessage(`"hi"`),
		}},
	}
	plan, err := cursorPlanFromChat(req, req.Model)
	require.NoError(t, err)
	return plan.configSampling.HexString()
}

// deepseek-v41-flash-1017 + reasoning.effort=high → 出站 config.reasoning_effort 变成 low。
func TestCursorDeepseekEffortDowngradePlanConfig(t *testing.T) {
	ctx := context.Background()
	upstream := "deepseek-v41-flash-1017"

	require.True(t, cursorUpstreamRejectsHighReasoningEffort(upstream),
		"deepseek-flash 上游必须被识别为不支持高 effort")
	downgraded := cursorEffectiveReasoningEffort(ctx, upstream, "high")
	require.Equal(t, "low", downgraded)

	// 用降级后的值构造的 plan.config 必须与直接写 low 的 plan 逐字节一致，
	// 且与写 high 的 plan 不同 —— 证明出站 config.reasoning_effort 真的从 high 变成了 low。
	require.Equal(t, cursorChatPlanConfigDigest(t, "low"), cursorChatPlanConfigDigest(t, downgraded))
	require.NotEqual(t, cursorChatPlanConfigDigest(t, "high"), cursorChatPlanConfigDigest(t, downgraded))
}

// 直接调用计划函数（resume 重建路径）：上游模型名 + high 也必须在写
// config.reasoning_effort 之前降级，出站采样摘要与直接写 low 一致。
func TestCursorDeepseekEffortDowngradeAtPlanWrite(t *testing.T) {
	highPlan := cursorChatPlanConfigDigestForModel(t, "deepseek-v41-flash-1017", "high")
	lowPlan := cursorChatPlanConfigDigestForModel(t, "deepseek-v41-flash-1017", "low")
	require.Equal(t, lowPlan, highPlan, "写 config.reasoning_effort 前必须降级 high→low")
}

func cursorChatPlanConfigDigestForModel(t *testing.T, model, effort string) string {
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

// 其它模型 effort=high 必须保持 high（零行为变化）。
func TestCursorEffortOtherModelUnchanged(t *testing.T) {
	ctx := context.Background()
	for _, model := range []string{
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-5-1",
		"grok-4.7", "deepseek-v4-pro", "", "unknown-model",
	} {
		require.False(t, cursorUpstreamRejectsHighReasoningEffort(model), "model=%q", model)
		require.Equal(t, "high", cursorEffectiveReasoningEffort(ctx, model, "high"), "model=%q", model)
	}
	// 出站摘要与直接写 high 完全一致。
	require.Equal(t, cursorChatPlanConfigDigest(t, "high"),
		cursorChatPlanConfigDigest(t, cursorEffectiveReasoningEffort(ctx, "claude-opus-5-5", "high")))
}

// deepseek 上游的非 high effort 值保持原样（字节级不变）。
func TestCursorDeepseekEffortNonHighUnchanged(t *testing.T) {
	ctx := context.Background()
	upstream := "deepseek-v41-flash-1017"
	for _, effort := range []string{"low", "medium", "xhigh", "none", "", " HIGH "} {
		// " HIGH " 规范化后是 high，属于明确判定的高 effort，应降级。
		want := effort
		if effort == " HIGH " {
			want = "low"
		}
		require.Equal(t, want, cursorEffectiveReasoningEffort(ctx, upstream, effort), "effort=%q", effort)
	}
}

// 无 reasoning 的请求：零变化，且请求对象不被原地修改。
func TestCursorEffortNoReasoningZeroChange(t *testing.T) {
	ctx := context.Background()
	body := []byte(`{"model":"deepseek-flash","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	var req apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(body, &req))
	require.Nil(t, req.Reasoning)

	ccReq, err := apicompat.ResponsesToChatCompletionsRequestWithOptions(&req, &apicompat.ResponsesToChatOptions{PreserveInstructions: true})
	require.NoError(t, err)
	require.Empty(t, ccReq.ReasoningEffort)
	require.Empty(t, cursorEffectiveReasoningEffort(ctx, "deepseek-v41-flash-1017", ccReq.ReasoningEffort))

	// 降级辅助函数对无 reasoning 请求原样返回同一指针（零分配）。
	require.Same(t, &req, cursorResponsesRequestWithEffectiveEffort(ctx, &req, "deepseek-v41-flash-1017"))

	// 同样输入下 plan.config 摘要非空且稳定（未因修复引入漂移）。
	sem, err := cursorDecodeResponsesSemantic(&req)
	require.NoError(t, err)
	analysis := cursorAnalyzeSemanticMessages(sem)
	plan, err := cursorPlanFromResponsesCore(sem, analysis, &req, req.Model)
	require.NoError(t, err)
	require.NotEmpty(t, plan.config.HexString())
}

// Responses 入站转换：high → low，且原始请求对象不被改动（raw_body 仍可一字不改重放）。
func TestCursorDeepseekEffortDowngradeResponsesInbound(t *testing.T) {
	ctx := context.Background()
	body := []byte(`{"model":"deepseek-flash","reasoning":{"effort":"high"},"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	var req apicompat.ResponsesRequest
	require.NoError(t, json.Unmarshal(body, &req))
	require.NotNil(t, req.Reasoning)
	require.Equal(t, "high", req.Reasoning.Effort)

	effective := cursorResponsesRequestWithEffectiveEffort(ctx, &req, "deepseek-v41-flash-1017")
	require.NotSame(t, &req, effective, "降级应返回副本，不改原始对象")
	require.Equal(t, "low", effective.Reasoning.Effort)
	require.Equal(t, "high", req.Reasoning.Effort, "原始入站请求必须保持不变")

	// 用降级后的请求做 Responses → Chat 转换，出站 reasoning_effort 应为 low。
	ccReq, err := apicompat.ResponsesToChatCompletionsRequestWithOptions(effective, &apicompat.ResponsesToChatOptions{PreserveInstructions: true})
	require.NoError(t, err)
	require.Equal(t, "low", ccReq.ReasoningEffort)

	// 映射后的上游模型名才是判据：客户端可见名相同但映射到其它上游时不降级。
	unchanged := cursorResponsesRequestWithEffectiveEffort(ctx, &req, "claude-opus-5-5")
	require.Same(t, &req, unchanged, "非 deepseek-flash 上游必须零变化")
}
