//go:build unit

package service

// 2026-11-04 用户裁定的三项「别把内部契约冲突甩给用户」定向测试：
//  1. thinking 参数按模型契约自动翻译（enabled → adaptive），而不是回 400；
//  2. 上游内容审核拒绝必须识别（进换号）并给中文终态文案，不许透传英文；
//  3. 国产厂商越界 max_tokens 夹取已于 2026-11-06 按用户裁定（A 全撤）删除，
//     本文件不再保留相关用例。

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)


func TestNormalizeClaude55ThinkingRewritesLegacyEnabled(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5-5","thinking":{"type":"enabled","budget_tokens":4096},"max_tokens":64}`)
	out := normalizeClaude55Thinking(body, "claude-opus-5-5")

	require.Equal(t, "adaptive", gjson.GetBytes(out, "thinking.type").String())
	require.False(t, gjson.GetBytes(out, "thinking.budget_tokens").Exists(), "adaptive 不接受 budget_tokens")
	require.Equal(t, "high", gjson.GetBytes(out, "output_config.effort").String(), "缺 effort 时补默认值")
	require.Equal(t, `{"model":"claude-opus-5-5","thinking":{"type":"enabled","budget_tokens":4096},"max_tokens":64}`, string(body),
		"不得就地修改入参")
}

func TestNormalizeClaude55ThinkingKeepsSupportedShapes(t *testing.T) {
	cases := []struct {
		name  string
		model string
		body  string
	}{
		{"sonnet between_tools 是合法模式", "claude-sonnet-5-5", `{"thinking":{"type":"between_tools","display":"x"}}`},
		{"已经是 adaptive", "claude-opus-5-5", `{"thinking":{"type":"adaptive"},"output_config":{"effort":"low"}}`},
		{"不是 5.5 系列", "claude-sonnet-4-5", `{"thinking":{"type":"enabled","budget_tokens":2048}}`},
		{"没有 thinking 字段", "claude-opus-5-5", `{"model":"x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := []byte(tc.body)
			out := normalizeClaude55Thinking(in, tc.model)
			require.Equal(t, string(in), string(out), "不需要改写的请求必须逐字节不变")
		})
	}
}

func TestNormalizeClaude55ThinkingRewritesUnsupportedBetweenTools(t *testing.T) {
	body := []byte(`{"thinking":{"type":"between_tools"}}`)
	out := normalizeClaude55Thinking(body, "claude-opus-5-5")
	require.Equal(t, "adaptive", gjson.GetBytes(out, "thinking.type").String())
	require.Equal(t, "high", gjson.GetBytes(out, "output_config.effort").String())
}

func TestIsOpenAIContentScreeningRejection(t *testing.T) {
	cases := []struct {
		name   string
		status int
		msg    string
		body   string
		want   bool
	}{
		{
			name:   "商汤结构体 safety check failed",
			status: 400,
			body:   `{"error":{"code":"9","message":"safety check failed","type":"failed_precondition_error"}}`,
			want:   true,
		},
		{
			name:   "DeepSeek 英文审核话术",
			status: 400,
			body:   `{"error":{"message":"Inappropriate input/output rejected for security reasons","type":"invalid_request_error"}}`,
			want:   true,
		},
		{
			name:   "纯文本错误体",
			status: 400,
			body:   `safety check failed`,
			want:   true,
		},
		{
			name:   "普通参数错误不得误判",
			status: 400,
			msg:    "model not found",
			body:   `{"error":{"message":"model not found"}}`,
			want:   false,
		},
		{
			name:   "非 400 不算审核拒绝",
			status: 429,
			msg:    "safety check failed",
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsOpenAIContentScreeningRejection(tc.status, tc.msg, []byte(tc.body)))
		})
	}
}

func TestOpenAIContentScreeningClientMessageIsChinese(t *testing.T) {
	msg := OpenAIContentScreeningClientMessage()
	require.NotEmpty(t, msg)
	require.Contains(t, msg, "审核", "终态文案必须是中文，不能让用户看到英文原文")
}

// 2026-12-02 Devin 200 错误信封中文化：文案判定函数的边界用例。
// 关键：新话术只在文案专用表，绝不进入 400 换号判定（外审 must_fix 锁定）。
func TestIsContentScreeningRejectionForClientMessage(t *testing.T) {
	const devinBody = `{"error":{"code":"permission_denied","message":"Your request was blocked by our content policy. Please remove sensitive or unsafe content from your prompt, memories, and other settings and try again."}}`
	cases := []struct {
		name   string
		status int
		msg    string
		body   string
		want   bool
	}{
		{
			name:   "Devin 200 审核拒绝→命中",
			status: 200,
			msg:    "Your request was blocked by our content policy. Please remove sensitive or unsafe content from your prompt, memories, and other settings and try again.",
			body:   devinBody,
			want:   true,
		},
		{
			name:   "Devin 200 上游内部错误→不得误判",
			status: 200,
			msg:    "an internal error occurred",
			body:   `{"error":{"code":"permission_denied","message":"an internal error occurred"}}`,
			want:   false,
		},
		{
			name:   "200 普通业务错误→不得误判",
			status: 200,
			msg:    "model not found",
			body:   `{"error":{"code":"model_not_found","message":"model not found"}}`,
			want:   false,
		},
		{
			name:   "200 无错误信封的合法 JSON→不得误判",
			status: 200,
			body:   `{"choices":[]}`,
			want:   false,
		},
		{
			name:   "400 新话术→文案判定仍命中",
			status: 400,
			msg:    "blocked by our content policy",
			body:   `{"error":{"code":"permission_denied","message":"blocked by our content policy"}}`,
			want:   true,
		},
		{
			name:   "400 既有换号话术→文案判定命中",
			status: 400,
			body:   `{"error":{"code":"9","message":"safety check failed"}}`,
			want:   true,
		},
		{
			name:   "429 不进入文案判定",
			status: 429,
			msg:    "blocked by our content policy",
			body:   devinBody,
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsContentScreeningRejectionForClientMessage(tc.status, tc.msg, []byte(tc.body)))
		})
	}
}

// 外审 must_fix 验收断言：新话术只进文案专用表，绝不改变 400 换号语义。
func TestNewScreeningMarkerDoesNotChange400Failover(t *testing.T) {
	const body = `{"error":{"code":"permission_denied","message":"blocked by our content policy"}}`
	require.False(t, IsOpenAIContentScreeningRejection(400, "", []byte(body)),
		"新话术不得进入 400 换号判定表")
	require.True(t, IsContentScreeningRejectionForClientMessage(400, "", []byte(body)),
		"新话术仍应命中文案改写")
	// 既有换号话术保持原样
	require.True(t, IsOpenAIContentScreeningRejection(400, "", []byte(`{"error":{"code":"9","message":"safety check failed"}}`)),
		"既有 400 换号话术语义不得变化")
}
