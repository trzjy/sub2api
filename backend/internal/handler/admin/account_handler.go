// Package admin provides HTTP handlers for administrative operations.
package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/typesafe"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/errgroup"
)

// OAuthHandler handles OAuth-related operations for accounts
type OAuthHandler struct {
	oauthService *service.OAuthService
}

// NewOAuthHandler creates a new OAuth handler
func NewOAuthHandler(oauthService *service.OAuthService) *OAuthHandler {
	return &OAuthHandler{
		oauthService: oauthService,
	}
}

// AccountHandler handles admin account management
type AccountHandler struct {
	claudeResetCredits      claudeResetReader
	adminService            service.AdminService
	oauthService            *service.OAuthService
	openaiOAuthService      *service.OpenAIOAuthService
	geminiOAuthService      *service.GeminiOAuthService
	antigravityOAuthService *service.AntigravityOAuthService
	grokOAuthService        service.GrokOAuthTokenService
	rateLimitService        *service.RateLimitService
	accountUsageService     *service.AccountUsageService
	accountBalanceProbe     *service.AccountBalanceProbeService
	accountTestService      *service.AccountTestService
	concurrencyService      *service.ConcurrencyService
	crsSyncService          *service.CRSSyncService
	sessionLimitCache       service.SessionLimitCache
	rpmCache                service.RPMCache
	tokenCacheInvalidator   service.TokenCacheInvalidator
	grokImportProber        grokImportProber
	upstreamBillingProbe    *service.UpstreamBillingProbeService
	ollamaCloudUsage        *service.OllamaCloudUsageService
	codeBuddyRefresher      codeBuddyAccountRefresher
	cfg                     *config.Config
	opencodeGoUsage         *service.OpenCodeGoUsageService

	// webPlatformAutoLogin 是网页版平台自动登录服务（由并行任务实现并注入）。
	// 以本地接口类型持有，便于在测试中替换为 mock。
	webPlatformAutoLogin   webPlatformAutoLoginService
	webLoginChallengeStore *service.WebLoginChallengeSessionStore
	webLoginCaptchaHelper  service.LocalCaptchaHelper

	// freshnessAlertService 是 D4 状态新鲜度陈旧告警服务（可选注入）；管理端透传账号两维
	// 观测/阈值/告警状态时使用。未注入时告警状态字段缺省为 false。
	freshnessAlertService *service.FreshnessAlertService

	// quotaKeyService 是 Cursor 激活码（quota key）服务（可选注入，C5b）：
	// 账号列表/详情据此回填 quota_key_id / quota_key_label（= code_masked），
	// 列表顶层一次性填充 quota_key_summaries（§4.4）。未注入时两个脱敏字段缺省省略。
	quotaKeyService *service.QuotaKeyService
}

// codeBuddyAccountRefresher 是管理端账号「刷新」动作所需的 CodeBuddy 能力，
// 由 CodeBuddyOAuthHandler 实现。可选注入：未注入时 codebuddy 账号刷新显式报错，
// 而不是继续落到通用 OAuth 刷新链路打到错误上游（活体验收 F10）。
type codeBuddyAccountRefresher interface {
	RefreshAccountCredentials(ctx context.Context, account *service.Account) (map[string]any, error)
}

// SetUpstreamBillingProbeService attaches the optional remote billing probe service.
func (h *AccountHandler) SetUpstreamBillingProbeService(probe *service.UpstreamBillingProbeService) {
	h.upstreamBillingProbe = probe
}

func (h *AccountHandler) SetOllamaCloudUsageService(usage *service.OllamaCloudUsageService) {
	h.ollamaCloudUsage = usage
}

// SetCodeBuddyAccountRefresher attaches the optional CodeBuddy refresher used by the
// account refresh action（与 upstreamBillingProbe / ollamaCloudUsage 同一 setter 模式，
// 避免改动 ProvideAdminHandlers 的参数列表与 wire_gen 手工同步）。
func (h *AccountHandler) SetCodeBuddyAccountRefresher(r codeBuddyAccountRefresher) {
	h.codeBuddyRefresher = r
}

// SetWebPlatformAutoLoginService 注入网页版平台自动登录服务（由并行任务实现）。
// 以 *service.WebPlatformAutoLoginService 注入，因它实现了本包的本地接口
// webPlatformAutoLoginService。
func (h *AccountHandler) SetWebPlatformAutoLoginService(s *service.WebPlatformAutoLoginService) {
	h.webPlatformAutoLogin = s
}

// SetWebLoginCaptchaHelper 注入本地人工挑战 helper；未注入时保持 context_gap 失败关闭。
func (h *AccountHandler) SetWebLoginCaptchaHelper(helper service.LocalCaptchaHelper) {
	h.webLoginCaptchaHelper = helper
}

// SetFreshnessAlertService 注入 D4 状态新鲜度陈旧告警服务（可选；管理端账号观测透传用）。
func (h *AccountHandler) SetFreshnessAlertService(svc *service.FreshnessAlertService) {
	h.freshnessAlertService = svc
}

// SetQuotaKeyService 注入 Cursor 激活码服务（可选；同 SetUpstreamBillingProbeService
// 等 setter 模式）。未注入时列表/详情的 quota_key 脱敏字段保持缺省。
func (h *AccountHandler) SetQuotaKeyService(svc *service.QuotaKeyService) {
	h.quotaKeyService = svc
}

func (h *AccountHandler) SetAccountBalanceProbeService(probe *service.AccountBalanceProbeService) {
	h.accountBalanceProbe = probe
}

func (h *AccountHandler) SetOpenCodeGoUsageService(usage *service.OpenCodeGoUsageService) {
	h.opencodeGoUsage = usage
}

// NewAccountHandler creates a new admin account handler
func NewAccountHandler(
	adminService service.AdminService,
	oauthService *service.OAuthService,
	openaiOAuthService *service.OpenAIOAuthService,
	geminiOAuthService *service.GeminiOAuthService,
	antigravityOAuthService *service.AntigravityOAuthService,
	grokOAuthService service.GrokOAuthTokenService,
	rateLimitService *service.RateLimitService,
	accountUsageService *service.AccountUsageService,
	accountTestService *service.AccountTestService,
	concurrencyService *service.ConcurrencyService,
	crsSyncService *service.CRSSyncService,
	sessionLimitCache service.SessionLimitCache,
	rpmCache service.RPMCache,
	tokenCacheInvalidator service.TokenCacheInvalidator,
) *AccountHandler {
	return &AccountHandler{
		adminService:            adminService,
		oauthService:            oauthService,
		openaiOAuthService:      openaiOAuthService,
		geminiOAuthService:      geminiOAuthService,
		antigravityOAuthService: antigravityOAuthService,
		grokOAuthService:        grokOAuthService,
		rateLimitService:        rateLimitService,
		accountUsageService:     accountUsageService,
		accountTestService:      accountTestService,
		concurrencyService:      concurrencyService,
		crsSyncService:          crsSyncService,
		sessionLimitCache:       sessionLimitCache,
		rpmCache:                rpmCache,
		tokenCacheInvalidator:   tokenCacheInvalidator,
		webLoginChallengeStore:  service.NewWebLoginChallengeSessionStore(),
	}
}

// CreateAccountRequest represents create account request
type CreateAccountRequest struct {
	Name                    string         `json:"name" binding:"required"`
	Notes                   *string        `json:"notes"`
	Platform                string         `json:"platform" binding:"required"`
	Type                    string         `json:"type" binding:"required,oneof=oauth setup-token apikey upstream bedrock service_account"`
	Credentials             map[string]any `json:"credentials" binding:"required"`
	Extra                   map[string]any `json:"extra"`
	ProxyID                 *int64         `json:"proxy_id"`
	Concurrency             int            `json:"concurrency"`
	Priority                int            `json:"priority"`
	RateMultiplier          *float64       `json:"rate_multiplier"`
	LoadFactor              *int           `json:"load_factor"`
	QuotaKeyID              *int64         `json:"quota_key_id,omitempty"` // 归属激活码 ID（v3.4 §4.4：cursor 建号必填，其余平台可省略）
	GroupIDs                []int64        `json:"group_ids"`
	ExpiresAt               *int64         `json:"expires_at"`
	AutoPauseOnExpired      *bool          `json:"auto_pause_on_expired"`
	ProbeEnabled            *bool          `json:"upstream_billing_probe_enabled"`
	ConfirmMixedChannelRisk *bool          `json:"confirm_mixed_channel_risk"` // 用户确认混合渠道风险
}

// UpdateAccountRequest represents update account request
// 使用指针类型来区分"未提供"和"设置为0"
type UpdateAccountRequest struct {
	Name                    string         `json:"name"`
	Notes                   *string        `json:"notes"`
	Type                    string         `json:"type" binding:"omitempty,oneof=oauth setup-token apikey upstream bedrock service_account"`
	Credentials             map[string]any `json:"credentials"`
	Extra                   map[string]any `json:"extra"`
	ProxyID                 *int64         `json:"proxy_id"`
	Concurrency             *int           `json:"concurrency"`
	Priority                *int           `json:"priority"`
	RateMultiplier          *float64       `json:"rate_multiplier"`
	LoadFactor              *int           `json:"load_factor"`
	Status                  string         `json:"status" binding:"omitempty,oneof=active inactive error"`
	GroupIDs                *[]int64       `json:"group_ids"`
	ExpiresAt               *int64         `json:"expires_at"`
	AutoPauseOnExpired      *bool          `json:"auto_pause_on_expired"`
	ProbeEnabled            *bool          `json:"upstream_billing_probe_enabled"`
	RateSyncEnabled         *bool          `json:"upstream_billing_rate_sync_enabled"`
	ConfirmMixedChannelRisk *bool          `json:"confirm_mixed_channel_risk"` // 用户确认混合渠道风险
	// QuotaKeyID 归属激活码 ID（v3.4 §4.4）。用 json.RawMessage 而非 *int64 承载三态：
	// 字段缺失 = 未提供（沿用现有归属）；显式 null = 清空（仅非 cursor 允许）；数值 = 设置。
	// *int64 无法区分"字段缺失"与"显式 null"（两者都解成 nil）。
	QuotaKeyID json.RawMessage `json:"quota_key_id,omitempty"`
}

// parseQuotaKeyIDUpdate 解析更新请求中的 quota_key_id 三态。
//
//   - 字段缺失（raw 为空）→ (nil, false)：未提供，沿用现有归属
//   - 显式 null          → (nil, true)：清空归属
//   - 数值               → (&id, true)：设置为该激活码
func parseQuotaKeyIDUpdate(raw json.RawMessage) (*int64, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	if string(trimmed) == "null" {
		return nil, true, nil
	}
	var id int64
	if err := json.Unmarshal(trimmed, &id); err != nil {
		return nil, true, fmt.Errorf("quota_key_id must be an integer or null")
	}
	return &id, true, nil
}

// BulkUpdateAccountsRequest represents the payload for bulk editing accounts
type BulkUpdateAccountsRequest struct {
	AccountIDs              []int64                   `json:"account_ids"`
	Filters                 *BulkUpdateAccountFilters `json:"filters"`
	Name                    string                    `json:"name"`
	ProxyID                 *int64                    `json:"proxy_id"`
	Concurrency             *int                      `json:"concurrency"`
	Priority                *int                      `json:"priority"`
	RateMultiplier          *float64                  `json:"rate_multiplier"`
	LoadFactor              *int                      `json:"load_factor"`
	Status                  string                    `json:"status" binding:"omitempty,oneof=active inactive error"`
	Schedulable             *bool                     `json:"schedulable"`
	GroupIDs                *[]int64                  `json:"group_ids"`
	Credentials             map[string]any            `json:"credentials"`
	Extra                   map[string]any            `json:"extra"`
	ProbeEnabled            *bool                     `json:"upstream_billing_probe_enabled"`
	ConfirmMixedChannelRisk *bool                     `json:"confirm_mixed_channel_risk"` // 用户确认混合渠道风险
}

type BulkUpdateAccountFilters struct {
	Platform    string `json:"platform"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Group       string `json:"group"`
	Search      string `json:"search"`
	PrivacyMode string `json:"privacy_mode"`
	// QuotaKeyID 归属激活码过滤；空串 = 不过滤。
	QuotaKeyID string `json:"quota_key_id"`
}

// CheckMixedChannelRequest represents check mixed channel risk request
type CheckMixedChannelRequest struct {
	Platform  string  `json:"platform" binding:"required"`
	GroupIDs  []int64 `json:"group_ids"`
	AccountID *int64  `json:"account_id"`
}

// AccountWithConcurrency extends Account with real-time concurrency info
type AccountWithConcurrency struct {
	*dto.Account
	// quotaKeyUsageFields 携带「所属激活码额度」与「供应商账号额度未提供」两维投影
	// （§25.6⑥ / §25.7-B）；与 lite 行结构同名字段、同值（§25.8 lite/full 同值）。
	quotaKeyUsageFields
	simpleMode         bool                         `json:"-"`
	CurrentConcurrency int                          `json:"current_concurrency"`
	SchedulerScore     *AccountSchedulerScore       `json:"scheduler_score,omitempty"`
	SchedulerScores    []AccountSchedulerGroupScore `json:"scheduler_scores,omitempty"`
	// 以下字段仅对 Anthropic OAuth/SetupToken 账号有效，且仅在启用相应功能时返回
	CurrentWindowCost *float64 `json:"current_window_cost,omitempty"` // 当前窗口费用
	ActiveSessions    *int     `json:"active_sessions,omitempty"`     // 当前活跃会话数
	CurrentRPM        *int     `json:"current_rpm,omitempty"`         // 当前分钟 RPM 计数
}

// AccountListItemWithConcurrency is the compact account-list envelope used
// for lite=1. It embeds dto.AccountListItem instead of the full dto.Account,
// so groups/account_groups never appear in the list payload.
type AccountListItemWithConcurrency struct {
	*dto.AccountListItem
	// quotaKeyUsageFields 与 full 行同名字段、同一份批量投影值（§25.8 lite/full 同值）。
	quotaKeyUsageFields
	CurrentConcurrency int                          `json:"current_concurrency"`
	SchedulerScore     *AccountSchedulerScore       `json:"scheduler_score,omitempty"`
	SchedulerScores    []AccountSchedulerGroupScore `json:"scheduler_scores,omitempty"`
	CurrentWindowCost  *float64                     `json:"current_window_cost,omitempty"`
	ActiveSessions     *int                         `json:"active_sessions,omitempty"`
	CurrentRPM         *int                         `json:"current_rpm,omitempty"`
}

type simpleModeGroupReference struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Status   string `json:"status"`
}

type simpleModeAccountGroupReference struct {
	AccountID int64                     `json:"account_id"`
	GroupID   int64                     `json:"group_id"`
	Priority  int                       `json:"priority"`
	CreatedAt time.Time                 `json:"created_at"`
	Group     *simpleModeGroupReference `json:"group,omitempty"`
}

func simpleModeGroupReferenceFromDTO(group *dto.Group) *simpleModeGroupReference {
	if group == nil {
		return nil
	}
	return &simpleModeGroupReference{ID: group.ID, Name: group.Name, Platform: group.Platform, Status: group.Status}
}

func simpleModeCompositeGroupIDs(account *dto.Account) map[int64]struct{} {
	hidden := make(map[int64]struct{})
	if account == nil {
		return hidden
	}
	for _, group := range account.Groups {
		if group != nil && group.Platform == service.PlatformComposite {
			hidden[group.ID] = struct{}{}
		}
	}
	for _, accountGroup := range account.AccountGroups {
		if accountGroup.Group != nil && accountGroup.Group.Platform == service.PlatformComposite {
			hidden[accountGroup.GroupID] = struct{}{}
		}
	}
	return hidden
}

func filterSimpleModeGroupIDs(groupIDs []int64, hidden map[int64]struct{}) []int64 {
	visible := make([]int64, 0, len(groupIDs))
	for _, groupID := range groupIDs {
		if _, ok := hidden[groupID]; !ok {
			visible = append(visible, groupID)
		}
	}
	return visible
}

func simpleModeCompositeServiceGroupIDs(account *service.Account) map[int64]struct{} {
	hidden := make(map[int64]struct{})
	if account == nil {
		return hidden
	}
	for _, group := range account.Groups {
		if group != nil && group.Platform == service.PlatformComposite {
			hidden[group.ID] = struct{}{}
		}
	}
	for _, accountGroup := range account.AccountGroups {
		if accountGroup.Group != nil && accountGroup.Group.Platform == service.PlatformComposite {
			hidden[accountGroup.GroupID] = struct{}{}
		}
	}
	return hidden
}

func (a AccountWithConcurrency) MarshalJSON() ([]byte, error) {
	type alias AccountWithConcurrency
	if !a.simpleMode || a.Account == nil {
		return json.Marshal(alias(a))
	}
	groups := make([]simpleModeGroupReference, 0, len(a.Groups))
	compositeIDs := simpleModeCompositeGroupIDs(a.Account)
	for _, group := range a.Groups {
		if group != nil && group.Platform == service.PlatformComposite {
			continue
		}
		if ref := simpleModeGroupReferenceFromDTO(group); ref != nil {
			groups = append(groups, *ref)
		}
	}
	accountGroups := make([]simpleModeAccountGroupReference, 0, len(a.AccountGroups))
	for _, accountGroup := range a.AccountGroups {
		if accountGroup.Group != nil && accountGroup.Group.Platform == service.PlatformComposite {
			continue
		}
		if _, hidden := compositeIDs[accountGroup.GroupID]; hidden {
			continue
		}
		accountGroups = append(accountGroups, simpleModeAccountGroupReference{
			AccountID: accountGroup.AccountID, GroupID: accountGroup.GroupID,
			CreatedAt: accountGroup.CreatedAt, Group: simpleModeGroupReferenceFromDTO(accountGroup.Group),
		})
	}
	return json.Marshal(struct {
		alias
		GroupIDs      []int64                           `json:"group_ids,omitempty"`
		Groups        []simpleModeGroupReference        `json:"groups"`
		AccountGroups []simpleModeAccountGroupReference `json:"account_groups"`
	}{alias: alias(a), GroupIDs: filterSimpleModeGroupIDs(a.GroupIDs, compositeIDs), Groups: groups, AccountGroups: accountGroups})
}

type AccountSchedulerScore struct {
	BaseScore             float64 `json:"base_score"`
	StickyScore           float64 `json:"sticky_score"`
	StickyScoreInfinity   bool    `json:"sticky_score_infinity"`
	StickyWeightedEnabled bool    `json:"sticky_weighted_enabled"`
}

type AccountSchedulerGroupScore struct {
	GroupID       *int64 `json:"group_id"`
	GroupName     string `json:"group_name,omitempty"`
	GroupPriority *int   `json:"group_priority,omitempty"`
	AccountSchedulerScore
}

const accountListGroupUngroupedQueryValue = "ungrouped"

func (h *AccountHandler) accountResponseFromService(account *service.Account) *dto.Account {
	out := dto.AccountFromService(account)
	if h != nil && h.ollamaCloudUsage != nil && out != nil {
		h.ollamaCloudUsage.EnrichState(out.OllamaCloudUsage)
	}
	return out
}

func (h *AccountHandler) accountListResponseFromService(account *service.Account) *dto.Account {
	out := dto.AccountFromServiceShallow(account)
	if out != nil && account != nil {
		out.Proxy = dto.ProxyFromService(account.Proxy)
	}
	if h != nil && h.ollamaCloudUsage != nil && out != nil {
		h.ollamaCloudUsage.EnrichState(out.OllamaCloudUsage)
	}
	return out
}

func (h *AccountHandler) isSimpleMode() bool {
	return h != nil && h.cfg != nil && h.cfg.RunMode == config.RunModeSimple
}

func (h *AccountHandler) buildAccountResponseWithRuntime(ctx context.Context, account *service.Account) AccountWithConcurrency {
	item := AccountWithConcurrency{
		Account:            h.accountResponseFromService(account),
		simpleMode:         h.isSimpleMode(),
		CurrentConcurrency: 0,
	}
	if account == nil {
		return item
	}

	if h.concurrencyService != nil {
		if counts, err := h.concurrencyService.GetAccountConcurrencyBatch(ctx, []int64{account.ID}); err == nil {
			item.CurrentConcurrency = counts[account.ID]
		}
	}

	if account.IsAnthropicOAuthOrSetupToken() {
		if h.accountUsageService != nil && account.GetWindowCostLimit() > 0 {
			startTime := account.GetCurrentWindowStartTime()
			if stats, err := h.accountUsageService.GetAccountWindowStats(ctx, account.ID, startTime); err == nil && stats != nil {
				cost := stats.StandardCost
				item.CurrentWindowCost = &cost
			}
		}

		if h.sessionLimitCache != nil && account.GetMaxSessions() > 0 {
			idleTimeout := time.Duration(account.GetSessionIdleTimeoutMinutes()) * time.Minute
			idleTimeouts := map[int64]time.Duration{account.ID: idleTimeout}
			if sessions, err := h.sessionLimitCache.GetActiveSessionCountBatch(ctx, []int64{account.ID}, idleTimeouts); err == nil {
				if count, ok := sessions[account.ID]; ok {
					item.ActiveSessions = &count
				}
			}
		}

		if h.rpmCache != nil && account.GetBaseRPM() > 0 {
			if rpm, err := h.rpmCache.GetRPM(ctx, account.ID); err == nil {
				item.CurrentRPM = &rpm
			}
		}
	}

	h.enrichShadowParents(ctx, []AccountWithConcurrency{item})

	return item
}

// scoreOpenAIAccountSchedulerPool 对池内 OpenAI 账号计算调度分数快照。
// loadMap 为共享的账号负载数据（含池内全部账号即可，多余条目无害）；传 nil 时自行批查。
func (h *AccountHandler) scoreOpenAIAccountSchedulerPool(ctx context.Context, accounts []service.Account, loadMap map[int64]*service.AccountLoadInfo) map[int64]AccountSchedulerScore {
	if len(accounts) == 0 {
		return nil
	}

	openAIAccounts := make([]*service.Account, 0, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		if account.Platform != service.PlatformOpenAI {
			continue
		}
		openAIAccounts = append(openAIAccounts, account)
	}
	if len(openAIAccounts) == 0 {
		return nil
	}

	if loadMap == nil {
		loadMap = h.fetchOpenAIAccountLoadMap(ctx, openAIAccounts)
	}

	var scores map[int64]service.OpenAIAccountSchedulerScoreSnapshot
	if h.rateLimitService != nil {
		scores = h.rateLimitService.BuildOpenAIAccountSchedulerScoreSnapshot(ctx, openAIAccounts, loadMap)
	} else {
		scores = service.BuildOpenAIAccountSchedulerScoreSnapshot(openAIAccounts, loadMap)
	}
	result := make(map[int64]AccountSchedulerScore, len(scores))
	for accountID, score := range scores {
		result[accountID] = AccountSchedulerScore{
			BaseScore:             score.BaseScore,
			StickyScore:           score.StickyScore,
			StickyScoreInfinity:   score.StickyScoreInfinity,
			StickyWeightedEnabled: score.StickyWeightedEnabled,
		}
	}
	return result
}

// fetchOpenAIAccountLoadMap 一次性批查给定 OpenAI 账号的负载数据；
// 失败时记录日志并返回空表（分数按零负载计算，属可接受降级）。
func (h *AccountHandler) fetchOpenAIAccountLoadMap(ctx context.Context, openAIAccounts []*service.Account) map[int64]*service.AccountLoadInfo {
	loadMap := map[int64]*service.AccountLoadInfo{}
	if h.concurrencyService == nil || len(openAIAccounts) == 0 {
		return loadMap
	}
	seen := make(map[int64]struct{}, len(openAIAccounts))
	loadReq := make([]service.AccountWithConcurrency, 0, len(openAIAccounts))
	for _, account := range openAIAccounts {
		if account == nil {
			continue
		}
		if _, ok := seen[account.ID]; ok {
			continue
		}
		seen[account.ID] = struct{}{}
		loadReq = append(loadReq, service.AccountWithConcurrency{
			ID:             account.ID,
			MaxConcurrency: account.EffectiveLoadFactor(),
		})
	}
	if batchLoad, err := h.concurrencyService.GetAccountsLoadBatch(ctx, loadReq); err != nil {
		slog.Warn("openai_scheduler_score_load_batch_failed", "error", err)
	} else if batchLoad != nil {
		loadMap = batchLoad
	}
	return loadMap
}

func (h *AccountHandler) buildOpenAIAccountSchedulerScores(
	ctx context.Context,
	accounts []service.Account,
	filterPool []service.Account,
) (map[int64]*AccountSchedulerScore, map[int64][]AccountSchedulerGroupScore) {
	if len(accounts) == 0 {
		return nil, nil
	}
	if len(filterPool) == 0 {
		filterPool = accounts
	}

	pageOpenAIAccountIDs := make(map[int64]struct{})
	groupIDs := make(map[int64]struct{})
	for i := range accounts {
		account := &accounts[i]
		if account.Platform != service.PlatformOpenAI {
			continue
		}
		pageOpenAIAccountIDs[account.ID] = struct{}{}
		if len(account.AccountGroups) == 0 && len(account.GroupIDs) == 0 {
			continue
		}
		for _, accountGroup := range account.AccountGroups {
			if accountGroup.GroupID > 0 {
				groupIDs[accountGroup.GroupID] = struct{}{}
			}
		}
		for _, groupID := range account.GroupIDs {
			if groupID > 0 {
				groupIDs[groupID] = struct{}{}
			}
		}
	}
	if len(pageOpenAIAccountIDs) == 0 {
		return nil, nil
	}

	// 先取各分组池，再对"过滤池 ∪ 分组池"的账号并集做一次负载批查，
	// 避免每个池各查一次 Redis 的 N+1。
	groupIDList := make([]int64, 0, len(groupIDs))
	for groupID := range groupIDs {
		groupIDList = append(groupIDList, groupID)
	}
	sort.Slice(groupIDList, func(i, j int) bool { return groupIDList[i] < groupIDList[j] })

	groupPools := make(map[int64][]service.Account, len(groupIDList))
	if h.adminService != nil {
		for _, groupID := range groupIDList {
			gid := groupID
			pool, err := h.adminService.ListOpenAISchedulableAccountsForSchedulerScore(ctx, &gid)
			if err != nil {
				slog.Warn("openai_scheduler_group_score_pool_failed", "group_id", gid, "error", err)
				continue
			}
			groupPools[gid] = pool
		}
	}

	loadUnion := make([]*service.Account, 0, len(filterPool))
	collectOpenAIAccounts := func(pool []service.Account) {
		for i := range pool {
			if pool[i].Platform == service.PlatformOpenAI {
				loadUnion = append(loadUnion, &pool[i])
			}
		}
	}
	collectOpenAIAccounts(filterPool)
	for _, pool := range groupPools {
		collectOpenAIAccounts(pool)
	}
	loadMap := h.fetchOpenAIAccountLoadMap(ctx, loadUnion)

	baseScores := make(map[int64]*AccountSchedulerScore)
	for accountID, score := range h.scoreOpenAIAccountSchedulerPool(ctx, filterPool, loadMap) {
		copiedScore := score
		baseScores[accountID] = &copiedScore
	}

	groupScoresByAccount := make(map[int64][]AccountSchedulerGroupScore)
	scoreGroupPool := func(groupID *int64, groupNameByID map[int64]string, groupPriorityByAccount map[int64]int, pool []service.Account) {
		if len(pool) == 0 {
			return
		}
		scores := h.scoreOpenAIAccountSchedulerPool(ctx, pool, loadMap)
		for accountID, schedulerScore := range scores {
			if _, ok := pageOpenAIAccountIDs[accountID]; !ok {
				continue
			}
			groupScore := AccountSchedulerGroupScore{
				GroupID:               groupID,
				AccountSchedulerScore: schedulerScore,
			}
			if groupID != nil {
				groupScore.GroupName = groupNameByID[*groupID]
				if priority, ok := groupPriorityByAccount[accountID]; ok {
					groupScore.GroupPriority = &priority
				}
			}
			groupScoresByAccount[accountID] = append(groupScoresByAccount[accountID], groupScore)
		}
	}

	for _, groupID := range groupIDList {
		gid := groupID
		pool, ok := groupPools[gid]
		if !ok {
			continue
		}
		groupNameByID := make(map[int64]string)
		groupPriorityByAccount := make(map[int64]int)
		for i := range pool {
			account := &pool[i]
			for _, accountGroup := range account.AccountGroups {
				if accountGroup.GroupID != gid {
					continue
				}
				if accountGroup.Group != nil {
					groupNameByID[gid] = accountGroup.Group.Name
				}
			}
		}
		scoreGroupPool(&gid, groupNameByID, groupPriorityByAccount, pool)
	}

	for accountID := range groupScoresByAccount {
		sort.SliceStable(groupScoresByAccount[accountID], func(i, j int) bool {
			left := groupScoresByAccount[accountID][i]
			right := groupScoresByAccount[accountID][j]
			return *left.GroupID < *right.GroupID
		})
	}
	return baseScores, groupScoresByAccount
}

func (h *AccountHandler) listAccountSchedulerScoreFilterPool(
	ctx context.Context,
	platform, accountType, status, search string,
	groupID int64,
	privacyMode string,
) []service.Account {
	if h.adminService == nil || (platform != "" && platform != service.PlatformOpenAI) {
		return nil
	}
	// 池只用于 OpenAI 分数计算（非 OpenAI 账号会在打分时被丢弃），
	// 无论列表页平台过滤为何，查询一律限定 openai，避免无过滤时全表扫描。
	accounts, err := h.adminService.ListAccountsForSchedulerScoreFilter(ctx, service.PlatformOpenAI, accountType, status, search, groupID, privacyMode)
	if err != nil {
		slog.Warn("openai_scheduler_filter_score_pool_failed", "error", err)
		return nil
	}
	return accounts
}

// loadQuotaKeySummaries 一次性取出本页涉及的激活码汇总：id → 脱敏 summary + 额度快照投影。
//
// 只在存在任意 quota_key_id 时才查询，且无论本页多少账号都只调用一次
// QuotaKeyService.ListWithUsageProjections（常量次查询，杜绝 N+1；不逐行网络查询、
// 不复制整份 key 聚合——方案 §25.6 消费闭包⑥）。查询失败按降级处理：
// 仅缺失这两个展示字段，不影响账号列表主数据（§4.4 展示层增强，非主链路）。
func (h *AccountHandler) loadQuotaKeySummaries(ctx context.Context, quotaKeyIDs []int64) map[int64]quotaKeySummaryView {
	if h == nil || h.quotaKeyService == nil || len(quotaKeyIDs) == 0 {
		return nil
	}
	wanted := make(map[int64]struct{}, len(quotaKeyIDs))
	for _, id := range quotaKeyIDs {
		wanted[id] = struct{}{}
	}
	statuses, err := h.quotaKeyService.ListWithUsageProjections(ctx)
	if err != nil {
		slog.Warn("admin_account_quota_key_summaries_failed", "error", err)
		return nil
	}
	out := make(map[int64]quotaKeySummaryView, len(statuses))
	for _, st := range statuses {
		if st == nil {
			continue
		}
		if _, ok := wanted[st.ID]; !ok {
			continue
		}
		out[st.ID] = quotaKeySummaryView{
			// 与 quota key 列表/详情/probe 同一份投影值（§25.8 lite/full 同值）：
			// 字段投影唯一实现在 maskedQuotaKey，此处不得再复制字段子集。
			QuotaKey: maskedQuotaKey(st),
			Usage:    st.Usage,
		}
	}
	return out
}

// applyQuotaKeyLabel 回填单个账号 DTO 的 quota_key_id / quota_key_label（F7：
// 账号项只带两个脱敏标量，绝不内嵌 QuotaKey 聚合对象）。
func applyQuotaKeyLabel(acc *dto.Account, quotaKeyID *int64, summaries map[int64]quotaKeySummaryView) {
	if acc == nil || quotaKeyID == nil {
		return
	}
	summary, ok := summaries[*quotaKeyID]
	if !ok {
		return
	}
	acc.QuotaKeyID = quotaKeyID
	label := summary.CodeMasked
	acc.QuotaKeyLabel = &label
}

// quotaKeyUsageFields 是账号行上的额度展示投影（§25.6⑥ / §25.7-B）。
//
// 两层额度在账号页必须分开表达：
//   - QuotaKeyUsage：**所属激活码额度**（供应商按激活码合并的额度，带 scope/label 标签），
//     值来自上面那次批量 summary，不逐行查询；
//   - VendorAccountQuota：供应商**账号级**真实余额未提供（provided 恒 false + 注明），
//     明确不出现余额数值或百分比，也不拿激活码剩余冒充账号余额。
//
// 账号自身维度仍走既有 usage/quota_dimensions 通路（本站真实已结算用量），本结构不改写它。
type quotaKeyUsageFields struct {
	QuotaKeyUsage      *service.QuotaKeyUsageProjection `json:"quota_key_usage,omitempty"`
	VendorAccountQuota *vendorAccountQuotaView          `json:"vendor_account_quota,omitempty"`
}

// vendorAccountQuotaView 是 §25.7-B 展示口径的类型化表达：只有"未提供"这一事实，
// 刻意没有任何余额/百分比字段——缺失不是 0，接口层面就不给伪造留位置。
type vendorAccountQuotaView struct {
	Provided bool   `json:"provided"`
	Note     string `json:"note"`
}

// applyQuotaKeyUsageFields 按批量 summary 投影把额度字段写入账号行。
//
// 无归属激活码（非 Cursor 账号）时不写任何字段：其它厂商/账号自身快照的展示不受影响。
// 有归属但服务层取不到该 summary（降级/失败）时只写"供应商账号额度未提供"注明，
// 绝不补 0 或百分比。
func applyQuotaKeyUsageFields(target *quotaKeyUsageFields, quotaKeyID *int64, summaries map[int64]quotaKeySummaryView) {
	if target == nil || quotaKeyID == nil {
		return
	}
	target.VendorAccountQuota = &vendorAccountQuotaView{
		Provided: false,
		Note:     service.VendorAccountQuotaUnavailableNote,
	}
	if summary, ok := summaries[*quotaKeyID]; ok && summary.Usage != nil {
		target.QuotaKeyUsage = summary.Usage
	}
}

// quotaKeySummariesOrdered 按给定的激活码 ID 顺序输出汇总（稳定顺序：便于 ETag 与快照对比）。
func quotaKeySummariesOrdered(quotaKeyIDs []int64, summaries map[int64]quotaKeySummaryView) []quotaKeySummaryView {
	out := make([]quotaKeySummaryView, 0, len(quotaKeyIDs))
	for _, id := range quotaKeyIDs {
		if summary, ok := summaries[id]; ok {
			out = append(out, summary)
		}
	}
	return out
}

// collectQuotaKeyIDs 汇总本页账号涉及的激活码 ID（去重）。
func collectQuotaKeyIDs(accounts []service.Account) []int64 {
	seen := make(map[int64]struct{})
	ids := make([]int64, 0, len(accounts))
	for i := range accounts {
		id := accounts[i].QuotaKeyID
		if id == nil {
			continue
		}
		if _, dup := seen[*id]; dup {
			continue
		}
		seen[*id] = struct{}{}
		ids = append(ids, *id)
	}
	return ids
}

// List handles listing all accounts with pagination
// GET /api/v1/admin/accounts
func (h *AccountHandler) List(c *gin.Context) {
	page, pageSize := response.ParsePagination(c)
	platform := c.Query("platform")
	accountType := c.Query("type")
	status := c.Query("status")
	search := c.Query("search")
	privacyMode := strings.TrimSpace(c.Query("privacy_mode"))
	sortBy := c.DefaultQuery("sort_by", "name")
	sortOrder := c.DefaultQuery("sort_order", "asc")
	// 标准化和验证 search 参数
	search = strings.TrimSpace(search)
	if len(search) > 100 {
		search = search[:100]
	}
	lite := parseBoolQueryWithDefault(c.Query("lite"), false)
	// 调度分需要跨候选池批量打分并读取负载，默认列表不计算；只有前端列可见时才显式开启。
	includeSchedulerScore := parseBoolQueryWithDefault(c.Query("include_scheduler_score"), false)

	var groupID int64
	if groupIDStr := c.Query("group"); groupIDStr != "" {
		if groupIDStr == accountListGroupUngroupedQueryValue {
			groupID = service.AccountListGroupUngrouped
		} else {
			parsedGroupID, parseErr := strconv.ParseInt(groupIDStr, 10, 64)
			if parseErr != nil {
				response.ErrorFrom(c, infraerrors.BadRequest("INVALID_GROUP_FILTER", "invalid group filter"))
				return
			}
			if parsedGroupID < 0 {
				response.ErrorFrom(c, infraerrors.BadRequest("INVALID_GROUP_FILTER", "invalid group filter"))
				return
			}
			groupID = parsedGroupID
		}
	}

	// quota_key_id：归属激活码过滤（深链 ?quota_key_id=N）。
	// 仅接受正整数；缺省/空串 = 不过滤；非法值直接 400（与 group 过滤同口径），
	// 避免把"过滤条件拼错"静默降级成"不过滤"而让用户误判数据范围。
	var quotaKeyID int64
	if quotaKeyIDStr := strings.TrimSpace(c.Query("quota_key_id")); quotaKeyIDStr != "" {
		parsedQuotaKeyID, parseErr := strconv.ParseInt(quotaKeyIDStr, 10, 64)
		if parseErr != nil || parsedQuotaKeyID <= 0 {
			response.ErrorFrom(c, infraerrors.BadRequest("INVALID_QUOTA_KEY_FILTER", "invalid quota key filter"))
			return
		}
		quotaKeyID = parsedQuotaKeyID
	}

	accounts, total, err := h.adminService.ListAccounts(c.Request.Context(), page, pageSize, platform, accountType, status, search, groupID, privacyMode, sortBy, sortOrder, quotaKeyID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if len(accounts) > 0 {
		accountPointers := make([]*service.Account, len(accounts))
		for index := range accounts {
			accountPointers[index] = &accounts[index]
		}
		if h.ollamaCloudUsage != nil {
			if err := h.ollamaCloudUsage.ResolveAccounts(c.Request.Context(), accountPointers); err != nil {
				response.ErrorFrom(c, err)
				return
			}
		}
		if h.opencodeGoUsage != nil {
			if err := h.opencodeGoUsage.ResolveOpenCodeGoUsageAccounts(c.Request.Context(), accountPointers); err != nil {
				response.ErrorFrom(c, err)
				return
			}
		}
	}

	// §4.4：本页涉及的激活码一次性取全（常量次查询），供账号项 label 与顶层
	// quota_key_summaries 复用，杜绝逐账号回填导致的 N+1。
	quotaKeyIDs := collectQuotaKeyIDs(accounts)
	quotaKeysByID := h.loadQuotaKeySummaries(c.Request.Context(), quotaKeyIDs)
	quotaKeySummaries := quotaKeySummariesOrdered(quotaKeyIDs, quotaKeysByID)

	// Get current concurrency counts for all accounts
	accountIDs := make([]int64, len(accounts))
	for i, acc := range accounts {
		accountIDs[i] = acc.ID
	}

	concurrencyCounts := make(map[int64]int)
	var windowCosts map[int64]float64
	var activeSessions map[int64]int
	var rpmCounts map[int64]int
	// 双重门控：用户要看该列，且当前页确实有 OpenAI 账号，才进入昂贵的候选池打分路径。
	var schedulerScores map[int64]*AccountSchedulerScore
	var schedulerGroupScores map[int64][]AccountSchedulerGroupScore
	pageHasOpenAIAccounts := false
	for i := range accounts {
		if accounts[i].Platform == service.PlatformOpenAI {
			pageHasOpenAIAccounts = true
			break
		}
	}
	if includeSchedulerScore && pageHasOpenAIAccounts {
		schedulerFilterPool := h.listAccountSchedulerScoreFilterPool(c.Request.Context(), platform, accountType, status, search, groupID, privacyMode)
		schedulerScores, schedulerGroupScores = h.buildOpenAIAccountSchedulerScores(c.Request.Context(), accounts, schedulerFilterPool)
	}

	// 始终获取并发数（Redis ZCARD，极低开销）
	if h.concurrencyService != nil {
		if cc, ccErr := h.concurrencyService.GetAccountConcurrencyBatch(c.Request.Context(), accountIDs); ccErr == nil && cc != nil {
			concurrencyCounts = cc
		}
	}

	// 识别需要查询窗口费用、会话数和 RPM 的账号（Anthropic OAuth/SetupToken 且启用了相应功能）
	windowCostAccountIDs := make([]int64, 0)
	sessionLimitAccountIDs := make([]int64, 0)
	rpmAccountIDs := make([]int64, 0)
	sessionIdleTimeouts := make(map[int64]time.Duration) // 各账号的会话空闲超时配置
	for i := range accounts {
		acc := &accounts[i]
		if acc.IsAnthropicOAuthOrSetupToken() {
			if acc.GetWindowCostLimit() > 0 {
				windowCostAccountIDs = append(windowCostAccountIDs, acc.ID)
			}
			if acc.GetMaxSessions() > 0 {
				sessionLimitAccountIDs = append(sessionLimitAccountIDs, acc.ID)
				sessionIdleTimeouts[acc.ID] = time.Duration(acc.GetSessionIdleTimeoutMinutes()) * time.Minute
			}
			if acc.GetBaseRPM() > 0 {
				rpmAccountIDs = append(rpmAccountIDs, acc.ID)
			}
		}
	}

	// 始终获取 RPM 计数（Redis GET，极低开销）
	if len(rpmAccountIDs) > 0 && h.rpmCache != nil {
		rpmCounts, _ = h.rpmCache.GetRPMBatch(c.Request.Context(), rpmAccountIDs)
		if rpmCounts == nil {
			rpmCounts = make(map[int64]int)
		}
	}

	// 始终获取活跃会话数（Redis ZCARD，低开销）
	if len(sessionLimitAccountIDs) > 0 && h.sessionLimitCache != nil {
		activeSessions, _ = h.sessionLimitCache.GetActiveSessionCountBatch(c.Request.Context(), sessionLimitAccountIDs, sessionIdleTimeouts)
		if activeSessions == nil {
			activeSessions = make(map[int64]int)
		}
	}

	// 始终获取窗口费用（PostgreSQL 聚合查询）
	if len(windowCostAccountIDs) > 0 {
		windowCosts = make(map[int64]float64)
		var mu sync.Mutex
		g, gctx := errgroup.WithContext(c.Request.Context())
		g.SetLimit(10) // 限制并发数

		for i := range accounts {
			acc := &accounts[i]
			if !acc.IsAnthropicOAuthOrSetupToken() || acc.GetWindowCostLimit() <= 0 {
				continue
			}
			accCopy := acc // 闭包捕获
			g.Go(func() error {
				// 使用统一的窗口开始时间计算逻辑（考虑窗口过期情况）
				startTime := accCopy.GetCurrentWindowStartTime()
				stats, err := h.accountUsageService.GetAccountWindowStats(gctx, accCopy.ID, startTime)
				if err == nil && stats != nil {
					mu.Lock()
					windowCosts[accCopy.ID] = stats.StandardCost // 使用标准费用
					mu.Unlock()
				}
				return nil // 不返回错误，允许部分失败
			})
		}
		_ = g.Wait()
	}

	// Build response with concurrency info
	result := make([]AccountWithConcurrency, len(accounts))
	for i := range accounts {
		acc := &accounts[i]
		accountResponse := h.accountResponseFromService(acc)
		if lite {
			accountResponse = h.accountListResponseFromService(acc)
			if h.isSimpleMode() {
				accountResponse.GroupIDs = filterSimpleModeGroupIDs(accountResponse.GroupIDs, simpleModeCompositeServiceGroupIDs(acc))
			}
		}
		// 回填脱敏标量 quota_key_id / quota_key_label（F7：不内嵌 QuotaKey 聚合）。
		applyQuotaKeyLabel(accountResponse, acc.QuotaKeyID, quotaKeysByID)
		// 同一批 summary 投影额度两维（所属激活码额度 + 供应商账号额度未提供），
		// 每行只查内存 map，绝不逐行查询/复制整份 key 聚合（§25.6⑥）。
		var usageFields quotaKeyUsageFields
		applyQuotaKeyUsageFields(&usageFields, acc.QuotaKeyID, quotaKeysByID)
		item := AccountWithConcurrency{
			Account:             accountResponse,
			quotaKeyUsageFields: usageFields,
			simpleMode:          h.isSimpleMode(),
			CurrentConcurrency:  concurrencyCounts[acc.ID],
			SchedulerScore:      schedulerScores[acc.ID],
			SchedulerScores:     schedulerGroupScores[acc.ID],
		}

		// 添加窗口费用（仅当启用时）
		if windowCosts != nil {
			if cost, ok := windowCosts[acc.ID]; ok {
				item.CurrentWindowCost = &cost
			}
		}

		// 添加活跃会话数（仅当启用时）
		if activeSessions != nil {
			if count, ok := activeSessions[acc.ID]; ok {
				item.ActiveSessions = &count
			}
		}

		// 添加 RPM 计数（仅当启用时）
		if rpmCounts != nil {
			if rpm, ok := rpmCounts[acc.ID]; ok {
				item.CurrentRPM = &rpm
			}
		}

		result[i] = item
	}

	h.enrichShadowParents(c.Request.Context(), result)

	if lite {
		compact := make([]AccountListItemWithConcurrency, len(result))
		for i := range result {
			item := result[i]
			compact[i] = AccountListItemWithConcurrency{
				AccountListItem:     dto.AccountListItemFromAccount(item.Account),
				quotaKeyUsageFields: item.quotaKeyUsageFields,
				CurrentConcurrency:  item.CurrentConcurrency,
				SchedulerScore:      item.SchedulerScore,
				SchedulerScores:     item.SchedulerScores,
				CurrentWindowCost:   item.CurrentWindowCost,
				ActiveSessions:      item.ActiveSessions,
				CurrentRPM:          item.CurrentRPM,
			}
		}
		etag := buildAccountsListETag(compact, total, page, pageSize, platform, accountType, status, search, true)
		if etag != "" {
			c.Header("ETag", etag)
			c.Header("Vary", "If-None-Match")
			if ifNoneMatchMatched(c.GetHeader("If-None-Match"), etag) {
				c.Status(http.StatusNotModified)
				return
			}
		}
		// 顶层附带 quota_key_summaries（无 cursor 账号时 omitempty，形态与既有一致）。
		respondQuotaKeySummaries(c, compact, total, page, pageSize, quotaKeySummaries)
		return
	}

	etag := buildAccountsListETag(result, total, page, pageSize, platform, accountType, status, search, false)
	if etag != "" {
		c.Header("ETag", etag)
		c.Header("Vary", "If-None-Match")
		if ifNoneMatchMatched(c.GetHeader("If-None-Match"), etag) {
			c.Status(http.StatusNotModified)
			return
		}
	}

	// 顶层附带 quota_key_summaries（无 cursor 账号时 omitempty，形态与既有一致）。
	respondQuotaKeySummaries(c, result, total, page, pageSize, quotaKeySummaries)
}

func buildAccountsListETag[T any](
	items []T,
	total int64,
	page, pageSize int,
	platform, accountType, status, search string,
	lite bool,
) string {
	payload := struct {
		Total       int64  `json:"total"`
		Page        int    `json:"page"`
		PageSize    int    `json:"page_size"`
		Platform    string `json:"platform"`
		AccountType string `json:"type"`
		Status      string `json:"status"`
		Search      string `json:"search"`
		Lite        bool   `json:"lite"`
		Items       []T    `json:"items"`
	}{
		Total:       total,
		Page:        page,
		PageSize:    pageSize,
		Platform:    platform,
		AccountType: accountType,
		Status:      status,
		Search:      search,
		Lite:        lite,
		Items:       items,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "\"" + hex.EncodeToString(sum[:]) + "\""
}

func ifNoneMatchMatched(ifNoneMatch, etag string) bool {
	if etag == "" || ifNoneMatch == "" {
		return false
	}
	for _, token := range strings.Split(ifNoneMatch, ",") {
		candidate := strings.TrimSpace(token)
		if candidate == "*" {
			return true
		}
		if candidate == etag {
			return true
		}
		if strings.HasPrefix(candidate, "W/") && strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

// GetByID handles getting an account by ID
// GET /api/v1/admin/accounts/:id
func (h *AccountHandler) GetByID(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if h.ollamaCloudUsage != nil {
		if err := h.ollamaCloudUsage.ResolveAccounts(c.Request.Context(), []*service.Account{account}); err != nil {
			response.ErrorFrom(c, err)
			return
		}
	}
	if h.opencodeGoUsage != nil {
		if err := h.opencodeGoUsage.ResolveOpenCodeGoUsageAccounts(c.Request.Context(), []*service.Account{account}); err != nil {
			response.ErrorFrom(c, err)
			return
		}
	}

	accountResponse := h.buildAccountResponseWithRuntime(c.Request.Context(), account)
	// §4.4：详情项同样回填 quota_key_id / quota_key_label（脱敏标量，F7），
	// 并按同一批量 summary 投影额度两维（与列表 lite/full 同值）。
	if qkID := account.QuotaKeyID; qkID != nil {
		summaries := h.loadQuotaKeySummaries(c.Request.Context(), []int64{*qkID})
		applyQuotaKeyLabel(accountResponse.Account, qkID, summaries)
		applyQuotaKeyUsageFields(&accountResponse.quotaKeyUsageFields, qkID, summaries)
	}
	response.Success(c, accountResponse)
}

// CheckMixedChannel handles checking mixed channel risk for account-group binding.
// POST /api/v1/admin/accounts/check-mixed-channel
func (h *AccountHandler) CheckMixedChannel(c *gin.Context) {
	var req CheckMixedChannelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	if len(req.GroupIDs) == 0 {
		response.Success(c, gin.H{"has_risk": false})
		return
	}

	accountID := int64(0)
	if req.AccountID != nil {
		accountID = *req.AccountID
	}

	err := h.adminService.CheckMixedChannelRisk(c.Request.Context(), accountID, req.Platform, req.GroupIDs)
	if err != nil {
		var mixedErr *service.MixedChannelError
		if errors.As(err, &mixedErr) {
			response.Success(c, gin.H{
				"has_risk": true,
				"error":    "mixed_channel_warning",
				"message":  mixedErr.Error(),
				"details": gin.H{
					"group_id":         mixedErr.GroupID,
					"group_name":       mixedErr.GroupName,
					"current_platform": mixedErr.CurrentPlatform,
					"other_platform":   mixedErr.OtherPlatform,
				},
			})
			return
		}

		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{"has_risk": false})
}

// Create handles creating a new account
// POST /api/v1/admin/accounts
func (h *AccountHandler) Create(c *gin.Context) {
	var req CreateAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if err := service.ValidateOpenAILongContextBillingExtra(req.Platform, req.Extra); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if req.RateMultiplier != nil && *req.RateMultiplier < 0 {
		response.BadRequest(c, "rate_multiplier must be >= 0")
		return
	}
	// base_rpm 输入校验：负值归零，超过 10000 截断
	sanitizeExtraBaseRPM(req.Extra)
	if err := service.ValidateUpstreamRequestIDHeaderExtra(req.Extra); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 确定是否跳过混合渠道检查
	skipCheck := req.ConfirmMixedChannelRisk != nil && *req.ConfirmMixedChannelRisk

	// 捕获闭包内创建的账号引用，用于创建成功后触发异步探测。
	// 幂等重放时闭包不会执行 → createdAccount 为 nil → 不重复调度。
	var createdAccount *service.Account

	result, err := executeAdminIdempotent(c, "admin.accounts.create", req, service.DefaultWriteIdempotencyTTL(), func(ctx context.Context) (any, error) {
		// 登录会话去重（纵深防御，web-platform-account-pool-auto-login-plan.md §0）：
		// ValidateWebCredentials 预校验端点之外的创建路径（CreateAccountModal 主表单
		// 直接粘贴、直连 API 调用）同样不得复用既有账号登录态伪装成新账号。
		// 此检查必须位于幂等执行闭包内：相同 Idempotency-Key 重试已成功的建号请求
		// 走 coordinator 重放路径（不执行闭包），直接重放第一次成功响应；若检查位于
		// 闭包之外，重放请求会被去重误判 409 而非重放。命中即 409 且不落库。
		if service.IsWebLoginPlatform(req.Platform) {
			if mode, _ := req.Credentials["access_mode"].(string); strings.TrimSpace(mode) == service.AccountAccessModeWeb {
				existing, dupErr := h.duplicateWebCredentialAccount(ctx, req.Platform, req.Credentials, 0)
				if dupErr != nil {
					return nil, dupErr
				}
				if existing != "" {
					return nil, &webCredentialDuplicateError{existing: existing}
				}
			}
		}
		account, execErr := h.adminService.CreateAccount(ctx, &service.CreateAccountInput{
			Name:                  req.Name,
			Notes:                 req.Notes,
			Platform:              req.Platform,
			Type:                  req.Type,
			Credentials:           req.Credentials,
			Extra:                 req.Extra,
			ProxyID:               req.ProxyID,
			Concurrency:           req.Concurrency,
			Priority:              req.Priority,
			RateMultiplier:        req.RateMultiplier,
			LoadFactor:            req.LoadFactor,
			QuotaKeyID:            req.QuotaKeyID,
			GroupIDs:              req.GroupIDs,
			ExpiresAt:             req.ExpiresAt,
			AutoPauseOnExpired:    req.AutoPauseOnExpired,
			ProbeEnabled:          req.ProbeEnabled,
			SkipMixedChannelCheck: skipCheck,
		})
		if execErr != nil {
			return nil, execErr
		}
		createdAccount = account
		// Antigravity OAuth: 新账号直接设置隐私
		h.adminService.ForceAntigravityPrivacy(ctx, account)
		// OpenAI OAuth: 新账号直接设置隐私
		h.adminService.ForceOpenAIPrivacy(ctx, account)
		return h.buildAccountResponseWithRuntime(ctx, account), nil
	})
	if err != nil {
		// 幂等闭包内登录会话去重命中：映射回 409 + reason=web_credential_duplicate
		//（闭包错误经 coordinator 透传，状态码语义在 handler 层还原）。
		var dupErr *webCredentialDuplicateError
		if errors.As(err, &dupErr) {
			respondWebCredentialDuplicate(c, dupErr.existing)
			return
		}

		// 检查是否为混合渠道错误
		var mixedErr *service.MixedChannelError
		if errors.As(err, &mixedErr) {
			// 创建接口仅返回最小必要字段，详细信息由专门检查接口提供
			c.JSON(409, gin.H{
				"error":   "mixed_channel_warning",
				"message": mixedErr.Error(),
			})
			return
		}

		if retryAfter := service.RetryAfterSecondsFromError(err); retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		response.ErrorFrom(c, err)
		return
	}

	if result != nil && result.Replayed {
		c.Header("X-Idempotency-Replayed", "true")
	}
	// OpenAI APIKey 账号创建后异步探测上游 /v1/responses 能力。
	// 探测失败不影响账号创建响应。
	h.scheduleOpenAIResponsesProbe(createdAccount)
	h.scheduleGrokImportProbe(createdAccount)
	response.Success(c, result.Data)
}

// Duplicate handles creating an independent account from an existing account's configuration.
// POST /api/v1/admin/accounts/:id/duplicate
func (h *AccountHandler) Duplicate(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	actorScope := adminActorScope(c)

	// 登录会话去重：web 平台（IsWebLoginPlatform + access_mode=web）账号持有
	// 唯一的网页登录会话，复制产生的是共享同一登录态的第二账号而非新账号，
	// 显式 409 拒绝（web-platform-account-pool-auto-login-plan.md §0）。
	// 账号不存在/查询失败时不拦截，交由 DuplicateAccount 返回规范错误。
	if srcAccount, getErr := h.adminService.GetAccount(c.Request.Context(), accountID); getErr == nil && srcAccount != nil &&
		service.IsWebLoginPlatform(srcAccount.Platform) && srcAccount.Type == service.AccountTypeAPIKey {
		if mode, _ := srcAccount.Credentials["access_mode"].(string); strings.TrimSpace(mode) == service.AccountAccessModeWeb {
			respondWebCredentialDuplicate(c, srcAccount.Name)
			return
		}
	}

	result, err := executeAdminIdempotent(
		c,
		"admin.accounts.duplicate",
		struct {
			AccountID int64 `json:"account_id"`
		}{AccountID: accountID},
		service.DefaultWriteIdempotencyTTL(),
		func(ctx context.Context) (any, error) {
			account, execErr := h.adminService.DuplicateAccount(ctx, accountID, actorScope, c.GetHeader("Idempotency-Key"))
			if execErr != nil {
				return nil, execErr
			}
			return h.buildAccountResponseWithRuntime(ctx, account), nil
		},
	)
	if err != nil {
		reason := infraerrors.Reason(err)
		if reason == infraerrors.Reason(service.ErrIdempotencyInProgress) || reason == infraerrors.Reason(service.ErrIdempotencyStoreUnavail) {
			recovered, recoverErr := h.adminService.RecoverDuplicateAccount(c.Request.Context(), accountID, actorScope, c.GetHeader("Idempotency-Key"))
			if recoverErr != nil {
				slog.Warn("account_duplicate_recovery_failed", "account_id", accountID, "actor_scope", actorScope, "reason", reason, "error", recoverErr)
			} else if recovered != nil {
				c.Header("X-Idempotency-Recovered", "true")
				response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), recovered))
				return
			}
		}
		response.ErrorFrom(c, err)
		return
	}

	if result != nil && result.Replayed {
		c.Header("X-Idempotency-Replayed", "true")
	}
	response.Success(c, result.Data)
}

// Update handles updating an account
// PUT /api/v1/admin/accounts/:id
func (h *AccountHandler) Update(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	var req UpdateAccountRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if req.RateMultiplier != nil && *req.RateMultiplier < 0 {
		response.BadRequest(c, "rate_multiplier must be >= 0")
		return
	}
	// base_rpm 输入校验：负值归零，超过 10000 截断
	sanitizeExtraBaseRPM(req.Extra)
	if err := service.ValidateUpstreamRequestIDHeaderExtra(req.Extra); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 确定是否跳过混合渠道检查
	skipCheck := req.ConfirmMixedChannelRisk != nil && *req.ConfirmMixedChannelRisk

	// 归属激活码三态（#3）：非法值在进 service 前拦掉，避免 400 被泛化成 500。
	quotaKeyID, quotaKeyIDSet, err := parseQuotaKeyIDUpdate(req.QuotaKeyID)
	if err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	// 登录会话去重（排除自身）：web 平台账号更新携带 Cookie/access_token 时，
	// 不得把它改成其他账号已持有的登录态（否则两个账号共享同一网页登录会话）。
	// 去重门仅对"合并后目标 access_mode 仍为 web"生效：请求 credentials 中
	// access_mode 显式为 web，或未显式提供 access_mode 且原账号 access_mode=web
	//（沿用原模式）。web→api 模式切换时 Cookie 由 SanitizeStoredCredentials
	// 常规剥离，不做 web 登录态去重。排除自身 ID：更新自身当前登录态（值不变）
	// 不受影响。账号查询失败不拦截，交由 UpdateAccount 返回规范错误。
	targetAccessModeWeb := false
	if srcAccount, getErr := h.adminService.GetAccount(c.Request.Context(), accountID); getErr == nil && srcAccount != nil &&
		service.IsWebLoginPlatform(srcAccount.Platform) && len(req.Credentials) > 0 {
		if reqMode, ok := req.Credentials["access_mode"].(string); ok && strings.TrimSpace(reqMode) != "" {
			targetAccessModeWeb = strings.TrimSpace(reqMode) == service.AccountAccessModeWeb
		} else {
			srcMode, _ := srcAccount.Credentials["access_mode"].(string)
			targetAccessModeWeb = strings.TrimSpace(srcMode) == service.AccountAccessModeWeb
		}
		if targetAccessModeWeb {
			if existing, err := h.duplicateWebCredentialAccount(c.Request.Context(), srcAccount.Platform, req.Credentials, accountID); err != nil {
				response.InternalError(c, "检查重复登录会话失败")
				return
			} else if existing != "" {
				respondWebCredentialDuplicate(c, existing)
				return
			}
		}
	}

	account, err := h.adminService.UpdateAccount(c.Request.Context(), accountID, &service.UpdateAccountInput{
		Name:                  req.Name,
		Notes:                 req.Notes,
		Type:                  req.Type,
		Credentials:           req.Credentials,
		Extra:                 req.Extra,
		ProxyID:               req.ProxyID,
		Concurrency:           req.Concurrency, // 指针类型，nil 表示未提供
		Priority:              req.Priority,    // 指针类型，nil 表示未提供
		RateMultiplier:        req.RateMultiplier,
		LoadFactor:            req.LoadFactor,
		QuotaKeyID:            quotaKeyID,
		QuotaKeyIDSet:         quotaKeyIDSet,
		Status:                req.Status,
		GroupIDs:              req.GroupIDs,
		ExpiresAt:             req.ExpiresAt,
		AutoPauseOnExpired:    req.AutoPauseOnExpired,
		ProbeEnabled:          req.ProbeEnabled,
		RateSyncEnabled:       req.RateSyncEnabled,
		SkipMixedChannelCheck: skipCheck,
	})
	if err != nil {
		// 检查是否为混合渠道错误
		var mixedErr *service.MixedChannelError
		if errors.As(err, &mixedErr) {
			// 更新接口仅返回最小必要字段，详细信息由专门检查接口提供
			c.JSON(409, gin.H{
				"error":   "mixed_channel_warning",
				"message": mixedErr.Error(),
			})
			return
		}

		response.ErrorFrom(c, err)
		return
	}

	// OpenAI APIKey: credentials 修改后重新探测上游能力（base_url/api_key 可能变更）。
	// 异步执行，探测失败不影响账号更新响应。
	if len(req.Credentials) > 0 {
		h.scheduleOpenAIResponsesProbe(account)
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// scheduleOpenAIResponsesProbe 异步触发 OpenAI APIKey 账号的 Responses API 能力探测。
//
// 对 platform=openai/CN/other && type=apikey 账号生效；openai 走网络探测，
// CN/other 在探测函数内直接落标（不发网络请求）。探测错误仅记录日志，
// 不向上下文传播：探测失败时标记保持缺失，网关会按"现状即证据"默认走 Responses。
func (h *AccountHandler) scheduleOpenAIResponsesProbe(account *service.Account) {
	if account == nil || account.Type != service.AccountTypeAPIKey ||
		(account.Platform != service.PlatformOpenAI && !account.RoutesProtocolByInbound() &&
			account.Platform != service.PlatformOther) {
		return
	}
	if h.accountTestService == nil {
		return
	}
	accountID := account.ID
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("openai_responses_probe_panic", "account_id", accountID, "recover", r)
			}
		}()
		h.accountTestService.ProbeOpenAIAPIKeyResponsesSupport(context.Background(), accountID)
	}()
}

// Delete handles deleting an account
// DELETE /api/v1/admin/accounts/:id
func (h *AccountHandler) Delete(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	err = h.adminService.DeleteAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{"message": "Account deleted successfully"})
}

// TestAccountRequest represents the request body for testing an account
type TestAccountRequest struct {
	ModelID string `json:"model_id"`
	Prompt  string `json:"prompt"`
	Mode    string `json:"mode"`
	// Optional media for Grok (and future) real generation tests.
	// ImageDataURL / AudioDataURL are data:<mime>;base64,... payloads.
	ImageDataURL string `json:"image_data_url"`
	AudioDataURL string `json:"audio_data_url"`
}

type SyncFromCRSRequest struct {
	BaseURL            string   `json:"base_url" binding:"required"`
	Username           string   `json:"username" binding:"required"`
	Password           string   `json:"password" binding:"required"`
	SyncProxies        *bool    `json:"sync_proxies"`
	SelectedAccountIDs []string `json:"selected_account_ids"`
}

type PreviewFromCRSRequest struct {
	BaseURL  string `json:"base_url" binding:"required"`
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// ValidateWebCredentialsRequest represents the request body for pre-create web
// platform credential validation (W5，docs-local/web-reverse-embedded-login-plan.md §2.1)。
type ValidateWebCredentialsRequest struct {
	Platform    string         `json:"platform" binding:"required"`
	Credentials map[string]any `json:"credentials" binding:"required"`
}

// ValidateWebCredentials 校验网页逆向平台凭证（建号前预校验）。
// POST /api/v1/admin/accounts/validate-web-credentials
//
// 仅复用创建链路的 validateWebAccountCredential 准入校验（Cookie 非空 / Kimi
// access_token 非空），不含任何上游请求逻辑——真实上游可用性经转发路径验证
// （方案 §5.1 W7 验收），本端点不得伪造"上游可达"结论。
func (h *AccountHandler) ValidateWebCredentials(c *gin.Context) {
	var req ValidateWebCredentialsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	// 平台归并后 web-* 平台已退役，网页接入 = 官方平台（deepseek/zhipu/kimi）
	// + credentials.access_mode == "web"（方案 §5.5 / web-platform-account-pool-
	// auto-login-plan.md）。严格语义：当且仅当官方平台且 access_mode(trim)=="web"
	// 时才放行；普通 API 账号（无论是否带 access_mode）一律 400。
	mode, _ := req.Credentials["access_mode"].(string)
	if !service.IsWebLoginPlatform(req.Platform) || strings.TrimSpace(mode) != service.AccountAccessModeWeb {
		response.BadRequest(c, "platform "+req.Platform+" is not a web provider (requires access_mode=web)")
		return
	}
	if err := service.ValidateWebAccountCredential(req.Platform, service.AccountTypeAPIKey, req.Credentials); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	// 登录会话去重：同平台既有 web 账号已持有相同登录态（Cookie / Kimi
	// access_token）时拒绝创建——新建会话复用同一网页登录会话不是新账号，
	// 必须给出明确错误而不是伪装成多账号成功（web-platform-account-pool-
	// auto-login-plan.md §0：登录会话隔离）。
	if existing, err := h.duplicateWebCredentialAccount(c.Request.Context(), req.Platform, req.Credentials, 0); err != nil {
		response.InternalError(c, "检查重复登录会话失败")
		return
	} else if existing != "" {
		respondWebCredentialDuplicate(c, existing)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

// webCredentialDuplicateMessage 登录会话重复 409 文案（不含候选凭证值），
// 供 respondWebCredentialDuplicate 与批量导入类逐项错误复用。
func webCredentialDuplicateMessage(existing string) string {
	return "检测到已有账号（" + existing + "）持有相同登录会话的凭证：新建账号会复用同一网页登录会话而非新账号。请先在官方页面退出当前账号，或使用无痕窗口/独立浏览器 Profile 登录新账号后再试。"
}

// webCredentialDuplicateError 登录会话重复错误：幂等执行闭包内产生（Create），
// 经 executeAdminIdempotent 错误透传后由 handler 错误分支映射回
// 409 + reason=web_credential_duplicate（respondWebCredentialDuplicate）。
type webCredentialDuplicateError struct {
	existing string
}

func (e *webCredentialDuplicateError) Error() string {
	return webCredentialDuplicateMessage(e.existing)
}

// respondWebCredentialDuplicate 统一返回登录会话重复 409
// （reason=web_credential_duplicate），文案不含候选凭证值。
func respondWebCredentialDuplicate(c *gin.Context, existing string) {
	response.ErrorWithDetails(c, http.StatusConflict,
		webCredentialDuplicateMessage(existing),
		"web_credential_duplicate", map[string]string{"existing_account": existing})
}

// duplicateWebCredentialAccount 检查同平台既有 web 账号是否持有与候选凭证相同的
// 登录态（zhipu/deepseek 按 credentials["cookie"] 整串比较；kimi 按
// credentials["access_token"] 比较）。命中返回既有账号名，无命中返回空串。
// 仅比较 type=apikey 且 access_mode=web 的账号。Cookie 比较做顺序无关归一化
// （按 name=value 对集合比较）：同一会话的 Cookie 串字段顺序/空白差异不影响判定。
// excludeAccountID 用于更新场景排除自身账号：更新账号自身登录态（含不变值）
// 不得被误判为与他人重复；传 0 表示不排除（创建类路径）。
func (h *AccountHandler) duplicateWebCredentialAccount(ctx context.Context, platform string, credentials map[string]any, excludeAccountID int64) (string, error) {
	if h.adminService == nil {
		return "", nil
	}
	// 候选登录态：kimi 用 access_token，其余（zhipu/deepseek）用整串 cookie。
	candidate := ""
	if platform == service.PlatformKimi {
		candidate, _ = credentials["access_token"].(string)
	} else {
		candidate, _ = credentials["cookie"].(string)
	}
	candidate = strings.TrimSpace(candidate)
	if candidate == "" {
		return "", nil
	}
	// 全量扫描（不分页）：分页查询在账号数超过单页上限时会截断，导致超出
	// 部分的既有账号登录态漏判。仅按 platform + type=apikey 过滤，凭证比较
	// 在内存做（与 Cookie 归一化比较逻辑一致）。
	accounts, err := h.adminService.ListAccountsForSchedulerScoreFilter(ctx, platform, service.AccountTypeAPIKey, "", "", 0, "")
	if err != nil {
		return "", err
	}
	for _, acc := range accounts {
		if excludeAccountID != 0 && acc.ID == excludeAccountID {
			continue
		}
		if acc.Type != service.AccountTypeAPIKey {
			continue
		}
		mode, _ := acc.Credentials["access_mode"].(string)
		if mode != service.AccountAccessModeWeb {
			continue
		}
		existing := ""
		if platform == service.PlatformKimi {
			existing, _ = acc.Credentials["access_token"].(string)
		} else {
			existing, _ = acc.Credentials["cookie"].(string)
		}
		if sameLoginState(platform, existing, candidate) {
			return acc.Name, nil
		}
	}
	return "", nil
}

// sameLoginState 比较登录态是否相同：kimi 按 access_token 精确比较（trim 后）；
// Cookie 平台按顺序无关归一化比较（name=value 对集合）。
func sameLoginState(platform, existing, candidate string) bool {
	if platform == service.PlatformKimi {
		return strings.TrimSpace(existing) == candidate
	}
	return normalizeCookieString(existing) == normalizeCookieString(candidate)
}

// normalizeCookieString 把 Cookie 串归一化为顺序无关的 name=value 对集合：
// 按 ";" 切分、trim、排序后重新拼接。
func normalizeCookieString(cookieStr string) string {
	parts := strings.Split(cookieStr, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return strings.Join(out, "; ")
}

// Test handles testing account connectivity with SSE streaming
// POST /api/v1/admin/accounts/:id/test
func (h *AccountHandler) Test(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	var req TestAccountRequest
	// Allow empty body, model_id is optional
	_ = c.ShouldBindJSON(&req)

	opts := service.AccountTestOptions{
		ImageDataURL: req.ImageDataURL,
		AudioDataURL: req.AudioDataURL,
	}

	// Use AccountTestService to test the account with SSE streaming
	if err := h.accountTestService.TestAccountConnection(c, accountID, req.ModelID, req.Prompt, req.Mode, opts); err != nil {
		// Error already sent via SSE, just log
		return
	}

	if h.rateLimitService != nil {
		if _, err := h.rateLimitService.RecoverAccountAfterSuccessfulTest(c.Request.Context(), accountID); err != nil {
			_ = c.Error(err)
		}
	}
}

// RecoverState handles unified recovery of recoverable account runtime state.
// POST /api/v1/admin/accounts/:id/recover-state
func (h *AccountHandler) RecoverState(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	if h.rateLimitService == nil {
		response.Error(c, http.StatusServiceUnavailable, "Rate limit service unavailable")
		return
	}

	if _, err := h.rateLimitService.RecoverAccountState(c.Request.Context(), accountID, service.AccountRecoveryOptions{
		InvalidateToken: true,
	}); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// SyncFromCRS handles syncing accounts from claude-relay-service (CRS)
// POST /api/v1/admin/accounts/sync/crs
func (h *AccountHandler) SyncFromCRS(c *gin.Context) {
	var req SyncFromCRSRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	// Default to syncing proxies (can be disabled by explicitly setting false)
	syncProxies := true
	if req.SyncProxies != nil {
		syncProxies = *req.SyncProxies
	}

	result, err := h.crsSyncService.SyncFromCRS(c.Request.Context(), service.SyncFromCRSInput{
		BaseURL:            req.BaseURL,
		Username:           req.Username,
		Password:           req.Password,
		SyncProxies:        syncProxies,
		SelectedAccountIDs: req.SelectedAccountIDs,
	})
	if err != nil {
		// Provide detailed error message for CRS sync failures
		response.InternalError(c, "CRS sync failed: "+err.Error())
		return
	}

	response.Success(c, result)
}

// PreviewFromCRS handles previewing accounts from CRS before sync
// POST /api/v1/admin/accounts/sync/crs/preview
func (h *AccountHandler) PreviewFromCRS(c *gin.Context) {
	var req PreviewFromCRSRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	result, err := h.crsSyncService.PreviewFromCRS(c.Request.Context(), service.SyncFromCRSInput{
		BaseURL:  req.BaseURL,
		Username: req.Username,
		Password: req.Password,
	})
	if err != nil {
		response.InternalError(c, "CRS preview failed: "+err.Error())
		return
	}

	response.Success(c, result)
}

// refreshSingleAccount refreshes credentials for a single OAuth account.
// Returns (updatedAccount, warning, error) where warning is used for Antigravity ProjectIDMissing scenario.
func (h *AccountHandler) refreshSingleAccount(ctx context.Context, account *service.Account) (*service.Account, string, error) {
	if !account.IsOAuth() {
		return nil, "", infraerrors.BadRequest("NOT_OAUTH", "cannot refresh non-OAuth account")
	}
	// spark 影子凭据由母账号管理、自身恒空,刷新无意义且会先打上游;在调用上游前早拒
	// (覆盖单账号与批量两入口;批量侧将其计为 failed 并附说明)(外审第6轮)。
	if account.IsCredentialShadow() {
		return nil, "", infraerrors.BadRequest("SPARK_SHADOW_NO_REFRESH",
			"cannot refresh spark shadow account; its credentials are managed by the parent account")
	}

	var newCredentials map[string]any

	if account.IsOpenAI() {
		tokenInfo, err := h.openaiOAuthService.RefreshAccountToken(ctx, account)
		if err != nil {
			// 刷新失败但 access_token 可能仍有效，尝试设置隐私
			h.adminService.EnsureOpenAIPrivacy(ctx, account)
			return nil, "", err
		}

		newCredentials = h.openaiOAuthService.BuildAccountCredentials(tokenInfo)
		for k, v := range account.Credentials {
			if _, exists := newCredentials[k]; !exists {
				newCredentials[k] = v
			}
		}
		newCredentials = service.NormalizeOpenAIPersonalAccessTokenCredentials(account, tokenInfo, newCredentials)
	} else if account.Platform == service.PlatformGemini {
		tokenInfo, err := h.geminiOAuthService.RefreshAccountToken(ctx, account)
		if err != nil {
			return nil, "", fmt.Errorf("failed to refresh credentials: %w", err)
		}

		newCredentials = h.geminiOAuthService.BuildAccountCredentials(tokenInfo)
		for k, v := range account.Credentials {
			if _, exists := newCredentials[k]; !exists {
				newCredentials[k] = v
			}
		}
	} else if account.Platform == service.PlatformAntigravity {
		tokenInfo, err := h.antigravityOAuthService.RefreshAccountToken(ctx, account)
		if err != nil {
			return nil, "", err
		}

		newCredentials = h.antigravityOAuthService.BuildAccountCredentials(tokenInfo)
		for k, v := range account.Credentials {
			if _, exists := newCredentials[k]; !exists {
				newCredentials[k] = v
			}
		}

		// 特殊处理 project_id：如果新值为空但旧值非空，保留旧值
		// 这确保了即使 LoadCodeAssist 失败，project_id 也不会丢失
		if newProjectID, _ := newCredentials["project_id"].(string); newProjectID == "" {
			if oldProjectID := strings.TrimSpace(account.GetCredential("project_id")); oldProjectID != "" {
				newCredentials["project_id"] = oldProjectID
			}
		}

		// 如果 project_id 获取失败，更新凭证但不标记为 error
		if tokenInfo.ProjectIDMissing {
			updatedAccount, updateErr := h.adminService.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
				Credentials: newCredentials,
			})
			if updateErr != nil {
				return nil, "", fmt.Errorf("failed to update credentials: %w", updateErr)
			}
			h.adminService.EnsureAntigravityPrivacy(ctx, updatedAccount)
			return updatedAccount, "missing_project_id_temporary", nil
		}

		// 成功获取到 project_id，如果之前是 missing_project_id 错误则清除
		if account.Status == service.StatusError && strings.Contains(account.ErrorMessage, "missing_project_id:") {
			if _, clearErr := h.adminService.ClearAccountError(ctx, account.ID); clearErr != nil {
				return nil, "", fmt.Errorf("failed to clear account error: %w", clearErr)
			}
		}
	} else if account.Platform == service.PlatformGrok {
		if h.grokOAuthService == nil {
			return nil, "", fmt.Errorf("grok oauth service is not configured")
		}
		tokenInfo, err := h.grokOAuthService.RefreshAccountToken(ctx, account)
		if err != nil {
			return nil, "", fmt.Errorf("failed to refresh Grok credentials: %w", err)
		}

		newCredentials = service.MergeCredentials(account.Credentials, h.grokOAuthService.BuildAccountCredentials(tokenInfo))
		if baseURL := strings.TrimSpace(account.GetCredential("base_url")); baseURL != "" {
			newCredentials["base_url"] = baseURL
		}
	} else if account.Platform == service.PlatformCodeBuddy {
		// CodeBuddy 必须走专用刷新链路（copilot.tencent.com + §2.4 指纹头）。此前缺该分支，
		// 会兜底到通用 OAuth 刷新打到 ChatGPT/Codex 后端被 Cloudflare 403（活体验收 F10）。
		if h.codeBuddyRefresher == nil {
			return nil, "", fmt.Errorf("codebuddy account refresher is not configured")
		}
		refreshed, refreshErr := h.codeBuddyRefresher.RefreshAccountCredentials(ctx, account)
		if refreshErr != nil {
			return nil, "", refreshErr
		}
		newCredentials = refreshed
	} else {
		// Use Anthropic/Claude OAuth service to refresh token
		tokenInfo, err := h.oauthService.RefreshAccountToken(ctx, account)
		if err != nil {
			return nil, "", err
		}

		// Copy existing credentials to preserve non-token settings (e.g., intercept_warmup_requests)
		newCredentials = make(map[string]any)
		for k, v := range account.Credentials {
			newCredentials[k] = v
		}

		// Update token-related fields
		newCredentials["access_token"] = tokenInfo.AccessToken
		newCredentials["token_type"] = tokenInfo.TokenType
		newCredentials["expires_in"] = strconv.FormatInt(tokenInfo.ExpiresIn, 10)
		newCredentials["expires_at"] = strconv.FormatInt(tokenInfo.ExpiresAt, 10)
		if strings.TrimSpace(tokenInfo.RefreshToken) != "" {
			newCredentials["refresh_token"] = tokenInfo.RefreshToken
		}
		if strings.TrimSpace(tokenInfo.Scope) != "" {
			newCredentials["scope"] = tokenInfo.Scope
		}
	}

	updatedAccount, err := h.adminService.UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
		Credentials: newCredentials,
	})
	if err != nil {
		return nil, "", err
	}

	// 刷新成功后，清除 token 缓存，确保下次请求使用新 token
	if h.tokenCacheInvalidator != nil {
		if invalidateErr := h.tokenCacheInvalidator.InvalidateToken(ctx, updatedAccount); invalidateErr != nil {
			log.Printf("[WARN] Failed to invalidate token cache for account %d: %v", updatedAccount.ID, invalidateErr)
		}
	}

	// OpenAI OAuth: 刷新成功后检查并设置 privacy_mode
	h.adminService.EnsureOpenAIPrivacy(ctx, updatedAccount)
	// Antigravity OAuth: 刷新成功后检查并设置 privacy_mode
	h.adminService.EnsureAntigravityPrivacy(ctx, updatedAccount)

	return updatedAccount, "", nil
}

// Refresh handles refreshing account credentials
// POST /api/v1/admin/accounts/:id/refresh
func (h *AccountHandler) Refresh(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	// Get account
	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}

	updatedAccount, warning, err := h.refreshSingleAccount(c.Request.Context(), account)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	if warning == "missing_project_id_temporary" {
		response.Success(c, gin.H{
			"account": h.buildAccountResponseWithRuntime(c.Request.Context(), updatedAccount),
			"message": "Token refreshed successfully, but project_id could not be retrieved (will retry automatically)",
			"warning": "missing_project_id_temporary",
		})
		return
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), updatedAccount))
}

// ApplyOAuthCredentialsRequest is the payload for persisting re-authorized OAuth credentials.
type ApplyOAuthCredentialsRequest struct {
	Type        string         `json:"type" binding:"required,oneof=oauth setup-token"`
	Credentials map[string]any `json:"credentials" binding:"required"`
	Extra       map[string]any `json:"extra"`
}

// ApplyOAuthCredentials 将"重新授权"得到的新凭据原子落库。
// POST /api/v1/admin/accounts/:id/apply-oauth-credentials
//
// 与通用 PUT /:id (Update) 接口的关键区别：
//   - 仅接收 type / credentials / extra 三个字段（不接受 concurrency / rpm / quota_* 等可能误传的字段）
//   - Extra 走 UpdateAccountExtra(JSONB key 级合并)，**绝不**全量覆盖；
//     避免 base_rpm / window_cost_limit / max_sessions / quota_* / privacy_mode
//     等持久化配置在重新授权后丢失
//   - 内置 ClearError + InvalidateToken，避免前端额外两次调用，
//     并修复旧路径未失效 token 缓存导致重新授权后立即 401 的隐性 bug
//
// 与 /refresh 的区别：/refresh 用现有 refresh_token 换 access_token（无用户交互），
// 本接口承接前端完成完整 OAuth 流程后的落库步骤。
func (h *AccountHandler) ApplyOAuthCredentials(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	var req ApplyOAuthCredentialsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	ctx := c.Request.Context()

	// 预检查账号存在 + OAuth 类型（与 Refresh handler 语义一致，提供更友好的错误信息）。
	existing, err := h.adminService.GetAccount(ctx, accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}
	if !existing.IsOAuth() {
		response.ErrorFrom(c, infraerrors.BadRequest("NOT_OAUTH", "cannot apply oauth credentials to non-OAuth account"))
		return
	}
	if err := service.ValidateOpenAILongContextBillingExtra(existing.Platform, req.Extra); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	if err := service.ValidateUpstreamRequestIDHeaderExtra(req.Extra); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// Re-auth only returns authentication fields. Preserve account configuration
	// stored alongside them (for example model_mapping), while allowing the new
	// OAuth values to replace their existing counterparts.
	req.Credentials = service.MergeCredentials(existing.Credentials, req.Credentials)
	// Drop SSO/password residue; re-auth must leave only OAuth tokens on disk.
	req.Credentials = service.SanitizeStoredCredentials(existing.Platform, req.Credentials)

	updatedAccount, err := h.adminService.UpdateAccount(ctx, accountID, &service.UpdateAccountInput{
		Type:        req.Type,
		Credentials: req.Credentials,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 增量合并 Extra（JSONB key 级 merge，绝不覆盖 base_rpm / window_cost_limit /
	// max_sessions / quota_* / privacy_mode 等持久化键）。
	// best-effort：失败仅记日志；下方 ClearAccountError 会从 DB 重新读取最新 account，
	// 因此响应里的 extra 始终以 DB 为准——这里不需要手动维护内存快照。
	if len(req.Extra) > 0 {
		if extraErr := h.adminService.UpdateAccountExtra(ctx, accountID, req.Extra); extraErr != nil {
			extraKeys := make([]string, 0, len(req.Extra))
			for k := range req.Extra {
				extraKeys = append(extraKeys, k)
			}
			slog.Error("apply_oauth_credentials.update_extra_failed",
				"account_id", accountID,
				"extra_keys", extraKeys,
				"err", extraErr,
			)
		}
	}

	// Successful re-auth clears the soft spending-limit reauth flag for Grok.
	if existing.Platform == service.PlatformGrok {
		if clearErr := h.adminService.UpdateAccountExtra(ctx, accountID, map[string]any{
			"grok_needs_reauth":        false,
			"grok_needs_reauth_reason": "",
			"grok_needs_reauth_at":     "",
		}); clearErr != nil {
			slog.Warn("apply_oauth_credentials.clear_grok_reauth_failed",
				"account_id", accountID,
				"err", clearErr,
			)
		}
	}

	if cleared, clearErr := h.adminService.ClearAccountError(ctx, accountID); clearErr != nil {
		slog.Warn("apply_oauth_credentials.clear_error_failed",
			"account_id", accountID,
			"err", clearErr,
		)
	} else if cleared != nil {
		updatedAccount = cleared
	}

	if h.tokenCacheInvalidator != nil && updatedAccount.IsOAuth() {
		if invalidateErr := h.tokenCacheInvalidator.InvalidateToken(ctx, updatedAccount); invalidateErr != nil {
			slog.Warn("apply_oauth_credentials.invalidate_token_failed",
				"account_id", accountID,
				"err", invalidateErr,
			)
		}
	}

	response.Success(c, h.buildAccountResponseWithRuntime(ctx, updatedAccount))
}

// GetStats handles getting account statistics
// GET /api/v1/admin/accounts/:id/stats
func (h *AccountHandler) GetStats(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	// Parse days parameter (default 30)
	days := 30
	if daysStr := c.Query("days"); daysStr != "" {
		if d, err := strconv.Atoi(daysStr); err == nil && d > 0 && d <= 90 {
			days = d
		}
	}

	// Calculate time range
	now := timezone.Now()
	endTime := timezone.StartOfDay(now.AddDate(0, 0, 1))
	startTime := timezone.StartOfDay(now.AddDate(0, 0, -days+1))

	stats, err := h.accountUsageService.GetAccountUsageStats(c.Request.Context(), accountID, startTime, endTime)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, stats)
}

// ClearError handles clearing account error
// POST /api/v1/admin/accounts/:id/clear-error
func (h *AccountHandler) ClearError(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	account, err := h.adminService.ClearAccountError(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 清除错误后，同时清除 token 缓存，确保下次请求会获取最新的 token（触发刷新或从 DB 读取）
	// 这解决了管理员重置账号状态后，旧的失效 token 仍在缓存中导致立即再次 401 的问题
	if h.tokenCacheInvalidator != nil && account.IsOAuth() {
		if invalidateErr := h.tokenCacheInvalidator.InvalidateToken(c.Request.Context(), account); invalidateErr != nil {
			log.Printf("[WARN] Failed to invalidate token cache for account %d: %v", accountID, invalidateErr)
		}
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// RevertProxyFallback handles reverting account proxy to original before fallback.
// POST /api/v1/admin/accounts/:id/revert-proxy-fallback
func (h *AccountHandler) RevertProxyFallback(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	if err := h.adminService.RevertAccountProxyFallback(c.Request.Context(), id); err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, gin.H{"message": "reverted"})
}

// BatchDelete handles deleting multiple accounts with bounded concurrency.
// POST /api/v1/admin/accounts/batch-delete
func (h *AccountHandler) BatchDelete(c *gin.Context) {
	var req struct {
		AccountIDs []int64 `json:"account_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	accountIDs := normalizeInt64IDList(req.AccountIDs)
	if len(accountIDs) == 0 {
		response.BadRequest(c, "account_ids is required")
		return
	}

	accounts, err := h.adminService.GetAccountsByIDs(c.Request.Context(), accountIDs)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	type deleteError struct {
		AccountID int64  `json:"account_id"`
		Error     string `json:"error"`
	}

	requestedIDs := make(map[int64]struct{}, len(accountIDs))
	for _, accountID := range accountIDs {
		requestedIDs[accountID] = struct{}{}
	}
	accountsByID := make(map[int64]*service.Account, len(accounts))
	for _, account := range accounts {
		if account != nil {
			accountsByID[account.ID] = account
		}
	}

	rootIDs := make([]int64, 0, len(accountIDs))
	dependentIDs := make(map[int64][]int64)
	failedIDs := make([]int64, 0)
	errorsByAccount := make([]deleteError, 0)
	for _, accountID := range accountIDs {
		account := accountsByID[accountID]
		if account == nil {
			failedIDs = append(failedIDs, accountID)
			errorsByAccount = append(errorsByAccount, deleteError{
				AccountID: accountID,
				Error:     "account not found",
			})
			continue
		}

		rootID := accountID
		visited := map[int64]struct{}{accountID: {}}
		for {
			current := accountsByID[rootID]
			if current == nil || current.ParentAccountID == nil {
				break
			}
			parentID := *current.ParentAccountID
			if _, selected := requestedIDs[parentID]; !selected {
				break
			}
			if _, exists := accountsByID[parentID]; !exists {
				break
			}
			if _, cyclic := visited[parentID]; cyclic {
				rootID = accountID
				break
			}
			visited[parentID] = struct{}{}
			rootID = parentID
		}

		if rootID != accountID {
			dependentIDs[rootID] = append(dependentIDs[rootID], accountID)
			continue
		}
		rootIDs = append(rootIDs, accountID)
	}

	const maxConcurrency = 5
	g, gctx := errgroup.WithContext(c.Request.Context())
	g.SetLimit(maxConcurrency)

	var mu sync.Mutex
	successIDs := make([]int64, 0, len(accountIDs))

	// Every worker returns nil so one account failure does not cancel the remaining deletions.
	for _, id := range rootIDs {
		accountID := id
		g.Go(func() error {
			err := h.adminService.DeleteAccount(gctx, accountID)

			mu.Lock()
			defer mu.Unlock()
			affectedIDs := append([]int64{accountID}, dependentIDs[accountID]...)
			if err != nil {
				for _, affectedID := range affectedIDs {
					failedIDs = append(failedIDs, affectedID)
					errorsByAccount = append(errorsByAccount, deleteError{
						AccountID: affectedID,
						Error:     err.Error(),
					})
				}
				return nil
			}
			successIDs = append(successIDs, affectedIDs...)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	sort.Slice(successIDs, func(i, j int) bool { return successIDs[i] < successIDs[j] })
	sort.Slice(failedIDs, func(i, j int) bool { return failedIDs[i] < failedIDs[j] })
	sort.Slice(errorsByAccount, func(i, j int) bool {
		return errorsByAccount[i].AccountID < errorsByAccount[j].AccountID
	})

	response.Success(c, gin.H{
		"total":       len(accountIDs),
		"success":     len(successIDs),
		"failed":      len(failedIDs),
		"success_ids": successIDs,
		"failed_ids":  failedIDs,
		"errors":      errorsByAccount,
	})
}

// BatchClearError handles batch clearing account errors
// POST /api/v1/admin/accounts/batch-clear-error
func (h *AccountHandler) BatchClearError(c *gin.Context) {
	var req struct {
		AccountIDs []int64 `json:"account_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if len(req.AccountIDs) == 0 {
		response.BadRequest(c, "account_ids is required")
		return
	}

	ctx := c.Request.Context()

	const maxConcurrency = 10
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrency)

	var mu sync.Mutex
	var successCount, failedCount int
	var errors []gin.H

	// 注意：所有 goroutine 必须 return nil，避免 errgroup cancel 其他并发任务
	for _, id := range req.AccountIDs {
		accountID := id // 闭包捕获
		g.Go(func() error {
			account, err := h.adminService.ClearAccountError(gctx, accountID)
			if err != nil {
				mu.Lock()
				failedCount++
				errors = append(errors, gin.H{
					"account_id": accountID,
					"error":      err.Error(),
				})
				mu.Unlock()
				return nil
			}

			// 清除错误后，同时清除 token 缓存
			if h.tokenCacheInvalidator != nil && account.IsOAuth() {
				if invalidateErr := h.tokenCacheInvalidator.InvalidateToken(gctx, account); invalidateErr != nil {
					log.Printf("[WARN] Failed to invalidate token cache for account %d: %v", accountID, invalidateErr)
				}
			}

			mu.Lock()
			successCount++
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{
		"total":   len(req.AccountIDs),
		"success": successCount,
		"failed":  failedCount,
		"errors":  errors,
	})
}

// BatchRefresh handles batch refreshing account credentials
// POST /api/v1/admin/accounts/batch-refresh
func (h *AccountHandler) BatchRefresh(c *gin.Context) {
	var req struct {
		AccountIDs []int64 `json:"account_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if len(req.AccountIDs) == 0 {
		response.BadRequest(c, "account_ids is required")
		return
	}

	ctx := c.Request.Context()

	accounts, err := h.adminService.GetAccountsByIDs(ctx, req.AccountIDs)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 建立已获取账号的 ID 集合，检测缺失的 ID
	foundIDs := make(map[int64]bool, len(accounts))
	for _, acc := range accounts {
		if acc != nil {
			foundIDs[acc.ID] = true
		}
	}

	const maxConcurrency = 10
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrency)

	var mu sync.Mutex
	var successCount, failedCount int
	var errors []gin.H
	var warnings []gin.H

	// 将不存在的账号 ID 标记为失败
	for _, id := range req.AccountIDs {
		if !foundIDs[id] {
			failedCount++
			errors = append(errors, gin.H{
				"account_id": id,
				"error":      "account not found",
			})
		}
	}

	// 注意：所有 goroutine 必须 return nil，避免 errgroup cancel 其他并发任务
	for _, account := range accounts {
		acc := account // 闭包捕获
		if acc == nil {
			continue
		}
		g.Go(func() error {
			_, warning, err := h.refreshSingleAccount(gctx, acc)
			mu.Lock()
			if err != nil {
				failedCount++
				errors = append(errors, gin.H{
					"account_id": acc.ID,
					"error":      err.Error(),
				})
			} else {
				successCount++
				if warning != "" {
					warnings = append(warnings, gin.H{
						"account_id": acc.ID,
						"warning":    warning,
					})
				}
			}
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{
		"total":    len(req.AccountIDs),
		"success":  successCount,
		"failed":   failedCount,
		"errors":   errors,
		"warnings": warnings,
	})
}

// BatchCreate handles batch creating accounts
// POST /api/v1/admin/accounts/batch
func (h *AccountHandler) BatchCreate(c *gin.Context) {
	var req struct {
		Accounts []CreateAccountRequest `json:"accounts" binding:"required,min=1"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	for _, item := range req.Accounts {
		if err := service.ValidateOpenAILongContextBillingExtra(item.Platform, item.Extra); err != nil {
			response.ErrorFrom(c, err)
			return
		}
	}
	groupIDs := make([]int64, 0)
	for _, item := range req.Accounts {
		groupIDs = append(groupIDs, item.GroupIDs...)
	}
	if err := h.adminService.ValidateAccountGroupBindings(c.Request.Context(), groupIDs); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	executeAdminIdempotentJSON(c, "admin.accounts.batch_create", req, service.DefaultWriteIdempotencyTTL(), func(ctx context.Context) (any, error) {
		success := 0
		failed := 0
		results := make([]gin.H, 0, len(req.Accounts))
		// 收集需要异步设置隐私的 OAuth 账号
		var antigravityPrivacyAccounts []*service.Account
		var openaiPrivacyAccounts []*service.Account

		for _, item := range req.Accounts {
			if item.RateMultiplier != nil && *item.RateMultiplier < 0 {
				failed++
				results = append(results, gin.H{
					"name":    item.Name,
					"success": false,
					"error":   "rate_multiplier must be >= 0",
				})
				continue
			}

			// base_rpm 输入校验：负值归零，超过 10000 截断
			sanitizeExtraBaseRPM(item.Extra)
			if err := service.ValidateUpstreamRequestIDHeaderExtra(item.Extra); err != nil {
				failed++
				results = append(results, gin.H{
					"name":    item.Name,
					"success": false,
					"error":   err.Error(),
				})
				continue
			}

			skipCheck := item.ConfirmMixedChannelRisk != nil && *item.ConfirmMixedChannelRisk

			// 登录会话去重（与 Create 同一语义）：web 平台 + access_mode=web 的
			// 批量项不得复用既有账号登录态（含同批次先建成功的项）伪装成新账号。
			// 命中按批量语义计为该项 failed，其余项继续。
			if service.IsWebLoginPlatform(item.Platform) {
				if mode, _ := item.Credentials["access_mode"].(string); strings.TrimSpace(mode) == service.AccountAccessModeWeb {
					existing, derr := h.duplicateWebCredentialAccount(ctx, item.Platform, item.Credentials, 0)
					if derr != nil {
						failed++
						results = append(results, gin.H{
							"name":    item.Name,
							"success": false,
							"error":   "检查重复登录会话失败",
						})
						continue
					}
					if existing != "" {
						failed++
						results = append(results, gin.H{
							"name":    item.Name,
							"success": false,
							"error":   webCredentialDuplicateMessage(existing),
						})
						continue
					}
				}
			}

			account, err := h.adminService.CreateAccount(ctx, &service.CreateAccountInput{
				Name:                  item.Name,
				Notes:                 item.Notes,
				Platform:              item.Platform,
				Type:                  item.Type,
				Credentials:           item.Credentials,
				Extra:                 item.Extra,
				ProxyID:               item.ProxyID,
				Concurrency:           item.Concurrency,
				Priority:              item.Priority,
				RateMultiplier:        item.RateMultiplier,
				GroupIDs:              item.GroupIDs,
				ExpiresAt:             item.ExpiresAt,
				AutoPauseOnExpired:    item.AutoPauseOnExpired,
				SkipMixedChannelCheck: skipCheck,
			})
			if err != nil {
				failed++
				results = append(results, gin.H{
					"name":    item.Name,
					"success": false,
					"error":   err.Error(),
				})
				continue
			}
			// 收集需要异步设置隐私的 OAuth 账号
			if account.Type == service.AccountTypeOAuth {
				switch account.Platform {
				case service.PlatformAntigravity:
					antigravityPrivacyAccounts = append(antigravityPrivacyAccounts, account)
				case service.PlatformOpenAI:
					openaiPrivacyAccounts = append(openaiPrivacyAccounts, account)
				}
			}
			// OpenAI APIKey 账号异步探测 /v1/responses 能力。
			h.scheduleOpenAIResponsesProbe(account)
			h.scheduleGrokImportProbe(account)
			success++
			results = append(results, gin.H{
				"name":    item.Name,
				"id":      account.ID,
				"success": true,
			})
		}

		// 异步设置隐私，避免批量创建时阻塞请求
		adminSvc := h.adminService
		if len(antigravityPrivacyAccounts) > 0 {
			accounts := antigravityPrivacyAccounts
			go func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error("batch_create_antigravity_privacy_panic", "recover", r)
					}
				}()
				bgCtx := context.Background()
				for _, acc := range accounts {
					adminSvc.ForceAntigravityPrivacy(bgCtx, acc)
				}
			}()
		}
		if len(openaiPrivacyAccounts) > 0 {
			accounts := openaiPrivacyAccounts
			go func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error("batch_create_openai_privacy_panic", "recover", r)
					}
				}()
				bgCtx := context.Background()
				for _, acc := range accounts {
					adminSvc.ForceOpenAIPrivacy(bgCtx, acc)
				}
			}()
		}

		return gin.H{
			"success": success,
			"failed":  failed,
			"results": results,
		}, nil
	})
}

// BatchUpdateCredentialsRequest represents batch credentials update request
type BatchUpdateCredentialsRequest struct {
	AccountIDs []int64 `json:"account_ids" binding:"required,min=1"`
	Field      string  `json:"field" binding:"required,oneof=account_uuid org_uuid intercept_warmup_requests"`
	Value      any     `json:"value"`
}

// BatchUpdateCredentials handles batch updating credentials fields
// POST /api/v1/admin/accounts/batch-update-credentials
func (h *AccountHandler) BatchUpdateCredentials(c *gin.Context) {
	var req BatchUpdateCredentialsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	// Validate value type based on field
	if req.Field == "intercept_warmup_requests" {
		// Must be boolean
		if _, ok := req.Value.(bool); !ok {
			response.BadRequest(c, "intercept_warmup_requests must be boolean")
			return
		}
	} else {
		// account_uuid and org_uuid can be string or null
		if req.Value != nil {
			if _, ok := req.Value.(string); !ok {
				response.BadRequest(c, req.Field+" must be string or null")
				return
			}
		}
	}

	ctx := c.Request.Context()

	// 阶段一：预验证所有账号存在，收集 credentials
	type accountUpdate struct {
		ID          int64
		Credentials map[string]any
	}
	updates := make([]accountUpdate, 0, len(req.AccountIDs))
	for _, accountID := range req.AccountIDs {
		account, err := h.adminService.GetAccount(ctx, accountID)
		if err != nil {
			response.Error(c, 404, fmt.Sprintf("Account %d not found", accountID))
			return
		}
		if account.Credentials == nil {
			account.Credentials = make(map[string]any)
		}
		account.Credentials[req.Field] = req.Value
		updates = append(updates, accountUpdate{ID: accountID, Credentials: account.Credentials})
	}

	// 阶段二：依次更新，返回每个账号的成功/失败明细，便于调用方重试
	success := 0
	failed := 0
	successIDs := make([]int64, 0, len(updates))
	failedIDs := make([]int64, 0, len(updates))
	results := make([]gin.H, 0, len(updates))
	for _, u := range updates {
		updateInput := &service.UpdateAccountInput{Credentials: u.Credentials}
		if _, err := h.adminService.UpdateAccount(ctx, u.ID, updateInput); err != nil {
			failed++
			failedIDs = append(failedIDs, u.ID)
			results = append(results, gin.H{
				"account_id": u.ID,
				"success":    false,
				"error":      err.Error(),
			})
			continue
		}
		success++
		successIDs = append(successIDs, u.ID)
		results = append(results, gin.H{
			"account_id": u.ID,
			"success":    true,
		})
	}

	response.Success(c, gin.H{
		"success":     success,
		"failed":      failed,
		"success_ids": successIDs,
		"failed_ids":  failedIDs,
		"results":     results,
	})
}

// BulkUpdate handles bulk updating accounts with selected fields/credentials.
// POST /api/v1/admin/accounts/bulk-update
func (h *AccountHandler) BulkUpdate(c *gin.Context) {
	var req BulkUpdateAccountsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if req.RateMultiplier != nil && *req.RateMultiplier < 0 {
		response.BadRequest(c, "rate_multiplier must be >= 0")
		return
	}
	if len(req.AccountIDs) == 0 && req.Filters == nil {
		response.BadRequest(c, "account_ids or filters is required")
		return
	}
	// base_rpm 输入校验：负值归零，超过 10000 截断
	sanitizeExtraBaseRPM(req.Extra)
	if err := service.ValidateUpstreamRequestIDHeaderExtra(req.Extra); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	// 确定是否跳过混合渠道检查
	skipCheck := req.ConfirmMixedChannelRisk != nil && *req.ConfirmMixedChannelRisk

	hasUpdates := req.Name != "" ||
		req.ProxyID != nil ||
		req.Concurrency != nil ||
		req.Priority != nil ||
		req.RateMultiplier != nil ||
		req.LoadFactor != nil ||
		req.Status != "" ||
		req.Schedulable != nil ||
		req.GroupIDs != nil ||
		len(req.Credentials) > 0 ||
		len(req.Extra) > 0 ||
		req.ProbeEnabled != nil

	if !hasUpdates {
		response.BadRequest(c, "No updates provided")
		return
	}

	result, err := h.adminService.BulkUpdateAccounts(c.Request.Context(), &service.BulkUpdateAccountsInput{
		AccountIDs:            req.AccountIDs,
		Filters:               toServiceBulkUpdateAccountFilters(req.Filters),
		Name:                  req.Name,
		ProxyID:               req.ProxyID,
		Concurrency:           req.Concurrency,
		Priority:              req.Priority,
		RateMultiplier:        req.RateMultiplier,
		LoadFactor:            req.LoadFactor,
		Status:                req.Status,
		Schedulable:           req.Schedulable,
		GroupIDs:              req.GroupIDs,
		Credentials:           req.Credentials,
		Extra:                 req.Extra,
		ProbeEnabled:          req.ProbeEnabled,
		SkipMixedChannelCheck: skipCheck,
	})
	if err != nil {
		var mixedErr *service.MixedChannelError
		if errors.As(err, &mixedErr) {
			c.JSON(409, gin.H{
				"error":   "mixed_channel_warning",
				"message": mixedErr.Error(),
				"details": gin.H{
					"group_id":         mixedErr.GroupID,
					"group_name":       mixedErr.GroupName,
					"current_platform": mixedErr.CurrentPlatform,
					"other_platform":   mixedErr.OtherPlatform,
				},
			})
			return
		}
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, result)
}

func toServiceBulkUpdateAccountFilters(filters *BulkUpdateAccountFilters) *service.BulkUpdateAccountFilters {
	if filters == nil {
		return nil
	}
	return &service.BulkUpdateAccountFilters{
		Platform:    filters.Platform,
		Type:        filters.Type,
		Status:      filters.Status,
		Group:       filters.Group,
		Search:      filters.Search,
		PrivacyMode: filters.PrivacyMode,
		QuotaKeyID:  filters.QuotaKeyID,
	}
}

// ========== OAuth Handlers ==========

// GenerateAuthURLRequest represents the request for generating auth URL
type GenerateAuthURLRequest struct {
	ProxyID *int64 `json:"proxy_id"`
}

// GenerateAuthURL generates OAuth authorization URL with full scope
// POST /api/v1/admin/accounts/generate-auth-url
func (h *OAuthHandler) GenerateAuthURL(c *gin.Context) {
	var req GenerateAuthURLRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		// Allow empty body
		req = GenerateAuthURLRequest{}
	}

	result, err := h.oauthService.GenerateAuthURL(c.Request.Context(), req.ProxyID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, result)
}

// GenerateSetupTokenURL generates OAuth authorization URL for setup token (inference only)
// POST /api/v1/admin/accounts/generate-setup-token-url
func (h *OAuthHandler) GenerateSetupTokenURL(c *gin.Context) {
	var req GenerateAuthURLRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		// Allow empty body
		req = GenerateAuthURLRequest{}
	}

	result, err := h.oauthService.GenerateSetupTokenURL(c.Request.Context(), req.ProxyID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, result)
}

// ExchangeCodeRequest represents the request for exchanging auth code
type ExchangeCodeRequest struct {
	SessionID string `json:"session_id" binding:"required"`
	Code      string `json:"code" binding:"required"`
	ProxyID   *int64 `json:"proxy_id"`
}

// ExchangeCode exchanges authorization code for tokens
// POST /api/v1/admin/accounts/exchange-code
func (h *OAuthHandler) ExchangeCode(c *gin.Context) {
	var req ExchangeCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	tokenInfo, err := h.oauthService.ExchangeCode(c.Request.Context(), &service.ExchangeCodeInput{
		SessionID: req.SessionID,
		Code:      req.Code,
		ProxyID:   req.ProxyID,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, tokenInfo)
}

// ExchangeSetupTokenCode exchanges authorization code for setup token
// POST /api/v1/admin/accounts/exchange-setup-token-code
func (h *OAuthHandler) ExchangeSetupTokenCode(c *gin.Context) {
	var req ExchangeCodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	tokenInfo, err := h.oauthService.ExchangeCode(c.Request.Context(), &service.ExchangeCodeInput{
		SessionID: req.SessionID,
		Code:      req.Code,
		ProxyID:   req.ProxyID,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, tokenInfo)
}

// CookieAuthRequest represents the request for cookie-based authentication
type CookieAuthRequest struct {
	SessionKey string `json:"code" binding:"required"` // Using 'code' field as sessionKey (frontend sends it this way)
	ProxyID    *int64 `json:"proxy_id"`
}

// CookieAuth performs OAuth using sessionKey (cookie-based auto-auth)
// POST /api/v1/admin/accounts/cookie-auth
func (h *OAuthHandler) CookieAuth(c *gin.Context) {
	var req CookieAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	tokenInfo, err := h.oauthService.CookieAuth(c.Request.Context(), &service.CookieAuthInput{
		SessionKey: req.SessionKey,
		ProxyID:    req.ProxyID,
		Scope:      "full",
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, tokenInfo)
}

// SetupTokenCookieAuth performs OAuth using sessionKey for setup token (inference only)
// POST /api/v1/admin/accounts/setup-token-cookie-auth
func (h *OAuthHandler) SetupTokenCookieAuth(c *gin.Context) {
	var req CookieAuthRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	tokenInfo, err := h.oauthService.CookieAuth(c.Request.Context(), &service.CookieAuthInput{
		SessionKey: req.SessionKey,
		ProxyID:    req.ProxyID,
		Scope:      "inference",
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, tokenInfo)
}

// GetUsage handles getting account usage information
// codeBuddyCreditUsage 构造 CodeBuddy 账号的余额查询结果。
//   - force=true：调 CodeBuddyQuotaService.QueryUsage 实时探测（内部落 extra 快照）；
//   - 否则：从 extra 聚合键还原上次成功快照，不触上游。
//
// 探测失败以 UsageInfo.Error 降级返回（HTTP 200），与 Anthropic 链的降级口径一致，
// 不再把上游 401 直接抛成 500。
func (h *AccountHandler) codeBuddyCreditUsage(ctx context.Context, account *service.Account, force bool) *service.UsageInfo {
	now := time.Now()
	usage := &service.UsageInfo{Source: "passive", UpdatedAt: &now}
	quota := service.CodeBuddyQuotaServiceInstance()
	if quota == nil {
		usage.Error = "codebuddy quota service is not configured"
		return usage
	}
	if !force {
		usage.CodeBuddyCredit = service.CodeBuddyCreditProbeFromExtra(account.Extra)
		return usage
	}
	usage.Source = "active"
	result, err := quota.QueryUsage(ctx, account.ID)
	if err != nil {
		usage.Error = err.Error()
		return usage
	}
	usage.CodeBuddyCredit = result
	if result.FetchedAt > 0 {
		fetchedAt := time.Unix(result.FetchedAt, 0)
		usage.UpdatedAt = &fetchedAt
	}
	return usage
}

// GET /api/v1/admin/accounts/:id/usage?source=passive|active&force=true
func (h *AccountHandler) GetUsage(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	source := c.DefaultQuery("source", "active")
	force := c.Query("force") == "true"

	var usage *service.UsageInfo
	if h.accountBalanceProbe != nil && source == "balance-probe" {
		if !force {
			account, accountErr := h.adminService.GetAccount(c.Request.Context(), accountID)
			if accountErr != nil {
				response.ErrorFrom(c, accountErr)
				return
			}
			if snapshot, ok := account.Extra[service.BalanceProbeSnapshotExtraKey]; ok {
				raw, marshalErr := json.Marshal(snapshot)
				if marshalErr == nil {
					var result service.BalanceProbeResult
					if unmarshalErr := json.Unmarshal(raw, &result); unmarshalErr == nil {
						usage = &service.UsageInfo{
							Source:       "balance_probe",
							UpdatedAt:    &result.FetchedAt,
							BalanceProbe: &result,
						}
					}
				}
			}
		}
	}
	if source == "balance-probe" && usage == nil && h.accountBalanceProbe != nil {
		result, probeErr := h.accountBalanceProbe.Query(c.Request.Context(), accountID)
		if probeErr != nil {
			response.ErrorFrom(c, probeErr)
			return
		}
		if !result.Success {
			usage = &service.UsageInfo{ErrorCode: "balance_probe_failed", Error: result.Error}
		} else {
			usage = &service.UsageInfo{
				Source:       "balance_probe",
				UpdatedAt:    &result.FetchedAt,
				BalanceProbe: result,
			}
		}
	}
	if usage == nil {
		// CodeBuddy：余额走自家 billing 探针，不能落到 Anthropic OAuth 用量链
		// （该平台无 /api/oauth/usage，固定 401，此前「刷新余额」必 500）。
		if acc, accErr := h.adminService.GetAccount(c.Request.Context(), accountID); accErr == nil &&
			acc.Platform == service.PlatformCodeBuddy && acc.Type == service.AccountTypeOAuth {
			usage = h.codeBuddyCreditUsage(c.Request.Context(), acc, force)
		}
	}
	if usage == nil {
		if source == "balance-probe" {
			response.ErrorFrom(c, fmt.Errorf("balance probe snapshot unavailable"))
			return
		}
		if source == "passive" {
			usage, err = h.accountUsageService.GetPassiveUsage(c.Request.Context(), accountID)
		} else {
			usage, err = h.accountUsageService.GetUsage(c.Request.Context(), accountID, force)
		}
	}
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, usage)
}

// GetDevinQuotaHistory 回看某 Devin 账号的官方额度历史快照。
// GET /api/v1/admin/accounts/:id/devin-quota-history?limit=200
func (h *AccountHandler) GetDevinQuotaHistory(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 0 {
			response.BadRequest(c, "Invalid limit")
			return
		}
	}
	samples, err := h.accountUsageService.GetDevinQuotaHistory(c.Request.Context(), accountID, limit)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, samples)
}

// ClearRateLimit handles clearing account rate limit status
// POST /api/v1/admin/accounts/:id/clear-rate-limit
func (h *AccountHandler) ClearRateLimit(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	err = h.rateLimitService.ClearRateLimit(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// accountFreshnessObservation 是单条账号限流观测的管理端透传视图（D4 工作项 3 / 验收 6）：
// 三维（账号+模型 / 账号级）的观测时间戳、有效阈值、陈旧状态、告警状态。
type accountFreshnessObservation struct {
	Scope                     string  `json:"scope"`
	Dimension                 string  `json:"dimension"` // "account_model" | "account_level"
	ObservedAt                string  `json:"observed_at,omitempty"`
	AttemptedAt               string  `json:"attempted_at,omitempty"`
	ResetAt                   string  `json:"reset_at,omitempty"`
	Reason                    string  `json:"reason,omitempty"`
	EffectiveThresholdSeconds float64 `json:"effective_threshold_seconds"`
	Stale                     bool    `json:"stale"`
	ActiveAlert               bool    `json:"active_alert"`
	// DisplayState 展示语义：observed（已观测）/ stale（陈旧）/ waiting_probe（无信号占位，
	// 等待主动复探，不得显示为正常倒计时）。
	DisplayState string `json:"display_state"`
}

// GetAccountFreshness GET /api/v1/admin/accounts/:id/freshness
// 透传某账号的账号+模型 / 账号级限流观测：观测时间戳、有效阈值、陈旧状态、告警状态。
// 维度枚举自账号 extra->model_rate_limits（含 tokenharbor_account_level_probe 账号级 scope）。
func (h *AccountHandler) GetAccountFreshness(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || accountID <= 0 {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	limits, _ := account.Extra[service.ModelRateLimitsKey].(map[string]any)
	out := make([]accountFreshnessObservation, 0, len(limits))
	for scope := range limits {
		obs, err := h.buildFreshnessObservation(c.Request.Context(), accountID, scope)
		if err != nil {
			// 任一 scope 读取失败即整体失败关闭：不得把 DB/存储故障序列化为
			// waiting_probe/stale=false 的正常空态，导致管理员无法区分
			// 「无观测」与「不可读取」。
			response.ErrorFrom(c, err)
			return
		}
		out = append(out, obs)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Scope < out[j].Scope })
	response.Success(c, gin.H{
		"account_id":   accountID,
		"observations": out,
	})
}

// buildFreshnessObservation 构造单条账号观测透传视图（D4）。
// 展示语义与陈旧判定收在 service.BuildAccountFreshnessView（同一计算结果），本方法只做
// 告警状态查询与序列化，避免管理端另立一套判定。
// 返回 error：观测条目读取失败（DB/存储故障）或同维度告警查询失败时整体失败关闭，
// 调用方以明确错误响应结束请求，不得把读取故障当作「无观测 / 无告警」正常空态
// ——管理员必须能区分「无数据」与「不可读取」（E11 观测读取 / E15 告警读取）。
// （threshold 为三维唯一公式的纯计算、无错误路径，见 ratelimit_service.go。）
func (h *AccountHandler) buildFreshnessObservation(ctx context.Context, accountID int64, scope string) (accountFreshnessObservation, error) {
	// threshold 为三维唯一公式的纯计算（账号侧冻结上界已由探测调度器冻结并注入），
	// 不涉及存储读取、无错误路径；观测条目读取失败时整体失败关闭。
	threshold := h.rateLimitService.AccountFreshnessThreshold(accountID, scope)
	entry, err := h.rateLimitService.GetModelRateLimitObservation(ctx, accountID, scope)
	if err != nil {
		return accountFreshnessObservation{}, err
	}

	// 告警状态：同维度查询活跃 firing 告警（与陈旧评估使用同一维度键）。
	// 告警读取失败（Ops/DB 故障）沿本方法 error 返回路径传播——调用方整体失败关闭，
	// 不得把「告警不可读取」序列化为 active_alert=false 的正常无告警态。
	// 与「未注入告警服务」（freshnessAlertService == nil）的合法构造语义区分：
	// nil 服务是「无告警服务」的部署形态，读取故障才是「有服务但读不到」，两者语义不同。
	activeAlert := false
	if h.freshnessAlertService != nil {
		dims := service.FreshnessAccountModelDims(accountID, scope)
		if scope == service.TokenHarborAccountLevelScope {
			dims = service.FreshnessAccountLevelDims(accountID)
		}
		ev, e := h.freshnessAlertService.GetActiveFreshnessAlert(ctx, dims)
		if e != nil {
			return accountFreshnessObservation{}, fmt.Errorf("read active freshness alert: %w", e)
		}
		if ev != nil {
			activeAlert = true
		}
	}

	v, err := service.BuildAccountFreshnessView(entry, scope, threshold, time.Now(), activeAlert)
	if err != nil {
		// 权威数据损坏（observed_at 存在但格式非法）：不得降级序列化为 observed/健康，
		// 沿本方法既有 error 路径失败关闭（E16，与告警评估 accountObservedAt 同口径）。
		return accountFreshnessObservation{}, fmt.Errorf("build freshness view: %w", err)
	}
	return accountFreshnessObservation{
		Scope:                     v.Scope,
		Dimension:                 v.Dimension,
		ObservedAt:                v.ObservedAt,
		AttemptedAt:               v.AttemptedAt,
		ResetAt:                   v.ResetAt,
		Reason:                    v.Reason,
		EffectiveThresholdSeconds: v.EffectiveThreshold.Seconds(),
		Stale:                     v.Stale,
		ActiveAlert:               v.ActiveAlert,
		DisplayState:              v.DisplayState,
	}, nil
}

// POST /api/v1/admin/accounts/:id/reset-quota
func (h *AccountHandler) ResetQuota(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	if err := h.adminService.ResetAccountQuota(c.Request.Context(), accountID); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// ListShadows handles listing all shadow accounts of a parent account.
// GET /api/v1/admin/accounts/:id/shadows
func (h *AccountHandler) ListShadows(c *gin.Context) {
	parentID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	shadows, err := h.adminService.ListAccountShadows(c.Request.Context(), parentID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, shadows)
}

// GetTempUnschedulable handles getting temporary unschedulable status
// GET /api/v1/admin/accounts/:id/temp-unschedulable
func (h *AccountHandler) GetTempUnschedulable(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	state, err := h.rateLimitService.GetTempUnschedStatus(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	if state == nil || state.UntilUnix <= time.Now().Unix() {
		response.Success(c, gin.H{"active": false})
		return
	}

	response.Success(c, gin.H{
		"active": true,
		"state":  state,
	})
}

// ClearTempUnschedulable handles clearing temporary unschedulable status
// DELETE /api/v1/admin/accounts/:id/temp-unschedulable
func (h *AccountHandler) ClearTempUnschedulable(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	if err := h.rateLimitService.ClearTempUnschedulable(c.Request.Context(), accountID); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{"message": "Temp unschedulable cleared successfully"})
}

// GetTodayStats handles getting account today statistics
// GET /api/v1/admin/accounts/:id/today-stats
func (h *AccountHandler) GetTodayStats(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	stats, err := h.accountUsageService.GetTodayStats(c.Request.Context(), accountID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, stats)
}

// BatchTodayStatsRequest 批量今日统计请求体。
type BatchTodayStatsRequest struct {
	AccountIDs []int64 `json:"account_ids" binding:"required"`
}

type BatchUsageRequest struct {
	AccountIDs []int64 `json:"account_ids" binding:"required"`
	Force      bool    `json:"force"`
}

// GetBatchTodayStats 批量获取多个账号的今日统计。
// POST /api/v1/admin/accounts/today-stats/batch
func (h *AccountHandler) GetBatchTodayStats(c *gin.Context) {
	var req BatchTodayStatsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	accountIDs := normalizeInt64IDList(req.AccountIDs)
	if len(accountIDs) == 0 {
		response.Success(c, gin.H{"stats": map[string]any{}})
		return
	}

	cacheKey := buildAccountTodayStatsBatchCacheKey(accountIDs)
	if cached, ok := accountTodayStatsBatchCache.Get(cacheKey); ok {
		if cached.ETag != "" {
			c.Header("ETag", cached.ETag)
			c.Header("Vary", "If-None-Match")
			if ifNoneMatchMatched(c.GetHeader("If-None-Match"), cached.ETag) {
				c.Status(http.StatusNotModified)
				return
			}
		}
		c.Header("X-Snapshot-Cache", "hit")
		response.Success(c, cached.Payload)
		return
	}

	stats, err := h.accountUsageService.GetTodayStatsBatch(c.Request.Context(), accountIDs)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	payload := gin.H{"stats": stats}
	cached := accountTodayStatsBatchCache.Set(cacheKey, payload)
	if cached.ETag != "" {
		c.Header("ETag", cached.ETag)
		c.Header("Vary", "If-None-Match")
	}
	c.Header("X-Snapshot-Cache", "miss")
	response.Success(c, payload)
}

// GetBatchUsage 批量获取多个账号的 current usage。
// POST /api/v1/admin/accounts/usage/batch
func (h *AccountHandler) GetBatchUsage(c *gin.Context) {
	var req BatchUsageRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	accountIDs := normalizeInt64IDList(req.AccountIDs)
	if len(accountIDs) == 0 {
		response.Success(c, gin.H{
			"usage":  map[string]any{},
			"errors": map[string]string{},
		})
		return
	}

	usageByAccount, errorsByAccount, err := h.accountUsageService.GetUsageBatch(c.Request.Context(), accountIDs, req.Force)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, gin.H{
		"usage":  usageByAccount,
		"errors": errorsByAccount,
	})
}

// SetSchedulableRequest represents the request body for setting schedulable status
type SetSchedulableRequest struct {
	Schedulable bool `json:"schedulable"`
}

// SetSchedulable handles toggling account schedulable status
// POST /api/v1/admin/accounts/:id/schedulable
func (h *AccountHandler) SetSchedulable(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	var req SetSchedulableRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	account, err := h.adminService.SetAccountSchedulable(c.Request.Context(), accountID, req.Schedulable)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// setRequestSizeScopeRequest 是账号请求规模三态归属的请求体。
// scope 取值：any（不限制）/ large_only（只接大请求）/ small_only（只接小请求）。
type setRequestSizeScopeRequest struct {
	Scope string `json:"scope" binding:"required"`
}

// SetRequestSizeScope 是账号请求规模三态归属的唯一写入口。
// POST /api/v1/admin/accounts/:id/request-size-scope
func (h *AccountHandler) SetRequestSizeScope(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	var req setRequestSizeScopeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	scope, ok := service.ParseRequestSizeScope(req.Scope)
	if !ok {
		response.BadRequest(c, "Invalid scope: must be one of any|large_only|small_only")
		return
	}

	account, err := h.adminService.SetAccountRequestSizeScope(c.Request.Context(), accountID, scope)
	if err != nil {
		// response.ErrorFrom 透传 REQUEST_SIZE_SCOPE_POOL_EXHAUSTED 的 400 语义
		response.ErrorFrom(c, err)
		return
	}

	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
}

// GetAvailableModels handles getting available models for an account
// GET /api/v1/admin/accounts/:id/models
func (h *AccountHandler) GetAvailableModels(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}

	// CodeBuddy 账号（母/影子）：模型来自上游动态清单（site 感知），**不存在静态默认目录**。
	// 只返回已同步的模型快照（extra，只读）+ 显式模型映射；两者都缺时返回空集。
	// 绝不回落到下方通用的 claude.DefaultModels —— 否则会把通用 Claude 目录误显示为
	// 该 CodeBuddy 账号的真实授权（实测误导：intl 账号 62 曾被显示成"提供 11 个 Claude 模型"）。
	if account.Platform == service.PlatformCodeBuddy ||
		(account.IsShadow() && account.QuotaDimension == service.QuotaDimensionCodeBuddy) {
		idSet := make(map[string]struct{})
		if snapshot := account.GetUpstreamModelMetadataSnapshot(); snapshot != nil {
			for id := range snapshot.Models {
				if trimmed := strings.TrimSpace(id); trimmed != "" {
					idSet[trimmed] = struct{}{}
				}
			}
		}
		for _, mapped := range account.GetModelMapping() {
			if trimmed := strings.TrimSpace(mapped); trimmed != "" {
				idSet[trimmed] = struct{}{}
			}
		}
		// CodeBuddy 影子账号创建时只写入 extra[ShadowModelExtraKey]（上游服务模型名），
		// 无 model_mapping、也无上游快照，否则测试模型下拉列表为空。把它作为真实可用模型补入。
		if account.IsShadow() {
			if shadowModel := strings.TrimSpace(account.GetExtraString(service.ShadowModelExtraKey)); shadowModel != "" {
				idSet[shadowModel] = struct{}{}
			}
		}
		ids := make([]string, 0, len(idSet))
		for id := range idSet {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		models := make([]claude.Model, 0, len(ids))
		for _, id := range ids {
			models = append(models, claude.Model{ID: id, Type: "model", DisplayName: id})
		}
		response.Success(c, models)
		return
	}

	// Cursor 账号：模型完全来自账号 model_mapping（IsModelSupported 对 cursor 空映射失败
	// 关闭，与 other/muse 同契约）。请求侧模型名 = mapping 的键；排除通配键（不把通配表达式
	// 当可测试模型发往 Cursor 原生端点）；无有效映射返回空集——绝不回落 claude.DefaultModels
	//（否则会把通用 Claude 目录误显示为该账号可测模型，实测误导），也绝不把全局上游目录
	// 包装成"该账号全部模型已验活"（§20.2-C）。
	if account.Platform == service.PlatformCursor {
		mapping := account.GetModelMapping()
		models := make([]claude.Model, 0, len(mapping))
		keys := make([]string, 0, len(mapping))
		for requestedModel := range mapping {
			trimmed := strings.TrimSpace(requestedModel)
			if trimmed == "" || strings.Contains(trimmed, "*") {
				continue // 空键 / 通配表达式不作可测试模型
			}
			keys = append(keys, trimmed)
		}
		sort.Strings(keys)
		for _, id := range keys {
			models = append(models, claude.Model{ID: id, Type: "model", DisplayName: id})
		}
		response.Success(c, models)
		return
	}

	// Handle OpenAI accounts
	if account.IsOpenAI() {
		// Prefer the shared, account-keyed upstream catalog. If discovery fails,
		// retain the legacy local catalog below so the test dialog remains usable.
		if h.accountTestService != nil {
			if models, fetchErr := h.accountTestService.FetchOpenAIAccountModels(c.Request.Context(), account); fetchErr == nil {
				response.Success(c, models)
				return
			}
		}
		// OpenAI 自动透传会绕过常规模型改写，测试/模型列表也应回落到默认模型集。
		if account.IsOpenAIPassthroughEnabled() {
			response.Success(c, openai.DefaultModels)
			return
		}

		mapping := account.GetModelMapping()
		if len(mapping) == 0 {
			response.Success(c, openai.DefaultModels)
			return
		}

		// Return mapped models
		var models []openai.Model
		for requestedModel := range mapping {
			var found bool
			for _, dm := range openai.DefaultModels {
				if dm.ID == requestedModel {
					models = append(models, dm)
					found = true
					break
				}
			}
			if !found {
				models = append(models, openai.Model{
					ID:          requestedModel,
					Object:      "model",
					Type:        "model",
					DisplayName: requestedModel,
				})
			}
		}
		response.Success(c, models)
		return
	}

	// Handle Gemini accounts
	if account.IsGemini() {
		// Consumer Google One OAuth still uses the legacy Gemini CLI / Code
		// Assist channel. Do not advertise newer 3.x or image models that the
		// channel cannot serve.
		if account.IsOAuth() {
			if account.IsGeminiGoogleOne() {
				response.Success(c, geminicli.GoogleOneModels)
				return
			}
			response.Success(c, geminicli.DefaultModels)
			return
		}

		// For API Key accounts: return models based on model_mapping
		mapping := account.GetModelMapping()
		if len(mapping) == 0 {
			response.Success(c, geminicli.DefaultModels)
			return
		}

		var models []geminicli.Model
		for requestedModel := range mapping {
			var found bool
			for _, dm := range geminicli.DefaultModels {
				if dm.ID == requestedModel {
					models = append(models, dm)
					found = true
					break
				}
			}
			if !found {
				models = append(models, geminicli.Model{
					ID:          requestedModel,
					Type:        "model",
					DisplayName: requestedModel,
					CreatedAt:   "",
				})
			}
		}
		response.Success(c, models)
		return
	}

	// Explicit account mappings expose their request-side names to connectivity tests.
	if account.Platform == service.PlatformAntigravity {
		response.Success(c, antigravityAccountTestModels(account.Credentials["model_mapping"]))
		return
	}

	// Handle Grok accounts
	if account.Platform == service.PlatformGrok {
		defaultModels := xai.DefaultModels()

		hasExplicitMapping := false
		switch rawMapping := account.Credentials["model_mapping"].(type) {
		case map[string]any:
			hasExplicitMapping = len(rawMapping) > 0
		case map[string]string:
			hasExplicitMapping = len(rawMapping) > 0
		}
		if !hasExplicitMapping {
			response.Success(c, defaultModels)
			return
		}

		mapping := account.GetModelMapping()
		if len(mapping) == 0 {
			response.Success(c, defaultModels)
			return
		}

		defaultByID := make(map[string]xai.Model, len(defaultModels))
		for _, model := range defaultModels {
			defaultByID[model.ID] = model
		}

		requestedModels := make([]string, 0, len(mapping))
		for requestedModel := range mapping {
			requestedModels = append(requestedModels, requestedModel)
		}
		sort.Strings(requestedModels)

		var models []xai.Model
		for _, requestedModel := range requestedModels {
			if defaultModel, found := defaultByID[requestedModel]; found {
				models = append(models, defaultModel)
				continue
			}
			models = append(models, xai.Model{
				ID:          requestedModel,
				Object:      "model",
				OwnedBy:     "xai",
				DisplayName: requestedModel,
			})
		}
		response.Success(c, models)
		return
	}

	// TypeSafe accounts serve only the native System One model.
	if account.IsTypeSafe() {
		response.Success(c, []claude.Model{{ID: typesafe.JevLatestModel, Type: "model", DisplayName: typesafe.JevLatestModel}})
		return
	}

	// Handle Claude/Anthropic accounts
	// For OAuth and Setup-Token accounts: return default models
	if account.IsOAuth() {
		response.Success(c, claude.DefaultModels)
		return
	}

	// For API Key accounts: return models based on model_mapping
	mapping := account.GetModelMapping()
	if account.Platform == service.PlatformOther {
		// other 无平台默认模型目录：仅暴露 mapping 键；空映射返回空列表，避免宣称
		// 支持 Claude 默认模型后被发往任意自定义上游（落地外审-2），与网关契约一致。
		otherModels := make([]claude.Model, 0, len(mapping))
		for requestedModel := range mapping {
			otherModels = append(otherModels, claude.Model{ID: requestedModel, Type: "model", DisplayName: requestedModel})
		}
		response.Success(c, otherModels)
		return
	}
	// 网页逆向接入（web 接入模式账号，平台归并后 platform 已是官方值）：空 model_mapping
	// 时回落到平台默认模型目录（方案 §3.3 映射表），而非误回落到 Claude 默认模型。
	// 按账号接入模式判定（取代旧平台值判定，方案 §2.4 红线）。
	if account.IsWebAccessMode() {
		webPlatform := account.Platform
		if mapped := service.WebModelCatalogPlatform(account.Platform); mapped != "" {
			webPlatform = mapped
		}
		// 返回 = 平台默认目录 ∪ 账号 model_mapping 的键（去重、保序），与上方
		// CodeBuddy 分支同口径。此前只返回硬编码目录、完全忽略 model_mapping，
		// 导致管理员配的救命映射（如 kimi-k3 → k2d6-chat）在下拉里根本选不到
		// （2026-09-22 线上故障）。
		mappingKeys := make([]string, 0, len(mapping))
		for requestedModel := range mapping {
			if trimmed := strings.TrimSpace(requestedModel); trimmed != "" {
				mappingKeys = append(mappingKeys, trimmed)
			}
		}
		sort.Strings(mappingKeys)
		webIDs := service.MergeAndDedupModelIDs(
			service.DefaultWebModelIDs(webPlatform, service.AccountAccessModeWeb),
			mappingKeys,
		)
		webModels := make([]claude.Model, 0, len(webIDs))
		for _, id := range webIDs {
			webModels = append(webModels, claude.Model{ID: id, Type: "model", DisplayName: id})
		}
		response.Success(c, webModels)
		return
	}

	if len(mapping) == 0 {
		// No mapping configured, return default models
		response.Success(c, claude.DefaultModels)
		return
	}

	// Return mapped models (keys of the mapping are the available model IDs)
	var models []claude.Model
	for requestedModel := range mapping {
		// Try to find display info from default models
		var found bool
		for _, dm := range claude.DefaultModels {
			if dm.ID == requestedModel {
				models = append(models, dm)
				found = true
				break
			}
		}
		// If not found in defaults, create a basic entry
		if !found {
			models = append(models, claude.Model{
				ID:          requestedModel,
				Type:        "model",
				DisplayName: requestedModel,
				CreatedAt:   "",
			})
		}
	}

	response.Success(c, models)
}

// antigravityAccountTestModels uses the stored mapping rather than GetModelMapping,
// which supplies defaults and compatibility aliases that the administrator did not configure.
func antigravityAccountTestModels(rawMapping any) []antigravity.ClaudeModel {
	var mappedIDs []string
	switch mapping := rawMapping.(type) {
	case map[string]any:
		for id := range mapping {
			if strings.TrimSpace(id) != "" && !strings.Contains(id, "*") {
				mappedIDs = append(mappedIDs, id)
			}
		}
	case map[string]string:
		for id := range mapping {
			if strings.TrimSpace(id) != "" && !strings.Contains(id, "*") {
				mappedIDs = append(mappedIDs, id)
			}
		}
	}
	if len(mappedIDs) == 0 {
		return antigravity.DefaultModels()
	}

	sort.Strings(mappedIDs)
	defaultByID := make(map[string]antigravity.ClaudeModel)
	for _, model := range antigravity.DefaultModels() {
		defaultByID[model.ID] = model
	}
	models := make([]antigravity.ClaudeModel, 0, len(mappedIDs))
	for _, id := range mappedIDs {
		if model, ok := defaultByID[id]; ok {
			models = append(models, model)
			continue
		}
		models = append(models, antigravity.ClaudeModel{
			ID:          id,
			Type:        "model",
			DisplayName: id,
		})
	}
	return models
}

// SyncUpstreamModels handles syncing live supported models from an account's upstream.
// POST /api/v1/admin/accounts/:id/models/sync-upstream
func (h *AccountHandler) SyncUpstreamModels(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}

	if h.accountTestService == nil {
		response.InternalError(c, "Account test service is not configured")
		return
	}

	catalog, err := h.accountTestService.SyncUpstreamModelCatalog(c.Request.Context(), account)
	if err != nil {
		var syncErr *service.UpstreamModelSyncError
		if errors.As(err, &syncErr) {
			switch syncErr.Kind {
			case service.UpstreamModelSyncErrorConfiguration, service.UpstreamModelSyncErrorUnsupported:
				response.BadRequest(c, syncErr.SafeMessage())
			case service.UpstreamModelSyncErrorCredential:
				response.Error(c, http.StatusUnauthorized, syncErr.SafeMessage())
			case service.UpstreamModelSyncErrorInternal:
				response.InternalError(c, syncErr.SafeMessage())
			default:
				slog.Warn("sync_upstream_models_failed", "account_id", accountID, "kind", syncErr.Kind)
				response.Error(c, http.StatusBadGateway, syncErr.SafeMessage())
			}
			return
		}

		slog.Warn("sync_upstream_models_failed", "account_id", accountID)
		response.Error(c, http.StatusBadGateway, "Failed to sync upstream models from upstream")
		return
	}

	response.Success(c, catalog)
}

// SyncUpstreamModelsPreview handles syncing live supported models using provided credentials (no account ID needed).
// POST /api/v1/admin/accounts/models/sync-upstream-preview
func (h *AccountHandler) SyncUpstreamModelsPreview(c *gin.Context) {
	var req struct {
		Platform     string            `json:"platform" binding:"required"`
		Type         string            `json:"type" binding:"required"`
		BaseURL      string            `json:"base_url"`
		APIKey       string            `json:"api_key" binding:"required"`
		APIProtocol  string            `json:"api_protocol"`
		AccountMode  string            `json:"account_mode"`
		ModelMapping map[string]string `json:"model_mapping"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	modelMapping := make(map[string]any, len(req.ModelMapping))
	for sourceModel, upstreamModel := range req.ModelMapping {
		modelMapping[sourceModel] = upstreamModel
	}

	tempAccount := &service.Account{
		Platform: req.Platform,
		Type:     req.Type,
		Credentials: map[string]any{
			"api_key":       req.APIKey,
			"base_url":      req.BaseURL,
			"api_protocol":  req.APIProtocol,
			"account_mode":  req.AccountMode,
			"model_mapping": modelMapping,
		},
	}

	if h.accountTestService == nil {
		response.InternalError(c, "Account test service is not configured")
		return
	}

	catalog, err := h.accountTestService.SyncUpstreamModelCatalog(c.Request.Context(), tempAccount)
	if err != nil {
		var syncErr *service.UpstreamModelSyncError
		if errors.As(err, &syncErr) {
			switch syncErr.Kind {
			case service.UpstreamModelSyncErrorConfiguration, service.UpstreamModelSyncErrorUnsupported:
				response.BadRequest(c, syncErr.SafeMessage())
			case service.UpstreamModelSyncErrorCredential:
				response.Error(c, http.StatusUnauthorized, syncErr.SafeMessage())
			case service.UpstreamModelSyncErrorInternal:
				response.InternalError(c, syncErr.SafeMessage())
			default:
				slog.Warn("sync_upstream_models_preview_failed", "platform", req.Platform, "kind", syncErr.Kind)
				response.Error(c, http.StatusBadGateway, syncErr.SafeMessage())
			}
			return
		}

		slog.Warn("sync_upstream_models_preview_failed", "platform", req.Platform)
		response.Error(c, http.StatusBadGateway, "Failed to sync upstream models from upstream")
		return
	}

	response.Success(c, catalog)
}

// SyncVolcanoPlanModels handles the volcengine Ark Agent/Coding Plan model sync.
// POST /api/v1/admin/accounts/:id/models/sync-volcano-plan
//
// body: {apply:bool} —— apply=false 只返回预演（官方文档候选分类 + 差异，不动库）；
// apply=true 落库系统托管快照并调整 model_mapping（完全确认替换 / 部分确认只新增，
// 绝不删除人工映射）。复用 SyncUpstreamModels 相同的 UpstreamModelSyncError 错误映射。
func (h *AccountHandler) SyncVolcanoPlanModels(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}
	if !service.IsVolcanoPlanAccount(account) {
		response.BadRequest(c, "Only Volcengine Ark Agent/Coding Plan accounts support this sync")
		return
	}

	var req struct {
		Apply            bool     `json:"apply"`
		ExpectedRemovals []string `json:"expected_removals,omitempty"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	if h.accountTestService == nil {
		response.InternalError(c, "Account test service is not configured")
		return
	}

	result, err := h.accountTestService.SyncVolcanoPlanModels(c.Request.Context(), account, req.Apply, req.ExpectedRemovals)
	if err != nil {
		var syncErr *service.UpstreamModelSyncError
		if errors.As(err, &syncErr) {
			switch syncErr.Kind {
			case service.UpstreamModelSyncErrorConfiguration, service.UpstreamModelSyncErrorUnsupported:
				response.BadRequest(c, syncErr.SafeMessage())
			case service.UpstreamModelSyncErrorCredential:
				response.Error(c, http.StatusUnauthorized, syncErr.SafeMessage())
			case service.UpstreamModelSyncErrorInternal:
				response.InternalError(c, syncErr.SafeMessage())
			default:
				slog.Warn("sync_volcano_plan_models_failed", "account_id", accountID, "kind", syncErr.Kind)
				response.Error(c, http.StatusBadGateway, syncErr.SafeMessage())
			}
			return
		}

		slog.Warn("sync_volcano_plan_models_failed", "account_id", accountID)
		response.Error(c, http.StatusBadGateway, "Failed to sync volcengine plan models")
		return
	}

	response.Success(c, result)
}

// SetPrivacy handles setting privacy for a single OpenAI/Antigravity OAuth account
// POST /api/v1/admin/accounts/:id/set-privacy
func (h *AccountHandler) SetPrivacy(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	account, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}
	if account.Type != service.AccountTypeOAuth {
		response.BadRequest(c, "Only OAuth accounts support privacy setting")
		return
	}
	var mode string
	switch account.Platform {
	case service.PlatformOpenAI:
		mode = h.adminService.ForceOpenAIPrivacy(c.Request.Context(), account)
	case service.PlatformAntigravity:
		mode = h.adminService.ForceAntigravityPrivacy(c.Request.Context(), account)
	default:
		response.BadRequest(c, "Only OpenAI and Antigravity OAuth accounts support privacy setting")
		return
	}
	if mode == "" {
		response.BadRequest(c, "Cannot set privacy: missing access_token")
		return
	}
	// 从 DB 重新读取以确保返回最新状态
	updated, err := h.adminService.GetAccount(c.Request.Context(), accountID)
	if err != nil {
		// 隐私已设置成功但读取失败，回退到内存更新
		if account.Extra == nil {
			account.Extra = make(map[string]any)
		}
		account.Extra["privacy_mode"] = mode
		response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), account))
		return
	}
	response.Success(c, h.buildAccountResponseWithRuntime(c.Request.Context(), updated))
}

// RefreshTier handles refreshing Google One tier for a single account
// POST /api/v1/admin/accounts/:id/refresh-tier
func (h *AccountHandler) RefreshTier(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}

	ctx := c.Request.Context()
	account, err := h.adminService.GetAccount(ctx, accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}

	if account.Platform != service.PlatformGemini || account.Type != service.AccountTypeOAuth {
		response.BadRequest(c, "Only Gemini OAuth accounts support tier refresh")
		return
	}

	oauthType, _ := account.Credentials["oauth_type"].(string)
	if oauthType != "google_one" {
		response.BadRequest(c, "Only google_one OAuth accounts support tier refresh")
		return
	}

	tierID, extra, creds, err := h.geminiOAuthService.RefreshAccountGoogleOneTier(ctx, account)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	_, updateErr := h.adminService.UpdateAccount(ctx, accountID, &service.UpdateAccountInput{
		Credentials: creds,
		Extra:       extra,
	})
	if updateErr != nil {
		response.ErrorFrom(c, updateErr)
		return
	}

	response.Success(c, gin.H{
		"tier_id":             tierID,
		"storage_info":        extra,
		"drive_storage_limit": extra["drive_storage_limit"],
		"drive_storage_usage": extra["drive_storage_usage"],
		"updated_at":          extra["drive_tier_updated_at"],
	})
}

// BatchRefreshTierRequest represents batch tier refresh request
type BatchRefreshTierRequest struct {
	AccountIDs []int64 `json:"account_ids"`
}

// BatchRefreshTier handles batch refreshing Google One tier
// POST /api/v1/admin/accounts/batch-refresh-tier
func (h *AccountHandler) BatchRefreshTier(c *gin.Context) {
	var req BatchRefreshTierRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		req = BatchRefreshTierRequest{}
	}

	ctx := c.Request.Context()
	accounts := make([]*service.Account, 0)

	if len(req.AccountIDs) == 0 {
		allAccounts, _, err := h.adminService.ListAccounts(ctx, 1, 10000, "gemini", "oauth", "", "", 0, "", "name", "asc", 0)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		for i := range allAccounts {
			acc := &allAccounts[i]
			oauthType, _ := acc.Credentials["oauth_type"].(string)
			if oauthType == "google_one" {
				accounts = append(accounts, acc)
			}
		}
	} else {
		fetched, err := h.adminService.GetAccountsByIDs(ctx, req.AccountIDs)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}

		for _, acc := range fetched {
			if acc == nil {
				continue
			}
			if acc.Platform != service.PlatformGemini || acc.Type != service.AccountTypeOAuth {
				continue
			}
			oauthType, _ := acc.Credentials["oauth_type"].(string)
			if oauthType != "google_one" {
				continue
			}
			accounts = append(accounts, acc)
		}
	}

	const maxConcurrency = 10
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrency)

	var mu sync.Mutex
	var successCount, failedCount int
	var errors []gin.H

	for _, account := range accounts {
		acc := account // 闭包捕获
		g.Go(func() error {
			_, extra, creds, err := h.geminiOAuthService.RefreshAccountGoogleOneTier(gctx, acc)
			if err != nil {
				mu.Lock()
				failedCount++
				errors = append(errors, gin.H{
					"account_id": acc.ID,
					"error":      err.Error(),
				})
				mu.Unlock()
				return nil
			}

			_, updateErr := h.adminService.UpdateAccount(gctx, acc.ID, &service.UpdateAccountInput{
				Credentials: creds,
				Extra:       extra,
			})

			mu.Lock()
			if updateErr != nil {
				failedCount++
				errors = append(errors, gin.H{
					"account_id": acc.ID,
					"error":      updateErr.Error(),
				})
			} else {
				successCount++
			}
			mu.Unlock()

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		response.ErrorFrom(c, err)
		return
	}

	results := gin.H{
		"total":   len(accounts),
		"success": successCount,
		"failed":  failedCount,
		"errors":  errors,
	}

	response.Success(c, results)
}

// GetAntigravityDefaultModelMapping 获取 Antigravity 平台的默认模型映射
// GET /api/v1/admin/accounts/antigravity/default-model-mapping
func (h *AccountHandler) GetAntigravityDefaultModelMapping(c *gin.Context) {
	response.Success(c, domain.DefaultAntigravityModelMapping)
}

// sanitizeExtraBaseRPM 对 extra map 中的 base_rpm 值进行范围校验和归一化。
// 负值归零，超过 10000 截断为 10000。extra 为 nil 或不含 base_rpm 时无操作。
func sanitizeExtraBaseRPM(extra map[string]any) {
	if extra == nil {
		return
	}
	raw, ok := extra["base_rpm"]
	if !ok {
		return
	}
	v := service.ParseExtraInt(raw)
	if v < 0 {
		v = 0
	} else if v > 10000 {
		v = 10000
	}
	extra["base_rpm"] = v
}
