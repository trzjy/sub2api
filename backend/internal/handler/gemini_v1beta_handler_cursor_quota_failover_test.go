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

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// KNCY-403-R2：/v1beta 原生出口读到 kncy 上游「额度不足」403 时，
// 必须与 /v1/messages 桥接同型：首账号额度 403 → 换号重试；候选全耗尽 → 429 + 池耗尽文案，
// 且任何终态都不得把 kncy 原文回显给客户端。

const geminiV1BetaCursorQuotaBody = `{"error":{"message":"用户额度不足, 剩余额度: ＄0.000000"}}`

// newGeminiV1BetaCursorQuotaRequest 构造 /v1beta/models/*modelAction 原生请求上下文。
func newGeminiV1BetaCursorQuotaRequest(group *service.Group, groupID int64) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/claude-sonnet-4-5:generateContent", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))
	c.Params = gin.Params{{Key: "modelAction", Value: "/claude-sonnet-4-5:generateContent"}}
	c.Request = req
	apiKey := &service.APIKey{
		ID: 9411, UserID: 9412, GroupID: &groupID, Group: group, Status: service.StatusActive,
		User: &service.User{ID: 9412, Concurrency: 10, Balance: 100},
	}
	c.Set(string(middleware.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: apiKey.UserID, Concurrency: 10})
	return c, rec
}

func TestGeminiV1BetaCursorQuotaFailoverSwitchesToSecondAccount(t *testing.T) {
	groupID := int64(9331)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	quotaKeyID := int64(77) // PlatformCursor + QuotaKeyID>0 → quotaProbeKindForAccount 选 "quota"
	first := newCursorQuotaTestAccount(9332, groupID, &quotaKeyID)
	second := newCursorQuotaTestAccount(9333, groupID, nil)
	accounts := []*service.Account{first, second}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{first.ID: first, second.ID: second}}
	upstream := &cursorQuotaFailoverUpstream{quotaAccountID: first.ID}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newGeminiV1BetaCursorQuotaRequest(group, groupID)
	h.GeminiV1BetaModels(c)

	require.Equal(t, []int64{first.ID, second.ID}, upstream.calls, "首账号额度 403 后必须换到第二账号")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "SECOND_ACCOUNT_OK")
	require.NotContains(t, rec.Body.String(), "额度不足", "客户端不得收到首账号 kncy 错误体")
	require.NotContains(t, rec.Body.String(), "剩余额度")

	require.Len(t, repo.probeCalls, 1, "额度 403 必须走账号级恢复探测登记")
	probe := repo.probeCalls[0]
	require.Equal(t, first.ID, probe.accountID)
	require.Equal(t, "noecho", probe.mode)
	require.Equal(t, "quota", probe.kind)
	require.False(t, probe.due.IsZero())
}

func TestGeminiV1BetaCursorQuotaFailoverExhaustedReturns429(t *testing.T) {
	groupID := int64(9341)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	only := newCursorQuotaTestAccount(9342, groupID, nil)
	accounts := []*service.Account{only}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{only.ID: only}}
	upstream := &cursorQuotaFailoverUpstream{quotaAccountID: only.ID}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newGeminiV1BetaCursorQuotaRequest(group, groupID)
	h.GeminiV1BetaModels(c)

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

// geminiV1BetaCursorNon403Upstream 返回含「额度不足」文案的非 403 上游错误。
type geminiV1BetaCursorNon403Upstream struct {
	service.HTTPUpstream
	status int
	calls  []int64
}

func (u *geminiV1BetaCursorNon403Upstream) Do(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.calls = append(u.calls, accountID)
	return &http.Response{
		StatusCode: u.status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(geminiV1BetaCursorQuotaBody)),
	}, nil
}

func TestGeminiV1BetaCursorQuotaFailoverNon403NotMisclassified(t *testing.T) {
	// 最终标准：500 含「额度不足」属于上游不可用，走 5xx 换号而非额度终态；
	// 旧"原文照常写回"断言已被本标准取代。单账号耗尽时不得回显 kncy 原文、
	// 也不得登记额度 quota probe。
	groupID := int64(9351)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	only := newCursorQuotaTestAccount(9352, groupID, nil)
	accounts := []*service.Account{only}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{only.ID: only}}
	upstream := &geminiV1BetaCursorNon403Upstream{status: http.StatusInternalServerError}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newGeminiV1BetaCursorQuotaRequest(group, groupID)
	h.GeminiV1BetaModels(c)

	require.Equal(t, []int64{only.ID}, upstream.calls)
	require.NotEqual(t, http.StatusOK, rec.Code, "候选耗尽不得回成功")
	require.NotContains(t, rec.Body.String(), "额度不足", "5xx 换号失败不得回显 kncy 原文")
	require.NotContains(t, rec.Body.String(), "剩余额度")
	require.Empty(t, repo.probeCalls, "5xx 含额度文案也不得被当作额度耗尽登记恢复探测")
}

// /v1beta 5xx 换号闭环：首账号 500 后第二账号成功，客户端无首账号错误体。
func TestGeminiV1BetaCursorFailoverSwitchesOn5xx(t *testing.T) {
	groupID := int64(9371)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformGemini, Status: service.StatusActive}
	first := newCursorQuotaTestAccount(9372, groupID, nil)
	second := newCursorQuotaTestAccount(9373, groupID, nil)
	accounts := []*service.Account{first, second}
	repo := &cursorQuotaFailoverRepo{accounts: map[int64]*service.Account{first.ID: first, second.ID: second}}
	upstream := &cursorUnavailableFailoverUpstream{failedAccountID: first.ID, status: http.StatusInternalServerError}
	h, cleanup := newCursorQuotaFailoverHandler(t, group, accounts, repo, upstream, 3)
	defer cleanup()

	c, rec := newGeminiV1BetaCursorQuotaRequest(group, groupID)
	h.GeminiV1BetaModels(c)

	require.Equal(t, []int64{first.ID, second.ID}, upstream.calls, "首账号 5xx 后必须换到第二账号")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "SECOND_ACCOUNT_OK")
	require.NotContains(t, rec.Body.String(), "额度不足", "客户端不得收到首账号错误体")
	require.NotContains(t, rec.Body.String(), "剩余额度")
	require.Empty(t, repo.probeCalls, "5xx 不得走额度 quota probe")
	selected, ok := c.Get(opsAccountIDKey)
	require.True(t, ok)
	require.Equal(t, second.ID, selected)
}
