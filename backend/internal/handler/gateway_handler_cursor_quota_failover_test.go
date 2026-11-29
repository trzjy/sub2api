//go:build unit

package handler

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// KNCY-403-01：/v1/messages 上 Cursor apikey（kncy）账号上游额度 403 必须触发整条
// handler 换号链：账号级恢复探测登记（noecho + 与 quotaProbeKindForAccount 一致的
// kind）、失败账号进排除集、第二账号成功且客户端无首账号错误体；候选耗尽回 429 +
// 池耗尽文案，不回显 kncy 原文。

type cursorQuotaFailoverUpstream struct {
	service.HTTPUpstream
	quotaAccountID int64
	calls          []int64
}

func (u *cursorQuotaFailoverUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.calls = append(u.calls, accountID)
	if accountID == u.quotaAccountID {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"用户额度不足, 剩余额度: ＄0.000000"}}`)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"chatcmpl-second","object":"chat.completion","created":1,"model":"claude-sonnet-4-5",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"SECOND_ACCOUNT_OK"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)),
	}, nil
}

type cursorQuotaProbeCall struct {
	accountID int64
	due       time.Time
	mode      string
	kind      string
}

type cursorQuotaFailoverRepo struct {
	service.AccountRepository
	accounts   map[int64]*service.Account
	probeCalls []cursorQuotaProbeCall
}

func (r *cursorQuotaFailoverRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	return r.accounts[id], nil
}

func (r *cursorQuotaFailoverRepo) SetQuotaProbeSchedule(_ context.Context, id int64, due time.Time, mode, kind string) (bool, error) {
	r.probeCalls = append(r.probeCalls, cursorQuotaProbeCall{accountID: id, due: due, mode: mode, kind: kind})
	return true, nil
}

// ListModelAvailabilityCandidates 让 classifyNoAccountError 走「无可用账号」终态，
// 不影响额度 reason 的 429 映射。
func (r *cursorQuotaFailoverRepo) ListModelAvailabilityCandidates(_ context.Context, _ *int64, _ []string, _ bool) ([]service.Account, error) {
	return nil, nil
}

func newCursorQuotaFailoverHandler(
	t *testing.T,
	group *service.Group,
	accounts []*service.Account,
	repo *cursorQuotaFailoverRepo,
	upstream service.HTTPUpstream,
	maxSwitches int,
) (*GatewayHandler, func()) {
	t.Helper()
	h, cleanup := newTestGatewayHandler(t, group, accounts)
	schedulerCache := &fakeSchedulerCache{accounts: accounts}
	snapshot := service.NewSchedulerSnapshotService(schedulerCache, nil, nil, nil, nil)
	groupRepo := &fakeGroupRepo{group: group}
	gwSvc := service.NewGatewayService(
		repo,
		groupRepo,
		nil, nil, nil, nil, nil, nil, // usageLog / usageBilling / user / userSub / userGroupRate / cache
		nil,      // cfg
		snapshot, // schedulerSnapshot
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	h.gatewayService = gwSvc
	h.geminiCompatService = service.NewGeminiMessagesCompatService(
		repo, groupRepo, nil, nil, nil, nil, upstream, nil, &config.Config{}, nil)
	h.maxAccountSwitchesGemini = maxSwitches
	return h, cleanup
}

func newCursorQuotaTestAccount(id int64, groupID int64, quotaKeyID *int64) *service.Account {
	return &service.Account{
		ID:          id,
		Name:        "kncy-test",
		Platform:    service.PlatformCursor,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 1,
		QuotaKeyID:  quotaKeyID,
		Credentials: map[string]any{
			"api_key":  "kncy-test-key",
			"base_url": "https://kn-cy.example.com/v1",
			// cursor 账号无内置模型目录：空 model_mapping 会被判 model_unsupported，
			// 用例将走「无候选」终态而非换号链，故显式映射请求模型。
			"model_mapping": map[string]any{
				"claude-sonnet-4-5": "claude-sonnet-4-5",
			},
		},
		AccountGroups: []service.AccountGroup{{AccountID: id, GroupID: groupID}},
	}
}

func newCursorQuotaTestRequest(group *service.Group, groupID int64) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":false}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))
	c.Request = req
	apiKey := &service.APIKey{
		ID: 9401, UserID: 9402, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9402, Concurrency: 10, Balance: 100},
	}
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})
	return c, rec
}

func TestGatewayHandlerCursorQuotaFailoverSwitchesToSecondAccount(t *testing.T) {
	groupID := int64(9301)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	quotaKeyID := int64(77) // PlatformCursor + QuotaKeyID>0 → quotaProbeKindForAccount 选 "quota"
	first := newCursorQuotaTestAccount(9302, groupID, &quotaKeyID)
	second := newCursorQuotaTestAccount(9303, groupID, nil)
	accounts := []*service.Account{first, second}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{first.ID: first, second.ID: second}}
	upstream := &cursorQuotaFailoverUpstream{quotaAccountID: first.ID}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newCursorQuotaTestRequest(group, groupID)
	h.Messages(c)

	require.Equal(t, []int64{first.ID, second.ID}, upstream.calls, "首账号额度 403 后必须换到第二账号")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "SECOND_ACCOUNT_OK")
	require.NotContains(t, rec.Body.String(), "额度不足", "客户端不得收到首账号 kncy 错误体")
	require.NotContains(t, rec.Body.String(), "剩余额度")

	require.Len(t, repo.probeCalls, 1, "额度 403 必须走账号级恢复探测登记")
	probe := repo.probeCalls[0]
	require.Equal(t, first.ID, probe.accountID)
	require.Equal(t, "noecho", probe.mode)
	require.Equal(t, "quota", probe.kind, "kind 须与 quotaProbeKindForAccount 对首账号的判定一致")
	require.False(t, probe.due.IsZero())
	selected, ok := c.Get(opsAccountIDKey)
	require.True(t, ok)
	require.Equal(t, second.ID, selected)
}

func TestGatewayHandlerCursorQuotaFailoverExhaustedReturns429(t *testing.T) {
	groupID := int64(9311)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	only := newCursorQuotaTestAccount(9312, groupID, nil)
	accounts := []*service.Account{only}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{only.ID: only}}
	upstream := &cursorQuotaFailoverUpstream{quotaAccountID: only.ID}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newCursorQuotaTestRequest(group, groupID)
	h.Messages(c)

	require.Equal(t, []int64{only.ID}, upstream.calls)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), infraerrors.CursorResPoolExhausted)
	require.NotContains(t, rec.Body.String(), "额度不足", "候选耗尽不得回显 kncy 原文")
	require.NotContains(t, rec.Body.String(), "剩余额度")
	require.Len(t, repo.probeCalls, 1, "耗尽账号同样须登记恢复探测")
	require.Equal(t, only.ID, repo.probeCalls[0].accountID)
	require.Equal(t, "noecho", repo.probeCalls[0].mode)
	require.Equal(t, "actual", repo.probeCalls[0].kind)
}

// cursorUnavailableFailoverUpstream 首账号返回 5xx（带「额度不足」文案），
// 其余账号返回成功响应，用于验证 5xx 换号闭环与首账号错误体不回显。
type cursorUnavailableFailoverUpstream struct {
	service.HTTPUpstream
	failedAccountID int64
	status          int
	calls           []int64
}

func (u *cursorUnavailableFailoverUpstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.calls = append(u.calls, accountID)
	if accountID == u.failedAccountID {
		return &http.Response{
			StatusCode: u.status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"用户额度不足, 剩余额度: ＄0.000000"}}`)),
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"chatcmpl-second","object":"chat.completion","created":1,"model":"claude-sonnet-4-5",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"SECOND_ACCOUNT_OK"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)),
	}, nil
}

func TestGatewayHandlerCursorFailoverSwitchesOn5xx(t *testing.T) {
	groupID := int64(9361)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	first := newCursorQuotaTestAccount(9362, groupID, nil)
	second := newCursorQuotaTestAccount(9363, groupID, nil)
	accounts := []*service.Account{first, second}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{first.ID: first, second.ID: second}}
	upstream := &cursorUnavailableFailoverUpstream{failedAccountID: first.ID, status: http.StatusInternalServerError}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newCursorQuotaTestRequest(group, groupID)
	h.Messages(c)

	require.Equal(t, []int64{first.ID, second.ID}, upstream.calls, "首账号 5xx 后必须换到第二账号")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "SECOND_ACCOUNT_OK")
	require.NotContains(t, rec.Body.String(), "额度不足", "客户端不得收到首账号错误体")
	require.NotContains(t, rec.Body.String(), "剩余额度")
	require.Empty(t, repo.probeCalls, "5xx 含额度文案也不得走额度 quota probe")
	selected, ok := c.Get(opsAccountIDKey)
	require.True(t, ok)
	require.Equal(t, second.ID, selected)
}
