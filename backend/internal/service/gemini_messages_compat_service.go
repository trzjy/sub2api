package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	mathrand "math/rand"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/geminicli"
	"github.com/Wei-Shaw/sub2api/internal/pkg/googleapi"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/Wei-Shaw/sub2api/internal/util/urlvalidator"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const geminiStickySessionTTL = time.Hour

const (
	geminiMaxRetries     = 5
	geminiRetryBaseDelay = 1 * time.Second
	geminiRetryMaxDelay  = 16 * time.Second
)

// ErrGeminiNoAvailableAccounts 是「本分组没有任何可服务的 Gemini 原生候选」的**明确分类**
// （方案 §25.14-B 响应矩阵「原生候选查询失败」行）。
//
// 它是**确定的空集合结论**（选号方法正常完成、只是没有合格账号），必须与「读不到」
// （账号/来源/分组数据库读取失败，形如 `query accounts failed: %w`）严格区分：
//   - errors.Is(err, ErrGeminiNoAvailableAccounts) → 空集合，调用方按空目录处理；
//   - 其它 error → 依赖读取失败，调用方必须失败关闭（如 503 目录读取失败），
//     不得当成「这个分组只有 Cursor」。
//
// 调用方只允许用 errors.Is 判定，**禁止匹配错误字符串**。
var ErrGeminiNoAvailableAccounts = errors.New("no available Gemini accounts")

const (
	// google.rpc.RetryInfo 的标准 @type（Vertex AI 429 响应携带，retryDelay 形如 "39s"）
	geminiRetryInfoTypeURL = "type.googleapis.com/google.rpc.RetryInfo"
	// RetryInfo.retryDelay 的上限，防止异常值导致账号长时间不可用
	geminiRetryInfoMaxDelay = 15 * time.Minute
	// Vertex（service_account）账号自身的 429（按量付费的项目配额、预留吞吐超额等）无法解析重置时间时的兜底冷却：
	// 这类限速是短窗口 RPM/TPM，没有每日配额，不适用 PST 午夜重置；共享容量不足的 429 不冷却
	geminiVertexFallbackCooldown = time.Minute
)

// Gemini tool calling now requires `thoughtSignature` in parts that include `functionCall`.
// Many clients don't send it; we inject a known dummy signature to satisfy the validator.
// Ref: https://ai.google.dev/gemini-api/docs/thought-signatures
const geminiDummyThoughtSignature = "skip_thought_signature_validator"

type GeminiMessagesCompatService struct {
	accountRepo               AccountRepository
	groupRepo                 GroupRepository
	cache                     GatewayCache
	schedulerSnapshot         *SchedulerSnapshotService
	tokenProvider             *GeminiTokenProvider
	rateLimitService          *RateLimitService
	httpUpstream              HTTPUpstream
	antigravityGatewayService *AntigravityGatewayService
	cfg                       *config.Config
	responseHeaderFilter      *responseheaders.CompiledHeaderFilter
	// cursorExecution 是 Cursor 平台唯一执行部件（§24.2-2），构造注入；为 nil 时
	// Cursor 分支失败关闭。
	cursorExecution *CursorExecutionService
}

func (s *GeminiMessagesCompatService) readUpstreamErrorBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	limit := gatewayUpstreamErrorBodyReadLimit
	if s != nil && s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody && s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes > int(limit) {
		limit = int64(s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body
}

func NewGeminiMessagesCompatService(
	accountRepo AccountRepository,
	groupRepo GroupRepository,
	cache GatewayCache,
	schedulerSnapshot *SchedulerSnapshotService,
	tokenProvider *GeminiTokenProvider,
	rateLimitService *RateLimitService,
	httpUpstream HTTPUpstream,
	antigravityGatewayService *AntigravityGatewayService,
	cfg *config.Config,
	cursorExecution *CursorExecutionService,
) *GeminiMessagesCompatService {
	return &GeminiMessagesCompatService{
		accountRepo:               accountRepo,
		groupRepo:                 groupRepo,
		cache:                     cache,
		schedulerSnapshot:         schedulerSnapshot,
		tokenProvider:             tokenProvider,
		rateLimitService:          rateLimitService,
		httpUpstream:              httpUpstream,
		antigravityGatewayService: antigravityGatewayService,
		cursorExecution:           cursorExecution,
		cfg:                       cfg,
		responseHeaderFilter:      compileResponseHeaderFilter(cfg),
	}
}

// GetTokenProvider returns the token provider for OAuth accounts
func (s *GeminiMessagesCompatService) GetTokenProvider() *GeminiTokenProvider {
	return s.tokenProvider
}

func (s *GeminiMessagesCompatService) SelectAccountForModel(ctx context.Context, groupID *int64, sessionHash string, requestedModel string) (*Account, error) {
	return s.SelectAccountForModelWithExclusions(ctx, groupID, sessionHash, requestedModel, nil)
}

func (s *GeminiMessagesCompatService) SelectAccountForModelWithExclusions(ctx context.Context, groupID *int64, sessionHash string, requestedModel string, excludedIDs map[int64]struct{}) (*Account, error) {
	// 1. 确定目标平台和调度模式
	// Determine target platform and scheduling mode
	platform, useMixedScheduling, hasForcePlatform, err := s.resolvePlatformAndSchedulingMode(ctx, groupID)
	if err != nil {
		return nil, err
	}

	cacheKey := "gemini:" + sessionHash

	// 2. 查询可调度账户（强制平台模式：优先按分组查找，找不到再查全部）
	// 必须先取列表：粘性命中需要用它求出"本请求真正能服务的最小 priority 档"，
	// 否则一个低档账号一旦被粘住就会长期独占该会话，形成绕开优先级的旁路。
	accounts, err := s.listSchedulableAccountsOnce(ctx, groupID, platform, hasForcePlatform)
	if err != nil {
		return nil, fmt.Errorf("query accounts failed: %w", err)
	}
	// 强制平台模式下，分组中找不到账户时回退查询全部
	if len(accounts) == 0 && groupID != nil && hasForcePlatform {
		accounts, err = s.listSchedulableAccountsOnce(ctx, nil, platform, hasForcePlatform)
		if err != nil {
			return nil, fmt.Errorf("query accounts failed: %w", err)
		}
	}
	tierPriority, hasTier := minPriorityOfAccounts(accountPointers(accounts))

	// 3. 尝试粘性会话命中
	// Try sticky session hit
	if account := s.tryStickySessionHit(ctx, groupID, sessionHash, cacheKey, requestedModel, excludedIDs, platform, useMixedScheduling, tierPriority, hasTier); account != nil {
		return account, nil
	}

	// 4. 按优先级 + LRU 选择最佳账号
	// Select best account by priority + LRU
	selected := s.selectBestGeminiAccount(ctx, accounts, requestedModel, excludedIDs, platform, useMixedScheduling)

	if selected == nil {
		if requestedModel != "" {
			return nil, fmt.Errorf("%w supporting model: %s", ErrGeminiNoAvailableAccounts, requestedModel)
		}
		return nil, ErrGeminiNoAvailableAccounts
	}

	// 5. 设置粘性会话绑定
	// Set sticky session binding
	if sessionHash != "" {
		_ = s.cache.SetSessionAccountID(ctx, derefGroupID(groupID), cacheKey, selected.ID, geminiStickySessionTTL)
	}

	return s.hydrateSelectedAccount(ctx, selected)
}

// resolvePlatformAndSchedulingMode 解析目标平台和调度模式。
// 返回：平台名称、是否使用混合调度、是否强制平台、错误。
//
// resolvePlatformAndSchedulingMode resolves target platform and scheduling mode.
// Returns: platform name, whether to use mixed scheduling, whether force platform, error.
func (s *GeminiMessagesCompatService) resolvePlatformAndSchedulingMode(ctx context.Context, groupID *int64) (platform string, useMixedScheduling bool, hasForcePlatform bool, err error) {
	// 优先检查 context 中的强制平台（/antigravity 路由）
	forcePlatform, hasForcePlatform := ctx.Value(ctxkey.ForcePlatform).(string)
	if hasForcePlatform && forcePlatform != "" {
		return forcePlatform, false, true, nil
	}

	if groupID != nil {
		// 根据分组 platform 决定查询哪种账号
		var group *Group
		if ctxGroup, ok := ctx.Value(ctxkey.Group).(*Group); ok && IsGroupContextValid(ctxGroup) && ctxGroup.ID == *groupID {
			group = ctxGroup
		} else {
			group, err = s.groupRepo.GetByIDLite(ctx, *groupID)
			if err != nil {
				return "", false, false, fmt.Errorf("get group failed: %w", err)
			}
		}
		// gemini 分组支持混合调度（包含启用了 mixed_scheduling 的 antigravity 账户）
		return group.Platform, group.Platform == PlatformGemini, false, nil
	}

	// 无分组时只使用原生 gemini 平台
	return PlatformGemini, true, false, nil
}

// tryStickySessionHit 尝试从粘性会话获取账号。
// 如果命中且账号可用则返回账号；如果账号不可用则清理会话并返回 nil。
//
// tryStickySessionHit attempts to get account from sticky session.
// Returns account if hit and usable; clears session and returns nil if account unavailable.
func (s *GeminiMessagesCompatService) tryStickySessionHit(
	ctx context.Context,
	groupID *int64,
	sessionHash, cacheKey, requestedModel string,
	excludedIDs map[int64]struct{},
	platform string,
	useMixedScheduling bool,
	tierPriority int,
	hasTier bool,
) *Account {
	if sessionHash == "" {
		return nil
	}

	accountID, err := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), cacheKey)
	if err != nil || accountID <= 0 {
		return nil
	}

	if _, excluded := excludedIDs[accountID]; excluded {
		return nil
	}

	account, err := s.getSchedulableAccount(ctx, accountID)
	if err != nil {
		return nil
	}

	// 检查账号是否需要清理粘性会话
	// Check if sticky session should be cleared
	if shouldClearStickySession(account, requestedModel) {
		_ = s.cache.DeleteSessionAccountID(ctx, derefGroupID(groupID), cacheKey)
		return nil
	}

	// 验证账号是否可用于当前请求
	// Verify account is usable for current request
	if !s.isAccountUsableForRequest(ctx, account, requestedModel, platform, useMixedScheduling) {
		return nil
	}

	// 优先级档位校验：粘性账号必须属于当前最小 priority 档。
	// 跨档命中是绕开优先级的旁路；这里只放弃本次粘性命中，不删绑定。
	if !stickyAccountWithinPriorityTier(account, tierPriority, hasTier) {
		return nil
	}

	// 刷新会话 TTL 并返回账号
	// Refresh session TTL and return account
	_ = s.cache.RefreshSessionTTL(ctx, derefGroupID(groupID), cacheKey, geminiStickySessionTTL)
	return account
}

// isAccountUsableForRequest 检查账号是否可用于当前请求。
// 验证：模型调度、模型支持、平台匹配、速率限制预检。
//
// isAccountUsableForRequest checks if account is usable for current request.
// Validates: model scheduling, model support, platform matching, rate limit precheck.
func (s *GeminiMessagesCompatService) isAccountUsableForRequest(
	ctx context.Context,
	account *Account,
	requestedModel, platform string,
	useMixedScheduling bool,
) bool {
	return s.isAccountUsableForRequestWithPrecheck(ctx, account, requestedModel, platform, useMixedScheduling, nil)
}

func (s *GeminiMessagesCompatService) isAccountUsableForRequestWithPrecheck(
	ctx context.Context,
	account *Account,
	requestedModel, platform string,
	useMixedScheduling bool,
	precheckResult map[int64]bool,
) bool {
	// 检查模型调度能力
	// Check model scheduling capability
	if !account.IsSchedulableForModelWithContext(ctx, requestedModel) {
		return false
	}

	// 检查模型支持
	// Check model support
	if requestedModel != "" && !s.isModelSupportedByAccount(account, requestedModel) {
		return false
	}

	// 检查平台匹配
	// Check platform matching
	if !s.isAccountValidForPlatform(account, platform, useMixedScheduling) {
		return false
	}

	// 速率限制预检
	// Rate limit precheck
	if !s.passesRateLimitPreCheckWithCache(ctx, account, requestedModel, precheckResult) {
		return false
	}

	return true
}

// isAccountValidForPlatform 检查账号是否匹配目标平台。
// 原生平台直接匹配；混合调度模式下 antigravity 需要启用 mixed_scheduling。
//
// isAccountValidForPlatform checks if account matches target platform.
// Native platform matches directly; mixed scheduling mode requires antigravity to enable mixed_scheduling.
func (s *GeminiMessagesCompatService) isAccountValidForPlatform(account *Account, platform string, useMixedScheduling bool) bool {
	if account.Platform == platform {
		return true
	}
	if useMixedScheduling && account.Platform == PlatformAntigravity && account.IsMixedSchedulingEnabled() {
		return true
	}
	return false
}

func (s *GeminiMessagesCompatService) passesRateLimitPreCheckWithCache(ctx context.Context, account *Account, requestedModel string, precheckResult map[int64]bool) bool {
	if s.rateLimitService == nil || requestedModel == "" {
		return true
	}

	if precheckResult != nil {
		if ok, exists := precheckResult[account.ID]; exists {
			return ok
		}
	}

	ok, err := s.rateLimitService.PreCheckUsage(ctx, account, requestedModel)
	if err != nil {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini PreCheck] Account %d precheck error: %v", account.ID, err)
	}
	return ok
}

// selectBestGeminiAccount 从候选账号中选择最佳账号（优先级 + LRU + OAuth 优先）。
// 返回 nil 表示无可用账号。
//
// selectBestGeminiAccount selects best account from candidates (priority + LRU + OAuth preferred).
// Returns nil if no available account.
func (s *GeminiMessagesCompatService) selectBestGeminiAccount(
	ctx context.Context,
	accounts []Account,
	requestedModel string,
	excludedIDs map[int64]struct{},
	platform string,
	useMixedScheduling bool,
) *Account {
	var selected *Account
	precheckResult := s.buildPreCheckUsageResultMap(ctx, accounts, requestedModel)

	for i := range accounts {
		acc := &accounts[i]

		// 跳过被排除的账号
		if _, excluded := excludedIDs[acc.ID]; excluded {
			continue
		}

		// 检查账号是否可用于当前请求
		if !s.isAccountUsableForRequestWithPrecheck(ctx, acc, requestedModel, platform, useMixedScheduling, precheckResult) {
			continue
		}

		// 选择最佳账号
		if selected == nil {
			selected = acc
			continue
		}

		if s.isBetterGeminiAccount(acc, selected) {
			selected = acc
		}
	}

	return selected
}

func (s *GeminiMessagesCompatService) buildPreCheckUsageResultMap(ctx context.Context, accounts []Account, requestedModel string) map[int64]bool {
	if s.rateLimitService == nil || requestedModel == "" || len(accounts) == 0 {
		return nil
	}

	candidates := make([]*Account, 0, len(accounts))
	for i := range accounts {
		candidates = append(candidates, &accounts[i])
	}

	result, err := s.rateLimitService.PreCheckUsageBatch(ctx, candidates, requestedModel)
	if err != nil {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini PreCheckBatch] failed: %v", err)
	}
	return result
}

// isBetterGeminiAccount 判断 candidate 是否比 current 更优。
// 规则：优先级更高（数值更小）优先；同优先级时，未使用过的优先（OAuth > 非 OAuth），其次是最久未使用的。
//
// isBetterGeminiAccount checks if candidate is better than current.
// Rules: higher priority (lower value) wins; same priority: never used (OAuth > non-OAuth) > least recently used.
func (s *GeminiMessagesCompatService) isBetterGeminiAccount(candidate, current *Account) bool {
	// 优先级更高（数值更小）
	if candidate.Priority < current.Priority {
		return true
	}
	if candidate.Priority > current.Priority {
		return false
	}

	// 同优先级，比较最后使用时间
	switch {
	case candidate.LastUsedAt == nil && current.LastUsedAt != nil:
		// candidate 从未使用，优先
		return true
	case candidate.LastUsedAt != nil && current.LastUsedAt == nil:
		// current 从未使用，保持
		return false
	case candidate.LastUsedAt == nil && current.LastUsedAt == nil:
		// 都未使用，优先选择 OAuth 账号（更兼容 Code Assist 流程）
		return candidate.Type == AccountTypeOAuth && current.Type != AccountTypeOAuth
	default:
		// 都使用过，选择最久未使用的
		return candidate.LastUsedAt.Before(*current.LastUsedAt)
	}
}

// isModelSupportedByAccount 根据账户平台检查模型支持
func (s *GeminiMessagesCompatService) isModelSupportedByAccount(account *Account, requestedModel string) bool {
	if account.Platform == PlatformAntigravity {
		if strings.TrimSpace(requestedModel) == "" {
			return true
		}
		return mapAntigravityModel(account, requestedModel) != ""
	}
	return account.IsModelSupported(requestedModel)
}

// GetAntigravityGatewayService 返回 AntigravityGatewayService
func (s *GeminiMessagesCompatService) GetAntigravityGatewayService() *AntigravityGatewayService {
	return s.antigravityGatewayService
}

func (s *GeminiMessagesCompatService) getSchedulableAccount(ctx context.Context, accountID int64) (*Account, error) {
	if s.schedulerSnapshot != nil {
		return s.schedulerSnapshot.GetAccount(ctx, accountID)
	}
	return s.accountRepo.GetByID(ctx, accountID)
}

func (s *GeminiMessagesCompatService) hydrateSelectedAccount(ctx context.Context, account *Account) (*Account, error) {
	if account == nil || s.schedulerSnapshot == nil {
		return account, nil
	}
	hydrated, err := s.schedulerSnapshot.GetAccount(ctx, account.ID)
	if err != nil {
		return nil, err
	}
	if hydrated == nil {
		return nil, fmt.Errorf("selected gemini account %d not found during hydration", account.ID)
	}
	return hydrated, nil
}

func (s *GeminiMessagesCompatService) listSchedulableAccountsOnce(ctx context.Context, groupID *int64, platform string, hasForcePlatform bool) ([]Account, error) {
	if s.schedulerSnapshot != nil {
		accounts, _, err := s.schedulerSnapshot.ListSchedulableAccounts(ctx, groupID, platform, hasForcePlatform)
		return accounts, err
	}

	useMixedScheduling := platform == PlatformGemini && !hasForcePlatform
	queryPlatforms := []string{platform}
	if useMixedScheduling {
		queryPlatforms = []string{platform, PlatformAntigravity}
	}

	if groupID != nil {
		return s.accountRepo.ListSchedulableByGroupIDAndPlatforms(ctx, *groupID, queryPlatforms)
	}
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
		return s.accountRepo.ListSchedulableByPlatforms(ctx, queryPlatforms)
	}
	return s.accountRepo.ListSchedulableUngroupedByPlatforms(ctx, queryPlatforms)
}

func (s *GeminiMessagesCompatService) validateUpstreamBaseURL(raw string) (string, error) {
	if s.cfg != nil && !s.cfg.Security.URLAllowlist.Enabled {
		normalized, err := urlvalidator.ValidateURLFormat(raw, s.cfg.Security.URLAllowlist.AllowInsecureHTTP)
		if err != nil {
			return "", fmt.Errorf("invalid base_url: %w", err)
		}
		return normalized, nil
	}
	normalized, err := urlvalidator.ValidateHTTPSURL(raw, urlvalidator.ValidationOptions{
		AllowedHosts:     s.cfg.Security.URLAllowlist.UpstreamHosts,
		RequireAllowlist: true,
		AllowPrivate:     s.cfg.Security.URLAllowlist.AllowPrivateHosts,
	})
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return normalized, nil
}

// AntigravityGeminiModelIDs returns the effective Gemini mappings of schedulable
// Antigravity accounts. Mixed routes must additionally respect the account opt-in.
func (s *GeminiMessagesCompatService) AntigravityGeminiModelIDs(ctx context.Context, groupID *int64, requireMixed bool) ([]string, error) {
	accounts, err := s.listSchedulableAccountsOnce(ctx, groupID, PlatformAntigravity, false)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	for _, account := range accounts {
		if account.Platform != PlatformAntigravity || (requireMixed && !account.IsMixedSchedulingEnabled()) {
			continue
		}
		for model := range account.GetModelMapping() {
			if isAntigravityGeminiModel(model) {
				seen[model] = struct{}{}
			}
		}
	}
	models := make([]string, 0, len(seen))
	for model := range seen {
		models = append(models, model)
	}
	sort.Strings(models)
	return models, nil
}

// HasAntigravityAccounts 检查是否有可用的 antigravity 账户
func (s *GeminiMessagesCompatService) HasAntigravityAccounts(ctx context.Context, groupID *int64) (bool, error) {
	accounts, err := s.listSchedulableAccountsOnce(ctx, groupID, PlatformAntigravity, false)
	if err != nil {
		return false, err
	}
	return len(accounts) > 0, nil
}

// SelectAccountForAIStudioEndpoints selects an account that is likely to succeed against
// generativelanguage.googleapis.com (e.g. GET /v1beta/models).
//
// Preference order:
// 1) API key accounts (AI Studio)
// 2) OAuth accounts without project_id (AI Studio OAuth)
// 3) OAuth accounts explicitly marked as ai_studio
// 4) Any remaining Gemini accounts (fallback)
func (s *GeminiMessagesCompatService) SelectAccountForAIStudioEndpoints(ctx context.Context, groupID *int64) (*Account, error) {
	accounts, err := s.listSchedulableAccountsOnce(ctx, groupID, PlatformGemini, true)
	if err != nil {
		return nil, fmt.Errorf("query accounts failed: %w", err)
	}
	// AI Studio 模型列表端点（Gemini /v1beta/models）只能由真正的 Gemini 账号服务；
	// cursor 跨平台供给账号（即便被挂进该 gemini 分组）不承接该端点，必须从候选中剔除，
	// 否则会被误选去请求 cursor 原生端点。
	geminiOnly := make([]Account, 0, len(accounts))
	for i := range accounts {
		if accounts[i].Platform == PlatformCursor {
			continue
		}
		geminiOnly = append(geminiOnly, accounts[i])
	}
	accounts = geminiOnly
	if len(accounts) == 0 {
		return nil, ErrGeminiNoAvailableAccounts
	}

	rank := func(a *Account) int {
		if a == nil {
			return 999
		}
		switch a.Type {
		case AccountTypeAPIKey:
			if strings.TrimSpace(a.GetCredential("api_key")) != "" {
				return 0
			}
			return 9
		case AccountTypeOAuth:
			if strings.TrimSpace(a.GetCredential("project_id")) == "" {
				return 1
			}
			if strings.TrimSpace(a.GetCredential("oauth_type")) == "ai_studio" {
				return 2
			}
			// Code Assist OAuth tokens often lack AI Studio scopes for models listing.
			return 3
		case AccountTypeServiceAccount:
			// Vertex service accounts use aiplatform.googleapis.com, not the AI Studio
			// endpoint (generativelanguage.googleapis.com), so they cannot serve these requests.
			return 999
		default:
			return 10
		}
	}

	var selected *Account
	for i := range accounts {
		acc := &accounts[i]
		if selected == nil {
			selected = acc
			continue
		}

		r1, r2 := rank(acc), rank(selected)
		if r1 < r2 {
			selected = acc
			continue
		}
		if r1 > r2 {
			continue
		}

		if acc.Priority < selected.Priority {
			selected = acc
		} else if acc.Priority == selected.Priority {
			switch {
			case acc.LastUsedAt == nil && selected.LastUsedAt != nil:
				selected = acc
			case acc.LastUsedAt != nil && selected.LastUsedAt == nil:
				// keep selected
			case acc.LastUsedAt == nil && selected.LastUsedAt == nil:
				if acc.Type == AccountTypeOAuth && selected.Type != AccountTypeOAuth {
					selected = acc
				}
			default:
				if acc.LastUsedAt.Before(*selected.LastUsedAt) {
					selected = acc
				}
			}
		}
	}

	if selected == nil {
		return nil, ErrGeminiNoAvailableAccounts
	}
	return s.hydrateSelectedAccount(ctx, selected)
}

func (s *GeminiMessagesCompatService) Forward(ctx context.Context, c *gin.Context, account *Account, body []byte) (*ForwardResult, error) {
	// Cursor（shareai 号池中转）：入站是 Anthropic Messages，出站是 Cursor 原生
	// 协议端点，二者不兼容。必须在 Gemini 转换链之前分流——落到通用路径会把
	// Anthropic 形状的 body 转成 Gemini 形状发往 Cursor 端点，必然被拒并白耗额度。
	// 转换链：Anthropic → Chat Completions（apicompat）→ 契约 0.1 桥接入口
	// 唯一执行部件，再把其回写的 Chat Completions 回转成 Anthropic。
	// 分派口径：OpenAI 兼容的 apikey 账号（kn-cy 等，出站为 OpenAI 兼容的
	// /chat/completions 反代端点）走 forwardCursorOpenAICompatibleMessages；
	// 其余 cursor 账号（ShareAI 号池 OAuth 等）仍走 forwardCursorMessages 的
	// Cursor 原生协议执行部件（与 forwardCursorOpenAICompatibleNative 分派同构）。
	if isCursorAccount(account) {
		if isCursorOpenAICompatibleAccount(account) {
			return s.forwardCursorOpenAICompatibleMessages(ctx, c, account, body)
		}
		return s.forwardCursorMessages(ctx, c, account, body)
	}

	beginUpstreamResponseModelObservation(c)
	beginGeminiImageOutputObservation(c)
	startTime := time.Now()

	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("parse request: %w", err)
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, fmt.Errorf("missing model")
	}

	originalModel := req.Model
	mappedModel := req.Model
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mappedModel = account.GetMappedModel(req.Model)
	}

	geminiReq, err := convertClaudeMessagesToGeminiGenerateContent(body)
	if err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	}
	if geminiImageGenerationDenied(c, geminiReq, originalModel, mappedModel) {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", ImageGenerationPermissionMessage())
	}
	geminiReq = ensureGeminiFunctionCallThoughtSignatures(geminiReq)
	includeThoughts := req.Stream && claudeRequestEnablesThinking(body)
	geminiReq = applyGeminiCompatThinkingConfig(geminiReq, body, mappedModel, includeThoughts)
	originalClaudeBody := body

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	var requestIDHeader string
	var buildReq func(ctx context.Context) (*http.Request, string, error)
	useUpstreamStream := req.Stream
	if account.Type == AccountTypeOAuth && !req.Stream && strings.TrimSpace(account.GetCredential("project_id")) != "" {
		// Code Assist's non-streaming generateContent may return no content; use streaming upstream and aggregate.
		useUpstreamStream = true
	}

	switch account.Type {
	case AccountTypeAPIKey:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			apiKey := account.GetCredential("api_key")
			if strings.TrimSpace(apiKey) == "" {
				return nil, "", errors.New("gemini api_key not configured")
			}

			baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
			normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, "", err
			}

			action := "generateContent"
			if req.Stream {
				action = "streamGenerateContent"
			}
			fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, action, req.Stream)
			if err != nil {
				return nil, "", err
			}

			restGeminiReq := normalizeGeminiRequestForAIStudio(geminiReq)
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(restGeminiReq))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("x-goog-api-key", apiKey)
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	case AccountTypeOAuth:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			if s.tokenProvider == nil {
				return nil, "", errors.New("gemini token provider not configured")
			}
			accessToken, err := s.tokenProvider.GetAccessToken(ctx, account)
			if err != nil {
				return nil, "", err
			}

			projectID := strings.TrimSpace(account.GetCredential("project_id"))

			action := "generateContent"
			if useUpstreamStream {
				action = "streamGenerateContent"
			}

			// Two modes for OAuth:
			// 1. With project_id -> Code Assist API (wrapped request)
			// 2. Without project_id -> AI Studio API (direct OAuth, like API key but with Bearer token)
			if projectID != "" {
				// Mode 1: Code Assist API
				baseURL, err := s.validateUpstreamBaseURL(geminicli.GeminiCliBaseURL)
				if err != nil {
					return nil, "", err
				}
				fullURL := fmt.Sprintf("%s/v1internal:%s", strings.TrimRight(baseURL, "/"), action)
				if useUpstreamStream {
					fullURL += "?alt=sse"
				}

				wrapped := map[string]any{
					"model":   mappedModel,
					"project": projectID,
				}
				var inner any
				if err := json.Unmarshal(geminiReq, &inner); err != nil {
					return nil, "", fmt.Errorf("failed to parse gemini request: %w", err)
				}
				wrapped["request"] = inner
				wrappedBytes, _ := json.Marshal(wrapped)

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(wrappedBytes))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				upstreamReq.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
				return upstreamReq, "x-request-id", nil
			} else {
				// Mode 2: AI Studio API with OAuth (like API key mode, but using Bearer token)
				baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
				normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
				if err != nil {
					return nil, "", err
				}

				fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, action, useUpstreamStream)
				if err != nil {
					return nil, "", err
				}

				restGeminiReq := normalizeGeminiRequestForAIStudio(geminiReq)
				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(restGeminiReq))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				return upstreamReq, "x-request-id", nil
			}
		}
		requestIDHeader = "x-request-id"

	case AccountTypeServiceAccount:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			action := "generateContent"
			if req.Stream {
				action = "streamGenerateContent"
			}
			fullURL, err := buildVertexGeminiAccountURL(account, mappedModel, action, req.Stream)
			if err != nil {
				return nil, "", err
			}

			restGeminiReq := normalizeGeminiRequestForAIStudio(geminiReq)
			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(restGeminiReq))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			if err := setVertexGeminiAuth(ctx, upstreamReq, account, s.tokenProvider); err != nil {
				return nil, "", err
			}
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	default:
		return nil, fmt.Errorf("unsupported account type: %s", account.Type)
	}

	var resp *http.Response
	// checkedPolicy 是循环内对当前 resp 的错误策略检查结果，未检查时为 nil。
	var checkedPolicy *ErrorPolicyResult
	signatureRetryStage := 0
	for attempt := 1; attempt <= geminiMaxRetries; attempt++ {
		checkedPolicy = nil
		upstreamReq, idHeader, err := buildReq(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if failoverErr := s.handleVertexServiceAccountNotFound(ctx, c, account, err); failoverErr != nil {
				return nil, failoverErr
			}
			// Local build error: don't retry.
			if strings.Contains(err.Error(), "missing project_id") {
				return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
			}
			return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", err.Error())
		}
		requestIDHeader = idHeader

		resp, err = s.httpUpstream.Do(upstreamReq, proxyURL, account.ID, account.Concurrency)
		if err != nil {
			return nil, s.handleUpstreamTransportError(ctx, c, account, err)
		}

		// Special-case: signature/thought_signature validation errors are not transient, but may be fixed by
		// downgrading Claude thinking/tool history to plain text (conservative two-stage retry).
		if resp.StatusCode == http.StatusBadRequest && signatureRetryStage < 2 {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()

			if isGeminiSignatureRelatedError(respBody) {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "signature_error",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				var strippedClaudeBody []byte
				stageName := ""
				// 降级函数会把思考块改写成正文，Gemini 侧先删掉历史思考块再降级。
				retrySourceBody := dropClaudeHistoryThinkingBlocks(originalClaudeBody)
				// 路径说明：本处上游是 Gemini，但被剥离的 body 是 Anthropic 格式。传 originalModel
				// （客户端原 Anthropic model）而非 mappedModel（上游 Gemini model），让剥离逻辑按
				// 客户端请求的 Anthropic 子协议族判定（详见 ResolveThinkingProtocol 文档）。
				switch signatureRetryStage {
				case 0:
					// Stage 1: disable thinking + thinking->text
					strippedClaudeBody = FilterThinkingBlocksForRetry(retrySourceBody, originalModel)
					stageName = "thinking-only"
					signatureRetryStage = 1
				default:
					// Stage 2: additionally downgrade tool_use/tool_result blocks to text
					strippedClaudeBody = FilterSignatureSensitiveBlocksForRetry(retrySourceBody, originalModel)
					stageName = "thinking+tools"
					signatureRetryStage = 2
				}
				retryGeminiReq, txErr := convertClaudeMessagesToGeminiGenerateContent(strippedClaudeBody)
				if txErr == nil {
					logger.LegacyPrintf("service.gemini_messages_compat", "Gemini account %d: detected signature-related 400, retrying with downgraded Claude blocks (%s)", account.ID, stageName)
					// 降级只改写历史块，思考参数沿用客户端原始请求。
					geminiReq = applyGeminiCompatThinkingConfig(retryGeminiReq, originalClaudeBody, mappedModel, includeThoughts)
					// Consume one retry budget attempt and continue with the updated request payload.
					sleepGeminiBackoff(1)
					continue
				}
			}

			// Restore body for downstream error handling.
			resp = &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}
			break
		}

		// 错误策略优先：匹配则跳过重试直接处理。
		checked, rebuilt := s.checkErrorPolicyInLoop(ctx, account, resp, mappedModel)
		resp = rebuilt
		checkedPolicy = checked
		if checked != nil && *checked != ErrorPolicyNone {
			break
		}

		if resp.StatusCode >= 400 && s.shouldRetryGeminiUpstreamError(account, resp.StatusCode) {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			// Don't treat insufficient-scope as transient.
			if resp.StatusCode == 403 && isGeminiInsufficientScope(resp.Header, respBody) {
				resp = &http.Response{
					StatusCode: resp.StatusCode,
					Header:     resp.Header.Clone(),
					Body:       io.NopCloser(bytes.NewReader(respBody)),
				}
				break
			}
			if resp.StatusCode == 429 {
				// Apply account-scoped 429 handling early so concurrent requests avoid a rate-limited account.
				s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
			}
			if attempt < geminiMaxRetries {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "retry",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				logger.LegacyPrintf("service.gemini_messages_compat", "Gemini account %d: upstream status %d, retry %d/%d", account.ID, resp.StatusCode, attempt, geminiMaxRetries)
				sleepGeminiBackoff(attempt)
				continue
			}
			// Final attempt: surface the upstream error body (mapped below) instead of a generic retry error.
			resp = &http.Response{
				StatusCode: resp.StatusCode,
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}
			break
		}

		break
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		// 统一错误策略：自定义错误码 + 临时不可调度
		if s.rateLimitService != nil {
			policy := s.finalErrorPolicy(ctx, account, resp.StatusCode, respBody, mappedModel, checkedPolicy)
			switch policy {
			case ErrorPolicySkipped:
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				if failoverErr := s.skippedErrorPolicyFailoverError(c, account, resp.StatusCode, respBody, upstreamReqID); failoverErr != nil {
					return nil, failoverErr
				}
				if account.IsCustomErrorCodesEnabled() {
					return nil, s.writeGeminiCustomCodeSkippedError(c, account, resp.StatusCode, upstreamReqID, respBody, func() {
						_ = s.writeClaudeError(c, http.StatusInternalServerError, "api_error", geminiCustomCodeSkippedClientMessage)
					})
				}
				// 池模式：客户端写出与 ErrorPolicyNone 相同（按上游真实状态码映射），仅跳过账号状态标记。
				return nil, s.writeGeminiMappedError(c, account, resp.StatusCode, upstreamReqID, respBody)
			case ErrorPolicyMatched, ErrorPolicyTempUnscheduled:
				if policy == ErrorPolicyMatched {
					s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
				}
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "failover",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})
				return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: respBody}
			}
		}

		// ErrorPolicyNone → 原有逻辑
		s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
		// 精确匹配服务端配置类 400 错误，触发 failover + 临时封禁
		if resp.StatusCode == http.StatusBadRequest {
			msg400 := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
			if isGoogleProjectConfigError(msg400) {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				log.Printf("[Gemini] status=400 google_config_error failover=true upstream_message=%q account=%d", upstreamMsg, account.ID)
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "failover",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})
				return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: respBody, RetryableOnSameAccount: true}
			}
		}
		if s.shouldFailoverGeminiUpstreamError(resp.StatusCode) {
			upstreamReqID := resp.Header.Get(requestIDHeader)
			if upstreamReqID == "" {
				upstreamReqID = resp.Header.Get("x-goog-request-id")
			}
			upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
			upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
			upstreamDetail := ""
			if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
				maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
				if maxBytes <= 0 {
					maxBytes = 2048
				}
				upstreamDetail = truncateString(string(respBody), maxBytes)
			}
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  upstreamReqID,
				Kind:               "failover",
				Message:            upstreamMsg,
				Detail:             upstreamDetail,
			})
			return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: respBody}
		}
		upstreamReqID := resp.Header.Get(requestIDHeader)
		if upstreamReqID == "" {
			upstreamReqID = resp.Header.Get("x-goog-request-id")
		}
		return nil, s.writeGeminiMappedError(c, account, resp.StatusCode, upstreamReqID, respBody)
	}

	requestID := resp.Header.Get(requestIDHeader)
	if requestID == "" {
		requestID = resp.Header.Get("x-goog-request-id")
	}
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	clientDisconnect := false
	streamFinished := false
	if req.Stream {
		streamRes, err := s.handleStreamingResponse(c, resp, startTime, originalModel)
		if err != nil {
			return nil, err
		}
		usage = streamRes.usage
		firstTokenMs = streamRes.firstTokenMs
		clientDisconnect = streamRes.clientDisconnect
		streamFinished = streamRes.finished
	} else {
		if useUpstreamStream {
			collected, usageObj, err := collectGeminiSSE(resp.Body, true)
			if err != nil {
				return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", infraerrors.UpstreamStreamReadFailed)
			}
			collectedBytes, _ := json.Marshal(collected)
			upstreamResponseModelObserverFromContext(c).ObserveGemini(collectedBytes)
			observeGeminiImageOutputs(c, collectedBytes)
			claudeResp, usageObj2 := convertGeminiToClaudeMessage(collected, originalModel, collectedBytes, false)
			c.JSON(http.StatusOK, claudeResp)
			usage = usageObj2
			if usageObj != nil && (usageObj.InputTokens > 0 || usageObj.OutputTokens > 0) {
				usage = usageObj
			}
		} else {
			usage, err = s.handleNonStreamingResponse(c, resp, originalModel)
			if err != nil {
				return nil, err
			}
		}
	}

	// 图片生成计费
	imageInputSize := s.extractImageInputSize(body)
	imageSize := normalizeOpenAIImageSizeTier(imageInputSize)
	imageCount := resolveGeminiImageCount(c, originalModel, mappedModel)
	// 客户端在收到结束分片前断开时只计已送达的图片：Claude 兼容流不向客户端转发图片。
	if clientDisconnect && !streamFinished {
		imageCount = 0
	}

	return &ForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         originalModel,
		UpstreamModel:                 mappedModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		Stream:                        req.Stream,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
		ReasoningEffort:               extractGeminiReasoningEffortFromBody(geminiReq),
		ClientDisconnect:              clientDisconnect,
		ImageCount:                    imageCount,
		ImageSize:                     imageSize,
		ImageInputSize:                imageInputSize,
	}, nil
}

// forwardCursorOpenAICompatibleMessages 是 /v1/messages（Anthropic Messages）入口
// 的 OpenAI 兼容 cursor apikey 账号分流（cursor/acpikey，base https://kn-cy.com/v1）。
//
// 这类账号以 APIKey 形态接入、出站目标为 OpenAI 兼容的 /chat/completions 反代端点，
// 与通用 AI Studio（Gemini 原生）管线不兼容。本函数把 Anthropic Messages 入站经
// apicompat 转成 Chat Completions，以 Bearer api_key 打到 OpenAI 兼容端点，再把上游
// 的 Chat Completions 响应（流式/非流式）回转成 Anthropic 形状写回客户端。
// 与 forwardCursorOpenAICompatibleNative 的 v1beta 原生出口分派口径同构。
func (s *GeminiMessagesCompatService) forwardCursorOpenAICompatibleMessages(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
) (*ForwardResult, error) {
	var anthropicReq apicompat.AnthropicRequest
	if err := json.Unmarshal(body, &anthropicReq); err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", "parse request: "+err.Error())
	}
	originalModel := anthropicReq.Model
	if strings.TrimSpace(originalModel) == "" {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", "missing model")
	}

	apiKey := account.GetCredential("api_key")
	if strings.TrimSpace(apiKey) == "" {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "cursor openai-compatible: api_key not configured")
	}
	baseURL := strings.TrimSpace(account.GetOpenAIBaseURL())
	if baseURL == "" {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "cursor openai-compatible: base_url not configured")
	}
	mappedModel := originalModel
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mappedModel = account.GetMappedModel(originalModel)
	}

	chatReq, convErr := apicompat.AnthropicToChatCompletionsRequestWithMinOutputTokens(&anthropicReq, configuredMinOutputTokens(s.cfg))
	if convErr != nil {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", convErr.Error())
	}
	chatReq.Model = mappedModel
	chatReq.Stream = anthropicReq.Stream
	if anthropicReq.Stream {
		chatReq.StreamOptions = &apicompat.ChatStreamOptions{IncludeUsage: true}
	}
	ccBody, marshalErr := json.Marshal(chatReq)
	if marshalErr != nil {
		return nil, s.writeClaudeError(c, http.StatusInternalServerError, "upstream_error", marshalErr.Error())
	}

	normalizedBaseURL, vErr := s.validateUpstreamBaseURL(baseURL)
	if vErr != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", vErr.Error())
	}
	fullURL := strings.TrimRight(normalizedBaseURL, "/") + "/chat/completions"

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	startTime := time.Now()
	upstreamReq, bErr := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(ccBody))
	if bErr != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", bErr.Error())
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, dErr := s.httpUpstream.Do(upstreamReq, proxyURL, account.ID, account.Concurrency)
	if dErr != nil {
		return nil, s.handleUpstreamTransportError(ctx, c, account, dErr)
	}
	defer resp.Body.Close()

	requestID := resp.Header.Get("x-request-id")
	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		if resp.StatusCode == http.StatusForbidden && isCursorUpstreamQuotaInsufficient403(account, extractUpstreamErrorMessage(respBody), respBody) {
			return nil, &UpstreamFailoverError{
				StatusCode:        http.StatusForbidden,
				ResponseBody:      respBody,
				Scope:             GatewayFailureScopeAccount,
				Reason:            CursorQuotaExhaustedReason,
				NextAccountAction: NextAccountRetry,
				ClientStatusCode:  http.StatusTooManyRequests,
			}
		}
		if resp.StatusCode >= http.StatusInternalServerError {
			if s.rateLimitService != nil {
				s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, mappedModel)
			}
			return nil, &UpstreamFailoverError{
				StatusCode:        resp.StatusCode,
				ResponseBody:      respBody,
				Scope:             GatewayFailureScopeAccount,
				NextAccountAction: NextAccountRetry,
			}
		}
		return nil, s.writeClaudeError(c, resp.StatusCode, "upstream_error", extractUpstreamErrorMessage(respBody))
	}

	if anthropicReq.Stream {
		return s.writeCursorOpenAICompatibleMessagesStream(c, resp, originalModel, mappedModel, startTime, requestID)
	}
	return s.writeCursorOpenAICompatibleMessagesNonStream(c, resp, originalModel, mappedModel, startTime, requestID)
}

// writeCursorOpenAICompatibleMessagesNonStream 把 OpenAI Chat Completions 非流式响应
// 回转成 Anthropic Messages 响应（application/json）并写出。
func (s *GeminiMessagesCompatService) writeCursorOpenAICompatibleMessagesNonStream(
	c *gin.Context,
	resp *http.Response,
	originalModel string,
	mappedModel string,
	startTime time.Time,
	requestID string,
) (*ForwardResult, error) {
	respBody, rErr := io.ReadAll(resp.Body)
	if rErr != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "read upstream response: "+rErr.Error())
	}
	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", "parse upstream response: "+err.Error())
	}
	anthropicResp := apicompat.ChatCompletionsResponseToAnthropic(&ccResp, originalModel)
	c.JSON(http.StatusOK, anthropicResp)

	// AnthropicResponse.Usage 由桥接包从 ccResp.Usage 转换而来（prompt/completion/
	// cached/cache_write|cache_creation），直接搬运即与桥接包口径一致。
	u := anthropicResp.Usage
	return &ForwardResult{
		RequestID: requestID,
		Usage: ClaudeUsage{
			InputTokens:              u.InputTokens,
			OutputTokens:             u.OutputTokens,
			CacheCreationInputTokens: u.CacheCreationInputTokens,
			CacheReadInputTokens:     u.CacheReadInputTokens,
		},
		Model:         originalModel,
		UpstreamModel: mappedModel,
		Stream:        false,
		Duration:      time.Since(startTime),
	}, nil
}

// writeCursorOpenAICompatibleMessagesStream 把 OpenAI Chat Completions 流式响应
// （text/event-stream，data: {...}）逐帧回转成 Anthropic SSE 写出。
func (s *GeminiMessagesCompatService) writeCursorOpenAICompatibleMessagesStream(
	c *gin.Context,
	resp *http.Response,
	originalModel string,
	mappedModel string,
	startTime time.Time,
	requestID string,
) (*ForwardResult, error) {
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Header("Content-Type", "text/event-stream; charset=utf-8")
	c.Status(http.StatusOK)

	state := apicompat.NewChatCompletionsToAnthropicStreamState(originalModel)
	reader := bufio.NewReader(resp.Body)
	var firstTokenMs *int
	var sawTerminal bool
	var readErr error
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 && (err == nil || errors.Is(err, io.EOF)) {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if payload == "[DONE]" {
					sawTerminal = true
				} else if payload != "" {
					var chunk apicompat.ChatCompletionsChunk
					if jsonErr := json.Unmarshal([]byte(payload), &chunk); jsonErr == nil {
						for i := range chunk.Choices {
							if chunk.Choices[i].FinishReason != nil && strings.TrimSpace(*chunk.Choices[i].FinishReason) != "" {
								sawTerminal = true
							}
						}
						events := apicompat.ChatCompletionsChunkToAnthropicEvents(&chunk, state)
						if len(events) > 0 {
							if firstTokenMs == nil {
								ms := int(time.Since(startTime).Milliseconds())
								firstTokenMs = &ms
							}
							if wErr := writeAnthropicEvents(c, events); wErr != nil {
								return nil, wErr
							}
						}
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			readErr = err
			break
		}
		if err != nil {
			readErr = err
			break
		}
	}
	// 只有完整收到终态帧的上游流才允许 finalize 补发 message_stop；
	// 残缺流（非 EOF 读取错误，或 EOF 但无 finish_reason/[DONE]）必须报错，
	// 不能被包装成正常完成。
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, fmt.Errorf("cursor openai-compatible: upstream stream read: %w", readErr)
	}
	if !sawTerminal {
		return nil, errors.New("cursor openai-compatible: upstream stream truncated before terminal chunk")
	}
	if err := writeAnthropicEvents(c, apicompat.FinalizeChatCompletionsAnthropicStream(state)); err != nil {
		return nil, err
	}
	return &ForwardResult{
		RequestID: requestID,
		Usage: ClaudeUsage{
			InputTokens:              state.InputTokens,
			OutputTokens:             state.OutputTokens,
			CacheCreationInputTokens: state.CacheCreationInputTokens,
			CacheReadInputTokens:     state.CacheReadInputTokens,
		},
		Model:         originalModel,
		UpstreamModel: mappedModel,
		Stream:        true,
		Duration:      time.Since(startTime),
		FirstTokenMs:  firstTokenMs,
	}, nil
}

func isGeminiSignatureRelatedError(respBody []byte) bool {
	msg := strings.ToLower(strings.TrimSpace(extractAntigravityErrorMessage(respBody)))
	if msg == "" {
		msg = strings.ToLower(string(respBody))
	}
	return strings.Contains(msg, "thought_signature") || strings.Contains(msg, "signature")
}

// isDevinExcludedFromGeminiNative 判定账号是否必须被排除在 Gemini 原生
// /v1beta/...:generateContent|streamGenerateContent|countTokens 管线之外。
// devin（Cascade）只支持 Connect 协议的 chat/anthropic/responses 出口，不支持 Gemini
// 原生端点；放行会拿 devin 的 session token 以 x-goog-api-key 打 AI Studio，得到 401
// invalid x-api-key 并把账号打成 error。
func isDevinExcludedFromGeminiNative(account *Account) bool {
	return account != nil && account.Platform == PlatformDevin
}

func (s *GeminiMessagesCompatService) ForwardNative(ctx context.Context, c *gin.Context, account *Account, originalModel string, action string, stream bool, body []byte) (*ForwardResult, error) {
	beginUpstreamResponseModelObservation(c)
	beginGeminiImageOutputObservation(c)
	startTime := time.Now()

	// 防御门禁：devin 账号绝不进入下方 AI Studio / Cursor 原生转发管线。
	if isDevinExcludedFromGeminiNative(account) {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, "devin account does not support Gemini native endpoints")
	}

	if strings.TrimSpace(originalModel) == "" {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, infraerrors.ModelMissingInURL)
	}
	if strings.TrimSpace(action) == "" {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, infraerrors.MissingActionInURL)
	}
	if len(body) == 0 {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, infraerrors.RequestBodyEmpty)
	}

	// Cursor（shareai 号池中转）：v1beta 原生入口只有 generateContent /
	// streamGenerateContent 两种文本动作能落到 Cursor 的 AgentRun 通道；其余
	// 动作（countTokens 等）没有等价能力，**明确报错**而不是伪装成功。
	// 转换链：Gemini 原生请求 → Chat Completions → 契约 0.1 桥接入口，再回转原生响应。
	// 仅「cursor 且非 OpenAI 兼容账号」进 Connect 出站；OpenAI 兼容的 apikey 账号
	// （kn-cy 等）必须绕过 Cursor 原生协议执行部件，改为走下方通用 OpenAI 兼容转发
	// （Gemini 原生体 → Chat Completions → OpenAI 兼容 /chat/completions，带 Bearer
	// api_key；与 openai_gateway_chat_completions.go:143 口径一致）。
	if isCursorAccount(account) && !isCursorOpenAICompatibleAccount(account) {
		return s.forwardCursorNative(ctx, c, account, originalModel, action, stream, body)
	}

	// OpenAI 兼容的 cursor apikey 账号（kn-cy 等）：出站目标为 OpenAI 兼容的
	// /chat/completions 反代端点，与下方通用 Gemini 原生协议转发管线
	// （x-goog-api-key → AI Studio）不兼容，必须在此单独处理。把 Gemini 原生体转成
	// Chat Completions 后以 Bearer api_key 打到 OpenAI 兼容端点，再把 OpenAI 响应
	// 回转成 Gemini 原生形状（与 openai_gateway_chat_completions.go:143 的分派同构：
	// cursor 平台靠账号类型 api_key 区别于 OAuth Connect 账号）。
	if isCursorOpenAICompatibleAccount(account) {
		return s.forwardCursorOpenAICompatibleNative(ctx, c, account, originalModel, action, stream, body)
	}

	// 过滤掉 parts 为空的消息（Gemini API 不接受空 parts）
	if filteredBody, err := filterEmptyPartsFromGeminiRequest(body); err == nil {
		body = filteredBody
	}

	switch action {
	case "generateContent", "streamGenerateContent", "countTokens":
		// ok
	default:
		return nil, s.writeGoogleError(c, http.StatusNotFound, fmt.Sprintf(infraerrors.UnsupportedActionFormat, action))
	}

	// Some Gemini upstreams validate tool call parts strictly; ensure any `functionCall` part includes a
	// `thoughtSignature` to avoid frequent INVALID_ARGUMENT 400s.
	body = ensureGeminiFunctionCallThoughtSignatures(body)

	mappedModel := originalModel
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mappedModel = account.GetMappedModel(originalModel)
	}
	if action != "countTokens" && geminiImageGenerationDenied(c, body, originalModel, mappedModel) {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, ImageGenerationPermissionMessage())
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	useUpstreamStream := stream
	upstreamAction := action
	if account.Type == AccountTypeOAuth && !stream && action == "generateContent" && strings.TrimSpace(account.GetCredential("project_id")) != "" {
		// Code Assist's non-streaming generateContent may return no content; use streaming upstream and aggregate.
		useUpstreamStream = true
		upstreamAction = "streamGenerateContent"
	}
	forceAIStudio := action == "countTokens"

	var requestIDHeader string
	var buildReq func(ctx context.Context) (*http.Request, string, error)

	switch account.Type {
	case AccountTypeAPIKey:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			apiKey := account.GetCredential("api_key")
			if strings.TrimSpace(apiKey) == "" {
				return nil, "", errors.New("gemini api_key not configured")
			}

			baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
			normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, "", err
			}

			fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, upstreamAction, useUpstreamStream)
			if err != nil {
				return nil, "", err
			}

			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			upstreamReq.Header.Set("x-goog-api-key", apiKey)
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	case AccountTypeOAuth:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			if s.tokenProvider == nil {
				return nil, "", errors.New("gemini token provider not configured")
			}
			accessToken, err := s.tokenProvider.GetAccessToken(ctx, account)
			if err != nil {
				return nil, "", err
			}

			projectID := strings.TrimSpace(account.GetCredential("project_id"))

			// Two modes for OAuth:
			// 1. With project_id -> Code Assist API (wrapped request)
			// 2. Without project_id -> AI Studio API (direct OAuth, like API key but with Bearer token)
			if projectID != "" && !forceAIStudio {
				// Mode 1: Code Assist API
				baseURL, err := s.validateUpstreamBaseURL(geminicli.GeminiCliBaseURL)
				if err != nil {
					return nil, "", err
				}
				fullURL := fmt.Sprintf("%s/v1internal:%s", strings.TrimRight(baseURL, "/"), upstreamAction)
				if useUpstreamStream {
					fullURL += "?alt=sse"
				}

				wrapped := map[string]any{
					"model":   mappedModel,
					"project": projectID,
				}
				var inner any
				if err := json.Unmarshal(body, &inner); err != nil {
					return nil, "", fmt.Errorf("failed to parse gemini request: %w", err)
				}
				wrapped["request"] = inner
				wrappedBytes, _ := json.Marshal(wrapped)

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(wrappedBytes))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				upstreamReq.Header.Set("User-Agent", geminicli.GeminiCLIUserAgent)
				return upstreamReq, "x-request-id", nil
			} else {
				// Mode 2: AI Studio API with OAuth (like API key mode, but using Bearer token)
				baseURL := account.GetGeminiBaseURL(geminicli.AIStudioBaseURL)
				normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
				if err != nil {
					return nil, "", err
				}

				fullURL, err := buildGeminiAIStudioModelActionURL(normalizedBaseURL, mappedModel, upstreamAction, useUpstreamStream)
				if err != nil {
					return nil, "", err
				}

				upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
				if err != nil {
					return nil, "", err
				}
				upstreamReq.Header.Set("Content-Type", "application/json")
				upstreamReq.Header.Set("Authorization", "Bearer "+accessToken)
				return upstreamReq, "x-request-id", nil
			}
		}
		requestIDHeader = "x-request-id"

	case AccountTypeServiceAccount:
		buildReq = func(ctx context.Context) (*http.Request, string, error) {
			fullURL, err := buildVertexGeminiAccountURL(account, mappedModel, upstreamAction, useUpstreamStream)
			if err != nil {
				return nil, "", err
			}

			upstreamReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(body))
			if err != nil {
				return nil, "", err
			}
			upstreamReq.Header.Set("Content-Type", "application/json")
			if err := setVertexGeminiAuth(ctx, upstreamReq, account, s.tokenProvider); err != nil {
				return nil, "", err
			}
			return upstreamReq, "x-request-id", nil
		}
		requestIDHeader = "x-request-id"

	default:
		return nil, s.writeGoogleError(c, http.StatusBadGateway, infraerrors.AccountConfigUnsupported)
	}

	var resp *http.Response
	// checkedPolicy 是循环内对当前 resp 的错误策略检查结果，未检查时为 nil。
	var checkedPolicy *ErrorPolicyResult
	for attempt := 1; attempt <= geminiMaxRetries; attempt++ {
		checkedPolicy = nil
		upstreamReq, idHeader, err := buildReq(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if failoverErr := s.handleVertexServiceAccountNotFound(ctx, c, account, err); failoverErr != nil {
				return nil, failoverErr
			}
			// Local build error: don't retry.
			if strings.Contains(err.Error(), "missing project_id") {
				return nil, s.writeGoogleError(c, http.StatusBadRequest, err.Error())
			}
			return nil, s.writeGoogleError(c, http.StatusBadGateway, err.Error())
		}
		requestIDHeader = idHeader

		resp, err = s.httpUpstream.Do(upstreamReq, proxyURL, account.ID, account.Concurrency)
		if err != nil {
			transportErr := s.handleUpstreamTransportError(ctx, c, account, err)
			// countTokens 不因上游链路故障而失败：本地估算兜底，不换号。
			var failoverErr *UpstreamFailoverError
			if action == "countTokens" && errors.As(transportErr, &failoverErr) {
				estimated := estimateGeminiCountTokens(body)
				c.JSON(http.StatusOK, map[string]any{"totalTokens": estimated})
				return &ForwardResult{
					RequestID:     "",
					Usage:         ClaudeUsage{},
					Model:         originalModel,
					UpstreamModel: mappedModel,
					Stream:        false,
					Duration:      time.Since(startTime),
					FirstTokenMs:  nil,
				}, nil
			}
			return nil, transportErr
		}

		// 引用缓存不存在、上游网关持有缓存的账号不可用先于错误策略识别：错误策略会写临时不可调度，
		// 重试与换号也无法恢复。
		if passthrough, rebuilt := s.cachedContentPassthroughInLoop(ctx, account, resp); passthrough {
			resp = rebuilt
			break
		} else {
			resp = rebuilt
		}

		// 错误策略优先：匹配则跳过重试直接处理。
		checked, rebuilt := s.checkErrorPolicyInLoop(ctx, account, resp, mappedModel)
		resp = rebuilt
		checkedPolicy = checked
		if checked != nil && *checked != ErrorPolicyNone {
			break
		}

		if resp.StatusCode >= 400 && s.shouldRetryGeminiUpstreamError(account, resp.StatusCode) {
			respBody := s.readUpstreamErrorBody(resp)
			_ = resp.Body.Close()
			// Don't treat insufficient-scope as transient.
			if resp.StatusCode == 403 && isGeminiInsufficientScope(resp.Header, respBody) {
				resp = &http.Response{
					StatusCode: resp.StatusCode,
					Header:     resp.Header.Clone(),
					Body:       io.NopCloser(bytes.NewReader(respBody)),
				}
				break
			}
			if resp.StatusCode == 429 {
				s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
			}
			if attempt < geminiMaxRetries {
				upstreamReqID := resp.Header.Get(requestIDHeader)
				if upstreamReqID == "" {
					upstreamReqID = resp.Header.Get("x-goog-request-id")
				}
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  upstreamReqID,
					Kind:               "retry",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				logger.LegacyPrintf("service.gemini_messages_compat", "Gemini account %d: upstream status %d, retry %d/%d", account.ID, resp.StatusCode, attempt, geminiMaxRetries)
				sleepGeminiBackoff(attempt)
				continue
			}
			if action == "countTokens" {
				estimated := estimateGeminiCountTokens(body)
				c.JSON(http.StatusOK, map[string]any{"totalTokens": estimated})
				return &ForwardResult{
					RequestID:     "",
					Usage:         ClaudeUsage{},
					Model:         originalModel,
					UpstreamModel: mappedModel,
					Stream:        false,
					Duration:      time.Since(startTime),
					FirstTokenMs:  nil,
				}, nil
			}
			// Final attempt: surface the upstream error body (passed through below) instead of a generic retry error.
			resp = &http.Response{
				StatusCode: resp.StatusCode,
				Header:     resp.Header.Clone(),
				Body:       io.NopCloser(bytes.NewReader(respBody)),
			}
			break
		}

		break
	}
	defer func() { _ = resp.Body.Close() }()

	requestID := resp.Header.Get(requestIDHeader)
	if requestID == "" {
		requestID = resp.Header.Get("x-goog-request-id")
	}
	if requestID != "" {
		c.Header("x-request-id", requestID)
	}

	isOAuth := account.Type == AccountTypeOAuth

	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		// 引用缓存不存在是请求问题：统一返回 403，不改账号状态、不换号。
		if isGeminiCachedContentNotFound(resp.StatusCode, respBody) {
			return nil, s.writeGeminiCachedContentNotFound(c, account, resp, respBody, requestID, isOAuth)
		}
		// 上游网关的限流 / 不可用只针对其持有缓存的账号：不改本账号状态，交由绑定请求的耗尽处理透传。
		if isGeminiBoundCacheUpstreamPassthrough(ctx, account, resp.StatusCode) {
			return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: respBody, BoundUpstreamPassthrough: true}
		}
		// Best-effort fallback for OAuth tokens missing AI Studio scopes when calling countTokens.
		// This avoids Gemini SDKs failing hard during preflight token counting.
		// Checked before error policy so it always works regardless of custom error codes.
		if action == "countTokens" && isOAuth && isGeminiInsufficientScope(resp.Header, respBody) {
			estimated := estimateGeminiCountTokens(body)
			c.JSON(http.StatusOK, map[string]any{"totalTokens": estimated})
			return &ForwardResult{
				RequestID:       requestID,
				UpstreamHeaders: resp.Header,
				Usage:           ClaudeUsage{},
				Model:           originalModel,
				UpstreamModel:   mappedModel,
				Stream:          false,
				Duration:        time.Since(startTime),
				FirstTokenMs:    nil,
			}, nil
		}

		// 统一错误策略：自定义错误码 + 临时不可调度
		if s.rateLimitService != nil {
			policy := s.finalErrorPolicy(ctx, account, resp.StatusCode, respBody, mappedModel, checkedPolicy)
			switch policy {
			case ErrorPolicySkipped:
				if failoverErr := s.skippedErrorPolicyFailoverError(c, account, resp.StatusCode, respBody, requestID); failoverErr != nil {
					return nil, failoverErr
				}
				if account.IsCustomErrorCodesEnabled() {
					return nil, s.writeGeminiCustomCodeSkippedError(c, account, resp.StatusCode, requestID, respBody, func() {
						_ = s.writeGoogleError(c, http.StatusInternalServerError, geminiCustomCodeSkippedClientMessage)
					})
				}
				// 池模式：客户端写出与 ErrorPolicyNone 相同（状态码/响应体保真），仅跳过账号状态标记。
				return nil, s.writeGeminiNativeUpstreamError(c, account, resp, respBody, requestID, isOAuth)
			case ErrorPolicyMatched, ErrorPolicyTempUnscheduled:
				if policy == ErrorPolicyMatched {
					s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
				}
				evBody := unwrapIfNeeded(isOAuth, respBody)
				upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(evBody))
				upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(evBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  requestID,
					Kind:               "failover",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})
				return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: respBody}
			}
		}

		// ErrorPolicyNone → 原有逻辑
		s.handleGeminiUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
		// 精确匹配服务端配置类 400 错误，触发 failover + 临时封禁
		if resp.StatusCode == http.StatusBadRequest {
			msg400 := strings.ToLower(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
			if isGoogleProjectConfigError(msg400) {
				evBody := unwrapIfNeeded(isOAuth, respBody)
				upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(evBody)))
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(evBody), maxBytes)
				}
				log.Printf("[Gemini] status=400 google_config_error failover=true upstream_message=%q account=%d", upstreamMsg, account.ID)
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsUpstreamProxyID(account),
					ProxyName:          opsUpstreamProxyName(account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  requestID,
					Kind:               "failover",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})
				return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: evBody, RetryableOnSameAccount: true}
			}
		}
		if s.shouldFailoverGeminiUpstreamError(resp.StatusCode) {
			evBody := unwrapIfNeeded(isOAuth, respBody)
			upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(evBody))
			upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
			upstreamDetail := ""
			if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
				maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
				if maxBytes <= 0 {
					maxBytes = 2048
				}
				upstreamDetail = truncateString(string(evBody), maxBytes)
			}
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  requestID,
				Kind:               "failover",
				Message:            upstreamMsg,
				Detail:             upstreamDetail,
			})
			return nil, &UpstreamFailoverError{StatusCode: resp.StatusCode, ResponseBody: evBody}
		}

		return nil, s.writeGeminiNativeUpstreamError(c, account, resp, respBody, requestID, isOAuth)
	}

	var usage *ClaudeUsage
	var firstTokenMs *int
	clientDisconnect := false
	streamFinished := false

	if stream {
		streamRes, err := s.handleNativeStreamingResponse(c, resp, startTime, isOAuth, account, requestID)
		if err != nil {
			return nil, err
		}
		usage = streamRes.usage
		firstTokenMs = streamRes.firstTokenMs
		clientDisconnect = streamRes.clientDisconnect
		streamFinished = streamRes.finished
	} else {
		if useUpstreamStream {
			var best geminiResponseSignal
			collected, usageObj, stats, err := collectGeminiSSEObserved(resp.Body, isOAuth, func(rawBytes []byte) {
				if sig, ok := detectGeminiResponseSignal(rawBytes); ok && sig.Kind > best.Kind {
					best = sig
				}
			})
			if err != nil {
				return nil, s.writeGoogleError(c, http.StatusBadGateway, infraerrors.UpstreamStreamReadFailed)
			}
			s.finalizeGeminiSSESignal(c, account, false, requestID, best, stats.dataEvents > 0, stats.fallback)
			b, _ := json.Marshal(collected)
			upstreamResponseModelObserverFromContext(c).ObserveGemini(b)
			observeGeminiImageOutputs(c, b)
			c.Data(http.StatusOK, "application/json", b)
			usage = usageObj
		} else {
			usageResp, err := s.handleNativeNonStreamingResponse(c, resp, isOAuth, account, requestID)
			if err != nil {
				return nil, err
			}
			usage = usageResp
		}
	}

	if usage == nil {
		usage = &ClaudeUsage{}
	}

	// 图片生成计费
	imageInputSize := s.extractImageInputSize(body)
	imageSize := normalizeOpenAIImageSizeTier(imageInputSize)
	imageCount := resolveGeminiImageCount(c, originalModel, mappedModel)
	// 客户端在收到结束分片前断开时只计已送达的图片。
	if clientDisconnect && !streamFinished {
		imageCount = observedGeminiImageOutputs(c)
	}

	return &ForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         *usage,
		Model:                         originalModel,
		UpstreamModel:                 mappedModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		Stream:                        stream,
		ReasoningEffort:               extractGeminiReasoningEffortFromBody(body),
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
		ClientDisconnect:              clientDisconnect,
		ImageCount:                    imageCount,
		ImageSize:                     imageSize,
		ImageInputSize:                imageInputSize,
	}, nil
}

// checkErrorPolicyInLoop 在重试循环内对上游错误响应检查错误策略，resp 已重建可直接使用。
// checked 为 nil 表示未检查（非错误响应或未配置限流服务）；否则指向检查结果，
// 非 ErrorPolicyNone 时调用者应 break 并由循环外的错误处理复用该结果。
func (s *GeminiMessagesCompatService) checkErrorPolicyInLoop(
	ctx context.Context, account *Account, resp *http.Response, mappedModel string,
) (checked *ErrorPolicyResult, rebuilt *http.Response) {
	if resp.StatusCode < 400 || s.rateLimitService == nil {
		return nil, resp
	}
	body := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	rebuilt = &http.Response{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
	policy := s.rateLimitService.CheckErrorPolicy(ctx, account, resp.StatusCode, body, mappedModel)
	return &policy, rebuilt
}

// finalErrorPolicy 返回循环外处理最终上游错误响应时使用的错误策略。每个上游响应只检查一次：
// 错误策略检查会触发临时不可调度规则，并据账号上已记录的 401 暂停把 401 升级为 error。
// checked 非 nil 时它就是重试循环内对同一响应的检查结果，直接复用；否则在此检查。
// 调用方保证 s.rateLimitService 非 nil。
func (s *GeminiMessagesCompatService) finalErrorPolicy(
	ctx context.Context, account *Account, statusCode int, body []byte, mappedModel string, checked *ErrorPolicyResult,
) ErrorPolicyResult {
	if checked != nil {
		return *checked
	}
	return s.rateLimitService.CheckErrorPolicy(ctx, account, statusCode, body, mappedModel)
}

// cachedContentPassthroughInLoop 判断上游响应是否跳过同号重试与错误策略直接处理：引用缓存不存在，
// 或绑定缓存的请求在上游网关账号上收到的 429 / 5xx。读取过的响应体以内存副本重建。
func (s *GeminiMessagesCompatService) cachedContentPassthroughInLoop(ctx context.Context, account *Account, resp *http.Response) (passthrough bool, rebuilt *http.Response) {
	if isGeminiBoundCacheUpstreamPassthrough(ctx, account, resp.StatusCode) {
		return true, resp
	}
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
	default:
		return false, resp
	}
	body := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	rebuilt = &http.Response{
		StatusCode: resp.StatusCode,
		Header:     resp.Header.Clone(),
		Body:       io.NopCloser(bytes.NewReader(body)),
	}
	return isGeminiCachedContentNotFound(resp.StatusCode, body), rebuilt
}

func (s *GeminiMessagesCompatService) shouldRetryGeminiUpstreamError(account *Account, statusCode int) bool {
	switch statusCode {
	case 429, 500, 502, 503, 504, 529:
		return true
	case 403:
		// GeminiCli OAuth occasionally returns 403 transiently (activation/quota propagation); allow retry.
		if account == nil || account.Type != AccountTypeOAuth {
			return false
		}
		oauthType := strings.ToLower(strings.TrimSpace(account.GetCredential("oauth_type")))
		if oauthType == "" && strings.TrimSpace(account.GetCredential("project_id")) != "" {
			// Legacy/implicit Code Assist OAuth accounts.
			oauthType = "code_assist"
		}
		return oauthType == "code_assist"
	default:
		return false
	}
}

func (s *GeminiMessagesCompatService) shouldFailoverGeminiUpstreamError(statusCode int) bool {
	switch statusCode {
	case 401, 403, 404, 429, 529:
		return true
	default:
		return statusCode >= 500
	}
}

// skippedErrorPolicyFailoverError 命中 ErrorPolicySkipped（池模式、或自定义错误码未命中）
// 时构造 failover 错误：可 failover 的状态码返回 UpstreamFailoverError，交给 handler 层换号
// （池模式账号按 pool_mode_retry_count 先同账号重试）；返回 nil 表示状态码不可 failover，
// 由调用方决定客户端写出。Skipped 只豁免账号状态标记，不豁免换号，与 OpenAI 网关路径一致。
func (s *GeminiMessagesCompatService) skippedErrorPolicyFailoverError(c *gin.Context, account *Account, statusCode int, respBody []byte, upstreamRequestID string) *UpstreamFailoverError {
	if !s.shouldFailoverGeminiUpstreamError(statusCode) {
		return nil
	}
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(respBody)))
	upstreamDetail := s.upstreamErrorDetail(respBody)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: statusCode,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "failover",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	return &UpstreamFailoverError{
		StatusCode:             statusCode,
		ResponseBody:           respBody,
		RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(statusCode),
	}
}

// geminiCustomCodeSkippedClientMessage 自定义错误码未命中时对客户端隐藏上游细节的固定文案，
// 与 OpenAI 网关路径同场景的文案一致，复用 UpstreamGatewayError 常量避免裸串。
const geminiCustomCodeSkippedClientMessage = infraerrors.UpstreamGatewayError

// upstreamErrorDetail 按配置截断上游错误响应体，用于 ops 错误日志的 Detail 字段；
// 未开启 LogUpstreamErrorBody 时返回空。
func (s *GeminiMessagesCompatService) upstreamErrorDetail(body []byte) string {
	if s.cfg == nil || !s.cfg.Gateway.LogUpstreamErrorBody {
		return ""
	}
	maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
	if maxBytes <= 0 {
		maxBytes = 2048
	}
	return truncateString(string(body), maxBytes)
}

// writeGeminiCustomCodeSkippedError 处理自定义错误码未命中且不可 failover 的上游错误：
// 客户端统一收到 500 + 固定文案（由 write 按端点格式写出），不透传上游细节；
// 上游真实状态码与错误信息仅记录到 ops 错误日志。
func (s *GeminiMessagesCompatService) writeGeminiCustomCodeSkippedError(c *gin.Context, account *Account, upstreamStatus int, upstreamRequestID string, body []byte, write func()) error {
	upstreamMsg := sanitizeUpstreamErrorMessage(strings.TrimSpace(extractUpstreamErrorMessage(body)))
	upstreamDetail := s.upstreamErrorDetail(body)
	setOpsUpstreamError(c, upstreamStatus, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: upstreamStatus,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	write()
	if upstreamMsg == "" {
		return fmt.Errorf("gemini upstream error: %d (not in custom error codes)", upstreamStatus)
	}
	return fmt.Errorf("gemini upstream error: %d (not in custom error codes) message=%s", upstreamStatus, upstreamMsg)
}

// writeGeminiNativeUpstreamError 将不可 failover 的上游错误按原始状态码与响应体透传给客户端，
// 并记录 ops 错误事件。状态码保真：下游据此区分请求级错误与可重试的链路故障。
func (s *GeminiMessagesCompatService) writeGeminiNativeUpstreamError(c *gin.Context, account *Account, resp *http.Response, respBody []byte, requestID string, isOAuth bool) error {
	respBody = unwrapIfNeeded(isOAuth, respBody)
	upstreamMsg := s.recordGeminiNativeUpstreamError(c, account, resp.StatusCode, respBody, requestID)

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	MarkResponseCommitted(c)
	c.Data(resp.StatusCode, contentType, respBody)
	if upstreamMsg == "" {
		return fmt.Errorf("gemini upstream error: %d", resp.StatusCode)
	}
	return fmt.Errorf("gemini upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
}

// writeGeminiCachedContentNotFound 记录上游原始错误，并向客户端统一返回缓存不存在的 403：
// 各上游的响应形态不同，且 Vertex 的文案含上游缓存资源 ID。失败由请求引用的缓存决定，ops 按客户端请求错误统计。
func (s *GeminiMessagesCompatService) writeGeminiCachedContentNotFound(c *gin.Context, account *Account, resp *http.Response, respBody []byte, requestID string, isOAuth bool) error {
	respBody = unwrapIfNeeded(isOAuth, respBody)
	upstreamMsg := s.recordGeminiNativeUpstreamError(c, account, resp.StatusCode, respBody, requestID)
	MarkOpsRequestScopedError(c, "permission_error")
	MarkResponseCommitted(c)
	c.Data(http.StatusForbidden, "application/json", []byte(GeminiCachedContentNotFoundResponse))
	return fmt.Errorf("gemini upstream error: %d message=%s", resp.StatusCode, upstreamMsg)
}

// recordGeminiNativeUpstreamError 把上游错误响应登记到 ops 上下文，返回脱敏后的上游错误文案。
func (s *GeminiMessagesCompatService) recordGeminiNativeUpstreamError(c *gin.Context, account *Account, statusCode int, respBody []byte, requestID string) string {
	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	upstreamDetail := s.upstreamErrorDetail(respBody)
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini] native upstream error %d: %s", statusCode, truncateForLog(respBody, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes))
	}
	setOpsUpstreamError(c, statusCode, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: statusCode,
		UpstreamRequestID:  requestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	return upstreamMsg
}

func sleepGeminiBackoff(attempt int) {
	delay := geminiRetryBaseDelay * time.Duration(1<<uint(attempt-1))
	if delay > geminiRetryMaxDelay {
		delay = geminiRetryMaxDelay
	}

	// +/- 20% jitter
	r := mathrand.New(mathrand.NewSource(time.Now().UnixNano()))
	jitter := time.Duration(float64(delay) * 0.2 * (r.Float64()*2 - 1))
	sleepFor := delay + jitter
	if sleepFor < 0 {
		sleepFor = 0
	}
	time.Sleep(sleepFor)
}

var (
	sensitiveQueryParamRegex = regexp.MustCompile(`(?i)([?&](?:key|client_secret|access_token|refresh_token)=)[^&"\s]+`)
	retryInRegex             = regexp.MustCompile(`Please retry in ([0-9.]+)s`)
)

func sanitizeUpstreamErrorMessage(msg string) string {
	if msg == "" {
		return msg
	}
	return sensitiveQueryParamRegex.ReplaceAllString(msg, `$1***`)
}

func (s *GeminiMessagesCompatService) writeGeminiMappedError(c *gin.Context, account *Account, upstreamStatus int, upstreamRequestID string, body []byte) error {
	MarkResponseCommitted(c)
	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(body))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(body), maxBytes)
	}
	setOpsUpstreamError(c, upstreamStatus, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: upstreamStatus,
		UpstreamRequestID:  upstreamRequestID,
		Kind:               "http_error",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})

	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini] upstream error %d: %s", upstreamStatus, truncateForLog(body, s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes))
	}

	if status, errType, errMsg, matched := applyErrorPassthroughRule(
		c,
		PlatformGemini,
		upstreamStatus,
		body,
		http.StatusBadGateway,
		"upstream_error",
		infraerrors.UpstreamRequestFailed,
	); matched {
		c.JSON(status, gin.H{
			"type":  "error",
			"error": gin.H{"type": errType, "message": errMsg},
		})
		if upstreamMsg == "" {
			upstreamMsg = errMsg
		}
		if upstreamMsg == "" {
			return fmt.Errorf("upstream error: %d (passthrough rule matched)", upstreamStatus)
		}
		return fmt.Errorf("upstream error: %d (passthrough rule matched) message=%s", upstreamStatus, upstreamMsg)
	}

	var statusCode int
	var errType, errMsg string

	if mapped := mapGeminiErrorBodyToClaudeError(body); mapped != nil {
		errType = mapped.Type
		if mapped.Message != "" {
			errMsg = mapped.Message
		}
		if mapped.StatusCode > 0 {
			statusCode = mapped.StatusCode
		}
	}

	switch upstreamStatus {
	case 400:
		if statusCode == 0 {
			statusCode = http.StatusBadRequest
		}
		if errType == "" {
			errType = "invalid_request_error"
		}
		// 400 是确定性的请求错误：回传上游 message（已脱敏），客户端据此定位非法字段。
		if errMsg == "" {
			errMsg = upstreamMsg
		}
		if errMsg == "" {
			errMsg = infraerrors.InvalidRequest
		}
	case 401:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			errType = "authentication_error"
		}
		if errMsg == "" {
			errMsg = infraerrors.UpstreamAuthFailed
		}
	case 403:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			errType = "permission_error"
		}
		if errMsg == "" {
			errMsg = infraerrors.UpstreamForbidden
		}
	case 404:
		if statusCode == 0 {
			statusCode = http.StatusNotFound
		}
		if errType == "" {
			errType = "not_found_error"
		}
		if errMsg == "" {
			errMsg = infraerrors.ResourceNotFound
		}
	case 429:
		if statusCode == 0 {
			statusCode = http.StatusTooManyRequests
		}
		if errType == "" {
			errType = "rate_limit_error"
		}
		if errMsg == "" {
			errMsg = infraerrors.UpstreamRateLimited
		}
	case 529:
		if statusCode == 0 {
			statusCode = http.StatusServiceUnavailable
		}
		if errType == "" {
			errType = "overloaded_error"
		}
		if errMsg == "" {
			errMsg = infraerrors.UpstreamOverloaded
		}
	case 500, 502, 503, 504:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			switch upstreamStatus {
			case 504:
				errType = "timeout_error"
			case 503:
				errType = "overloaded_error"
			default:
				errType = "api_error"
			}
		}
		if errMsg == "" {
			errMsg = infraerrors.UpstreamUnavailable
		}
	default:
		if statusCode == 0 {
			statusCode = http.StatusBadGateway
		}
		if errType == "" {
			errType = "upstream_error"
		}
		if errMsg == "" {
			errMsg = infraerrors.UpstreamRequestFailed
		}
	}

	c.JSON(statusCode, gin.H{
		"type":  "error",
		"error": gin.H{"type": errType, "message": errMsg},
	})
	if upstreamMsg == "" {
		return fmt.Errorf("upstream error: %d", upstreamStatus)
	}
	return fmt.Errorf("upstream error: %d message=%s", upstreamStatus, upstreamMsg)
}

type claudeErrorMapping struct {
	Type       string
	Message    string
	StatusCode int
}

func mapGeminiErrorBodyToClaudeError(body []byte) *claudeErrorMapping {
	if len(body) == 0 {
		return nil
	}

	var parsed struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	if strings.TrimSpace(parsed.Error.Status) == "" && parsed.Error.Code == 0 && strings.TrimSpace(parsed.Error.Message) == "" {
		return nil
	}

	mapped := &claudeErrorMapping{
		Type:    mapGeminiStatusToClaudeErrorType(parsed.Error.Status),
		Message: "",
	}
	if mapped.Type == "" {
		mapped.Type = "upstream_error"
	}

	switch strings.ToUpper(strings.TrimSpace(parsed.Error.Status)) {
	case "INVALID_ARGUMENT":
		mapped.StatusCode = http.StatusBadRequest
	case "NOT_FOUND":
		mapped.StatusCode = http.StatusNotFound
	case "RESOURCE_EXHAUSTED":
		mapped.StatusCode = http.StatusTooManyRequests
	default:
		// Keep StatusCode unset and let HTTP status mapping decide.
	}

	// Keep messages generic by default; upstream error message can be long or include sensitive fragments.
	return mapped
}

func mapGeminiStatusToClaudeErrorType(status string) string {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "INVALID_ARGUMENT":
		return "invalid_request_error"
	case "PERMISSION_DENIED":
		return "permission_error"
	case "NOT_FOUND":
		return "not_found_error"
	case "RESOURCE_EXHAUSTED":
		return "rate_limit_error"
	case "UNAUTHENTICATED":
		return "authentication_error"
	case "UNAVAILABLE":
		return "overloaded_error"
	case "INTERNAL":
		return "api_error"
	case "DEADLINE_EXCEEDED":
		return "timeout_error"
	default:
		return ""
	}
}

type geminiStreamResult struct {
	usage            *ClaudeUsage
	firstTokenMs     *int
	clientDisconnect bool // 客户端在流式传输中途断开，结果为断开前已收集的部分
	finished         bool // 断开前已收到上游 finishReason
}

func (s *GeminiMessagesCompatService) handleNonStreamingResponse(c *gin.Context, resp *http.Response, originalModel string) (*ClaudeUsage, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", infraerrors.UpstreamResponseReadFailed)
	}

	unwrappedBody, err := unwrapGeminiResponse(body)
	if err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", infraerrors.UpstreamResponseParseFailed)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveGemini(unwrappedBody)
	observeGeminiImageOutputs(c, unwrappedBody)

	var geminiResp map[string]any
	if err := json.Unmarshal(unwrappedBody, &geminiResp); err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadGateway, "upstream_error", infraerrors.UpstreamResponseParseFailed)
	}

	claudeResp, usage := convertGeminiToClaudeMessage(geminiResp, originalModel, unwrappedBody, false)
	c.JSON(http.StatusOK, claudeResp)

	return usage, nil
}

func (s *GeminiMessagesCompatService) handleStreamingResponse(c *gin.Context, resp *http.Response, startTime time.Time, originalModel string) (*geminiStreamResult, error) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	messageID := generateAnthropicMsgID()
	messageStart := map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            messageID,
			"type":          "message",
			"role":          "assistant",
			"model":         originalModel,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  0,
				"output_tokens": 0,
			},
		},
	}
	writeSSE(c.Writer, "message_start", messageStart)
	flusher.Flush()

	var firstTokenMs *int
	var usage ClaudeUsage
	finishReason := ""
	sawToolUse := false

	nextBlockIndex := 0
	openBlockIndex := -1
	openBlockType := ""
	seenText := ""
	seenThought := ""
	tracker := &geminiToolCallTracker{index: -1, nextIndex: &nextBlockIndex}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			if geminiStreamAbortedWithBillableOutput(c, err, &usage) {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] Client disconnected during messages stream, billing collected usage: %v", err)
				return &geminiStreamResult{
					usage:            &usage,
					firstTokenMs:     firstTokenMs,
					clientDisconnect: true,
					finished:         finishReason != "",
				}, nil
			}
			return nil, fmt.Errorf("stream read error: %w", err)
		}

		if !strings.HasPrefix(line, "data:") {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			if errors.Is(err, io.EOF) {
				break
			}
			continue
		}

		unwrappedBytes, err := unwrapGeminiResponse([]byte(payload))
		if err != nil {
			continue
		}
		observer := upstreamResponseModelObserverFromContext(c)
		if observer == nil {
			observer = beginUpstreamResponseModelObservation(c)
		}
		observer.ObserveGemini(unwrappedBytes)
		observeGeminiImageOutputs(c, unwrappedBytes)

		var geminiResp map[string]any
		if err := json.Unmarshal(unwrappedBytes, &geminiResp); err != nil {
			continue
		}

		if fr := extractGeminiFinishReason(geminiResp); fr != "" {
			finishReason = fr
		}

		parts := extractGeminiParts(geminiResp)
		tracker.beginResponse()
		for _, part := range parts {
			if text, ok := part["text"].(string); ok && isGeminiThoughtPart(part) {
				delta, newSeen := computeGeminiTextDelta(seenThought, text)
				seenThought = newSeen
				if delta == "" {
					continue
				}
				if toolIdx := tracker.close(); toolIdx >= 0 {
					writeSSE(c.Writer, "content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": toolIdx,
					})
				}
				if openBlockType != "thinking" {
					if openBlockIndex >= 0 {
						writeSSE(c.Writer, "content_block_stop", map[string]any{
							"type":  "content_block_stop",
							"index": openBlockIndex,
						})
					}
					openBlockType = "thinking"
					openBlockIndex = nextBlockIndex
					nextBlockIndex++
					writeSSE(c.Writer, "content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": openBlockIndex,
						"content_block": map[string]any{
							"type":      "thinking",
							"thinking":  "",
							"signature": "",
						},
					})
				}
				if firstTokenMs == nil {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
				writeSSE(c.Writer, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": openBlockIndex,
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": delta,
					},
				})
				flusher.Flush()
				continue
			}
			if text, ok := part["text"].(string); ok && text != "" {
				// Close an open tool_use block before starting text, mirroring
				// the functionCall branch (which closes open text blocks) and
				// the chat-completions sibling's closeOpenTool(). Otherwise a
				// tool→text sequence keeps the tool_use block open while the
				// text block starts, emitting overlapping Anthropic content
				// blocks that violate the SSE contract.
				if toolIdx := tracker.close(); toolIdx >= 0 {
					writeSSE(c.Writer, "content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": toolIdx,
					})
				}

				delta, newSeen := computeGeminiTextDelta(seenText, text)
				seenText = newSeen
				if delta == "" {
					continue
				}

				if openBlockType != "text" {
					if openBlockIndex >= 0 {
						writeSSE(c.Writer, "content_block_stop", map[string]any{
							"type":  "content_block_stop",
							"index": openBlockIndex,
						})
					}
					openBlockType = "text"
					openBlockIndex = nextBlockIndex
					nextBlockIndex++
					writeSSE(c.Writer, "content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": openBlockIndex,
						"content_block": map[string]any{
							"type": "text",
							"text": "",
						},
					})
				}

				if firstTokenMs == nil {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
				writeSSE(c.Writer, "content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": openBlockIndex,
					"delta": map[string]any{
						"type": "text_delta",
						"text": delta,
					},
				})
				flusher.Flush()
				continue
			}

			if fc, ok := part["functionCall"].(map[string]any); ok && fc != nil {
				name, _ := fc["name"].(string)
				callID, _ := fc["id"].(string)
				argsText := geminiToolArgsText(fc["args"])
				if strings.TrimSpace(name) == "" {
					name = "tool"
				}

				// Close any open text block before tool_use.
				if openBlockIndex >= 0 {
					writeSSE(c.Writer, "content_block_stop", map[string]any{
						"type":  "content_block_stop",
						"index": openBlockIndex,
					})
					openBlockIndex = -1
					openBlockType = ""
				}

				d := tracker.handle(name, callID, argsText)
				switch d.action {
				case geminiToolCallNew:
					if d.closeIndex >= 0 {
						writeSSE(c.Writer, "content_block_stop", map[string]any{
							"type":  "content_block_stop",
							"index": d.closeIndex,
						})
					}
					writeSSE(c.Writer, "content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": d.index,
						"content_block": map[string]any{
							"type":  "tool_use",
							"id":    d.id,
							"name":  d.name,
							"input": map[string]any{},
						},
					})
					sawToolUse = true
				case geminiToolCallContinue, geminiToolCallIgnore:
					// No block lifecycle event; only a delta may follow.
				}
				if d.delta != "" {
					writeSSE(c.Writer, "content_block_delta", map[string]any{
						"type":  "content_block_delta",
						"index": d.index,
						"delta": map[string]any{
							"type":         "input_json_delta",
							"partial_json": d.delta,
						},
					})
				}
				flusher.Flush()
			}
		}

		if u := extractGeminiUsage(unwrappedBytes); u != nil {
			usage = *u
		}

		// Process the final unterminated line at EOF as well.
		if errors.Is(err, io.EOF) {
			break
		}
	}

	if openBlockIndex >= 0 {
		writeSSE(c.Writer, "content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": openBlockIndex,
		})
	}
	if toolIdx := tracker.close(); toolIdx >= 0 {
		writeSSE(c.Writer, "content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": toolIdx,
		})
	}

	stopReason := mapGeminiFinishReasonToClaudeStopReason(finishReason)
	if sawToolUse {
		stopReason = "tool_use"
	}

	usageObj := map[string]any{
		"output_tokens": usage.OutputTokens,
	}
	if usage.InputTokens > 0 {
		usageObj["input_tokens"] = usage.InputTokens
	}
	writeSSE(c.Writer, "message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": usageObj,
	})
	writeSSE(c.Writer, "message_stop", map[string]any{
		"type": "message_stop",
	})
	flusher.Flush()

	return &geminiStreamResult{usage: &usage, firstTokenMs: firstTokenMs}, nil
}

func writeSSE(w io.Writer, event string, data any) {
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	b, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// generateAnthropicMsgID 生成 Anthropic 官方格式的 message ID：msg_01 + 22 位 Base62
func generateAnthropicMsgID() string {
	const charset = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const idLen = 22
	randomBytes := make([]byte, idLen)
	if _, err := rand.Read(randomBytes); err != nil {
		return "msg_01" + randomHex(11)
	}
	b := make([]byte, idLen)
	for i := range b {
		b[i] = charset[int(randomBytes[i])%len(charset)]
	}
	return "msg_01" + string(b)
}

func (s *GeminiMessagesCompatService) writeClaudeError(c *gin.Context, status int, errType, message string) error {
	MarkResponseCommitted(c)
	c.JSON(status, gin.H{
		"type":  "error",
		"error": gin.H{"type": errType, "message": message},
	})
	return fmt.Errorf("%s", message)
}

func (s *GeminiMessagesCompatService) writeGoogleError(c *gin.Context, status int, message string) error {
	MarkResponseCommitted(c)
	c.JSON(status, gin.H{
		"error": gin.H{
			"code":    status,
			"message": message,
			"status":  googleapi.HTTPStatusToGoogleStatus(status),
		},
	})
	return fmt.Errorf("%s", message)
}

func unwrapIfNeeded(isOAuth bool, raw []byte) []byte {
	if !isOAuth {
		return raw
	}
	inner, err := unwrapGeminiResponse(raw)
	if err != nil {
		return raw
	}
	return inner
}

func collectGeminiSSE(body io.Reader, isOAuth bool) (map[string]any, *ClaudeUsage, error) {
	collected, usage, _, err := collectGeminiSSEObserved(body, isOAuth, nil)
	return collected, usage, err
}

// geminiSSECollectStats 记录一次 SSE 聚合读到的 data 事件数，以及非 data 行的兜底内容。
type geminiSSECollectStats struct {
	dataEvents int
	fallback   *geminiSSEFallbackBody
}

// collectGeminiSSEObserved 在聚合的同时把每个解包后的事件原文交给 observe（可为 nil）。
func collectGeminiSSEObserved(body io.Reader, isOAuth bool, observe func(rawBytes []byte)) (map[string]any, *ClaudeUsage, geminiSSECollectStats, error) {
	reader := bufio.NewReader(body)

	var last map[string]any
	var lastWithParts map[string]any
	var collectedTextParts []string // Collect all text parts for aggregation
	usage := &ClaudeUsage{}
	stats := geminiSSECollectStats{fallback: &geminiSSEFallbackBody{}}

	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(trimmed, "data:") {
				if stats.dataEvents == 0 {
					stats.fallback.AddLine(trimmed)
				}
			} else {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				switch payload {
				case "", "[DONE]":
					if payload == "[DONE]" {
						return mergeCollectedTextParts(pickGeminiCollectResult(last, lastWithParts), collectedTextParts), usage, stats, nil
					}
				default:
					var parsed map[string]any
					var rawBytes []byte
					if isOAuth {
						innerBytes, err := unwrapGeminiResponse([]byte(payload))
						if err == nil {
							rawBytes = innerBytes
							_ = json.Unmarshal(innerBytes, &parsed)
						}
					} else {
						rawBytes = []byte(payload)
						_ = json.Unmarshal(rawBytes, &parsed)
					}
					if len(rawBytes) > 0 {
						stats.dataEvents++
						if observe != nil {
							observe(rawBytes)
						}
					}
					if parsed != nil {
						last = parsed
						if u := extractGeminiUsage(rawBytes); u != nil {
							usage = u
						}
						if parts := extractGeminiParts(parsed); len(parts) > 0 {
							lastWithParts = parsed
							// Collect text from each part for aggregation
							for _, part := range parts {
								if text, ok := part["text"].(string); ok && text != "" {
									collectedTextParts = append(collectedTextParts, text)
								}
							}
						}
					}
				}
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, stats, err
		}
	}

	return mergeCollectedTextParts(pickGeminiCollectResult(last, lastWithParts), collectedTextParts), usage, stats, nil
}

func pickGeminiCollectResult(last map[string]any, lastWithParts map[string]any) map[string]any {
	if lastWithParts != nil {
		return lastWithParts
	}
	if last != nil {
		return last
	}
	return map[string]any{}
}

// mergeCollectedTextParts merges all collected text chunks into the final response.
// This fixes the issue where non-streaming responses only returned the last chunk
// instead of the complete aggregated text.
func mergeCollectedTextParts(response map[string]any, textParts []string) map[string]any {
	if len(textParts) == 0 {
		return response
	}

	// Join all text parts
	mergedText := strings.Join(textParts, "")

	// Deep copy response
	result := make(map[string]any)
	for k, v := range response {
		result[k] = v
	}

	// Get or create candidates
	candidates, ok := result["candidates"].([]any)
	if !ok || len(candidates) == 0 {
		candidates = []any{map[string]any{}}
	}

	// Get first candidate
	candidate, ok := candidates[0].(map[string]any)
	if !ok {
		candidate = make(map[string]any)
		candidates[0] = candidate
	}

	// Get or create content
	content, ok := candidate["content"].(map[string]any)
	if !ok {
		content = map[string]any{"role": "model"}
		candidate["content"] = content
	}

	// Get existing parts
	existingParts, ok := content["parts"].([]any)
	if !ok {
		existingParts = []any{}
	}

	// Find and update first text part, or create new one
	newParts := make([]any, 0, len(existingParts)+1)
	textUpdated := false

	for _, p := range existingParts {
		pm, ok := p.(map[string]any)
		if !ok {
			newParts = append(newParts, p)
			continue
		}
		if _, hasText := pm["text"]; hasText && !textUpdated {
			// Replace with merged text
			newPart := make(map[string]any)
			for k, v := range pm {
				newPart[k] = v
			}
			newPart["text"] = mergedText
			newParts = append(newParts, newPart)
			textUpdated = true
		} else {
			newParts = append(newParts, pm)
		}
	}

	if !textUpdated {
		newParts = append([]any{map[string]any{"text": mergedText}}, newParts...)
	}

	content["parts"] = newParts
	result["candidates"] = candidates

	return result
}

type geminiNativeStreamResult struct {
	usage            *ClaudeUsage
	firstTokenMs     *int
	clientDisconnect bool // 客户端在流式传输中途断开，结果为断开前已收集的部分
	finished         bool // 断开前已收到上游 finishReason
}

func isGeminiInsufficientScope(headers http.Header, body []byte) bool {
	if strings.Contains(strings.ToLower(headers.Get("Www-Authenticate")), "insufficient_scope") {
		return true
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "insufficient authentication scopes") || strings.Contains(lower, "access_token_scope_insufficient")
}

// isGeminiCachedContentNotFound 识别请求引用的显式缓存不存在（含已过期、已删除、不属于当前项目）时上游的响应，
// 这类响应由请求的 cachedContent 决定，与账号凭据状态无关：
//   - AI Studio 及本系统网关：一律 403 "CachedContent not found (or permission denied)"；
//   - Vertex 生成请求：400 "Invalid resource state for cache content {id}."；
//   - Vertex 缓存资源 GET / PATCH / DELETE：404 "Cached content {id} is not found."。
func isGeminiCachedContentNotFound(statusCode int, body []byte) bool {
	lower := strings.ToLower(string(body))
	switch statusCode {
	case http.StatusForbidden:
		return strings.Contains(lower, "cachedcontent not found")
	case http.StatusBadRequest:
		return strings.Contains(lower, "invalid resource state for cache content")
	case http.StatusNotFound:
		return strings.Contains(lower, "cached content") && strings.Contains(lower, "not found")
	default:
		return false
	}
}

func estimateGeminiCountTokens(reqBody []byte) int {
	total := 0

	// systemInstruction.parts[].text
	gjson.GetBytes(reqBody, "systemInstruction.parts").ForEach(func(_, part gjson.Result) bool {
		if t := strings.TrimSpace(part.Get("text").String()); t != "" {
			total += estimateTokensForText(t)
		}
		return true
	})

	// contents[].parts[].text
	gjson.GetBytes(reqBody, "contents").ForEach(func(_, content gjson.Result) bool {
		content.Get("parts").ForEach(func(_, part gjson.Result) bool {
			if t := strings.TrimSpace(part.Get("text").String()); t != "" {
				total += estimateTokensForText(t)
			}
			return true
		})
		return true
	})

	if total < 0 {
		return 0
	}
	return total
}

func estimateTokensForText(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	runes := []rune(s)
	if len(runes) == 0 {
		return 0
	}
	ascii := 0
	for _, r := range runes {
		if r <= 0x7f {
			ascii++
		}
	}
	asciiRatio := float64(ascii) / float64(len(runes))
	if asciiRatio >= 0.8 {
		// Roughly 4 chars per token for English-like text.
		return (len(runes) + 3) / 4
	}
	// For CJK-heavy text, approximate 1 rune per token.
	return len(runes)
}

type UpstreamHTTPResult struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func (s *GeminiMessagesCompatService) handleNativeNonStreamingResponse(c *gin.Context, resp *http.Response, isOAuth bool, account *Account, upstreamRequestID string) (*ClaudeUsage, error) {
	if s.cfg != nil && s.cfg.Gateway.GeminiDebugResponseHeaders {
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ========== Response Headers ==========")
		for key, values := range resp.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-ratelimit") {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] %s: %v", key, values)
			}
		}
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ========================================")
	}

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}

	if isOAuth {
		unwrappedBody, uwErr := unwrapGeminiResponse(respBody)
		if uwErr == nil {
			respBody = unwrappedBody
		}
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveGemini(respBody)
	observeGeminiImageOutputs(c, respBody)
	if sig, ok := detectGeminiResponseSignalInBody(respBody); ok {
		s.markGeminiResponseSignal(c, account, sig, false, upstreamRequestID)
	} else if isGeminiEmptyResponseBody(respBody) {
		s.markGeminiEmptyResponse(c, account, false, upstreamRequestID)
	}

	responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(resp.StatusCode, contentType, respBody)

	if u := extractGeminiUsage(respBody); u != nil {
		return u, nil
	}
	return &ClaudeUsage{}, nil
}

func (s *GeminiMessagesCompatService) handleNativeStreamingResponse(c *gin.Context, resp *http.Response, startTime time.Time, isOAuth bool, account *Account, upstreamRequestID string) (*geminiNativeStreamResult, error) {
	if s.cfg != nil && s.cfg.Gateway.GeminiDebugResponseHeaders {
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ========== Streaming Response Headers ==========")
		for key, values := range resp.Header {
			if strings.HasPrefix(strings.ToLower(key), "x-ratelimit") {
				logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] %s: %v", key, values)
			}
		}
		logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] ====================================================")
	}

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}

	c.Status(resp.StatusCode)
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/event-stream; charset=utf-8"
	}
	c.Header("Content-Type", contentType)

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return nil, errors.New("streaming not supported")
	}

	reader := bufio.NewReader(resp.Body)
	usage := &ClaudeUsage{}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	var firstTokenMs *int
	var best geminiResponseSignal
	sawDataEvent := false
	fallback := &geminiSSEFallbackBody{}
	clientDisconnect := false
	finished := false

	for {
		line, err := reader.ReadString('\n')
		// 读错误时 line 是未以换行结尾的残行，不透传也不参与用量统计；EOF 时的末行完整有效。
		if len(line) > 0 && (err == nil || errors.Is(err, io.EOF)) {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				// Keepalive / done markers
				if payload == "" || payload == "[DONE]" {
					_, _ = io.WriteString(c.Writer, line)
					flusher.Flush()
				} else {
					var rawToWrite string
					rawToWrite = payload

					var rawBytes []byte
					if isOAuth {
						innerBytes, err := unwrapGeminiResponse([]byte(payload))
						if err == nil {
							rawToWrite = string(innerBytes)
							rawBytes = innerBytes
						}
					} else {
						rawBytes = []byte(payload)
					}

					sawDataEvent = true
					if sig, ok := detectGeminiResponseSignal(rawBytes); ok && sig.Kind > best.Kind {
						best = sig
					}
					if u := extractGeminiUsage(rawBytes); u != nil {
						usage = u
					}
					observer.ObserveGemini(rawBytes)
					observeGeminiImageOutputs(c, rawBytes)

					if gjson.GetBytes(rawBytes, "candidates.0.finishReason").String() != "" {
						finished = true
					}

					if firstTokenMs == nil {
						ms := int(time.Since(startTime).Milliseconds())
						firstTokenMs = &ms
					}

					if isOAuth {
						// SSE format requires double newline (\n\n) to separate events
						_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", rawToWrite)
					} else {
						// Pass-through for AI Studio responses.
						_, _ = io.WriteString(c.Writer, line)
					}
					flusher.Flush()
				}
			} else {
				if !sawDataEvent {
					fallback.AddLine(trimmed)
				}
				_, _ = io.WriteString(c.Writer, line)
				flusher.Flush()
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if !geminiStreamAbortedWithBillableOutput(c, err, usage) {
				return nil, err
			}
			clientDisconnect = true
			logger.LegacyPrintf("service.gemini_messages_compat", "[GeminiAPI] Client disconnected during native stream (account=%d), billing collected usage: %v", account.ID, err)
			break
		}
	}

	s.finalizeGeminiSSESignal(c, account, true, upstreamRequestID, best, sawDataEvent, fallback)

	return &geminiNativeStreamResult{usage: usage, firstTokenMs: firstTokenMs, clientDisconnect: clientDisconnect, finished: finished}, nil
}

// unwrapGeminiResponse 解包 Gemini OAuth 响应中的 response 字段
// 使用 gjson 零拷贝提取，避免完整 Unmarshal+Marshal
func unwrapGeminiResponse(raw []byte) ([]byte, error) {
	result := gjson.GetBytes(raw, "response")
	if result.Exists() && result.Type == gjson.JSON {
		return []byte(result.Raw), nil
	}
	return raw, nil
}

func convertGeminiToClaudeMessage(geminiResp map[string]any, originalModel string, rawData []byte, includeInlineData bool) (map[string]any, *ClaudeUsage) {
	usage := extractGeminiUsage(rawData)
	if usage == nil {
		usage = &ClaudeUsage{}
	}

	contentBlocks := make([]any, 0)
	sawToolUse := false
	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if cand, ok := candidates[0].(map[string]any); ok {
			if content, ok := cand["content"].(map[string]any); ok {
				if parts, ok := content["parts"].([]any); ok {
					for _, part := range parts {
						pm, ok := part.(map[string]any)
						if !ok {
							continue
						}
						if text, ok := pm["text"].(string); ok && text != "" {
							contentBlocks = append(contentBlocks, map[string]any{
								"type": "text",
								"text": text,
							})
						}
						if inlineData, ok := pm["inlineData"].(map[string]any); includeInlineData && ok {
							mimeType, _ := inlineData["mimeType"].(string)
							data, _ := inlineData["data"].(string)
							if isGeminiInlineImageMIMEType(mimeType) && isValidBase64(data) {
								contentBlocks = append(contentBlocks, map[string]any{
									"type": "text",
									"text": fmt.Sprintf("![image](data:%s;base64,%s)", mimeType, data),
								})
							}
						}
						if fc, ok := pm["functionCall"].(map[string]any); ok {
							name, _ := fc["name"].(string)
							if strings.TrimSpace(name) == "" {
								name = "tool"
							}
							args := fc["args"]
							sawToolUse = true
							contentBlocks = append(contentBlocks, map[string]any{
								"type":  "tool_use",
								"id":    "toolu_" + randomHex(8),
								"name":  name,
								"input": args,
							})
						}
					}
				}
			}
		}
	}

	stopReason := mapGeminiFinishReasonToClaudeStopReason(extractGeminiFinishReason(geminiResp))
	if sawToolUse {
		stopReason = "tool_use"
	}

	resp := map[string]any{
		"id":            generateAnthropicMsgID(),
		"type":          "message",
		"role":          "assistant",
		"model":         originalModel,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  usage.InputTokens,
			"output_tokens": usage.OutputTokens,
		},
	}

	return resp, usage
}

func isGeminiInlineImageMIMEType(mimeType string) bool {
	switch mimeType {
	case "image/gif", "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

func isValidBase64(data string) bool {
	if data == "" {
		return false
	}
	_, err := base64.StdEncoding.DecodeString(data)
	return err == nil
}

func extractGeminiUsage(data []byte) *ClaudeUsage {
	usage := gjson.GetBytes(data, "usageMetadata")
	if !usage.Exists() {
		return nil
	}
	prompt := int(usage.Get("promptTokenCount").Int())
	cand := int(usage.Get("candidatesTokenCount").Int())
	cached := int(usage.Get("cachedContentTokenCount").Int())
	thoughts := int(usage.Get("thoughtsTokenCount").Int())

	// 从 candidatesTokensDetails 提取 IMAGE 模态 token 数
	imageTokens := 0
	candidateDetails := usage.Get("candidatesTokensDetails")
	if candidateDetails.Exists() {
		candidateDetails.ForEach(func(_, detail gjson.Result) bool {
			if detail.Get("modality").String() == "IMAGE" {
				imageTokens = int(detail.Get("tokenCount").Int())
				return false
			}
			return true
		})
	}

	// 注意：Gemini 的 promptTokenCount 包含 cachedContentTokenCount，
	// 但 Claude 的 input_tokens 不包含 cache_read_input_tokens，需要减去。
	// prompt 被拦截时上游可能只报 cachedContentTokenCount，差值下限为 0。
	return &ClaudeUsage{
		InputTokens:          max(prompt-cached, 0),
		OutputTokens:         cand + thoughts,
		CacheReadInputTokens: cached,
		ImageOutputTokens:    imageTokens,
	}
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case int:
		return t, true
	case int64:
		return int(t), true
	case json.Number:
		i, err := t.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	default:
		return 0, false
	}
}

func (s *GeminiMessagesCompatService) handleGeminiUpstreamError(ctx context.Context, account *Account, statusCode int, headers http.Header, body []byte) {
	// 遵守自定义错误码策略：未命中则跳过所有限流处理
	if !account.ShouldHandleErrorCode(statusCode) {
		return
	}
	if s.rateLimitService != nil && (statusCode == 401 || statusCode == 403 || statusCode == 529) {
		s.rateLimitService.HandleUpstreamError(ctx, account, statusCode, headers, body)
		return
	}
	if statusCode != 429 {
		return
	}
	// 池模式账号不写账号级限流：账号留在池内，由 failover / 同号重试消化 429。
	// 自定义错误码优先级高于池模式，开启后仍按其命中结果标记。
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return
	}
	if account.IsGeminiThirdPartyAPIKey() {
		s.handleGeminiThirdParty429(ctx, account, body)
		return
	}

	oauthType := account.GeminiOAuthType()
	tierID := account.GeminiTierID()
	projectID := strings.TrimSpace(account.GetCredential("project_id"))
	isCodeAssist := account.IsGeminiCodeAssist()

	resetAt := ParseGeminiRateLimitResetTime(body)
	if resetAt == nil {
		// 根据账号类型使用不同的默认重置时间
		var ra time.Time
		if isCodeAssist || oauthType == "google_one" {
			// Gemini CLI / Google One: fallback cooldown by tier
			cooldown := geminiCooldownForTier(tierID)
			if s.rateLimitService != nil {
				cooldown = s.rateLimitService.GeminiCooldown(ctx, account)
			}
			ra = time.Now().Add(cooldown)
			if isCodeAssist {
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Code Assist, tier=%s, project=%s) rate limited, cooldown=%v", account.ID, tierID, projectID, time.Until(ra).Truncate(time.Second))
			} else {
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Google One OAuth, tier=%s, project=%s) rate limited, cooldown=%v", account.ID, tierID, projectID, time.Until(ra).Truncate(time.Second))
			}
		} else if account.IsVertexServiceAccount() {
			// 共享容量不足描述的是请求当时的上游容量，不是账号额度：账号保持可调度，
			// 由请求内的同号退避重试与换号消化。
			if isVertexSharedCapacity429(body) {
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Vertex service account, project=%s) shared capacity exhausted, account stays schedulable", account.ID, projectID)
				return
			}
			// 项目配额、预留吞吐等账号自身的限速是短窗口 RPM/TPM，无每日配额，短冷却后即可恢复
			ra = time.Now().Add(geminiVertexFallbackCooldown)
			logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (Vertex service account, project=%s) rate limited, cooldown=%v", account.ID, projectID, time.Until(ra).Truncate(time.Second))
		} else {
			// API Key / AI Studio OAuth: PST 午夜
			if ts := nextGeminiDailyResetUnix(); ts != nil {
				ra = time.Unix(*ts, 0)
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (API Key/AI Studio, type=%s) rate limited, reset at PST midnight (%v)", account.ID, account.Type, ra)
			} else {
				// 兜底：5 分钟
				ra = time.Now().Add(5 * time.Minute)
				logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d rate limited, fallback to 5min", account.ID)
			}
		}
		_ = s.accountRepo.SetRateLimited(ctx, account.ID, ra)
		return
	}

	// 使用解析到的重置时间
	resetTime := time.Unix(*resetAt, 0)
	_ = s.accountRepo.SetRateLimited(ctx, account.ID, resetTime)
	logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d rate limited until %v (oauth_type=%s, tier=%s)",
		account.ID, resetTime, oauthType, tierID)
}

// isVertexSharedCapacity429 判断 Vertex 429 是否为按量付费共享容量不足：RESOURCE_EXHAUSTED、
// 不带任何错误明细（RetryInfo / QuotaFailure / ErrorInfo），文案为 "Resource exhausted ... try again later"
// 且不涉及项目配额或预留吞吐。其他形态的 429 按账号自身限速处理。
func isVertexSharedCapacity429(body []byte) bool {
	errObj := gjson.GetBytes(body, "error")
	if !errObj.Exists() {
		errObj = gjson.GetBytes(body, "0.error")
	}
	if !errObj.IsObject() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(errObj.Get("status").String()), "RESOURCE_EXHAUSTED") {
		return false
	}
	if len(errObj.Get("details").Array()) > 0 {
		return false
	}
	msg := strings.ToLower(errObj.Get("message").String())
	if !strings.Contains(msg, "resource exhausted") || !strings.Contains(msg, "try again later") {
		return false
	}
	return !strings.Contains(msg, "quota") && !strings.Contains(msg, "provisioned throughput")
}

// handleGeminiThirdParty429 处理第三方上游的 429：不套用 AI Studio 每日配额语义，
// 只认响应里显式给出的重试时间，否则走全局 429 兜底冷却。
func (s *GeminiMessagesCompatService) handleGeminiThirdParty429(ctx context.Context, account *Account, body []byte) {
	if resetAt := parseGeminiRetryDelayResetTime(body); resetAt != nil {
		resetTime := time.Unix(*resetAt, 0)
		_ = s.accountRepo.SetRateLimited(ctx, account.ID, resetTime)
		logger.LegacyPrintf("service.gemini_messages_compat", "[Gemini 429] Account %d (third-party API Key) rate limited until %v", account.ID, resetTime)
		return
	}
	if s.rateLimitService != nil {
		s.rateLimitService.apply429FallbackRateLimit(ctx, account, "gemini_third_party_no_reset_time")
		return
	}
	_ = s.accountRepo.SetRateLimited(ctx, account.ID, time.Now().Add(defaultRateLimit429CooldownSeconds*time.Second))
}

// ParseGeminiRateLimitResetTime 解析 Gemini 格式的 429 响应，返回重置时间的 Unix 时间戳
func ParseGeminiRateLimitResetTime(body []byte) *int64 {
	errMsg := gjson.GetBytes(body, "error.message").String()
	if looksLikeGeminiDailyQuota(errMsg) {
		if ts := nextGeminiDailyResetUnix(); ts != nil {
			return ts
		}
	}
	return parseGeminiRetryDelayResetTime(body)
}

// parseGeminiRetryDelayResetTime 只解析响应里显式给出的重试时长，返回重置时间的 Unix 时间戳。
func parseGeminiRetryDelayResetTime(body []byte) *int64 {
	// 第一阶段：gjson 结构化提取
	// 遍历 error.details 查找 quotaResetDelay（AI Studio）或 RetryInfo.retryDelay（Vertex）
	var found *int64
	gjson.GetBytes(body, "error.details").ForEach(func(_, detail gjson.Result) bool {
		if v := detail.Get("metadata.quotaResetDelay").String(); v != "" {
			if dur, err := time.ParseDuration(v); err == nil {
				// Use ceil to avoid undercounting fractional seconds (e.g. 10.1s should not become 10s),
				// which can affect scheduling decisions around thresholds (like 10s).
				ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
				found = &ts
				return false
			}
			return true
		}
		// Vertex 标准错误格式：google.rpc.RetryInfo.retryDelay（"39s" / "1.5s"）
		if detail.Get("@type").String() == geminiRetryInfoTypeURL {
			if dur, err := time.ParseDuration(detail.Get("retryDelay").String()); err == nil && dur > 0 {
				if dur > geminiRetryInfoMaxDelay {
					dur = geminiRetryInfoMaxDelay
				}
				ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
				found = &ts
				return false
			}
		}
		return true
	})
	if found != nil {
		return found
	}

	// 第二阶段：regex 回退匹配 "Please retry in Xs"
	matches := retryInRegex.FindStringSubmatch(string(body))
	if len(matches) == 2 {
		if dur, err := time.ParseDuration(matches[1] + "s"); err == nil {
			ts := time.Now().Unix() + int64(math.Ceil(dur.Seconds()))
			return &ts
		}
	}

	return nil
}

func looksLikeGeminiDailyQuota(message string) bool {
	m := strings.ToLower(message)
	if strings.Contains(m, "per day") || strings.Contains(m, "requests per day") || strings.Contains(m, "quota") && strings.Contains(m, "per day") {
		return true
	}
	return false
}

func nextGeminiDailyResetUnix() *int64 {
	reset := geminiDailyResetTime(time.Now())
	ts := reset.Unix()
	return &ts
}

func ensureGeminiFunctionCallThoughtSignatures(body []byte) []byte {
	// Fast path: only run when functionCall is present.
	if !bytes.Contains(body, []byte(`"functionCall"`)) {
		return body
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}

	contentsAny, ok := payload["contents"].([]any)
	if !ok || len(contentsAny) == 0 {
		return body
	}

	modified := false
	for _, c := range contentsAny {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		partsAny, ok := cm["parts"].([]any)
		if !ok || len(partsAny) == 0 {
			continue
		}
		for _, p := range partsAny {
			pm, ok := p.(map[string]any)
			if !ok || pm == nil {
				continue
			}
			if fc, ok := pm["functionCall"].(map[string]any); !ok || fc == nil {
				continue
			}
			ts, _ := pm["thoughtSignature"].(string)
			if strings.TrimSpace(ts) == "" {
				pm["thoughtSignature"] = geminiDummyThoughtSignature
				modified = true
			}
		}
	}

	if !modified {
		return body
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return b
}

func extractGeminiFinishReason(geminiResp map[string]any) string {
	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if cand, ok := candidates[0].(map[string]any); ok {
			if fr, ok := cand["finishReason"].(string); ok {
				return fr
			}
		}
	}
	return ""
}

func extractGeminiParts(geminiResp map[string]any) []map[string]any {
	if candidates, ok := geminiResp["candidates"].([]any); ok && len(candidates) > 0 {
		if cand, ok := candidates[0].(map[string]any); ok {
			if content, ok := cand["content"].(map[string]any); ok {
				if partsAny, ok := content["parts"].([]any); ok && len(partsAny) > 0 {
					out := make([]map[string]any, 0, len(partsAny))
					for _, p := range partsAny {
						pm, ok := p.(map[string]any)
						if !ok {
							continue
						}
						out = append(out, pm)
					}
					return out
				}
			}
		}
	}
	return nil
}

func computeGeminiTextDelta(seen, incoming string) (delta, newSeen string) {
	incoming = strings.TrimSuffix(incoming, "\u0000")
	if incoming == "" {
		return "", seen
	}

	// Cumulative mode: incoming contains full text so far.
	if strings.HasPrefix(incoming, seen) {
		return strings.TrimPrefix(incoming, seen), incoming
	}
	// Duplicate/rewind: ignore.
	if strings.HasPrefix(seen, incoming) {
		return "", seen
	}
	// Delta mode: treat incoming as incremental chunk.
	return incoming, seen + incoming
}

// geminiToolCallAction describes how a functionCall part relates to the
// currently open tool_use block.
type geminiToolCallAction int

const (
	geminiToolCallIgnore geminiToolCallAction = iota
	geminiToolCallContinue
	geminiToolCallNew
)

// geminiToolCallDecision is the converter's decision for one functionCall part.
// closeIndex >= 0 means an existing tool_use block must be stopped before the
// new one starts. index/id/name identify the current (or newly created) block;
// delta is the input_json_delta payload to emit (empty means no output).
type geminiToolCallDecision struct {
	action     geminiToolCallAction
	closeIndex int
	index      int
	id         string
	name       string
	delta      string
}

// geminiToolCallTracker owns the identity and accumulated arguments of the
// currently open tool_use block in a Gemini→Anthropic messages stream. It
// replaces the previous ad-hoc state that merged distinct same-name calls into
// one block and concatenated their complete JSON arguments.
type geminiToolCallTracker struct {
	index           int
	id              string
	upstreamID      string
	name            string
	acc             string
	partsInResponse int
	nextIndex       *int
}

func (tr *geminiToolCallTracker) beginResponse() {
	tr.partsInResponse = 0
}

// close stops the current tool_use block (if any) and resets all per-call
// state. It returns the index that needs a content_block_stop, or -1.
func (tr *geminiToolCallTracker) close() int {
	idx := tr.index
	tr.index = -1
	tr.id = ""
	tr.upstreamID = ""
	tr.name = ""
	tr.acc = ""
	return idx
}

func (tr *geminiToolCallTracker) ignored() geminiToolCallDecision {
	return geminiToolCallDecision{
		action:     geminiToolCallIgnore,
		closeIndex: -1,
		index:      tr.index,
		id:         tr.id,
		name:       tr.name,
	}
}

func (tr *geminiToolCallTracker) newCall(name, upstreamID, argsText string) geminiToolCallDecision {
	d := geminiToolCallDecision{
		action:     geminiToolCallNew,
		closeIndex: tr.index,
	}
	tr.upstreamID = upstreamID
	tr.id = "toolu_" + randomHex(8)
	tr.name = name
	tr.index = *tr.nextIndex
	*tr.nextIndex = *tr.nextIndex + 1
	if argsText == "{}" {
		// Empty args: content_block_start already carries input:{}. Do not emit
		// a "{}" delta — if a later frame brings real cumulative args, that
		// frame must be the sole partial_json or the call would end with two
		// concatenated JSON objects.
		d.delta = ""
		tr.acc = ""
	} else {
		d.delta = argsText
		tr.acc = argsText
	}
	d.index = tr.index
	d.id = tr.id
	d.name = tr.name
	return d
}

func (tr *geminiToolCallTracker) continueCall(argsText string) geminiToolCallDecision {
	d := geminiToolCallDecision{
		action:     geminiToolCallContinue,
		closeIndex: -1,
		index:      tr.index,
		id:         tr.id,
		name:       tr.name,
	}
	if argsText == "{}" {
		// Empty args frame inside an existing call: ignore, never append "{}".
		return d
	}
	if argsText == tr.acc || strings.HasPrefix(tr.acc, argsText) {
		// Duplicate or rewound frame: ignore.
		return d
	}
	if strings.HasPrefix(argsText, tr.acc) {
		// Cumulative frame: only the newly appended suffix is a delta.
		d.delta = strings.TrimPrefix(argsText, tr.acc)
		tr.acc = argsText
		return d
	}
	// Incremental frame: append in order. Two independent complete JSON values
	// never reach this branch (handle chooses newCall for them).
	d.delta = argsText
	tr.acc += argsText
	return d
}

func (tr *geminiToolCallTracker) handle(name, callID, argsText string) geminiToolCallDecision {
	priorParts := tr.partsInResponse
	tr.partsInResponse++

	// 1. No open tool_use.
	if tr.index < 0 {
		return tr.newCall(name, callID, argsText)
	}

	// 2. Upstream supplied an id: it is authoritative for identity, even when
	//    the name matches. A different id always starts a new call.
	if strings.TrimSpace(callID) != "" {
		if callID == tr.upstreamID {
			return tr.continueCall(argsText)
		}
		return tr.newCall(name, callID, argsText)
	}

	// 3. No id: decide by part count, name and argument content.
	if priorParts > 0 {
		// Several functionCall parts in one response are separate calls.
		return tr.newCall(name, callID, argsText)
	}
	if name != tr.name {
		// Without an id, a name change still identifies a distinct call —
		// check it before the argument-duplicate rules so a same-args tool
		// switch (Read -> Write) is not swallowed as a repeated frame.
		return tr.newCall(name, callID, argsText)
	}
	if argsText == tr.acc || strings.HasPrefix(tr.acc, argsText) {
		return tr.ignored()
	}
	if strings.HasPrefix(argsText, tr.acc) {
		return tr.continueCall(argsText)
	}
	if json.Valid([]byte(tr.acc)) && json.Valid([]byte(argsText)) {
		// Two independent complete JSON values: never concatenate them.
		return tr.newCall(name, callID, argsText)
	}
	return tr.continueCall(argsText)
}

// geminiToolArgsText serializes a Gemini functionCall.args value into the text
// used for an input_json_delta: nil/blank -> "{}", strings are trimmed of a
// trailing NUL and used verbatim, other values are JSON-marshaled.
func geminiToolArgsText(args any) string {
	switch v := args.(type) {
	case nil:
		return "{}"
	case string:
		s := strings.TrimSuffix(v, "\u0000")
		if strings.TrimSpace(s) == "" {
			return "{}"
		}
		return s
	default:
		b, err := json.Marshal(args)
		if err != nil || len(b) == 0 {
			return "{}"
		}
		return string(b)
	}
}

func mapGeminiFinishReasonToClaudeStopReason(finishReason string) string {
	switch strings.ToUpper(strings.TrimSpace(finishReason)) {
	case "MAX_TOKENS":
		return "max_tokens"
	case "STOP":
		return "end_turn"
	default:
		return "end_turn"
	}
}

// ConvertClaudeMessagesToGeminiGenerateContent 把 Anthropic Messages 形状的请求体
// 转成 Gemini generateContent 形状，供 Anthropic 入口在转发给 Antigravity 账号前调用。
//
// 为什么需要单独导出：Antigravity 的 Gemini 转发链路（ForwardGemini）只做
// 身份提示词注入 / schema 清理 / v1internal 包装，它假定入参已经是 Gemini 形状。
// 直接把 /v1/messages 的原始请求体塞进去，上游会收到 {"request":{"messages":…,
// "max_tokens":…}} 并返回 400 "Unknown name \"max_tokens\" at 'request'"。
func ConvertClaudeMessagesToGeminiGenerateContent(body []byte) ([]byte, error) {
	return convertClaudeMessagesToGeminiGenerateContent(body)
}

func convertClaudeMessagesToGeminiGenerateContent(body []byte) ([]byte, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}

	toolUseIDToName := make(map[string]string)

	systemText := extractClaudeSystemText(req["system"])
	contents, err := convertClaudeMessagesToGeminiContents(req["messages"], toolUseIDToName)
	if err != nil {
		return nil, err
	}

	out := make(map[string]any)
	if systemText != "" {
		out["systemInstruction"] = map[string]any{
			"parts": []any{map[string]any{"text": systemText}},
		}
	}
	out["contents"] = contents

	if tools := convertClaudeToolsToGeminiTools(req["tools"]); tools != nil {
		out["tools"] = tools
	}

	// A tool_choice that survived the Claude->Gemini conversion must be carried
	// into Gemini's toolConfig. Otherwise upstream ignores the caller's
	// "none"/"required" preference and may return tool_calls even for "none",
	// leaving the client with an empty final answer. Emit only when tools are
	// present, since Gemini rejects toolConfig without tools.
	if tools, ok := out["tools"].([]any); ok && len(tools) > 0 {
		toolConfig, err := convertClaudeToolChoiceToGeminiToolConfig(req["tool_choice"], claudeDeclaredToolNames(req["tools"]))
		if err != nil {
			return nil, err
		}
		if toolConfig != nil {
			out["toolConfig"] = toolConfig
		}
	}

	generationConfig := convertClaudeGenerationConfig(req)
	if generationConfig != nil {
		out["generationConfig"] = generationConfig
	}

	stripGeminiFunctionIDs(out)
	return json.Marshal(out)
}

// convertClaudeToolChoiceToGeminiToolConfig maps a Claude/Chat tool_choice to
// Gemini's toolConfig.functionCallingConfig. A nil result tells the caller to
// omit toolConfig entirely, preserving Gemini's default AUTO behaviour.
// Both the string form (from the Chat->Anthropic bridge) and the Claude object
// form are accepted:
//
//	"none" / {"type":"none"}                     -> {"mode":"NONE"}
//	"auto" / {"type":"auto"} / missing           -> nil (default AUTO, zero regression)
//	"required" / "any" / {"type":"any"}          -> {"mode":"ANY"} (+ optional allowedFunctionNames)
//	{"type":"tool","name":"x"}                   -> {"mode":"ANY","allowedFunctionNames":["x"]}
//	{"type":"function","function":{"name":"x"}}  -> {"mode":"ANY","allowedFunctionNames":["x"]}
//
// A {"type":"tool"} choice whose name is missing, blank, or not among the
// declared tools is rejected instead of silently widening to "call any tool".
func convertClaudeToolChoiceToGeminiToolConfig(raw any, declared map[string]struct{}) (map[string]any, error) {
	if raw == nil {
		return nil, nil
	}

	mode := ""
	allowed := make([]string, 0, 1)

	switch tc := raw.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(tc)) {
		case "none":
			mode = "NONE"
		case "auto":
			return nil, nil
		case "required", "any":
			mode = "ANY"
		default:
			return nil, nil
		}
	case map[string]any:
		choiceType := strings.ToLower(strings.TrimSpace(stringValue(tc["type"])))
		switch choiceType {
		case "none":
			mode = "NONE"
		case "auto":
			return nil, nil
		case "any", "required":
			mode = "ANY"
		case "tool":
			mode = "ANY"
			name := strings.TrimSpace(stringValue(tc["name"]))
			if _, ok := declared[name]; !ok {
				// Fail closed: a tool choice that does not resolve to a declared
				// tool must not be widened to "call any tool" (ANY with no names).
				return nil, fmt.Errorf("tool_choice references unknown tool %q", name)
			}
			allowed = append(allowed, name)
		case "function":
			mode = "ANY"
			name := strings.TrimSpace(stringValue(tc["name"]))
			if name == "" {
				if fn, ok := tc["function"].(map[string]any); ok {
					name = strings.TrimSpace(stringValue(fn["name"]))
				}
			}
			if name != "" {
				allowed = append(allowed, name)
			}
		default:
			return nil, nil
		}
		if mode == "ANY" && len(allowed) == 0 {
			switch names := tc["allowed_function_names"].(type) {
			case []any:
				for _, n := range names {
					if s := strings.TrimSpace(stringValue(n)); s != "" {
						allowed = append(allowed, s)
					}
				}
			case []string:
				for _, n := range names {
					if s := strings.TrimSpace(n); s != "" {
						allowed = append(allowed, s)
					}
				}
			}
		}
	default:
		return nil, nil
	}

	if mode == "" {
		return nil, nil
	}
	cfg := map[string]any{"mode": mode}
	if mode == "ANY" && len(allowed) > 0 {
		cfg["allowedFunctionNames"] = allowed
	}
	return map[string]any{"functionCallingConfig": cfg}, nil
}

// claudeDeclaredToolNames collects the tool names declared in a Claude request's
// "tools" array so a tool_choice naming a specific tool can be validated.
func claudeDeclaredToolNames(tools any) map[string]struct{} {
	names := make(map[string]struct{})
	arr, ok := tools.([]any)
	if !ok {
		return names
	}
	for _, t := range arr {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if name := strings.TrimSpace(stringValue(tm["name"])); name != "" {
			names[name] = struct{}{}
		}
	}
	return names
}

func stripGeminiFunctionIDs(req map[string]any) {
	// Defensive cleanup: some upstreams reject unexpected `id` fields in functionCall/functionResponse.
	contents, ok := req["contents"].([]any)
	if !ok {
		return
	}
	for _, c := range contents {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		contentParts, ok := cm["parts"].([]any)
		if !ok {
			continue
		}
		for _, p := range contentParts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if fc, ok := pm["functionCall"].(map[string]any); ok && fc != nil {
				delete(fc, "id")
			}
			if fr, ok := pm["functionResponse"].(map[string]any); ok && fr != nil {
				delete(fr, "id")
			}
		}
	}
}

func extractClaudeSystemText(system any) string {
	switch v := system.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, p := range v {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := pm["type"].(string); t != "text" {
				continue
			}
			if text, ok := pm["text"].(string); ok && strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

func convertClaudeMessagesToGeminiContents(messages any, toolUseIDToName map[string]string) ([]any, error) {
	arr, ok := messages.([]any)
	if !ok {
		return nil, errors.New("messages must be an array")
	}

	out := make([]any, 0, len(arr))
	for _, m := range arr {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		role = strings.ToLower(strings.TrimSpace(role))
		gRole := "user"
		if role == "assistant" {
			gRole = "model"
		}

		parts := make([]any, 0)
		droppedThinking := false
		switch content := mm["content"].(type) {
		case string:
			// 字符串形式的 content，保留所有内容（包括空白）
			parts = append(parts, map[string]any{"text": content})
		case []any:
			// 如果只有一个 block，不过滤空白（让上游 API 报错）
			singleBlock := len(content) == 1
			var toolImageParts []any

			for _, block := range content {
				bm, ok := block.(map[string]any)
				if !ok {
					continue
				}
				// 历史思考块不回传给 Gemini：Gemini 的思考连续性由 thoughtSignature 承载。
				if bt, _ := bm["type"].(string); bt == "thinking" || bt == "redacted_thinking" {
					droppedThinking = true
					continue
				}
				bt, _ := bm["type"].(string)
				switch bt {
				case "text":
					if text, ok := bm["text"].(string); ok {
						// 单个 block 时保留所有内容（包括空白）
						// 多个 blocks 时过滤掉空白
						if singleBlock || strings.TrimSpace(text) != "" {
							parts = append(parts, map[string]any{"text": text})
						}
					}
				case "tool_use":
					id, _ := bm["id"].(string)
					name, _ := bm["name"].(string)
					if strings.TrimSpace(id) != "" && strings.TrimSpace(name) != "" {
						toolUseIDToName[id] = name
					}
					signature, _ := bm["signature"].(string)
					signature = strings.TrimSpace(signature)
					if signature == "" {
						signature = geminiDummyThoughtSignature
					}
					parts = append(parts, map[string]any{
						"thoughtSignature": signature,
						"functionCall": map[string]any{
							"name": name,
							"args": bm["input"],
						},
					})
				case "tool_result":
					toolUseID, _ := bm["tool_use_id"].(string)
					name := toolUseIDToName[toolUseID]
					if name == "" {
						name = "tool"
					}
					text := extractClaudeContentText(bm["content"])
					images := extractClaudeToolResultImageParts(bm["content"])
					if text == "" && len(images) > 0 {
						text = "[image attached below]"
					}
					parts = append(parts, map[string]any{
						"functionResponse": map[string]any{
							"name": name,
							"response": map[string]any{
								"content": text,
							},
						},
					})
					toolImageParts = append(toolImageParts, images...)
				case "image":
					if src, ok := bm["source"].(map[string]any); ok {
						if srcType, _ := src["type"].(string); srcType == "base64" {
							mediaType, _ := src["media_type"].(string)
							data, _ := src["data"].(string)
							if mediaType != "" && data != "" {
								parts = append(parts, map[string]any{
									"inlineData": map[string]any{
										"mimeType": mediaType,
										"data":     data,
									},
								})
							}
						}
					}
				default:
					// best-effort: preserve unknown blocks as text
					if b, err := json.Marshal(bm); err == nil {
						parts = append(parts, map[string]any{"text": string(b)})
					}
				}
			}
			parts = append(parts, toolImageParts...)
		default:
			// ignore
		}
		// 只含思考块的消息去掉思考后为空，整条跳过（Gemini 拒收空 parts）。
		if droppedThinking && len(parts) == 0 {
			continue
		}

		out = append(out, map[string]any{
			"role":  gRole,
			"parts": parts,
		})
	}
	return out, nil
}

func extractClaudeContentText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var sb strings.Builder
		for _, part := range t {
			pm, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if pm["type"] == "text" {
				if text, ok := pm["text"].(string); ok {
					_, _ = sb.WriteString(text)
				}
			}
		}
		return sb.String()
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

func extractClaudeToolResultImageParts(v any) []any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}

	parts := make([]any, 0)
	for _, part := range arr {
		pm, ok := part.(map[string]any)
		if !ok || pm["type"] != "image" {
			continue
		}
		source, ok := pm["source"].(map[string]any)
		if !ok {
			continue
		}
		if sourceType, _ := source["type"].(string); sourceType != "base64" {
			continue
		}
		mediaType, _ := source["media_type"].(string)
		data, _ := source["data"].(string)
		if mediaType == "" || data == "" {
			continue
		}
		parts = append(parts, map[string]any{
			"inlineData": map[string]any{
				"mimeType": mediaType,
				"data":     data,
			},
		})
	}
	return parts
}

func convertClaudeToolsToGeminiTools(tools any) []any {
	arr, ok := tools.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}

	hasWebSearch := false
	funcDecls := make([]any, 0, len(arr))
	for _, t := range arr {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if isClaudeWebSearchToolMap(tm) {
			hasWebSearch = true
			continue
		}

		var name, desc string
		var params any

		// 检查是否为 custom 类型工具 (MCP)
		toolType, _ := tm["type"].(string)
		if toolType == "custom" {
			// Custom 格式: 从 custom 字段获取 description 和 input_schema
			custom, ok := tm["custom"].(map[string]any)
			if !ok {
				continue
			}
			name, _ = tm["name"].(string)
			desc, _ = custom["description"].(string)
			params = custom["input_schema"]
		} else {
			// 标准格式: 从顶层字段获取
			name, _ = tm["name"].(string)
			desc, _ = tm["description"].(string)
			params = tm["input_schema"]
		}

		if name == "" {
			continue
		}

		// 为 nil params 提供默认值
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		// 清理 JSON Schema
		cleanedParams := cleanToolSchema(params)

		funcDecls = append(funcDecls, map[string]any{
			"name":        name,
			"description": desc,
			"parameters":  cleanedParams,
		})
	}

	out := make([]any, 0, 2)
	if len(funcDecls) > 0 {
		out = append(out, map[string]any{
			"functionDeclarations": funcDecls,
		})
	}
	if hasWebSearch {
		out = append(out, map[string]any{
			"googleSearch": map[string]any{},
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeGeminiRequestForAIStudio(body []byte) []byte {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}

	tools, ok := payload["tools"].([]any)
	if !ok || len(tools) == 0 {
		return body
	}

	modified := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]any)
		if !ok {
			continue
		}
		googleSearch, ok := tool["googleSearch"]
		if !ok {
			continue
		}
		if _, exists := tool["google_search"]; exists {
			continue
		}
		tool["google_search"] = googleSearch
		delete(tool, "googleSearch")
		modified = true
	}

	if !modified {
		return body
	}

	normalized, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return normalized
}

func isClaudeWebSearchToolMap(tool map[string]any) bool {
	toolType, _ := tool["type"].(string)
	// A function named web_search is still a client-side function. This is
	// especially important for Chat Completions clients such as Hermes, whose
	// built-in runtime tools are represented as ordinary function tools.
	// Promote only explicitly typed server-side search tools to Gemini's
	// built-in googleSearch tool.
	return strings.HasPrefix(toolType, "web_search") || toolType == "google_search"
}

// cleanToolSchema 清理工具的 JSON Schema，移除 Gemini 不支持的字段
func cleanToolSchema(schema any) any {
	return cleanToolSchemaNode(schema, true)
}

func cleanToolSchemaNode(schema any, schemaNode bool) any {
	if schema == nil {
		return nil
	}

	switch v := schema.(type) {
	case map[string]any:
		if !schemaNode {
			cleaned := make(map[string]any, len(v))
			for key, value := range v {
				cleaned[key] = cleanToolSchemaNode(value, false)
			}
			return cleaned
		}

		cleaned := make(map[string]any)
		// Draft 2020-12 的 prefixItems 元组在 Gemini Schema 中不存在。若缺少可用的
		// items，先从 prefixItems 中选出最佳元素作为 items 候选；prefixItems 键本身
		// 始终不会写入 cleaned。
		var tupleItems any
		var useTupleItems bool
		if prefixItems, ok := v["prefixItems"].([]any); ok && len(prefixItems) > 0 {
			itemsValue, hasItems := v["items"]
			_, itemsIsBool := itemsValue.(bool)
			if !hasItems || itemsValue == nil || itemsIsBool {
				best := bestToolSchemaOption(prefixItems)
				if best == nil {
					best = map[string]any{"type": "STRING"}
				}
				tupleItems = cleanToolSchemaNode(best, true)
				useTupleItems = true
			}
		}
		for key, value := range v {
			// 跳过不支持的字段
			if key == "$schema" || key == "$id" || key == "$ref" ||
				key == "$defs" || key == "definitions" ||
				key == "additionalProperties" || key == "patternProperties" || key == "propertyNames" ||
				key == "prefixItems" || key == "minLength" ||
				key == "maxLength" || key == "minItems" || key == "maxItems" || key == "exclusiveMinimum" ||
				key == "deprecated" || key == "examples" {
				continue
			}

			switch key {
			case "properties", "dependentSchemas":
				if propertySchemas, ok := value.(map[string]any); ok {
					cleanedProperties := make(map[string]any, len(propertySchemas))
					for propertyName, propertySchema := range propertySchemas {
						cleanedProperties[propertyName] = cleanToolSchemaNode(propertySchema, true)
					}
					cleaned[key] = cleanedProperties
				} else {
					cleaned[key] = cleanToolSchemaNode(value, false)
				}
			case "items", "contains", "if", "then", "else", "not", "contentSchema",
				"additionalItems", "unevaluatedItems", "unevaluatedProperties":
				cleaned[key] = cleanToolSchemaNode(value, true)
			case "dependencies":
				if dependencies, ok := value.(map[string]any); ok {
					cleanedDependencies := make(map[string]any, len(dependencies))
					for propertyName, dependency := range dependencies {
						if dependencySchema, ok := dependency.(map[string]any); ok {
							cleanedDependencies[propertyName] = cleanToolSchemaNode(dependencySchema, true)
						} else {
							cleanedDependencies[propertyName] = cleanToolSchemaNode(dependency, false)
						}
					}
					cleaned[key] = cleanedDependencies
				} else {
					cleaned[key] = cleanToolSchemaNode(value, false)
				}
			case "anyOf", "allOf", "oneOf":
				if schemas, ok := value.([]any); ok {
					cleanedSchemas := make([]any, len(schemas))
					for i, childSchema := range schemas {
						cleanedSchemas[i] = cleanToolSchemaNode(childSchema, true)
					}
					cleaned[key] = cleanedSchemas
				} else {
					cleaned[key] = cleanToolSchemaNode(value, false)
				}
			default:
				cleaned[key] = cleanToolSchemaNode(value, false)
			}
		}
		if useTupleItems {
			cleaned["items"] = tupleItems
		}
		if constValue, exists := v["const"]; exists {
			if stringValue, ok := constValue.(string); ok {
				if originalEnum, hasEnum := v["enum"].([]any); hasEnum {
					intersection := make([]any, 0, 1)
					for _, value := range originalEnum {
						if enumString, ok := value.(string); ok && enumString == stringValue {
							intersection = append(intersection, stringValue)
							break
						}
					}
					cleaned["enum"] = intersection
				} else {
					cleaned["enum"] = []any{stringValue}
				}
				if _, hasType := cleaned["type"]; !hasType {
					cleaned["type"] = "STRING"
				}
			}
			// Non-string constants are unsupported: omit the constant, retain the
			// original type, and do not stringify the constant or infer a type.
			delete(cleaned, "const")
		}
		if enum, ok := cleaned["enum"].([]any); ok {
			if normalized, ok := normalizeGeminiEnum(enum); ok {
				cleaned["enum"] = normalized
			} else {
				delete(cleaned, "enum")
			}
		}
		// 规范化 type 字段为大写
		if typeVal, ok := cleaned["type"].(string); ok {
			cleaned["type"] = strings.ToUpper(typeVal)
		} else if typeValues, ok := cleaned["type"].([]any); ok {
			for _, typeValue := range typeValues {
				typeName, ok := typeValue.(string)
				if ok && !strings.EqualFold(typeName, "null") {
					cleaned["type"] = strings.ToUpper(typeName)
					break
				}
			}
			if _, ok := cleaned["type"].([]any); ok {
				delete(cleaned, "type")
			}
		}
		if cleaned["type"] == "INTEGER" {
			if minimum, ok := incrementIntegralSchemaBound(v["exclusiveMinimum"]); ok {
				if existing, exists := cleaned["minimum"]; !exists || schemaNumberLess(existing, minimum) {
					cleaned["minimum"] = minimum
				}
			}
		}
		return cleaned
	case []any:
		cleaned := make([]any, len(v))
		for i, item := range v {
			cleaned[i] = cleanToolSchemaNode(item, schemaNode)
		}
		return cleaned
	default:
		return v
	}
}

// bestToolSchemaOption 从候选 Schema 列表中选出评分最高的第一个；全部为 0 分时
// 返回 nil（由调用方回退到 STRING），评分口径与 antigravity 包的 scoreSchemaOption 一致。
func bestToolSchemaOption(options []any) any {
	var best any
	bestScore := 0
	for _, option := range options {
		if score := toolSchemaOptionScore(option); score > bestScore {
			bestScore = score
			best = option
		}
	}
	return best
}

func toolSchemaOptionScore(val any) int {
	m, ok := val.(map[string]any)
	if !ok {
		return 0
	}
	typeStr, _ := m["type"].(string)
	if _, hasProps := m["properties"]; hasProps || typeStr == "object" {
		return 3
	}
	if _, hasItems := m["items"]; hasItems || typeStr == "array" {
		return 2
	}
	if _, hasEnum := m["enum"]; hasEnum {
		return 1
	}
	if _, hasConst := m["const"]; hasConst {
		return 1
	}
	if typeStr != "" && typeStr != "null" {
		return 1
	}
	return 0
}

func normalizeGeminiEnum(values []any) ([]any, bool) {
	normalized := make([]any, len(values))
	for i, value := range values {
		if stringValue, ok := value.(string); ok {
			normalized[i] = stringValue
			continue
		}

		switch value.(type) {
		case nil, bool, float32, float64, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, json.Number:
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, false
			}
			normalized[i] = string(encoded)
		default:
			return nil, false
		}
	}
	return normalized, true
}

func incrementIntegralSchemaBound(value any) (any, bool) {
	switch v := value.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != math.Trunc(v) || v+1 <= v {
			return nil, false
		}
		return v + 1, true
	case int:
		if v == math.MaxInt {
			return nil, false
		}
		return v + 1, true
	case int64:
		if v == math.MaxInt64 {
			return nil, false
		}
		return v + 1, true
	case json.Number:
		i, err := v.Int64()
		if err != nil || i == math.MaxInt64 {
			return nil, false
		}
		return json.Number(fmt.Sprintf("%d", i+1)), true
	default:
		return nil, false
	}
}

func schemaNumberLess(left, right any) bool {
	leftNumber, leftOK := schemaNumberFloat64(left)
	rightNumber, rightOK := schemaNumberFloat64(right)
	return leftOK && rightOK && leftNumber < rightNumber
}

func schemaNumberFloat64(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil && !math.IsInf(n, 0)
	default:
		return 0, false
	}
}

func convertClaudeGenerationConfig(req map[string]any) map[string]any {
	out := make(map[string]any)
	if mt, ok := asInt(req["max_tokens"]); ok && mt > 0 {
		out["maxOutputTokens"] = mt
	}
	if temp, ok := req["temperature"].(float64); ok {
		out["temperature"] = temp
	}
	if topP, ok := req["top_p"].(float64); ok {
		out["topP"] = topP
	}
	if stopSeq, ok := req["stop_sequences"].([]any); ok && len(stopSeq) > 0 {
		out["stopSequences"] = stopSeq
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *GeminiMessagesCompatService) extractImageInputSize(body []byte) string {
	var req struct {
		GenerationConfig *struct {
			ImageConfig *struct {
				ImageSize string `json:"imageSize"`
			} `json:"imageConfig"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return ""
	}

	if req.GenerationConfig != nil && req.GenerationConfig.ImageConfig != nil {
		return strings.TrimSpace(req.GenerationConfig.ImageConfig.ImageSize)
	}

	return ""
}

// ════════════════════════════════════════════════════════════════════════════
// P1-C2：Gemini 三出口的 Cursor 早分流
//
// 三个入口的入站形状不同，但出站都收敛到契约 0.1 的包级桥接入口：
//
//	Messages（Anthropic 形状） → apicompat 转 Chat Completions → 唯一执行部件
//	Chat Completions          → 原样（已是 CC 形状）            → 唯一执行部件
//	原生 v1beta（Gemini 形状） → 本地转 Chat Completions         → 唯一执行部件
//
// 桥接会把**客户端响应按 Chat Completions 形状**写进传入的 gin.Context；三个出口
// 中只有 Chat Completions 出口与该形状一致，Messages / 原生出口必须先把桥接输出
// 捕获下来并按各自协议回转，否则客户端会收到错误协议的响应。
//
// 桥接内部一次性读完上游字节流（见 cursor_gateway_forward.go 的 readCursorUpstreamBody），
// 因此这里的捕获不会额外引入流式延迟；usage 一律沿用桥接返回的 ForwardResult.Usage
// （真实用量），三出口各自只把它写进协议规定的位置一次，桥内与出口层都不二次计费。
// ════════════════════════════════════════════════════════════════════════════

// cursorNativeTextActions 是 Cursor 账号在 v1beta 原生入口唯一支持的两类文本动作。
// 其余动作（countTokens 等）没有等价能力，必须明确报错而不是伪装成功。
var cursorNativeTextActions = map[string]bool{
	"generateContent":       true,
	"streamGenerateContent": true,
}

// forwardCursorChatCompletions 是 Chat Completions 出口的 Cursor 分流（Chat 直出）。
func (s *GeminiMessagesCompatService) forwardCursorChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
) (*ForwardResult, error) {
	return cursorExecuteChat(ctx, c, s.cursorExecution, account, body)
}

// cursorCompatErrorStatus 返回桥接错误对客户端可见的状态码。
//
// 上游拒绝（含流内拒付哨兵）与鉴权材料缺失都属于网关侧上游失败，统一 502；
// 入站形状/模型闸门失败也是失败关闭，但不向外区分内部细节。
func cursorCompatErrorStatus() int {
	return http.StatusBadGateway
}

// writeCursorMessagesError 把执行错误写成 Anthropic 形状的客户端错误。
//
// 已经开始写流（响应已提交）时不再重新写状态码/第二份 JSON 错误：沿原错误出口返回，
// 由上层按连接不可写处理（§25.17.2-6「开始流后不重写 HTTP 状态」）。
func (s *GeminiMessagesCompatService) writeCursorMessagesError(c *gin.Context, account *Account, err error) error {
	if IsResponseCommitted(c) {
		return err
	}
	if status, msg, ok := cursorCompatUserError(c, account, err); ok {
		errType := "api_error"
		if status >= 400 && status < 500 {
			errType = "invalid_request_error"
		}
		return s.writeClaudeError(c, status, errType, msg)
	}
	if status, reason := CursorResumeHTTPStatus(err); status != 0 {
		return s.writeClaudeError(c, status, cursorMessagesErrorType(reason), err.Error())
	}
	return s.writeClaudeError(c, cursorCompatErrorStatus(), "upstream_error", err.Error())
}

// writeCursorGoogleError 把执行错误写成 Gemini 原生形状的客户端错误（同样的提交纪律）。
func (s *GeminiMessagesCompatService) writeCursorGoogleError(c *gin.Context, account *Account, err error) error {
	if IsResponseCommitted(c) {
		return err
	}
	if status, msg, ok := cursorCompatUserError(c, account, err); ok {
		return s.writeGoogleError(c, status, msg)
	}
	if status, _ := CursorResumeHTTPStatus(err); status != 0 {
		return s.writeGoogleError(c, status, err.Error())
	}
	return s.writeGoogleError(c, cursorCompatErrorStatus(), err.Error())
}

// cursorCompatUserError 在 Cursor 账号上按 CursorUserFacingError 取面向用户的状态码与中文提示
// （方案 §2.2.2、§2.3 M3），命中时记 Warn cursor_user_error（只记错误码、状态与分类，不记原文）。
// ok=false（非 Cursor 账号或非 Cursor 链路错误）时调用方走原路径。
func cursorCompatUserError(c *gin.Context, account *Account, err error) (status int, message string, ok bool) {
	if !isCursorAccount(account) || c == nil || c.Request == nil {
		return 0, "", false
	}
	ctx := c.Request.Context()
	status, message, ok = CursorUserFacingError(ctx, err)
	if !ok {
		return 0, "", false
	}
	fields := []zap.Field{
		zap.Int("status", status),
		zap.String("error_class", cursorStreamErrClass(err)),
	}
	fields = append(fields, cursorFrameErrFields(err)...)
	logger.FromContext(ctx).Warn("cursor_user_error", fields...)
	return status, message, true
}

// cursorMessagesErrorType 把续轮拒绝原因映射为 Anthropic 错误类别。
func cursorMessagesErrorType(reason string) string {
	switch reason {
	case "identity_mismatch", "account_changed", "session_finished":
		return "permission_error"
	case "already_consumed", "session_busy":
		return "conflict_error"
	case "intake_unavailable":
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

// forwardCursorMessages 是 Messages 出口（Anthropic 形状）的 Cursor 分流。
//
// §25.17.2「Gemini 与 Messages 落点」：**直接委托**已存在的类型化 Messages 入口
// （cursorExecuteAnthropic）——计划、工具语义、摘要与 Anthropic writer 都由执行器统一
// 负责；不再先转 Chat 做摘要、再把整包 Chat 输出捕获回来回放（那条路径既丢工具，
// 又把首轮 Chat 摘要与续轮 Messages 摘要错位）。
func (s *GeminiMessagesCompatService) forwardCursorMessages(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
) (*ForwardResult, error) {
	if err := requireCursorExecution(s.cursorExecution); err != nil {
		return nil, s.writeClaudeError(c, cursorCompatErrorStatus(), "upstream_error", err.Error())
	}
	var req apicompat.AnthropicRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", "parse request: "+err.Error())
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, s.writeClaudeError(c, http.StatusBadRequest, "invalid_request_error", "missing model")
	}
	res, ferr := cursorExecuteAnthropic(ctx, c, s.cursorExecution, account, &req)
	if ferr != nil {
		return nil, s.writeCursorMessagesError(c, account, ferr)
	}
	return res, nil
}

// forwardCursorNative 是 v1beta 原生出口（Gemini 形状）的 Cursor 分流。
//
// §25.17.2：先从**原始 Gemini 请求**生成计划与工具语义，再交同一执行器的 Gemini writer
// 逐帧写出；首轮/续轮统一使用 Gemini codec，不再捕获整包 Chat 输出后回放。
func (s *GeminiMessagesCompatService) forwardCursorNative(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	originalModel string,
	action string,
	stream bool,
	body []byte,
) (*ForwardResult, error) {
	if !cursorNativeTextActions[action] {
		// 非文本动作没有 Cursor 等价通道：明确报错，绝不伪装成功。
		return nil, s.writeGoogleError(c, http.StatusBadRequest,
			fmt.Sprintf("cursor: native action %q is not supported", action))
	}
	res, ferr := cursorExecuteGeminiNative(ctx, c, s.cursorExecution, account, originalModel, stream, body)
	if ferr != nil {
		return nil, s.writeCursorGoogleError(c, account, ferr)
	}
	return res, nil
}

// forwardCursorOpenAICompatibleNative 是 v1beta 原生出口（Gemini 形状）的
// OpenAI 兼容 cursor apikey 账号分流（kn-cy 等）。
//
// 这类账号以 APIKey 形态接入、出站目标为 OpenAI 兼容的 /chat/completions 反代端点，
// 与下方通用 Gemini 原生协议转发管线（x-goog-api-key → AI Studio）不兼容，必须在此
// 单独处理：把 Gemini 原生入站转成 Chat Completions，再以 Bearer api_key 打到 OpenAI
// 兼容端点，最后把 OpenAI Chat Completions 响应回转成 Gemini 原生形状。
//
// 与 openai_gateway_chat_completions.go:143 的分派口径同构：cursor 平台靠账号类型
// （api_key）区别于既有的 OAuth Connect 账号；后者仍走 forwardCursorNative。
func (s *GeminiMessagesCompatService) forwardCursorOpenAICompatibleNative(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	originalModel string,
	action string,
	stream bool,
	body []byte,
) (*ForwardResult, error) {
	if action != "generateContent" && action != "streamGenerateContent" {
		// 非文本动作 OpenAI 兼容端点无等价能力：明确报错，绝不伪装成功。
		return nil, s.writeGoogleError(c, http.StatusBadRequest,
			fmt.Sprintf("cursor openai-compatible: native action %q is not supported", action))
	}

	apiKey := account.GetCredential("api_key")
	if strings.TrimSpace(apiKey) == "" {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, infraerrors.AccountConfigUnsupported)
	}
	baseURL := strings.TrimSpace(account.GetOpenAIBaseURL())
	if baseURL == "" {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, infraerrors.AccountConfigUnsupported)
	}
	mappedModel := originalModel
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mappedModel = account.GetMappedModel(originalModel)
	}

	ccBody, convErr := cursorGeminiRequestToChatCompletions(body, mappedModel, stream)
	if convErr != nil {
		return nil, s.writeGoogleError(c, http.StatusBadRequest, convErr.Error())
	}

	normalizedBaseURL, vErr := s.validateUpstreamBaseURL(baseURL)
	if vErr != nil {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, vErr.Error())
	}
	fullURL := strings.TrimRight(normalizedBaseURL, "/") + "/chat/completions"

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	startTime := time.Now()
	upstreamReq, bErr := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(ccBody))
	if bErr != nil {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, bErr.Error())
	}
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, dErr := s.httpUpstream.Do(upstreamReq, proxyURL, account.ID, account.Concurrency)
	if dErr != nil {
		transportErr := s.handleUpstreamTransportError(ctx, c, account, dErr)
		return nil, transportErr
	}
	defer resp.Body.Close()

	requestID := resp.Header.Get("x-request-id")
	if resp.StatusCode >= 400 {
		respBody := s.readUpstreamErrorBody(resp)
		if resp.StatusCode == http.StatusForbidden && isCursorUpstreamQuotaInsufficient403(account, extractUpstreamErrorMessage(respBody), respBody) {
			return nil, &UpstreamFailoverError{
				StatusCode:        http.StatusForbidden,
				ResponseBody:      respBody,
				Scope:             GatewayFailureScopeAccount,
				Reason:            CursorQuotaExhaustedReason,
				NextAccountAction: NextAccountRetry,
				ClientStatusCode:  http.StatusTooManyRequests,
			}
		}
		if resp.StatusCode >= http.StatusInternalServerError {
			if s.rateLimitService != nil {
				s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, mappedModel)
			}
			return nil, &UpstreamFailoverError{
				StatusCode:        resp.StatusCode,
				ResponseBody:      respBody,
				Scope:             GatewayFailureScopeAccount,
				NextAccountAction: NextAccountRetry,
			}
		}
		return nil, s.writeGoogleError(c, resp.StatusCode,
			extractUpstreamErrorMessage(respBody))
	}

	if stream {
		return s.writeCursorOpenAICompatibleNativeStream(c, account, resp, originalModel, mappedModel, startTime, requestID)
	}
	return s.writeCursorOpenAICompatibleNativeNonStream(c, account, resp, originalModel, mappedModel, startTime, requestID)
}

// writeCursorOpenAICompatibleNativeNonStream 把 OpenAI Chat Completions 非流式响应
// 回转成 Gemini generateContent 原生响应（application/json）并写出。
func (s *GeminiMessagesCompatService) writeCursorOpenAICompatibleNativeNonStream(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	originalModel string,
	mappedModel string,
	startTime time.Time,
	requestID string,
) (*ForwardResult, error) {
	respBody, rErr := io.ReadAll(resp.Body)
	if rErr != nil {
		return nil, s.writeGoogleError(c, http.StatusBadGateway, infraerrors.UpstreamRequestFailed)
	}
	geminiBody, usage, cErr := openAIChatCompletionsResponseToGemini(respBody)
	if cErr != nil {
		// 上游返回了非 Chat Completions 形状：原样透传，避免编造响应。
		c.Data(resp.StatusCode, "application/json", respBody)
		return &ForwardResult{
			RequestID:     requestID,
			Model:         originalModel,
			UpstreamModel: mappedModel,
			Stream:        false,
			Duration:      time.Since(startTime),
		}, nil
	}
	var usageVal ClaudeUsage
	if usage != nil {
		usageVal = *usage
	}
	c.Data(http.StatusOK, "application/json", geminiBody)
	return &ForwardResult{
		RequestID:     requestID,
		Usage:         usageVal,
		Model:         originalModel,
		UpstreamModel: mappedModel,
		Stream:        false,
		Duration:      time.Since(startTime),
	}, nil
}

// writeCursorOpenAICompatibleNativeStream 把 OpenAI Chat Completions 流式响应
// （text/event-stream，data: {...}）逐块回转成 Gemini 原生 SSE 写出。
func (s *GeminiMessagesCompatService) writeCursorOpenAICompatibleNativeStream(
	c *gin.Context,
	account *Account,
	resp *http.Response,
	originalModel string,
	mappedModel string,
	startTime time.Time,
	requestID string,
) (*ForwardResult, error) {
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Header("Content-Type", "text/event-stream; charset=utf-8")
	c.Status(http.StatusOK)

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return nil, errors.New("cursor openai-compatible: streaming not supported")
	}

	reader := bufio.NewReader(resp.Body)
	usage := &ClaudeUsage{}
	var firstTokenMs *int
	sawContent := false
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 && (err == nil || errors.Is(err, io.EOF)) {
			trimmed := strings.TrimRight(line, "\r\n")
			if !strings.HasPrefix(trimmed, "data:") {
				if !sawContent {
					_, _ = io.WriteString(c.Writer, line)
					flusher.Flush()
				}
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if payload == "" || payload == "[DONE]" {
				continue
			}
			geminiChunk, u := openAIChatCompletionsChunkToGemini([]byte(payload))
			if u != nil {
				usage = u
			}
			if geminiChunk != nil {
				if firstTokenMs == nil {
					ms := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &ms
				}
				sawContent = true
				_, _ = fmt.Fprintf(c.Writer, "data: %s\n\n", string(geminiChunk))
				flusher.Flush()
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			break
		}
	}
	var usageVal ClaudeUsage
	if usage != nil {
		usageVal = *usage
	}
	return &ForwardResult{
		RequestID:     requestID,
		Usage:         usageVal,
		Model:         originalModel,
		UpstreamModel: mappedModel,
		Stream:        true,
		Duration:      time.Since(startTime),
		FirstTokenMs:  firstTokenMs,
	}, nil
}

// openAIChatCompletionsResponseToGemini 把 OpenAI Chat Completions 非流式响应转成
// Gemini generateContent 原生响应（与上游真实用量一致，不折算、不补默认值）。
func openAIChatCompletionsResponseToGemini(body []byte) ([]byte, *ClaudeUsage, error) {
	var oc struct {
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &oc); err != nil {
		return nil, nil, err
	}
	candidates := make([]map[string]any, 0, len(oc.Choices))
	for _, ch := range oc.Choices {
		candidates = append(candidates, map[string]any{
			"content": map[string]any{
				"parts": []map[string]any{{"text": ch.Message.Content}},
				"role":  "model",
			},
			"finishReason": normalizeOpenAIFinishReason(ch.FinishReason),
		})
	}
	if len(candidates) == 0 {
		candidates = append(candidates, map[string]any{
			"content":      map[string]any{"parts": []any{}, "role": "model"},
			"finishReason": "STOP",
		})
	}
	gemini := map[string]any{"candidates": candidates}
	if oc.Usage != nil {
		gemini["usageMetadata"] = map[string]any{
			"promptTokenCount":     oc.Usage.PromptTokens,
			"candidatesTokenCount": oc.Usage.CompletionTokens,
			"totalTokenCount":      oc.Usage.TotalTokens,
		}
	}
	out, err := json.Marshal(gemini)
	if err != nil {
		return nil, nil, err
	}
	var usage *ClaudeUsage
	if oc.Usage != nil {
		usage = &ClaudeUsage{
			InputTokens:  oc.Usage.PromptTokens,
			OutputTokens: oc.Usage.CompletionTokens,
		}
	}
	return out, usage, nil
}

// openAIChatCompletionsChunkToGemini 把 OpenAI Chat Completions 流式块（data: {...}）
// 转成 Gemini 原生 SSE 块；上游未携带增量内容或已结束的块返回 nil chunk（仅更新用量）。
func openAIChatCompletionsChunkToGemini(chunk []byte) ([]byte, *ClaudeUsage) {
	var oc struct {
		Choices []struct {
			Delta struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(chunk, &oc); err != nil {
		return nil, nil
	}
	candidates := make([]map[string]any, 0, len(oc.Choices))
	for _, ch := range oc.Choices {
		part := map[string]any{}
		if ch.Delta.Content != "" {
			part["text"] = ch.Delta.Content
		}
		cand := map[string]any{
			"content": map[string]any{
				"parts": []map[string]any{part},
				"role":  "model",
			},
		}
		if fr := normalizeOpenAIFinishReason(ch.FinishReason); fr != "" {
			cand["finishReason"] = fr
		}
		candidates = append(candidates, cand)
	}
	gemini := map[string]any{"candidates": candidates}
	if oc.Usage != nil {
		gemini["usageMetadata"] = map[string]any{
			"promptTokenCount":     oc.Usage.PromptTokens,
			"candidatesTokenCount": oc.Usage.CompletionTokens,
			"totalTokenCount":      oc.Usage.TotalTokens,
		}
	}
	out, err := json.Marshal(gemini)
	if err != nil {
		return nil, nil
	}
	var usage *ClaudeUsage
	if oc.Usage != nil {
		usage = &ClaudeUsage{
			InputTokens:  oc.Usage.PromptTokens,
			OutputTokens: oc.Usage.CompletionTokens,
		}
	}
	return out, usage
}

// normalizeOpenAIFinishReason 把 OpenAI finish_reason 映射为 Gemini finishReason。
// 未知值回落 STOP（仅 apikey 反代场景，工具调用等罕见）。
func normalizeOpenAIFinishReason(reason string) string {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "STOP":
		return "STOP"
	case "LENGTH":
		return "MAX_TOKENS"
	case "CONTENT_FILTER":
		return "SAFETY"
	case "TOOL_CALLS", "FUNCTION_CALL":
		return "STOP"
	default:
		return ""
	}
}

// cursorClaudeUsageToAnthropicUsage 逐字段搬运真实用量（不折算、不补默认值）。
func cursorClaudeUsageToAnthropicUsage(u ClaudeUsage) apicompat.AnthropicUsage {
	return apicompat.AnthropicUsage{
		InputTokens:              u.InputTokens,
		OutputTokens:             u.OutputTokens,
		CacheCreationInputTokens: u.CacheCreationInputTokens,
		CacheReadInputTokens:     u.CacheReadInputTokens,
	}
}

// cursorSSEDataPayloads 按 SSE 规范取出全部 data 字段（兼容 "data:" / "data: "）。
func cursorSSEDataPayloads(body []byte) []string {
	var payloads []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimRight(line, "\r")
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			payloads = append(payloads, strings.TrimSpace(payload))
		}
	}
	return payloads
}

// cursorGeminiPart 是原生入站 parts 元素的文本投影。
type cursorGeminiPart struct {
	Text *string `json:"text"`
}

// cursorGeminiFunctionCall 是 parts[].functionCall 的投影。
type cursorGeminiFunctionCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// cursorGeminiFunctionResponse 是 parts[].functionResponse 的投影。
type cursorGeminiFunctionResponse struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

// cursorGeminiRequestToChatCompletions 把 v1beta generateContent 入站转成
// Chat Completions 请求，**完整**带上工具语义（§25.17.2）。
//
// 必须真实进入转换而不只进摘要的对象：
//   - tools[].functionDeclarations 的名称/描述/参数 schema → Chat tools；
//   - toolConfig.functionCallingConfig → tool_choice（模式与允许集合的合法性在此校验）；
//   - contents 内 functionCall → assistant.tool_calls（保留 call ID/名称/args）；
//   - contents 内 functionResponse → tool 消息（按同一 call ID 关联回原 exec）。
func cursorGeminiRequestToChatCompletions(body []byte, model string, stream bool) ([]byte, error) {
	var req struct {
		Contents []struct {
			Role  string            `json:"role"`
			Parts []json.RawMessage `json:"parts"`
		} `json:"contents"`
		SystemInstruction *struct {
			Parts []json.RawMessage `json:"parts"`
		} `json:"systemInstruction"`
		GenerationConfig struct {
			Temperature     *float64 `json:"temperature"`
			TopP            *float64 `json:"topP"`
			MaxOutputTokens *int     `json:"maxOutputTokens"`
		} `json:"generationConfig"`
		Tools      json.RawMessage `json:"tools"`
		ToolConfig json.RawMessage `json:"toolConfig"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("cursor: parse gemini request: %w", err)
	}
	if strings.TrimSpace(model) == "" {
		return nil, errors.New("cursor: missing model for native request")
	}

	messages := make([]apicompat.ChatMessage, 0, len(req.Contents)+1)

	if req.SystemInstruction != nil {
		text, err := cursorGeminiPartsText(req.SystemInstruction.Parts)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(text) != "" {
			messages = append(messages, cursorChatTextMessage("system", text))
		}
	}

	for _, content := range req.Contents {
		role := strings.ToLower(strings.TrimSpace(content.Role))
		switch role {
		case "", "user":
			role = "user"
		case "model":
			role = "assistant"
		default:
			return nil, fmt.Errorf("cursor: unsupported gemini role %q", content.Role)
		}
		var textParts strings.Builder
		var calls []apicompat.ChatToolCall
		for _, raw := range content.Parts {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				return nil, fmt.Errorf("cursor: parse gemini part: %w", err)
			}
			if textRaw, ok := fields["text"]; ok {
				var text string
				if err := json.Unmarshal(textRaw, &text); err != nil {
					return nil, fmt.Errorf("cursor: parse gemini part text: %w", err)
				}
				textParts.WriteString(text)
				continue
			}
			if callRaw, ok := fields["functionCall"]; ok {
				var call cursorGeminiFunctionCall
				if err := json.Unmarshal(callRaw, &call); err != nil {
					return nil, fmt.Errorf("cursor: parse gemini functionCall: %w", err)
				}
				name := strings.TrimSpace(call.Name)
				if name == "" {
					return nil, fmt.Errorf("cursor: gemini functionCall without name")
				}
				args := "{}"
				if len(bytes.TrimSpace(call.Args)) > 0 {
					args = string(bytes.TrimSpace(call.Args))
				}
				callID := strings.TrimSpace(call.ID)
				if callID == "" {
					// 原生 functionCall 不带 id 时按 §25.14-D 明确失败：不凭名字猜关联。
					return nil, fmt.Errorf("cursor: gemini functionCall %q without id (ambiguous association)", name)
				}
				calls = append(calls, apicompat.ChatToolCall{
					ID:       callID,
					Type:     "function",
					Function: apicompat.ChatFunctionCall{Name: name, Arguments: args},
				})
				continue
			}
			if respRaw, ok := fields["functionResponse"]; ok {
				var result cursorGeminiFunctionResponse
				if err := json.Unmarshal(respRaw, &result); err != nil {
					return nil, fmt.Errorf("cursor: parse gemini functionResponse: %w", err)
				}
				callID := strings.TrimSpace(result.ID)
				if callID == "" {
					return nil, fmt.Errorf("cursor: gemini functionResponse without id (ambiguous association)")
				}
				payload := strings.TrimSpace(string(result.Response))
				if payload == "" || payload == "null" {
					payload = "{}"
				}
				responseText := payload
				if err := json.Unmarshal([]byte(payload), &responseText); err != nil {
					responseText = payload
				}
				content, err := json.Marshal(responseText)
				if err != nil {
					return nil, fmt.Errorf("cursor: encode gemini functionResponse: %w", err)
				}
				messages = append(messages, apicompat.ChatMessage{
					Role:       "tool",
					ToolCallID: callID,
					Content:    content,
				})
				continue
			}
			// 其余 part 类型（inlineData 等）没有 Cursor 等价语义：明确失败关闭，不静默丢弃。
			return nil, fmt.Errorf("cursor: gemini native request only supports text/functionCall/functionResponse parts, got %s", cursorGeminiPartKind(raw))
		}
		if role == "assistant" && len(calls) > 0 {
			message := apicompat.ChatMessage{Role: "assistant", ToolCalls: calls}
			if text := textParts.String(); strings.TrimSpace(text) != "" {
				content, _ := json.Marshal(text)
				message.Content = content
			}
			messages = append(messages, message)
			continue
		}
		text := textParts.String()
		if strings.TrimSpace(text) == "" {
			continue
		}
		messages = append(messages, cursorChatTextMessage(role, text))
	}

	if len(messages) == 0 {
		return nil, errors.New("cursor: gemini request carries no text content")
	}

	cc := apicompat.ChatCompletionsRequest{
		Model:    model,
		Messages: messages,
		Stream:   stream,
	}
	if req.GenerationConfig.Temperature != nil {
		cc.Temperature = req.GenerationConfig.Temperature
	}
	if req.GenerationConfig.TopP != nil {
		cc.TopP = req.GenerationConfig.TopP
	}
	if req.GenerationConfig.MaxOutputTokens != nil && *req.GenerationConfig.MaxOutputTokens > 0 {
		v := *req.GenerationConfig.MaxOutputTokens
		cc.MaxCompletionTokens = &v
	}
	// 工具声明：名称/描述/参数 schema 逐字进入 Chat tools（不只进摘要）。
	tools, err := cursorGeminiToolsToChatTools(req.Tools)
	if err != nil {
		return nil, err
	}
	// ANY 模式显式 allowedFunctionNames → 实际转换只暴露**允许子集**（§25.17.2 Gemini 段）。
	// 声明中未被允许的工具不得进入上游；AUTO/NONE 与非显式 ANY 保持现有全量语义。
	if allowed := cursorGeminiAllowedFunctionNames(body); len(allowed) > 0 {
		set := make(map[string]struct{}, len(allowed))
		for _, name := range allowed {
			set[strings.TrimSpace(name)] = struct{}{}
		}
		subset := make([]apicompat.ChatTool, 0, len(tools))
		for _, tool := range tools {
			if tool.Function != nil {
				if _, ok := set[strings.TrimSpace(tool.Function.Name)]; ok {
					subset = append(subset, tool)
				}
			}
		}
		tools = subset
	}
	cc.Tools = tools
	// 工具选择：模式与允许集合在适配边界校验（未知模式/未声明名称 → 400，未出站）。
	if len(bytes.TrimSpace(req.ToolConfig)) > 0 {
		mode, _, err := cursorGeminiToolChoiceMode(body)
		if err != nil {
			return nil, err
		}
		switch mode {
		case "auto":
			cc.ToolChoice = json.RawMessage(`"auto"`)
		case "none":
			cc.ToolChoice = json.RawMessage(`"none"`)
		case "required":
			cc.ToolChoice = json.RawMessage(`"required"`)
		}
	}

	out, err := json.Marshal(cc)
	if err != nil {
		return nil, fmt.Errorf("cursor: marshal chat completions request: %w", err)
	}
	return out, nil
}

// cursorGeminiAllowedFunctionNames 从 toolConfig.functionCallingConfig 提取 ANY 模式下的
// 允许函数名子集。仅当 mode 为 ANY 且显式给出非空 allowedFunctionNames 时返回该子集；
// 其余情况返回 nil（交由现有全量语义）。声明合法性由 cursorGeminiToolChoiceMode 在出站前
// 校验，此处只负责按已接受的约束裁剪实际转换产物，不新增选择器或放宽一致性。
func cursorGeminiAllowedFunctionNames(body []byte) []string {
	var doc struct {
		ToolConfig *struct {
			FunctionCallingConfig *struct {
				Mode                 string   `json:"mode"`
				AllowedFunctionNames []string `json:"allowedFunctionNames"`
			} `json:"functionCallingConfig"`
		} `json:"toolConfig"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	if doc.ToolConfig == nil || doc.ToolConfig.FunctionCallingConfig == nil {
		return nil
	}
	if strings.ToUpper(strings.TrimSpace(doc.ToolConfig.FunctionCallingConfig.Mode)) != "ANY" {
		return nil
	}
	allowed := make([]string, 0, len(doc.ToolConfig.FunctionCallingConfig.AllowedFunctionNames))
	for _, raw := range doc.ToolConfig.FunctionCallingConfig.AllowedFunctionNames {
		if name := strings.TrimSpace(raw); name != "" {
			allowed = append(allowed, name)
		}
	}
	return allowed
}

// cursorGeminiToolsToChatTools 把 functionDeclarations 转成 Chat tools（逐字段保真）。
func cursorGeminiToolsToChatTools(raw json.RawMessage) ([]apicompat.ChatTool, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var declarations []struct {
		FunctionDeclarations []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"functionDeclarations"`
	}
	if err := json.Unmarshal(raw, &declarations); err != nil {
		return nil, fmt.Errorf("cursor: parse gemini functionDeclarations: %w", err)
	}
	var tools []apicompat.ChatTool
	for _, entry := range declarations {
		for _, decl := range entry.FunctionDeclarations {
			name := strings.TrimSpace(decl.Name)
			if name == "" {
				return nil, fmt.Errorf("cursor: gemini functionDeclaration without name")
			}
			tools = append(tools, apicompat.ChatTool{
				Type: "function",
				Function: &apicompat.ChatFunction{
					Name:        name,
					Description: decl.Description,
					Parameters:  decl.Parameters,
				},
			})
		}
	}
	return tools, nil
}

// cursorGeminiPartsText 拼接 parts 中的文本；出现非文本 part 即失败关闭。
func cursorGeminiPartsText(parts []json.RawMessage) (string, error) {
	var b strings.Builder
	for _, raw := range parts {
		var part cursorGeminiPart
		if err := json.Unmarshal(raw, &part); err != nil {
			return "", fmt.Errorf("cursor: parse gemini part: %w", err)
		}
		if part.Text == nil {
			// 不猜 part 类型：直接把原始 part 名写进错误便于定位（不含用户内容）。
			return "", fmt.Errorf("cursor: gemini native request only supports text parts, got %s", cursorGeminiPartKind(raw))
		}
		b.WriteString(*part.Text)
	}
	return b.String(), nil
}

// cursorGeminiPartKind 返回 part 的首个键名（仅用于错误文案，不含内容）。
func cursorGeminiPartKind(raw json.RawMessage) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "unknown"
	}
	for _, key := range []string{"inlineData", "fileData", "functionCall", "functionResponse", "executableCode", "codeExecutionResult"} {
		if _, ok := fields[key]; ok {
			return key
		}
	}
	return "unknown"
}

// cursorChatTextMessage 构造一条纯文本 Chat Completions 消息（content 为 JSON 字符串）。
func cursorChatTextMessage(role, text string) apicompat.ChatMessage {
	content, _ := json.Marshal(text)
	return apicompat.ChatMessage{Role: role, Content: content}
}

// cursorGeminiFinishReason 把 Chat Completions 的 finish_reason 映射为 Gemini 枚举。
func cursorGeminiFinishReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	case "tool_calls", "function_call":
		return "STOP"
	default:
		return "STOP"
	}
}

// cursorChatMessageText 从 ChatMessage.Content 提取纯文本（字符串或纯文本 parts）。
func cursorChatMessageText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []apicompat.ChatContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, part := range parts {
			if part.Type == "text" {
				b.WriteString(part.Text)
			}
		}
		return b.String()
	}
	return ""
}
