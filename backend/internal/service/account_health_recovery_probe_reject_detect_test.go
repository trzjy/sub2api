//go:build unit

// 探针撞上 cursor 上游"参数不支持"拒绝话术时，必须判为探测失败，不能当成功把账号放回来。
package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCursorProbeParameterUnsupportedIsFailure(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		text   string
		wantOK bool
	}{
		{
			name:   "bare notice template",
			status: http.StatusOK,
			text:   cursorParameterNoticeTemplate,
		},
		{
			name:   "notice with valid event id",
			status: http.StatusOK,
			text:   cursorParameterNoticeTemplate + " [8] (1795667813078-ac3caa14)",
		},
		{
			name:   "notice with unexpected suffix uses prefix fallback",
			status: http.StatusOK,
			text:   cursorParameterNoticeTemplate + " 探针侧额外尾缀",
		},
		{
			name:   "guard ordinary text still succeeds",
			status: http.StatusOK,
			text:   "这是模型的正常回答正文。",
			wantOK: true,
		},
		{
			name:   "guard empty body still fails",
			status: http.StatusOK,
			text:   "",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			p := &AccountHealthRecoveryProbeService{
				cursorExec: &CursorExecutionService{},
				cursorAgentRunProbe: func(_ context.Context, _ *CursorExecutionService, _ *Account, _ string, _ int) (int, string, string, error) {
					calls++
					return tt.status, "", tt.text, nil
				},
			}
			acc := &Account{ID: 1, Platform: PlatformCursor, Type: AccountTypeOAuth}
			ok, err := p.runCursorConnectProbeForModel(context.Background(), acc, "probe-model")
			require.NoError(t, err)
			require.Equal(t, tt.wantOK, ok)
			require.Equal(t, 1, calls, "探测必须恰好发出一次真实调用，且不触发换号")
		})
	}
}
