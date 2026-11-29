package service

import (
	"bytes"
	"context"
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

// KNCY-403-01：/v1/messages 的 Cursor OpenAI 兼容桥接读到 kncy 上游「额度不足」403
// 时必须直接在写客户端之前返回可换号的 *UpstreamFailoverError；普通 403 与非 Cursor
// 账号不得被误分类，原有 writeClaudeError 路径逐字保持。

const cursorQuotaTestBody = `{"error":{"message":"用户额度不足, 剩余额度: ＄0.000000"}}`

func TestForwardCursorOpenAICompatibleMessagesQuota403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := []byte(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	account := &Account{
		ID:       1101,
		Platform: PlatformCursor,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "kncy-test-key",
			"base_url": "https://kn-cy.example.com/v1",
		},
		Concurrency: 1,
	}
	stub := &geminiCompatHTTPUpstreamStub{
		response: &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(cursorQuotaTestBody)),
		},
	}
	svc := &GeminiMessagesCompatService{httpUpstream: stub, cfg: &config.Config{}}

	sizeBefore := c.Writer.Size()
	_, err := svc.forwardCursorOpenAICompatibleMessages(context.Background(), c, account, reqBody)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, http.StatusForbidden, fe.StatusCode)
	require.Equal(t, cursorQuotaTestBody, string(fe.ResponseBody))
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Equal(t, CursorQuotaExhaustedReason, fe.Reason)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.Equal(t, http.StatusTooManyRequests, fe.ClientStatusCode)
	require.Empty(t, fe.ClientMessage, "上游原文不得进入 ClientMessage")
	require.False(t, fe.RetryableOnSameAccount)
	require.False(t, fe.RequestScopedTransient)
	require.True(t, fe.ShouldRetryNextAccount())

	require.Equal(t, sizeBefore, c.Writer.Size(), "额度 403 不得写任何客户端字节")
	require.False(t, IsResponseCommitted(c), "额度 403 不得 MarkResponseCommitted")
	require.Equal(t, 0, rec.Body.Len(), "额度 403 不得写客户端响应体")
}

func TestForwardCursorOpenAICompatibleMessagesQuotaNonQuota403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := []byte(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	account := &Account{
		ID:       1102,
		Platform: PlatformCursor,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "kncy-test-key",
			"base_url": "https://kn-cy.example.com/v1",
		},
		Concurrency: 1,
	}
	stub := &geminiCompatHTTPUpstreamStub{
		response: &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"account may be suspended"}}`)),
		},
	}
	svc := &GeminiMessagesCompatService{httpUpstream: stub, cfg: &config.Config{}}

	sizeBefore := c.Writer.Size()
	_, err := svc.forwardCursorOpenAICompatibleMessages(context.Background(), c, account, reqBody)

	var fe *UpstreamFailoverError
	require.False(t, errors.As(err, &fe), "普通 Cursor 403 不得被分类为额度 failover")
	require.Greater(t, c.Writer.Size(), sizeBefore, "普通 403 仍须沿用既有写回")
	require.True(t, IsResponseCommitted(c))
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "account may be suspended")
}

func TestForwardCursorOpenAICompatibleMessagesQuotaNonCursor403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := []byte(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	account := &Account{
		ID:       1103,
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":  "kncy-test-key",
			"base_url": "https://kn-cy.example.com/v1",
		},
		Concurrency: 1,
	}
	stub := &geminiCompatHTTPUpstreamStub{
		response: &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(cursorQuotaTestBody)),
		},
	}
	svc := &GeminiMessagesCompatService{httpUpstream: stub, cfg: &config.Config{}}

	sizeBefore := c.Writer.Size()
	_, err := svc.forwardCursorOpenAICompatibleMessages(context.Background(), c, account, reqBody)

	var fe *UpstreamFailoverError
	require.False(t, errors.As(err, &fe), "非 Cursor 账号即使措辞相同也不得被分类为额度 failover")
	require.Greater(t, c.Writer.Size(), sizeBefore, "非 Cursor 403 仍须沿用既有写回")
	require.True(t, IsResponseCommitted(c))
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "额度不足")
}

func TestForwardCursorOpenAICompatibleMessagesQuotaNon403Status(t *testing.T) {
	// 最终标准：500/502 即使响应体含「额度不足」，也属于上游不可用而非额度耗尽。
	// 必须走 5xx 换号分支（空 reason），不得把它误判为额度 403、不得把上游错误体
	// 直接甩给客户端。旧"沿用 writeClaudeError 写回原文"断言已被本标准取代。
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			reqBody := []byte(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
			account := &Account{
				ID:       1104,
				Platform: PlatformCursor,
				Type:     AccountTypeAPIKey,
				Credentials: map[string]any{
					"api_key":  "kncy-test-key",
					"base_url": "https://kn-cy.example.com/v1",
				},
				Concurrency: 1,
			}
			stub := &geminiCompatHTTPUpstreamStub{
				response: &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(cursorQuotaTestBody)),
				},
			}
			svc := &GeminiMessagesCompatService{httpUpstream: stub, cfg: &config.Config{}}

			sizeBefore := c.Writer.Size()
			_, err := svc.forwardCursorOpenAICompatibleMessages(context.Background(), c, account, reqBody)

			var fe *UpstreamFailoverError
			require.ErrorAs(t, err, &fe)
			require.Equal(t, status, fe.StatusCode)
			require.Empty(t, fe.Reason, "5xx 含额度文案不得被标成额度耗尽 reason")
			require.Zero(t, fe.ClientStatusCode, "不得回 429 额度终态")
			require.True(t, fe.ShouldRetryNextAccount())
			require.Equal(t, sizeBefore, c.Writer.Size(), "5xx 换号必须零字节写客户端")
			require.False(t, IsResponseCommitted(c))
			require.Equal(t, 0, rec.Body.Len())
			require.NotContains(t, rec.Body.String(), "额度不足")
		})
	}
}

// cursorUnavailableAccountRepoStub 记录 5xx 分级停调的三类写入，其余方法不应被调用。
type cursorUnavailableAccountRepoStub struct {
	AccountRepository
	transportStops []cursorRecoveryStopCall
	quotaProbes    []cursorRecoveryProbeCall
	modelLimits    []cursorModelLimitCall
}

type cursorRecoveryStopCall struct {
	accountID int64
	until     time.Time
	due       time.Time
	mode      string
	reason    string
}

type cursorRecoveryProbeCall struct {
	accountID int64
	due       time.Time
	mode      string
	kind      string
}

type cursorModelLimitCall struct {
	accountID int64
	modelKey  string
	resetAt   time.Time
	reason    string
}

func (r *cursorUnavailableAccountRepoStub) SetTransportRecoveryStop(_ context.Context, id int64, until, due time.Time, mode, reasonJSON string) (bool, error) {
	r.transportStops = append(r.transportStops, cursorRecoveryStopCall{
		accountID: id, until: until, due: due, mode: mode, reason: reasonJSON,
	})
	return true, nil
}

func (r *cursorUnavailableAccountRepoStub) SetQuotaProbeSchedule(_ context.Context, id int64, due time.Time, mode, kind string) (bool, error) {
	r.quotaProbes = append(r.quotaProbes, cursorRecoveryProbeCall{
		accountID: id, due: due, mode: mode, kind: kind,
	})
	return true, nil
}

func (r *cursorUnavailableAccountRepoStub) SetModelRateLimit(_ context.Context, id int64, modelKey string, resetAt time.Time, reason ...string) error {
	call := cursorModelLimitCall{accountID: id, modelKey: modelKey, resetAt: resetAt}
	if len(reason) > 0 {
		call.reason = reason[0]
	}
	r.modelLimits = append(r.modelLimits, call)
	return nil
}

func newCursorUnavailableTestAccount(id int64) *Account {
	return &Account{
		ID:          id,
		Platform:    PlatformCursor,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "kncy-test-key", "base_url": "https://kn-cy.example.com/v1"},
		Concurrency: 1,
	}
}

// 500/502 带「额度不足」文案：走 5xx 换号 + 30 秒 transient 停调，
// 不得登记 quota probe、不得回 429 额度终态。
func TestForwardCursorOpenAICompatibleMessagesUnavailable5xxTransient(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			reqBody := []byte(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
			account := newCursorUnavailableTestAccount(1201)
			stub := &geminiCompatHTTPUpstreamStub{response: &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(cursorQuotaTestBody)),
			}}
			repo := &cursorUnavailableAccountRepoStub{}
			svc := &GeminiMessagesCompatService{
				httpUpstream:     stub,
				cfg:              &config.Config{},
				rateLimitService: &RateLimitService{accountRepo: repo},
			}

			before := time.Now()
			sizeBefore := c.Writer.Size()
			_, err := svc.forwardCursorOpenAICompatibleMessages(context.Background(), c, account, reqBody)

			var fe *UpstreamFailoverError
			require.ErrorAs(t, err, &fe)
			require.Equal(t, status, fe.StatusCode)
			require.Equal(t, cursorQuotaTestBody, string(fe.ResponseBody))
			require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
			require.Empty(t, fe.Reason, "5xx 换号 reason 留空，避免与 registerAccountScopedStop 双写")
			require.Equal(t, NextAccountRetry, fe.NextAccountAction)
			require.Zero(t, fe.ClientStatusCode)
			require.False(t, fe.RetryableOnSameAccount)
			require.False(t, fe.RequestScopedTransient)
			require.True(t, fe.ShouldRetryNextAccount())

			require.Equal(t, sizeBefore, c.Writer.Size(), "5xx 必须零字节写客户端")
			require.False(t, IsResponseCommitted(c))
			require.Equal(t, 0, rec.Body.Len())
			require.NotContains(t, rec.Body.String(), "额度不足")

			require.Len(t, repo.transportStops, 1, "必须复用 HandleUpstreamError 登记 transport 停调")
			stop := repo.transportStops[0]
			require.Equal(t, account.ID, stop.accountID)
			require.Equal(t, "transient", stop.mode)
			require.WithinDuration(t, before.Add(30*time.Second), stop.until, 5*time.Second)
			require.Empty(t, repo.quotaProbes, "5xx 含额度文案也不得登记额度 quota probe")
			require.Empty(t, repo.modelLimits, "非模型不存在不得写模型级标记")
		})
	}
}

// 503 + 账号级词表：复用 IsAccountScopedUpstreamUnavailable → 5 分钟账号级停调 + 换号。
func TestForwardCursorOpenAICompatibleMessagesUnavailable503AccountScoped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := []byte(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(reqBody))
	account := newCursorUnavailableTestAccount(1202)
	body := `{"error":{"message":"no available accounts"}}`
	stub := &geminiCompatHTTPUpstreamStub{response: &http.Response{
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}}
	repo := &cursorUnavailableAccountRepoStub{}
	svc := &GeminiMessagesCompatService{
		httpUpstream:     stub,
		cfg:              &config.Config{},
		rateLimitService: &RateLimitService{accountRepo: repo},
	}

	before := time.Now()
	_, err := svc.forwardCursorOpenAICompatibleMessages(context.Background(), c, account, reqBody)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, http.StatusServiceUnavailable, fe.StatusCode)
	require.Empty(t, fe.Reason)
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.True(t, fe.ShouldRetryNextAccount())
	require.Equal(t, 0, rec.Body.Len(), "503 换号必须零字节写客户端")

	require.Len(t, repo.transportStops, 1)
	stop := repo.transportStops[0]
	require.Equal(t, "unavailable", stop.mode, "503 + 账号级词表须命中 unavailable 分级")
	require.WithinDuration(t, before.Add(5*time.Minute), stop.until, 5*time.Second)
	require.Empty(t, repo.quotaProbes)
}

// /v1beta 原生桥接同型：5xx 也返回空 reason 的换号错误并零字节写客户端。
func TestForwardCursorOpenAICompatibleNativeUnavailable5xx(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reqBody := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/claude-3-5-sonnet:generateContent", bytes.NewReader(reqBody))
	account := newCursorUnavailableTestAccount(1203)
	stub := &geminiCompatHTTPUpstreamStub{response: &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(cursorQuotaTestBody)),
	}}
	repo := &cursorUnavailableAccountRepoStub{}
	svc := &GeminiMessagesCompatService{
		httpUpstream:     stub,
		cfg:              &config.Config{},
		rateLimitService: &RateLimitService{accountRepo: repo},
	}

	before := time.Now()
	sizeBefore := c.Writer.Size()
	_, err := svc.forwardCursorOpenAICompatibleNative(context.Background(), c, account,
		"claude-3-5-sonnet", "generateContent", false, reqBody)

	var fe *UpstreamFailoverError
	require.ErrorAs(t, err, &fe)
	require.Equal(t, http.StatusBadGateway, fe.StatusCode)
	require.Equal(t, cursorQuotaTestBody, string(fe.ResponseBody))
	require.Equal(t, GatewayFailureScopeAccount, fe.Scope)
	require.Empty(t, fe.Reason)
	require.Equal(t, NextAccountRetry, fe.NextAccountAction)
	require.Zero(t, fe.ClientStatusCode)
	require.False(t, fe.RetryableOnSameAccount)
	require.False(t, fe.RequestScopedTransient)
	require.True(t, fe.ShouldRetryNextAccount())

	require.Equal(t, sizeBefore, c.Writer.Size())
	require.False(t, IsResponseCommitted(c))
	require.Equal(t, 0, rec.Body.Len())
	require.Len(t, repo.transportStops, 1)
	require.Equal(t, "transient", repo.transportStops[0].mode)
	require.WithinDuration(t, before.Add(30*time.Second), repo.transportStops[0].until, 5*time.Second)
	require.Empty(t, repo.quotaProbes)
}

// 404 模型不存在：复用既有 HandleUpstreamModelNotFound 做模型级标记，
// 账号级停调与 quota probe 均不受影响。
func TestForwardCursorOpenAICompatibleHandleUpstreamErrorModelNotFound404(t *testing.T) {
	account := newCursorUnavailableTestAccount(1204)
	repo := &cursorUnavailableAccountRepoStub{}
	rl := &RateLimitService{accountRepo: repo}
	body := []byte(`{"error":{"message":"model not found: claude-3-5-sonnet"}}`)

	rl.HandleUpstreamError(context.Background(), account, http.StatusNotFound,
		http.Header{}, body, "claude-3-5-sonnet")

	require.Len(t, repo.modelLimits, 1, "404 须复用 HandleUpstreamModelNotFound 写模型级标记")
	require.Equal(t, account.ID, repo.modelLimits[0].accountID)
	require.Equal(t, "claude-3-5-sonnet", repo.modelLimits[0].modelKey)
	require.Empty(t, repo.transportStops, "404 不得登记账号级停调")
	require.Empty(t, repo.quotaProbes)
}
