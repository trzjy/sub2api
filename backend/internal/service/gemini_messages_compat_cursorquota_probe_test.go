//go:build unit

// CQ3：Cursor 上游返回额度不足 403 时，账号写 marker 停调并让当前请求换号。
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// cursorQuotaParkRepoStub 只接管停调写入；内嵌接口兜底其余方法（本测试不触发）。
type cursorQuotaParkRepoStub struct {
	AccountRepository
	calls       int
	accountID   int64
	until       time.Time
	reason      string
	ctxErr      error
	ctxDeadline bool
}

func (r *cursorQuotaParkRepoStub) SetTempUnschedulable(ctx context.Context, id int64, until time.Time, reason string) error {
	r.calls++
	r.accountID = id
	r.until = until
	r.reason = reason
	r.ctxErr = ctx.Err()
	_, r.ctxDeadline = ctx.Deadline()
	return nil
}

type cursorQuotaParkFailingRepoStub struct {
	AccountRepository
	calls int
}

func (r *cursorQuotaParkFailingRepoStub) SetTempUnschedulable(context.Context, int64, time.Time, string) error {
	r.calls++
	return errors.New("db write failed")
}

const cursorQuotaInsufficient403Body = `{"error":{"message":"用户额度不足, 剩余额度: ＄0.000000"}}`

func cursorQuotaProbeTestAccount() *Account {
	return &Account{
		ID:       7301,
		Platform: PlatformCursor,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "kn-cy-key",
			"base_url": "https://kn-cy.com/v1",
			"model_mapping": map[string]any{
				"gemini-3.8-flash": "gemini-3.8-flash-mapped",
			},
		},
		Concurrency: 1,
	}
}

func cursorQuota403Upstream(status int, body string) *geminiCompatHTTPUpstreamStub {
	return &geminiCompatHTTPUpstreamStub{
		response: &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		},
	}
}

func requireCursorQuotaPark(t *testing.T, repo *cursorQuotaParkRepoStub, account *Account, mappedModel string) {
	t.Helper()
	require.Equal(t, 1, repo.calls, "额度不足 403 必须写一次停调")
	require.Equal(t, account.ID, repo.accountID)

	var state TempUnschedState
	require.NoError(t, json.Unmarshal([]byte(repo.reason), &state))
	require.Equal(t, CursorUpstreamQuotaExhaustedMarker, state.MatchedKeyword)
	require.Equal(t, http.StatusForbidden, state.StatusCode)
	require.Contains(t, state.ErrorMessage, "额度不足")
	require.Equal(t, mappedModel, state.Model, "探针模型必须记录出站映射后的模型")
	require.Equal(t, int64(cursorQuotaExhaustedProbeWindow/time.Second), state.UntilUnix-state.TriggeredAtUnix)

	// marker 写入后，账号必须被探针链路识别为「等待恢复」的持续停调态。
	parked := *account
	parked.TempUnschedulableReason = repo.reason
	parked.Platform = PlatformCursor
	require.True(t, parked.IsParkedPendingCursorQuotaRecovery())
	require.False(t, parked.IsSchedulable())
}

func requireCursorQuotaFailover(t *testing.T, err error) {
	t.Helper()
	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, http.StatusForbidden, fe.StatusCode)
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, CursorQuotaExhaustedReason, fe.Reason)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.Equal(t, http.StatusTooManyRequests, fe.ClientStatusCode)
	require.True(t, fe.ShouldRetryNextAccount())
	require.Contains(t, string(fe.ResponseBody), "额度不足")
}

// TestCursorQuotaExhaustedMessagesPathParksAndFailsOver 覆盖 Anthropic Messages 出口：
// kn-cy「预扣费额度失败」文案命中后账号进入带 marker 的停调，请求返回可换号 failover。
func TestCursorQuotaExhaustedMessagesPathParksAndFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &cursorQuotaParkRepoStub{}
	svc := &GeminiMessagesCompatService{
		accountRepo:  repo,
		httpUpstream: cursorQuota403Upstream(http.StatusForbidden, cursorQuotaInsufficient403Body),
		cfg:          &config.Config{},
	}
	account := cursorQuotaProbeTestAccount()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gemini-3.8-flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))

	result, err := svc.Forward(context.Background(), c, account, body)

	require.Nil(t, result)
	requireCursorQuotaFailover(t, err)
	requireCursorQuotaPark(t, repo, account, "gemini-3.8-flash-mapped")
	require.Empty(t, rec.Body.String(), "failover 不应向客户端写出响应，由 handler 换号处理")
}

// TestCursorQuotaExhaustedNativePathParksAndFailsOver 覆盖 Gemini 原生出口的同一口径。
func TestCursorQuotaExhaustedNativePathParksAndFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &cursorQuotaParkRepoStub{}
	svc := &GeminiMessagesCompatService{
		accountRepo:  repo,
		httpUpstream: cursorQuota403Upstream(http.StatusForbidden, cursorQuotaInsufficient403Body),
		cfg:          &config.Config{},
	}
	account := cursorQuotaProbeTestAccount()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:generateContent", bytes.NewReader(body))

	result, err := svc.ForwardNative(context.Background(), c, account, "gemini-3.8-flash", "generateContent", false, body)

	require.Nil(t, result)
	requireCursorQuotaFailover(t, err)
	requireCursorQuotaPark(t, repo, account, "gemini-3.8-flash-mapped")
	require.Empty(t, rec.Body.String())
}

// TestCursorQuotaExhaustedOrdinary403StaysPassthrough 锁死回归红线：
// 不含额度不足文案的 403 一律走原透传、不写停调、不是 failover。
func TestCursorQuotaExhaustedOrdinary403StaysPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const ordinary403 = `{"error":{"message":"账号已被封禁，禁止访问"}}`

	cases := []struct {
		name    string
		forward func(svc *GeminiMessagesCompatService, c *gin.Context, account *Account) error
	}{
		{
			name: "messages",
			forward: func(svc *GeminiMessagesCompatService, c *gin.Context, account *Account) error {
				body := []byte(`{"model":"gemini-3.8-flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
				_, err := svc.Forward(context.Background(), c, account, body)
				return err
			},
		},
		{
			name: "native",
			forward: func(svc *GeminiMessagesCompatService, c *gin.Context, account *Account) error {
				body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
				_, err := svc.ForwardNative(context.Background(), c, account, "gemini-3.8-flash", "generateContent", false, body)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &cursorQuotaParkRepoStub{}
			svc := &GeminiMessagesCompatService{
				accountRepo:  repo,
				httpUpstream: cursorQuota403Upstream(http.StatusForbidden, ordinary403),
				cfg:          &config.Config{},
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

			err := tc.forward(svc, c, cursorQuotaProbeTestAccount())

			require.Error(t, err)
			var fe *UpstreamFailoverError
			require.NotErrorAs(t, err, &fe)
			require.Equal(t, 0, repo.calls, "普通 403 不得停号")
			require.Equal(t, http.StatusForbidden, rec.Code)
			require.Contains(t, rec.Body.String(), "账号已被封禁")
		})
	}
}

// TestParkCursorUpstreamQuotaExhaustedUsesDetachedContext 验证停调写入不受请求 ctx 取消影响，
// 且写入带有界超时（不会永久挂住）。
func TestParkCursorUpstreamQuotaExhaustedUsesDetachedContext(t *testing.T) {
	repo := &cursorQuotaParkRepoStub{}
	svc := &GeminiMessagesCompatService{accountRepo: repo}
	account := cursorQuotaProbeTestAccount()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	svc.parkCursorUpstreamQuotaExhausted(ctx, account, []byte(cursorQuotaInsufficient403Body),
		http.StatusForbidden, "gemini-3.8-flash-mapped")

	require.Equal(t, 1, repo.calls)
	require.NoError(t, repo.ctxErr, "写入 ctx 必须脱离已取消的请求 ctx")
	require.True(t, repo.ctxDeadline, "写入 ctx 必须带有界超时")
}

// TestCursorQuotaExhaustedParkWriteFailureStillFailsOver 验证落库失败只告警，
// 不影响主请求返回可换号 failover。
func TestCursorQuotaExhaustedParkWriteFailureStillFailsOver(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := &cursorQuotaParkFailingRepoStub{}
	svc := &GeminiMessagesCompatService{
		accountRepo:  repo,
		httpUpstream: cursorQuota403Upstream(http.StatusForbidden, cursorQuotaInsufficient403Body),
		cfg:          &config.Config{},
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gemini-3.8-flash","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))

	_, err := svc.Forward(context.Background(), c, cursorQuotaProbeTestAccount(), body)

	require.Equal(t, 1, repo.calls)
	requireCursorQuotaFailover(t, err)
}
