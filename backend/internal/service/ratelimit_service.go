package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/tidwall/gjson"
)

// RateLimitService 处理限流和过载状态管理
type RateLimitService struct {
	accountRepo           AccountRepository
	usageRepo             UsageLogRepository
	cfg                   *config.Config
	geminiQuotaService    *GeminiQuotaService
	tempUnschedCache      TempUnschedCache
	openAIAPIKeyHealth    OpenAIAPIKeyHealthCache
	timeoutCounterCache   TimeoutCounterCache
	openAI403CounterCache OpenAI403CounterCache
	settingService        *SettingService
	tokenCacheInvalidator TokenCacheInvalidator
	runtimeBlocker        AccountRuntimeBlocker
	opsRepo               OpsRepository
	// cnQuotaLifecycle 额度耗尽状态机响应式入口（D-QL-002，可选依赖；
	// CN 402/429 响应式信号经此移交停调语义，见 ratelimit_cn_providers.go）。
	cnQuotaLifecycle CNQuotaLifecycleEntry
	// modelTransient 是 OAuth 401 失败连击阶梯（AC-A1）的共享状态机引用。
	// 由 gateway 构造期注入同一实例（与 5xx 阶梯共用，单一事实源）；
	// 只存引用、不 new。为 nil 时 401 阶梯不生效，保持旧行为的 10 分钟失败
	// 关闭语义（wiring 回退）。
	modelTransient *openAIAccountModelTransientState
	// ollamaCloudUsageProbe is the optional Ollama Cloud usage probe scheduler
	// injected via SetOllamaCloudUsageProbeScheduler. See
	// ratelimit_service_ollama_429.go for how real-Ollama 429s schedule an async
	// probe to learn the true usage-window reset.
	ollamaCloudUsageProbe ollamaCloudUsageProbeScheduler
	usageCacheMu          sync.RWMutex
	usageCache            map[int64]*geminiUsageCacheEntry

	// OpenAI Team 联动熔断的进程内去重：teamID → 去重窗口截止时间
	openaiTeamLinkedMu     sync.Mutex
	openaiTeamLinkedRecent map[string]time.Time

	// D2：探测链写入入口的 per-account 串行锁已下沉到仓库层（E38）：由 accountRepository 的
	// modelRateLimitWriteLocks 经 WithModelRateLimitAccountLock 与 commitModelRateLimitSet 持有。
	// 探测族写入口（ApplyModelRateLimitObservation）与业务 SET（SetModelRateLimit /
	// SetModelRateLimitWithPreciseReset）经同一仓库锁互斥，确保同账号不同 model-key 的
	// read-modify-write 不互相覆盖（D：并发写合并）。service 层不再保留该锁。

	// D4：账号侧冻结上界来源（由探测调度器注入），用于管理端/阈值计算展示有效阈值。
	freshnessBoundsProvider AccountFreshnessUpperBoundProvider
	// D4：陈旧告警关闭钩子。在「恢复」的同一原子状态变更内（仓库层 per-account 写锁持有期间，
	// ApplyModelRateLimitObservation 经 WithModelRateLimitAccountLock 包裹）关闭对应维度的陈旧告警
	// ——关闭挂在写入口恢复路径内，不靠轮询收敛。
	freshnessAlertResolver func(ctx context.Context, accountID int64, scope string, accountLevel bool) error
}

type AccountRuntimeBlocker interface {
	BlockAccountScheduling(account *Account, until time.Time, reason string)
	ClearAccountSchedulingBlock(accountID int64)
}

// SuccessfulTestRecoveryResult 表示测试成功后恢复了哪些运行时状态。
type SuccessfulTestRecoveryResult struct {
	ClearedError     bool
	ClearedRateLimit bool
}

// AccountRecoveryOptions 控制账号恢复时的附加行为。
type AccountRecoveryOptions struct {
	InvalidateToken bool
}

type geminiUsageCacheEntry struct {
	windowStart time.Time
	cachedAt    time.Time
	totals      GeminiUsageTotals
}

type geminiUsageTotalsBatchProvider interface {
	GetGeminiUsageTotalsBatch(ctx context.Context, accountIDs []int64, startTime, endTime time.Time) (map[int64]GeminiUsageTotals, error)
}

const geminiPrecheckCacheTTL = time.Minute

const (
	defaultRateLimit429CooldownSeconds = 5
	maxRateLimit429CooldownSeconds     = 7200
)

const (
	openAIImageRateLimitDefaultCooldown = time.Minute
	openAIImageRateLimitReason          = "openai_image_rate_limited"
	openAIImageCapabilityLossCooldown   = 30 * time.Minute
	openAIImageCapabilityLossReason     = "openai_image_capability_lost"
)

var openAIImageTryAgainPattern = regexp.MustCompile(`(?i)try again in\s+([0-9]+(?:\.[0-9]+)?)\s*(ms|s|sec|secs|second|seconds|m|min|mins|minute|minutes)`)

var openCodeGoUsageLimitResetPattern = regexp.MustCompile(`(?i)\bresets\s+in\s+`)

var openCodeGoUsageLimitDurationPartPattern = regexp.MustCompile(`(?i)^([0-9]+(?:\.[0-9]+)?)\s*(s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|week|weeks)\b`)

const (
	openAI403CooldownMinutesDefault = 10
	openAI403DisableThreshold       = 3
	openAI403CounterWindowMinutes   = 180
)

// oauth401RecoverableMarker 是 OAuth 401 连击阶梯写入 TempUnschedState 的固定类别标记
// （AC-A1）。值等匹配用，不得填上游错误全文。
const oauth401RecoverableMarker = "oauth_401_recoverable"

// buildOAuth401RecoverableReason 生成 OAuth 401 连击阶梯可解析的 TempUnschedState JSON
// reason（AC-A1）：MatchedKeyword 固定为 oauth401RecoverableMarker，ErrorMessage 保留原 msg 文案
// （供排障），UntilUnix/TriggeredAtUnix 记录冷却窗口。
func buildOAuth401RecoverableReason(errorMsg string, until, now time.Time, streak int) string {
	state := TempUnschedState{
		UntilUnix:       until.Unix(),
		TriggeredAtUnix: now.Unix(),
		StatusCode:      401,
		MatchedKeyword:  oauth401RecoverableMarker,
		ErrorMessage:    errorMsg,
		TriggerCount:    int64(streak),
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return errorMsg
	}
	return string(raw)
}

// NewRateLimitService 创建RateLimitService实例
func NewRateLimitService(accountRepo AccountRepository, usageRepo UsageLogRepository, cfg *config.Config, geminiQuotaService *GeminiQuotaService, tempUnschedCache TempUnschedCache) *RateLimitService {
	return &RateLimitService{
		accountRepo:        accountRepo,
		usageRepo:          usageRepo,
		cfg:                cfg,
		geminiQuotaService: geminiQuotaService,
		tempUnschedCache:   tempUnschedCache,
		usageCache:         make(map[int64]*geminiUsageCacheEntry),
	}
}

// SetTimeoutCounterCache 设置超时计数器缓存（可选依赖）
func (s *RateLimitService) SetTimeoutCounterCache(cache TimeoutCounterCache) {
	s.timeoutCounterCache = cache
}

func (s *RateLimitService) SetOpenAIAPIKeyHealthCache(cache OpenAIAPIKeyHealthCache) {
	s.openAIAPIKeyHealth = cache
}

// SetOpenAI403CounterCache 设置 OpenAI 403 连续失败计数器（可选依赖）
func (s *RateLimitService) SetOpenAI403CounterCache(cache OpenAI403CounterCache) {
	s.openAI403CounterCache = cache
}

// OpenAI403CounterCache 只读暴露已注入的 403 连续失败计数缓存（供 wire 装配
// ProvideCNQuotaLifecycleService 将其回注额度耗尽状态机，使 2xx 恢复能清零三振计数；
// 方案 §3.3「2xx → 清 error 恢复并清零三振计数」在生产闭环生效）。未注入返回 nil
// （调用方据此跳过清零，不影响恢复闭环）。
func (s *RateLimitService) OpenAI403CounterCache() OpenAI403CounterCache {
	if s == nil {
		return nil
	}
	return s.openAI403CounterCache
}

// SetSettingService 设置系统设置服务（可选依赖）
func (s *RateLimitService) SetSettingService(settingService *SettingService) {
	s.settingService = settingService
}

// SetTokenCacheInvalidator 设置 token 缓存清理器（可选依赖）
func (s *RateLimitService) SetTokenCacheInvalidator(invalidator TokenCacheInvalidator) {
	s.tokenCacheInvalidator = invalidator
}

// SetModelTransientState 注入 OAuth 401 失败连击阶梯（AC-A1）共享状态机。
// 与 OpenAIGatewayService 持有的同一实例（单一事实源）；只存引用、不 new。
// 装配未注入（nil）时 401 阶梯不生效，走旧 10 分钟冷却回退语义。
func (s *RateLimitService) SetModelTransientState(state *openAIAccountModelTransientState) {
	s.modelTransient = state
}

func (s *RateLimitService) SetAccountRuntimeBlocker(blocker AccountRuntimeBlocker) {
	s.runtimeBlocker = blocker
}

// SetOpsRepository sets the ops repository used to record health-breaker warning
// alerts. Optional; when nil, L2 warnings are logged only.
func (s *RateLimitService) SetOpsRepository(opsRepo OpsRepository) {
	s.opsRepo = opsRepo
}

// SetFreshnessBoundsProvider 注入账号侧冻结上界来源（D4，由探测调度器提供）。
func (s *RateLimitService) SetFreshnessBoundsProvider(p AccountFreshnessUpperBoundProvider) {
	s.freshnessBoundsProvider = p
}

// SetFreshnessAlertResolver 注入陈旧告警关闭钩子（D4）。fn 在写入口恢复迁移的同一 ent 事务
// 内（仍持有该账号写锁）被调用，用于关闭对应维度的陈旧告警；fn 返回错误时随事务整体回滚
// （状态不提交、告警不变）并沿写入口传播（E20 #2，真原子语义）。
func (s *RateLimitService) SetFreshnessAlertResolver(fn func(ctx context.Context, accountID int64, scope string, accountLevel bool) error) {
	s.freshnessAlertResolver = fn
}

// resolveFreshnessAlertOnRecovery 在恢复写入的同一原子状态变更（ent 事务）内关闭对应维度告警。
// 失败不再吞错：错误沿写入口传播，由事务整体回滚（状态不提交、告警不变）。E20 #2。
func (s *RateLimitService) resolveFreshnessAlertOnRecovery(ctx context.Context, accountID int64, scope string, accountLevel bool) error {
	if s == nil || s.freshnessAlertResolver == nil {
		return nil
	}
	return s.freshnessAlertResolver(ctx, accountID, scope, accountLevel)
}

// AccountFreshnessUpperBound 返回某 (account, modelKey) 的有效上界（D4 三维阈值公式的
// 账号侧输入）；未注入来源时返回 0（调用方以 0 走基线）。
func (s *RateLimitService) AccountFreshnessUpperBound(accountID int64, modelKey string) time.Duration {
	if s == nil || s.freshnessBoundsProvider == nil {
		return 0
	}
	return s.freshnessBoundsProvider.AccountFreshnessUpperBound(accountID, modelKey)
}

// AccountFreshnessThreshold 返回某 (account, scope) 的有效阈值（D4 三维阈值公式）：
// max(对应维度基线, 该候选冻结上界)。scope == tokenHarbor_account_level_probe 走账号级基线，
// 其余走账号+模型基线。未注入上界来源时退化为对应维度基线。
//
// 入参 scope 是维度标识（可能为账号级占位 scope），但冻结上界的查询键必须是调度器
// 冻结时使用的 modelKey：账号级候选用空 modelKey 冻结（freezeCandidateBound(accID, "", total)），
// 故此处必须把特殊 scope 归一到空串再查上界；否则 provider 查不到该键返回 0，账号级
// 阈值退化为纯基线，与管理端展示、告警评估（EvaluateAccountLevelFreshness 已传 ""）
// 的取值不一致。模型级 scope 与 modelKey 同值，归一为空操作、行为不变。
func (s *RateLimitService) AccountFreshnessThreshold(accountID int64, scope string) time.Duration {
	baseline := accountModelFreshnessBaseline
	boundKey := scope
	if scope == tokenHarborAccountLevelProbeScope {
		baseline = accountLevelFreshnessBaseline
		boundKey = ""
	}
	return EffectiveFreshnessThreshold(baseline, s.AccountFreshnessUpperBound(accountID, boundKey))
}

func (s *RateLimitService) IsOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx context.Context) bool {
	if s == nil || s.settingService == nil {
		return false
	}
	gateway := &OpenAIGatewayService{rateLimitService: s}
	return gateway.isOpenAIAdvancedSchedulerStickyWeightedEnabled(ctx)
}

func (s *RateLimitService) notifyAccountSchedulingBlocked(account *Account, until time.Time, reason string) {
	if s == nil || s.runtimeBlocker == nil || account == nil {
		return
	}
	s.runtimeBlocker.BlockAccountScheduling(account, until, reason)
}

func (s *RateLimitService) notifyAccountSchedulingBlockCleared(accountID int64) {
	if s == nil || s.runtimeBlocker == nil || accountID <= 0 {
		return
	}
	s.runtimeBlocker.ClearAccountSchedulingBlock(accountID)
}

// ApplyAccountSchedulingThreshold evaluates admin-configured per-platform
// utilization thresholds and, when breached, parks the account as temp-
// unschedulable until the winning window resets. Returns true when the account
// is blocked (either newly or already paused for the same threshold reason).
func (s *RateLimitService) ApplyAccountSchedulingThreshold(ctx context.Context, account *Account) bool {
	if s == nil || s.settingService == nil || s.accountRepo == nil || account == nil || account.ID <= 0 {
		return false
	}
	if !account.IsActive() || !account.Schedulable {
		return false
	}

	now := time.Now().UTC()
	thresholds := s.settingService.GetAccountSchedulingThresholds(ctx)
	decision := EvaluateAccountSchedulingThreshold(account, thresholds, now)
	if !decision.ShouldPause || decision.Until == nil || !decision.Until.After(now) {
		s.applyAnthropicFableSchedulingThreshold(ctx, account, thresholds, now)
		return false
	}

	reason := BuildDetailedAccountSchedulingThresholdReason(AccountSchedulingThresholdReasonInput{
		Platform:         decision.Platform,
		Window:           decision.Window,
		Scope:            decision.Scope,
		ThresholdPercent: decision.ThresholdPercent,
		UsedPercent:      decision.UsedPercent,
		Until:            *decision.Until,
		Now:              now,
	})

	if accountHasSameSchedulingThresholdPause(account, *decision.Until, reason) {
		return true
	}
	if !account.IsSchedulable() {
		return false
	}

	account.TempUnschedulableUntil = cloneTimePtr(decision.Until)
	account.TempUnschedulableReason = reason
	s.notifyAccountSchedulingBlocked(account, *decision.Until, "account_scheduling_threshold")

	if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, *decision.Until, reason); err != nil {
		slog.Warn("account_scheduling_threshold_set_temp_unsched_failed",
			"account_id", account.ID,
			"platform", decision.Platform,
			"window", decision.Window,
			"scope", decision.Scope,
			"threshold_percent", decision.ThresholdPercent,
			"used_percent", decision.UsedPercent,
			"until", decision.Until.UTC(),
			"error", err)
	} else if s.tempUnschedCache != nil {
		if state := tempUnschedStateFromStoredReason(reason, decision.Until.Unix()); state != nil {
			if err := s.tempUnschedCache.SetTempUnsched(ctx, account.ID, state); err != nil {
				slog.Warn("account_scheduling_threshold_cache_set_failed", "account_id", account.ID, "error", err)
			}
		}
	}

	slog.Info("account_scheduling_threshold_temp_unschedulable",
		"account_id", account.ID,
		"platform", decision.Platform,
		"window", decision.Window,
		"scope", decision.Scope,
		"threshold_percent", decision.ThresholdPercent,
		"used_percent", decision.UsedPercent,
		"until", decision.Until.UTC())
	return true
}

func (s *RateLimitService) applyAnthropicFableSchedulingThreshold(ctx context.Context, account *Account, thresholds map[string]int, now time.Time) {
	decision := evaluateAnthropicFableSchedulingThreshold(account, thresholds, now)
	if !decision.ShouldPause || decision.Until == nil || !decision.Until.After(now) {
		return
	}
	if account.isRateLimitBlockingForKey(anthropicFableRateLimitKey) {
		return
	}

	reason := BuildDetailedAccountSchedulingThresholdReason(AccountSchedulingThresholdReasonInput{
		Platform:         decision.Platform,
		Window:           decision.Window,
		Scope:            decision.Scope,
		ThresholdPercent: decision.ThresholdPercent,
		UsedPercent:      decision.UsedPercent,
		Until:            *decision.Until,
		Now:              now,
	})
	setAccountModelRateLimitSnapshot(account, anthropicFableRateLimitKey, *decision.Until, reason, now)
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, anthropicFableRateLimitKey, *decision.Until, reason); err != nil {
		slog.Warn("anthropic_fable_scheduling_threshold_set_model_limit_failed",
			"account_id", account.ID,
			"threshold_percent", decision.ThresholdPercent,
			"used_percent", decision.UsedPercent,
			"until", decision.Until.UTC(),
			"error", err)
		return
	}

	slog.Info("anthropic_fable_scheduling_threshold_model_limited",
		"account_id", account.ID,
		"scope", anthropicFableRateLimitKey,
		"threshold_percent", decision.ThresholdPercent,
		"used_percent", decision.UsedPercent,
		"until", decision.Until.UTC())
}

func accountHasSameSchedulingThresholdPause(account *Account, until time.Time, reason string) bool {
	if account == nil || account.TempUnschedulableUntil == nil {
		return false
	}
	if account.TempUnschedulableUntil.UTC().Unix() != until.UTC().Unix() {
		return false
	}

	existing, ok := parseTempUnschedReasonPayload(account.TempUnschedulableReason)
	if !ok || existing.Source != AccountSchedulingThresholdReasonSource {
		return false
	}
	next, ok := parseTempUnschedReasonPayload(reason)
	if !ok || next.Source != AccountSchedulingThresholdReasonSource {
		return false
	}

	existing.TriggeredAtUnix = 0
	next.TriggeredAtUnix = 0
	return existing == next
}

// ErrorPolicyResult 表示错误策略检查的结果
type ErrorPolicyResult int

const (
	ErrorPolicyNone            ErrorPolicyResult = iota // 未命中任何策略，继续默认逻辑
	ErrorPolicySkipped                                  // 自定义错误码开启但未命中，跳过处理
	ErrorPolicyMatched                                  // 自定义错误码命中，应停止调度
	ErrorPolicyTempUnscheduled                          // 临时不可调度规则命中
)

// CheckErrorPolicy 检查自定义错误码和临时不可调度规则。
// 自定义错误码开启时覆盖后续所有逻辑（包括临时不可调度）。
func (s *RateLimitService) CheckErrorPolicy(ctx context.Context, account *Account, statusCode int, responseBody []byte, requestedModel ...string) ErrorPolicyResult {
	ctx = withTempUnschedulableModel(ctx, requestedModel)
	if account.IsCustomErrorCodesEnabled() {
		if account.ShouldHandleErrorCode(statusCode) {
			return ErrorPolicyMatched
		}
		slog.Info("account_error_code_skipped", "account_id", account.ID, "status_code", statusCode)
		return ErrorPolicySkipped
	}
	if account.IsPoolMode() {
		// 池模式只跳过默认账号状态处理；管理员显式配置的临时不可调度规则仍应生效。
		// 401 只在非凭据级且命中显式模型级规则时由规则处理，其余保留现有认证错误语义。
		if tempUnschedRulesApply(account, statusCode, responseBody, tempUnschedulableModel(ctx, nil)) &&
			s.tryTempUnschedulable(ctx, account, statusCode, responseBody) {
			return ErrorPolicyTempUnscheduled
		}
		return ErrorPolicySkipped
	}
	// The global overload cooldown is the default for ordinary accounts. Explicit
	// account policies above retain precedence over this fallback.
	if statusCode == 529 {
		return ErrorPolicyMatched
	}
	if s.tryTempUnschedulable(ctx, account, statusCode, responseBody, firstRequestedModel(requestedModel)) {
		return ErrorPolicyTempUnscheduled
	}
	return ErrorPolicyNone
}

// HandleUpstreamError 处理上游错误响应，标记账号状态
// 返回是否应该停止该账号的调度
func (s *RateLimitService) HandleUpstreamError(ctx context.Context, account *Account, statusCode int, headers http.Header, responseBody []byte, requestedModel ...string) (shouldDisable bool) {
	// 批1：5xx 的账号级停调登记（503 5 分钟 / 其它 5xx 30 秒）。
	// 必须早于池模式与自定义错误码早退：这两类账号同样需要进入停调池。
	// 判据不以 RetryableOnSameAccount 为前置。
	s.registerAccountScopedStop(ctx, account, statusCode, responseBody)
	ctx = withTempUnschedulableModel(ctx, requestedModel)
	// Team 联动熔断必须先于池模式/自定义错误码/临时不可调度的各类早退；
	// 同请求内与 fastpath 调用点的重复触发由方法内去重吸收。
	s.maybeHandleOpenAITeamLinkedError(ctx, account, statusCode, responseBody)
	customErrorCodesEnabled := account.IsCustomErrorCodesEnabled()

	// 池模式默认不标记本地账号状态；但管理员显式配置的临时不可调度规则优先。
	// 401 只在非凭据级且命中显式模型级规则时由规则处理，其余保留池模式现有的认证处理。
	if account.IsPoolMode() && !customErrorCodesEnabled {
		if tempUnschedRulesApply(account, statusCode, responseBody, tempUnschedulableModel(ctx, nil)) &&
			s.tryTempUnschedulable(ctx, account, statusCode, responseBody) {
			return true
		}
		// 池模式 401 升级处置（codebuddy-shadow-429 方案 §3 T5）：单次 401 仍不罚账号
		// （认证语义不变），但 5 分钟窗口累计满阈值时边沿触发临时停调，防止上游中转
		// key 失效后无限重试、永不冷却、永不告警。
		if statusCode == http.StatusUnauthorized {
			s.notePool401(ctx, account, time.Now())
		}
		slog.Info("pool_mode_error_skipped", "account_id", account.ID, "status_code", statusCode)
		return false
	}

	// apikey 类型账号：检查自定义错误码配置
	// 如果启用且错误码不在列表中，则不处理（不停止调度、不标记限流/过载）
	if !account.ShouldHandleErrorCode(statusCode) {
		slog.Info("account_error_code_skipped", "account_id", account.ID, "status_code", statusCode)
		return false
	}

	if statusCode == 529 {
		if customErrorCodesEnabled {
			s.handleCustomErrorCode(ctx, account, statusCode, extractUpstreamErrorMessage(responseBody))
			return true
		}
		s.handle529(ctx, account)
		return false
	}

	if len(requestedModel) > 0 && s.HandleUpstreamModelNotFound(ctx, account, requestedModel[0], statusCode, responseBody) {
		return true
	}

	// Anthropic official 5h / 7d window exhaustion is a hard account limit.
	// It must take precedence over user-configured 429 temp-unsched rules,
	// otherwise a broad "rate limit" keyword rule can shorten a multi-hour
	// cooldown to a local temporary pause.
	if statusCode == http.StatusTooManyRequests && account.Platform == PlatformAnthropic {
		// Fable may be rejected because the organization has no usage credits for
		// this model. Anthropic reports that as 429, but it is a model entitlement
		// failure rather than a shared account window exhaustion.
		fableCreditsRequired := s.persistAnthropicFableCreditsRequired(ctx, account, headers, responseBody, firstRequestedModel(requestedModel))
		// 7d_oi 是 Fable 模型专属的 7d 窗口：只标记模型级限流，账号对其他模型仍可调度。
		fableLimited := s.persistAnthropicFableWindowLimit(ctx, account, headers)
		if s.persistAnthropicExhaustedWindowLimit(ctx, account, headers) {
			return false
		}
		if fableCreditsRequired || fableLimited {
			return false
		}
	}

	// 先尝试临时不可调度规则（401 仅限非凭据级且命中显式模型级规则）
	// 如果匹配成功，直接返回，不执行后续禁用逻辑
	if tempUnschedRulesApply(account, statusCode, responseBody, tempUnschedulableModel(ctx, requestedModel)) {
		if s.tryTempUnschedulable(ctx, account, statusCode, responseBody, firstRequestedModel(requestedModel)) {
			return true
		}
	}

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(responseBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	if upstreamMsg != "" {
		upstreamMsg = truncateForLog([]byte(upstreamMsg), 512)
	}

	// Command Code 用量超限按文案区分、与状态码无关（见 ratelimit_command_code.go）；
	// 未识别的错误（含普通频率限制）继续走下面的默认逻辑。
	if account.IsCommandCode() && (statusCode == http.StatusPaymentRequired ||
		statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests) {
		if handled, disable := s.handleCommandCodeUsageError(ctx, account, statusCode, responseBody, upstreamMsg); handled {
			return disable
		}
	}
	// Cline 积分、花费上限与 ClinePass 超限按结构化错误区分，只冷却对应的钱包。
	// 400 是请求错误，不能因回显的模型名或请求内容触发钱包冷却。
	if account.IsCline() && (statusCode == http.StatusPaymentRequired ||
		statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests) {
		if s.handleClineError(ctx, account, statusCode, responseBody, upstreamMsg) {
			return false
		}
		// 402 只会是积分不足：冷却没写进去也不能落到下面的 402 默认分支——那里永久置
		// status=error，而周期探测只覆盖激活账号，充值后无法自动恢复。
		if statusCode == http.StatusPaymentRequired {
			return false
		}
	}

	switch statusCode {
	case 400:
		// "organization has been disabled" → 永久禁用
		if strings.Contains(strings.ToLower(upstreamMsg), "organization has been disabled") {
			msg := "Organization disabled (400): " + upstreamMsg
			s.handleAuthError(ctx, account, msg)
			shouldDisable = true
		} else if account.Platform == PlatformAnthropic && strings.Contains(strings.ToLower(upstreamMsg), "credit balance") {
			// Anthropic API key 余额不足（语义等同 402），停止调度
			msg := "Credit balance exhausted (400): " + upstreamMsg
			s.handleAuthError(ctx, account, msg)
			shouldDisable = true
		} else if strings.Contains(strings.ToLower(upstreamMsg), "identity verification is required") {
			// KYC 身份验证要求 → 永久禁用，账号需完成身份验证后才能恢复
			msg := "Identity verification required (400): " + upstreamMsg
			s.handleAuthError(ctx, account, msg)
			shouldDisable = true
		}
		// 其他 400 错误（如参数问题）不处理，不禁用账号
	case 401:
		// 外审第9轮:Spark 影子无独立凭据,401 是母账号 token 问题——失效缓存 / refresh_token 判断 /
		// 永久禁用 / 临时不可调度都必须落到凭据 owner(母账号),否则影子(无 refresh_token)必中
		// "refresh_token missing"永久禁用分支、母账号 token cache 也不会被清,把母账号可恢复的 token
		// 问题变成影子永久死亡。母账号被标记 temp-unschedulable 后由 parentHealthyForShadow 级联排除影子。
		// 非影子时 resolveCredentialAccount 返回自身;母账号缺失/损坏(orphan 影子,罕见)时回退到原 account。
		authAccount := account
		if resolved, rerr := resolveCredentialAccount(ctx, s.accountRepo, account); rerr == nil && resolved != nil {
			authAccount = resolved
		}
		// OpenAI: token_invalidated / token_revoked 表示 token 被永久作废（非过期），直接标记 error
		openai401Code := extractUpstreamErrorCode(responseBody)
		if authAccount.Platform == PlatformOpenAI && (openai401Code == "token_invalidated" || openai401Code == "token_revoked") {
			msg := "Token revoked (401): account authentication permanently revoked"
			if upstreamMsg != "" {
				msg = "Token revoked (401): " + upstreamMsg
			}
			s.handleAuthError(ctx, authAccount, msg)
			shouldDisable = true
			break
		}
		// OpenAI: {"detail":"Unauthorized"} 表示 token 完全无效（非标准 OpenAI 错误格式），直接标记 error
		if authAccount.Platform == PlatformOpenAI && gjson.GetBytes(responseBody, "detail").String() == "Unauthorized" {
			msg := "Unauthorized (401): account authentication failed permanently"
			if upstreamMsg != "" {
				msg = "Unauthorized (401): " + upstreamMsg
			}
			s.handleAuthError(ctx, authAccount, msg)
			shouldDisable = true
			break
		}
		// OAuth 账号在 401 错误时临时不可调度（给 token 刷新窗口）；非 OAuth 账号保持原有 SetError 行为。
		if authAccount.Type == AccountTypeOAuth {
			// 1. 失效缓存
			if s.tokenCacheInvalidator != nil {
				if err := s.tokenCacheInvalidator.InvalidateToken(ctx, authAccount); err != nil {
					slog.Warn("oauth_401_invalidate_cache_failed", "account_id", authAccount.ID, "error", err)
				}
			}
			// 缺少 refresh_token 的 OAuth 账号无法在冷却期内自愈（后台刷新服务也会跳过），
			// 直接走 SetError 永久禁用，避免冷却结束后再被选中产生一发无意义的 502。
			if strings.TrimSpace(authAccount.GetCredential("refresh_token")) == "" {
				msg := "Authentication failed (401): refresh_token missing, cannot recover"
				if upstreamMsg != "" {
					msg = "OAuth 401 (no refresh_token): " + upstreamMsg
				}
				s.handleAuthError(ctx, authAccount, msg)
				shouldDisable = true
				break
			}
			// 2. 临时不可调度，替代 SetError（保持 status=active 让刷新服务能拾取）
			// 注意：此处不再写回 account.Credentials/expires_at。
			// 原实现使用请求开始时的 account 快照整列覆盖 credentials JSONB（见
			// persistAccountCredentials → accountRepository.UpdateCredentials → SetCredentials），
			// 在另一个 worker 刚刷新完 refresh_token 的窄窗口内会把新 refresh_token 回滚为旧值，
			// 导致下一周期用旧 refresh_token 调上游拿到 invalid_grant 后，
			// tryRecoverFromRefreshRace 重读 DB 发现 currentRT == usedRT 也救不回来，账号被错误 disable。
			// 这里仅依赖 InvalidateToken + SetTempUnschedulable 让账号在冷却期内不被调度，
			// 冷却结束后由 token_provider 的 NeedsRefresh / token_refresh_service 走带分布式锁的正路刷新。
			msg := "Authentication failed (401): invalid or expired credentials"
			if upstreamMsg != "" {
				msg = "OAuth 401: " + upstreamMsg
			}
			if authAccount.Platform == PlatformAntigravity {
				extraUpdates := antigravityForceTokenRefreshExtra("401_invalid")
				if err := s.accountRepo.UpdateExtra(ctx, authAccount.ID, extraUpdates); err != nil {
					slog.Warn("antigravity_401_force_refresh_mark_failed", "account_id", authAccount.ID, "error", err)
				} else {
					authAccount.MergeExtra(extraUpdates)
					slog.Info("antigravity_401_force_refresh_marked", "account_id", authAccount.ID)
				}
			}
			// 失败连击阶梯（AC-A1）之前的模型键守门（AC-G2R6 must_fix 第3条主功能漏洞）：
			// 进入阶梯前检查模型键，空键（无 requestedModel，如定时刷新/保活触发或上游在非请求
			// 上下文返回 401）无法定位模型维度，阶梯失去意义且会对整账号无差别连击误伤；此时
			// 不进阶梯，直接走既有 OAuth401CooldownMinutes 冷却（失败关闭，同 modelTransient==nil
			// 的回退分支）。
			model := tempUnschedulableModel(ctx, requestedModel)
			// modelTransient 未注入（wiring 缺失）或模型键为空时回退旧行为：一次即 10 分钟冷却 + shouldDisable。
			if s.modelTransient == nil || strings.TrimSpace(model) == "" {
				if strings.TrimSpace(model) == "" {
					slog.Warn("oauth_401_empty_model_key_fallback_cooldown",
						"account_id", authAccount.ID, "platform", authAccount.Platform)
				}
				cooldownMinutes := s.cfg.RateLimit.OAuth401CooldownMinutes
				if cooldownMinutes <= 0 {
					cooldownMinutes = 10
				}
				until := time.Now().Add(time.Duration(cooldownMinutes) * time.Minute)
				s.notifyAccountSchedulingBlocked(authAccount, until, "oauth_401")
				if err := s.accountRepo.SetTempUnschedulable(ctx, authAccount.ID, until, msg); err != nil {
					slog.Warn("oauth_401_set_temp_unschedulable_failed", "account_id", authAccount.ID, "error", err)
				}
				shouldDisable = true
				break
			}
			// 失败连击阶梯（AC-A1）：共享状态机记录失败，按连击次数决定冷却。
			// streak==1：不置任何冷却，仅本次请求失败，账号继续可调度；
			// streak==2：冷却 openAIModelTransientShortCooldown（10s）；
			// streak>=3：冷却 openAIModelTransientLongCooldown（30s，用户裁定）。
			// 401 记账在 resolveCredentialAccount 解析后的母账号 ID 上（与下方 SetTempUnschedulable
			// 的 authAccount.ID 一致），成功出口对称清键（见 openai_account_scheduler.go）。
			decision := s.modelTransient.recordFailure(authAccount.ID, model, time.Now())
			if decision.Cooldown <= 0 {
				// streak==1：不置冷却、账号继续可调度（仅本次请求失败）。
				shouldDisable = false
				break
			}
			now := time.Now()
			until := now.Add(decision.Cooldown)
			s.notifyAccountSchedulingBlocked(authAccount, until, "oauth_401")
			// 写入可解析的 TempUnschedState JSON reason（MatchedKeyword 固定类别标记，
			// ErrorMessage 保留原 msg 排障文案）。
			reason := buildOAuth401RecoverableReason(msg, until, now, decision.FailureStreak)
			if err := s.accountRepo.SetTempUnschedulable(ctx, authAccount.ID, until, reason); err != nil {
				slog.Warn("oauth_401_set_temp_unschedulable_failed", "account_id", authAccount.ID, "error", err)
			}
			shouldDisable = true
		} else {
			// 非 OAuth：保持 SetError 行为
			msg := "Authentication failed (401): invalid or expired credentials"
			if upstreamMsg != "" {
				msg = "Authentication failed (401): " + upstreamMsg
			}
			s.handleAuthError(ctx, authAccount, msg)
			shouldDisable = true
		}
	case 402:
		// 国产供应商 / OpenCode Zen / Command Code：余额（积分）不足是可恢复状态
		// （充值/检测恢复后由周期任务自动解除），不能走 handleAuthError 永久置
		// status=error。改为可恢复的临时停调。
		// web 接入模式账号无 API 余额概念，排除在 CN 冷却链之外（方案 §6）——CN 侧
		// 用 isCNCoolingEligible，上游新增的 OpenCode Zen / Command Code 分支照常纳入。
		if isCNCoolingEligible(account) || account.IsOpenCodeZen() || account.IsCommandCode() {
			s.handleCNProviderInsufficientBalance(ctx, account, upstreamMsg)
			shouldDisable = true
			break
		}
		// OpenAI: deactivated_workspace 表示工作区已停用，直接标记 error
		if account.Platform == PlatformOpenAI && gjson.GetBytes(responseBody, "detail.code").String() == "deactivated_workspace" {
			msg := "Workspace deactivated (402): workspace has been deactivated"
			s.handleAuthError(ctx, account, msg)
			shouldDisable = true
			break
		}
		// 支付要求：余额不足或计费问题，停止调度
		msg := "Payment required (402): insufficient balance or billing issue"
		if upstreamMsg != "" {
			msg = "Payment required (402): " + upstreamMsg
		}
		s.handleAuthError(ctx, account, msg)
		shouldDisable = true
	case 403:
		logger.LegacyPrintf(
			"service.ratelimit",
			"[HandleUpstreamErrorRaw] account_id=%d platform=%s type=%s status=403 request_id=%s cf_ray=%s upstream_msg=%s raw_body=%s",
			account.ID,
			account.Platform,
			account.Type,
			strings.TrimSpace(headers.Get("x-request-id")),
			strings.TrimSpace(headers.Get("cf-ray")),
			upstreamMsg,
			truncateForLog(responseBody, 1024),
		)
		// KNCY-F：cursor 平台上游「额度不足」是「今天花完了」而非「账号坏了」，
		// 只做 5 分钟临时停调、额度刷新后由下一轮调度自然恢复，绝不 SetError 永久摘除。
		if isCursorUpstreamQuotaInsufficient403(account, upstreamMsg, responseBody) {
			s.handleCursorUpstreamQuotaInsufficient(ctx, account, upstreamMsg)
			shouldDisable = true // 本次请求换号，账号本身不判死
			break
		}
		shouldDisable = s.handle403(ctx, account, upstreamMsg, responseBody)
	case 429:
		// 证据留存：403 有原文日志，429 之前没有，导致免费档这类报错只能靠人工
		// 截图取证。此处固定记录可复现的最小证据（Retry-After 头 + 机读类型码 +
		// 512 字原文），后续同类问题直接查日志，不再找用户要截图。
		slog.Info("upstream_429_evidence",
			"account_id", account.ID,
			"platform", account.Platform,
			"retry_after", strings.TrimSpace(headers.Get("Retry-After")),
			"upstream_type", gjson.GetBytes(responseBody, "error.type").String(),
			"upstream_code", gjson.GetBytes(responseBody, "error.code").String(),
			"raw_body", truncateForLog(responseBody, 512),
		)
		s.handle429(ctx, account, headers, responseBody)
		shouldDisable = false
	case 529:
		// Handled after pool/custom-code policy gates above.
		shouldDisable = false
	default:
		// 自定义错误码启用时：在列表中的错误码都应该停止调度
		if customErrorCodesEnabled {
			msg := "Custom error code triggered"
			if upstreamMsg != "" {
				msg = upstreamMsg
			}
			s.handleCustomErrorCode(ctx, account, statusCode, msg)
			shouldDisable = true
		} else if statusCode >= 500 {
			// 未启用自定义错误码时：仅记录5xx错误
			slog.Warn("account_upstream_error", "account_id", account.ID, "status_code", statusCode)
			shouldDisable = false
		}
	}

	return shouldDisable
}

// PreCheckUsage proactively checks local quota before dispatching a request.
// Returns false when the account should be skipped.
func (s *RateLimitService) PreCheckUsage(ctx context.Context, account *Account, requestedModel string) (bool, error) {
	if account == nil || account.Platform != PlatformGemini {
		return true, nil
	}
	if s.usageRepo == nil || s.geminiQuotaService == nil {
		return true, nil
	}

	quota, ok := s.geminiQuotaService.QuotaForAccount(ctx, account)
	if !ok {
		return true, nil
	}

	now := time.Now()
	modelClass := geminiModelClassFromName(requestedModel)

	// 1) Daily quota precheck (RPD; resets at PST midnight)
	{
		var limit int64
		if quota.SharedRPD > 0 {
			limit = quota.SharedRPD
		} else {
			switch modelClass {
			case geminiModelFlash:
				limit = quota.FlashRPD
			default:
				limit = quota.ProRPD
			}
		}

		if limit > 0 {
			start := geminiDailyWindowStart(now)
			totals, ok := s.getGeminiUsageTotals(account.ID, start, now)
			if !ok {
				stats, err := s.usageRepo.GetModelStatsWithFilters(ctx, start, now, 0, 0, account.ID, 0, nil, nil, nil)
				if err != nil {
					return true, err
				}
				totals = geminiAggregateUsage(stats)
				s.setGeminiUsageTotals(account.ID, start, now, totals)
			}

			var used int64
			if quota.SharedRPD > 0 {
				used = totals.ProRequests + totals.FlashRequests
			} else {
				switch modelClass {
				case geminiModelFlash:
					used = totals.FlashRequests
				default:
					used = totals.ProRequests
				}
			}

			if used >= limit {
				resetAt := geminiDailyResetTime(now)
				// NOTE:
				// - This is a local precheck to reduce upstream 429s.
				// - Do NOT mark the account as rate-limited here; rate_limit_reset_at should reflect real upstream 429s.
				slog.Info("gemini_precheck_daily_quota_reached", "account_id", account.ID, "used", used, "limit", limit, "reset_at", resetAt)
				return false, nil
			}
		}
	}

	// 2) Minute quota precheck (RPM; fixed window current minute)
	{
		var limit int64
		if quota.SharedRPM > 0 {
			limit = quota.SharedRPM
		} else {
			switch modelClass {
			case geminiModelFlash:
				limit = quota.FlashRPM
			default:
				limit = quota.ProRPM
			}
		}

		if limit > 0 {
			start := now.Truncate(time.Minute)
			stats, err := s.usageRepo.GetModelStatsWithFilters(ctx, start, now, 0, 0, account.ID, 0, nil, nil, nil)
			if err != nil {
				return true, err
			}
			totals := geminiAggregateUsage(stats)

			var used int64
			if quota.SharedRPM > 0 {
				used = totals.ProRequests + totals.FlashRequests
			} else {
				switch modelClass {
				case geminiModelFlash:
					used = totals.FlashRequests
				default:
					used = totals.ProRequests
				}
			}

			if used >= limit {
				resetAt := start.Add(time.Minute)
				// Do not persist "rate limited" status from local precheck. See note above.
				slog.Info("gemini_precheck_minute_quota_reached", "account_id", account.ID, "used", used, "limit", limit, "reset_at", resetAt)
				return false, nil
			}
		}
	}

	return true, nil
}

// PreCheckUsageBatch performs quota precheck for multiple accounts in one request.
// Returned map value=false means the account should be skipped.
func (s *RateLimitService) PreCheckUsageBatch(ctx context.Context, accounts []*Account, requestedModel string) (map[int64]bool, error) {
	result := make(map[int64]bool, len(accounts))
	for _, account := range accounts {
		if account == nil {
			continue
		}
		result[account.ID] = true
	}

	if len(accounts) == 0 || requestedModel == "" {
		return result, nil
	}
	if s.usageRepo == nil || s.geminiQuotaService == nil {
		return result, nil
	}

	modelClass := geminiModelClassFromName(requestedModel)
	now := time.Now()
	dailyStart := geminiDailyWindowStart(now)
	minuteStart := now.Truncate(time.Minute)

	type quotaAccount struct {
		account *Account
		quota   GeminiQuota
	}
	quotaAccounts := make([]quotaAccount, 0, len(accounts))
	for _, account := range accounts {
		if account == nil || account.Platform != PlatformGemini {
			continue
		}
		quota, ok := s.geminiQuotaService.QuotaForAccount(ctx, account)
		if !ok {
			continue
		}
		quotaAccounts = append(quotaAccounts, quotaAccount{
			account: account,
			quota:   quota,
		})
	}
	if len(quotaAccounts) == 0 {
		return result, nil
	}

	// 1) Daily precheck (cached + batch DB fallback)
	dailyTotalsByID := make(map[int64]GeminiUsageTotals, len(quotaAccounts))
	dailyMissIDs := make([]int64, 0, len(quotaAccounts))
	for _, item := range quotaAccounts {
		limit := geminiDailyLimit(item.quota, modelClass)
		if limit <= 0 {
			continue
		}
		accountID := item.account.ID
		if totals, ok := s.getGeminiUsageTotals(accountID, dailyStart, now); ok {
			dailyTotalsByID[accountID] = totals
			continue
		}
		dailyMissIDs = append(dailyMissIDs, accountID)
	}
	if len(dailyMissIDs) > 0 {
		totalsBatch, err := s.getGeminiUsageTotalsBatch(ctx, dailyMissIDs, dailyStart, now)
		if err != nil {
			return result, err
		}
		for _, accountID := range dailyMissIDs {
			totals := totalsBatch[accountID]
			dailyTotalsByID[accountID] = totals
			s.setGeminiUsageTotals(accountID, dailyStart, now, totals)
		}
	}
	for _, item := range quotaAccounts {
		limit := geminiDailyLimit(item.quota, modelClass)
		if limit <= 0 {
			continue
		}
		accountID := item.account.ID
		used := geminiUsedRequests(item.quota, modelClass, dailyTotalsByID[accountID], true)
		if used >= limit {
			resetAt := geminiDailyResetTime(now)
			slog.Info("gemini_precheck_daily_quota_reached_batch", "account_id", accountID, "used", used, "limit", limit, "reset_at", resetAt)
			result[accountID] = false
		}
	}

	// 2) Minute precheck (batch DB)
	minuteIDs := make([]int64, 0, len(quotaAccounts))
	for _, item := range quotaAccounts {
		accountID := item.account.ID
		if !result[accountID] {
			continue
		}
		if geminiMinuteLimit(item.quota, modelClass) <= 0 {
			continue
		}
		minuteIDs = append(minuteIDs, accountID)
	}
	if len(minuteIDs) == 0 {
		return result, nil
	}

	minuteTotalsByID, err := s.getGeminiUsageTotalsBatch(ctx, minuteIDs, minuteStart, now)
	if err != nil {
		return result, err
	}
	for _, item := range quotaAccounts {
		accountID := item.account.ID
		if !result[accountID] {
			continue
		}

		limit := geminiMinuteLimit(item.quota, modelClass)
		if limit <= 0 {
			continue
		}

		used := geminiUsedRequests(item.quota, modelClass, minuteTotalsByID[accountID], false)
		if used >= limit {
			resetAt := minuteStart.Add(time.Minute)
			slog.Info("gemini_precheck_minute_quota_reached_batch", "account_id", accountID, "used", used, "limit", limit, "reset_at", resetAt)
			result[accountID] = false
		}
	}

	return result, nil
}

func (s *RateLimitService) getGeminiUsageTotalsBatch(ctx context.Context, accountIDs []int64, start, end time.Time) (map[int64]GeminiUsageTotals, error) {
	result := make(map[int64]GeminiUsageTotals, len(accountIDs))
	if len(accountIDs) == 0 {
		return result, nil
	}

	ids := make([]int64, 0, len(accountIDs))
	seen := make(map[int64]struct{}, len(accountIDs))
	for _, accountID := range accountIDs {
		if accountID <= 0 {
			continue
		}
		if _, ok := seen[accountID]; ok {
			continue
		}
		seen[accountID] = struct{}{}
		ids = append(ids, accountID)
	}
	if len(ids) == 0 {
		return result, nil
	}

	if batchReader, ok := s.usageRepo.(geminiUsageTotalsBatchProvider); ok {
		stats, err := batchReader.GetGeminiUsageTotalsBatch(ctx, ids, start, end)
		if err != nil {
			return nil, err
		}
		for _, accountID := range ids {
			result[accountID] = stats[accountID]
		}
		return result, nil
	}

	for _, accountID := range ids {
		stats, err := s.usageRepo.GetModelStatsWithFilters(ctx, start, end, 0, 0, accountID, 0, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		result[accountID] = geminiAggregateUsage(stats)
	}
	return result, nil
}

func geminiDailyLimit(quota GeminiQuota, modelClass geminiModelClass) int64 {
	if quota.SharedRPD > 0 {
		return quota.SharedRPD
	}
	switch modelClass {
	case geminiModelFlash:
		return quota.FlashRPD
	default:
		return quota.ProRPD
	}
}

func geminiMinuteLimit(quota GeminiQuota, modelClass geminiModelClass) int64 {
	if quota.SharedRPM > 0 {
		return quota.SharedRPM
	}
	switch modelClass {
	case geminiModelFlash:
		return quota.FlashRPM
	default:
		return quota.ProRPM
	}
}

func geminiUsedRequests(quota GeminiQuota, modelClass geminiModelClass, totals GeminiUsageTotals, daily bool) int64 {
	if daily {
		if quota.SharedRPD > 0 {
			return totals.ProRequests + totals.FlashRequests
		}
	} else {
		if quota.SharedRPM > 0 {
			return totals.ProRequests + totals.FlashRequests
		}
	}
	switch modelClass {
	case geminiModelFlash:
		return totals.FlashRequests
	default:
		return totals.ProRequests
	}
}

func (s *RateLimitService) getGeminiUsageTotals(accountID int64, windowStart, now time.Time) (GeminiUsageTotals, bool) {
	s.usageCacheMu.RLock()
	defer s.usageCacheMu.RUnlock()

	if s.usageCache == nil {
		return GeminiUsageTotals{}, false
	}

	entry, ok := s.usageCache[accountID]
	if !ok || entry == nil {
		return GeminiUsageTotals{}, false
	}
	if !entry.windowStart.Equal(windowStart) {
		return GeminiUsageTotals{}, false
	}
	if now.Sub(entry.cachedAt) >= geminiPrecheckCacheTTL {
		return GeminiUsageTotals{}, false
	}
	return entry.totals, true
}

func (s *RateLimitService) setGeminiUsageTotals(accountID int64, windowStart, now time.Time, totals GeminiUsageTotals) {
	s.usageCacheMu.Lock()
	defer s.usageCacheMu.Unlock()
	if s.usageCache == nil {
		s.usageCache = make(map[int64]*geminiUsageCacheEntry)
	}
	s.usageCache[accountID] = &geminiUsageCacheEntry{
		windowStart: windowStart,
		cachedAt:    now,
		totals:      totals,
	}
}

// GeminiCooldown returns the fallback cooldown duration for Gemini 429s based on tier.
func (s *RateLimitService) GeminiCooldown(ctx context.Context, account *Account) time.Duration {
	if account == nil {
		return 5 * time.Minute
	}
	if s.geminiQuotaService == nil {
		return 5 * time.Minute
	}
	return s.geminiQuotaService.CooldownForAccount(ctx, account)
}

// handleAuthError 处理认证类错误(401/403)，停止账号调度
func (s *RateLimitService) handleAuthError(ctx context.Context, account *Account, errorMsg string) {
	s.notifyAccountSchedulingBlocked(account, time.Time{}, "auth_error")
	if err := s.accountRepo.SetError(ctx, account.ID, errorMsg); err != nil {
		slog.Warn("account_set_error_failed", "account_id", account.ID, "error", err)
		return
	}
	slog.Warn("account_disabled_auth_error", "account_id", account.ID, "error", errorMsg)
}

func buildForbiddenErrorMessage(prefix string, upstreamMsg string, responseBody []byte, fallback string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix != "" && !strings.HasSuffix(prefix, " ") {
		prefix += " "
	}

	if msg := strings.TrimSpace(upstreamMsg); msg != "" {
		return prefix + msg
	}

	rawBody := bytes.TrimSpace(responseBody)
	if len(rawBody) > 0 {
		if json.Valid(rawBody) {
			var compact bytes.Buffer
			if err := json.Compact(&compact, rawBody); err == nil {
				return prefix + truncateForLog(compact.Bytes(), 512)
			}
		}
		return prefix + truncateForLog(rawBody, 512)
	}

	return prefix + fallback
}

// isCNCoolingEligible 报告账号是否走国产供应商（CN）余额/额度/403/429 冷却链。
// web 接入模式账号（access_mode=web）虽属官方平台，但无 API 余额/额度概念，
// 不得被吸入 CN 冷却链（方案 §6 红线，单测钉住）。
func isCNCoolingEligible(account *Account) bool {
	return account != nil && account.IsCNProvider() && !account.IsWebAccessMode()
}

// isGenericCFEdge403Body 严格识别 Cloudflare 边缘通用 403 报文：合法 JSON，且
// error.message=="Upstream request failed"（trim+小写）、error.type=="upstream_error"、
// 顶层 type=="error" 三者同时成立。近似报文一律不命中，避免把真正的账号级 403
// 误吸入 F3 恢复链。
func isGenericCFEdge403Body(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return false
	}
	var payload struct {
		Type  string `json:"type"`
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return false
	}
	message := strings.ToLower(strings.TrimSpace(payload.Error.Message))
	errorType := strings.ToLower(strings.TrimSpace(payload.Error.Type))
	topType := strings.ToLower(strings.TrimSpace(payload.Type))
	return message == "upstream request failed" &&
		errorType == "upstream_error" &&
		topType == "error"
}

// handle403 处理 403 Forbidden 错误
// Antigravity 平台区分 validation/violation/generic 三种类型，均 SetError 永久禁用；
// Cloudflare 1010 是请求/边缘级拦截，不应视为账号级故障；其他平台保持既有行为。
func (s *RateLimitService) handle403(ctx context.Context, account *Account, upstreamMsg string, responseBody []byte) (shouldDisable bool) {
	if isCloudflareBotBlockResponse(responseBody) {
		slog.Warn(
			"403_cloudflare_bot_block_skips_account_penalty",
			"account_id", account.ID,
			"platform", account.Platform,
			"upstream_message", upstreamMsg,
		)
		return false
	}

	// Gemini apikey 账号的通用 CF 边缘 403（message=Upstream request failed /
	// type=upstream_error / 顶层 type=error）是边缘级拦截，不构成账号凭据失效证据。
	// 走 F3 403 恢复链，由 lifecycle sweep 独家拥有恢复探测；F3 写入后不得再
	// handleAuthError / SetError，否则会破坏 F3 的 CAS 所有权。
	if account != nil && account.IsGemini() && account.Type == AccountTypeAPIKey && isGenericCFEdge403Body(responseBody) {
		msg := buildForbiddenErrorMessage(
			"Access forbidden (403):",
			upstreamMsg,
			responseBody,
			"account may be suspended or lack permissions",
		)
		if f3Repo, ok := s.accountRepo.(http403RecoveryRepo); ok {
			// Gemini 分支禁止任何 SetError 降级：写失败只记 Warn 并返回 failover 信号，
			// 账号保持现状，不做无法恢复的永久判死。
			s.writeF3ThreeStrikeEntry(ctx, account, msg, upstreamMsg, responseBody, f3Repo, true)
		} else {
			slog.Warn("gemini_403_f3_repo_unsupported",
				"account_id", account.ID,
				"reason", "accountRepo does not implement http403RecoveryRepo; no SetError fallback")
		}
		return true
	}

	if account.Platform == PlatformAntigravity {
		return s.handleAntigravity403(ctx, account, upstreamMsg, responseBody)
	}
	// Kimi reports its transient per-account concurrency/business limit as a 403.
	// Keep the normal 403 failover signal (true), but never feed this exact message
	// into the escalating 403 counter that can permanently mark the account error.
	if isCNProviderConcurrencyLimit403(account, upstreamMsg) {
		s.handleCNProviderConcurrencyLimit403(ctx, account)
		return true
	}
	// Kimi 等 CN 供应商把 Coding Plan 配额窗口耗尽打成 403
	// （error.type=access_terminated_error），这是窗口到期后自动恢复的限流
	// 信号而非封禁：按 429 口径冷却到真实窗口重置点，避免落入下方通用 403
	// 升级计数后被永久 SetError。
	if isCNProviderQuotaExhausted403(account, responseBody, upstreamMsg) {
		s.handleCNProviderQuotaExhausted403(ctx, account, upstreamMsg)
		return true
	}
	// 国产供应商与 openai 同口径:HTML 403(CDN/代理拦截页)不构成账号失效证据,
	// 且 403 在 failover 状态集里会被逐账号重放——直接 SetError 会让一个坏请求/
	// 一层坏代理连环永久禁用整组账号。走 HTML 豁免 + N 次累计 + 临时冷却。
	// 平台集 = openai + 上游多协议 API Key 供应商（国产厂商 + OpenCode/Command
	// Code/Cline，IsMultiProtocolAPIKey ⊇ IsCNProvider，见 c02 account.go 裁决）；
	// web 接入模式账号仍排除在 CN 冷却链之外（方案 §6 红线），故多协议分支加 web 守卫。
	if account.Platform == PlatformOpenAI || (account.IsMultiProtocolAPIKey() && !account.IsWebAccessMode()) {
		return s.handleOpenAI403(ctx, account, upstreamMsg, responseBody)
	}
	// CodeBuddy 原生路径（platform=codebuddy 直连账号，非影子）：403 + code=11140 的
	// 语义已分化，按响应体语义二选一（下游 handleOpenAI403 共用同一对谓词与同一处置）：
	//   - 含「安全审核 / safety review」→ 内容安全审核拒绝（请求级），同账号换内容即可
	//     成功，跳过账号处罚；
	//   - 其余（生产形态：displayMsg「账号存在异常行为，已被限制使用」）→ 账号级限制，
	//     判死账号，当前请求继续 failover 换号。
	// 注：未命中 11140 的 CodeBuddy 403 仍落到下方既有通用 403 分支，行为不变。
	if account.Platform == PlatformCodeBuddy {
		if isCodeBuddyContentSafetyError(responseBody) {
			slog.Warn(
				"codebuddy_403_content_safety_request_rejected_no_account_penalty",
				"account_id", account.ID,
				"platform", account.Platform,
				"upstream_message", upstreamMsg,
			)
			return false
		}
		if isCodeBuddyAccountRestrictedError(http.StatusForbidden, responseBody) {
			s.handleCodeBuddyAccountRestricted(ctx, account, http.StatusForbidden, upstreamMsg)
			return true
		}
	}
	// 非 Antigravity 平台：保持原有行为
	msg := buildForbiddenErrorMessage(
		"Access forbidden (403):",
		upstreamMsg,
		responseBody,
		"account may be suspended or lack permissions",
	)
	s.handleAuthError(ctx, account, msg)
	return true
}

const (
	cursorUpstreamQuotaInsufficientReason   = "cursor upstream quota insufficient"
	cursorUpstreamQuotaInsufficientCooldown = 5 * time.Minute
)

// isCursorUpstreamQuotaInsufficient403 只认 cursor 平台 + 上游明确的「额度不足」措辞。
// 实测原文（2026-11-14，kn-cy/New API）："用户额度不足, 剩余额度: ＄0.000000"。
// 2026-12-01 新增 kn-cy 预扣费失败原文："预扣费额度失败, 用户剩余额度: ＄0.060364,
// 需要预扣费额度: ＄0.089806"。此类消息同上走既有 CursorQuotaExhaustedReason →
// tempUnscheduleCursorQuotaExhausted → probe_due_at 额度探测恢复，不另起一套停调。
// 其它 403（账号封禁、权限不足、CF 拦截）一律不命中，保持既有处置。
func isCursorUpstreamQuotaInsufficient403(account *Account, upstreamMsg string, body []byte) bool {
	if account == nil || account.Platform != PlatformCursor {
		return false
	}
	hay := strings.ToLower(upstreamMsg + " " + string(body))
	if strings.Contains(hay, "额度不足") {
		return true
	}
	// 新措辞（kn-cy 预扣费失败）：两个短语必须同处一条文案，避免跨 JSON 字段误拼。
	// 中文片段匹配对全角/半角货币符号与英文大小写不敏感。
	prepayFailed := strings.Contains(hay, "预扣费额度失败")
	remaining := strings.Contains(hay, "剩余额度") || strings.Contains(hay, "需要预扣费额度")
	return prepayFailed && remaining
}

// handleCursorUpstreamQuotaInsufficient 把「上游余额不足」写成 5 分钟临时停调，
// 不 SetError、不清 schedulable：额度刷新后由下一轮调度自然恢复。
func (s *RateLimitService) handleCursorUpstreamQuotaInsufficient(
	ctx context.Context, account *Account, upstreamMsg string,
) {
	until := time.Now().UTC().Add(cursorUpstreamQuotaInsufficientCooldown)
	account.TempUnschedulableUntil = &until
	account.TempUnschedulableReason = cursorUpstreamQuotaInsufficientReason
	if s.accountRepo == nil {
		return
	}
	if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, until, cursorUpstreamQuotaInsufficientReason); err != nil {
		slog.Warn("cursor_quota_insufficient_temp_unsched_failed",
			"account_id", account.ID, "error", err)
		return
	}
	slog.Info("cursor_quota_insufficient_temp_unschedulable",
		"account_id", account.ID, "until", until, "msg", truncateForLog([]byte(upstreamMsg), 200))
}

func (s *RateLimitService) handleOpenAI403(ctx context.Context, account *Account, upstreamMsg string, responseBody []byte) (shouldDisable bool) {
	// 上游代理 / CDN 在请求到达 OpenAI API 之前就拦下时，回的是 HTML 403 页面而不是
	// {"error":{...}} 结构化错误。这类响应描述的是「这条链路 / 这个端点被挡了」，
	// 不构成账号凭据或权限失效的证据——例如无效的 /v1/responses 子路径（#5334）。
	//
	// 据此写账号状态会把请求级错误放大成账号级处罚：首次即 temp-unschedulable，
	// 连续 openAI403DisableThreshold 次直接永久禁用；而 403 又在 failover 状态集里，
	// 同一个坏请求会被逐个账号重放，足以把整组账号打下线。
	//
	// 与既有口径一致：count_tokens 路径的 isOpenAIOAuthInputTokensUnsupported 已把
	// 「HTML 403 page without a structured error」按端点级响应处理；
	// shouldApplyOpenAIAlphaSearchAccountErrorSideEffects 的不变式也是端点级错误
	// 只换号、不写账号错误状态。这里只跳过账号处罚，不改变 failover 行为——
	// 换个走不同代理的账号仍有可能成功。
	if isHTMLResponse(responseBody) {
		slog.Warn(
			"openai_403_html_body_skips_account_penalty",
			"account_id", account.ID,
			"upstream_message", upstreamMsg,
		)
		return false
	}
	if isCloudflareBotBlockResponse(responseBody) {
		slog.Warn(
			"openai_403_cloudflare_bot_block_skips_account_penalty",
			"account_id", account.ID,
			"platform", account.Platform,
			"upstream_message", upstreamMsg,
		)
		return false
	}

	// CodeBuddy 上游（CN 站点/经 OpenAI 兼容路径的影子账号）的 403 + code=11140 语义
	// 已分化，判定与处置必须与 handle403 的 CodeBuddy 原生分支完全一致（共用同一对
	// 谓词，不得出现第二套口径）：
	//   - 含「安全审核 / safety review」→ 内容安全审核拒绝：请求级错误，换内容同账号
	//     即可成功，不构成账号凭据/权限失效的证据。与上方 HTML 403 豁免同构：不计数、
	//     不冷却、不禁用。
	//   - 其余 → 账号级限制（「账号存在异常行为，已被限制使用」）：判死账号，绕过下方
	//     三振计数直接 SetError——限制结论不需要重复计数确认，留号只会逐请求被重放；
	//     当前请求仍返回 failover 信号（true）换健康账号。
	if isCodeBuddyContentSafetyError(responseBody) {
		slog.Warn(
			"openai_403_content_safety_request_rejected_no_account_penalty",
			"account_id", account.ID,
			"platform", account.Platform,
			"upstream_message", upstreamMsg,
		)
		return false
	}
	if isCodeBuddyAccountRestrictedError(http.StatusForbidden, responseBody) {
		s.handleCodeBuddyAccountRestricted(ctx, account, http.StatusForbidden, upstreamMsg)
		return true
	}

	msg := buildForbiddenErrorMessage(
		"Access forbidden (403):",
		upstreamMsg,
		responseBody,
		"account may be suspended or lack permissions",
	)

	if s.openAI403CounterCache == nil {
		s.handleAuthError(ctx, account, msg)
		return true
	}

	count, err := s.openAI403CounterCache.IncrementOpenAI403Count(ctx, account.ID, openAI403CounterWindowMinutes)
	if err != nil {
		slog.Warn("openai_403_increment_failed", "account_id", account.ID, "error", err)
		s.handleAuthError(ctx, account, msg)
		return true
	}

	if count >= openAI403DisableThreshold {
		msg = fmt.Sprintf("%s | consecutive_403=%d/%d", msg, count, openAI403DisableThreshold)

		// F3 写点（派发单 C1-b② 4 / 方案 §3.3）：三振达阈值即进入 F3 403 恢复链接管，
		// 由 cn_quota_lifecycle sweep 独家拥有恢复探测（不再走 handleAuthError 永久禁用）。
		// repo 不支持 F3 窄面 → 能力降级回退 handleAuthError + Warn（不吞错）。
		if f3Repo, ok := s.accountRepo.(http403RecoveryRepo); ok {
			s.writeF3ThreeStrikeEntry(ctx, account, msg, upstreamMsg, responseBody, f3Repo, false)
		} else {
			slog.Warn("openai_403_f3_repo_unsupported",
				"account_id", account.ID,
				"reason", "accountRepo does not implement http403RecoveryRepo; falling back to handleAuthError (capability degradation)")
			s.handleAuthError(ctx, account, msg)
		}
		return true
	}

	until := time.Now().Add(time.Duration(openAI403CooldownMinutesDefault) * time.Minute)
	reason := fmt.Sprintf("OpenAI 403 temporary cooldown (%d/%d): %s", count, openAI403DisableThreshold, msg)
	s.notifyAccountSchedulingBlocked(account, until, "openai_403_temp")
	if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, until, reason); err != nil {
		slog.Warn("openai_403_set_temp_unschedulable_failed", "account_id", account.ID, "error", err)
		s.handleAuthError(ctx, account, msg)
		return true
	}

	slog.Warn(
		"openai_403_temp_unschedulable",
		"account_id", account.ID,
		"until", until,
		"count", count,
		"threshold", openAI403DisableThreshold,
	)
	return true
}

// writeF3ThreeStrikeEntry 三振达阈值时进入 F3 403 恢复链（派发单 C1-b② 4 / 方案 §3.3）：
// 解析上游 403 报文的 paused-until——成功 → AllocHTTP403Generation + Mark403PausedWithRecovery
// （until=解析值、tempUnschedulable=nil，恢复探测权独交 lifecycle sweep）；失败 → 同原语 +
// until=now+10min 冷却循环（无 until 也须保持 ops 可见，入冷却轮，下轮 sweep 续探）。解析
// 成功/失败均发 §7.1 事件。noSetErrorFallback=true（Gemini 通用 CF 403 专用）时，repo 原语失败
// 只记 Warn 不回退 handleAuthError，避免无法恢复的永久判死；false（三振路径）保持原回退语义。
func (s *RateLimitService) writeF3ThreeStrikeEntry(ctx context.Context, account *Account, msg, upstreamMsg string, responseBody []byte, f3Repo http403RecoveryRepo, noSetErrorFallback bool) {
	generation, err := f3Repo.AllocHTTP403Generation(ctx, account.ID)
	if err != nil {
		slog.Warn("openai_403_f3_alloc_failed", "account_id", account.ID, "error", err)
		if !noSetErrorFallback {
			s.handleAuthError(ctx, account, msg)
		}
		return
	}
	until, ok := ParseHTTP403PausedUntil(upstreamMsg, responseBody)
	reason := "http_403_recovery three-strike entry"
	if ok {
		slog.Info(eventCNQuota403PausedUntilParsed,
			"account_id", account.ID, "generation", generation, "until", until.UTC().Format(time.RFC3339))
	} else {
		until = time.Now().Add(time.Duration(openAI403CooldownMinutesDefault) * time.Minute)
		reason = "http_403_recovery three-strike no-until cooldown"
		slog.Info(eventCNQuota403PausedUntilParseFailed,
			"account_id", account.ID, "generation", generation, "until", until.UTC().Format(time.RFC3339),
			"reason", "403 at three-strike threshold had no parseable paused-until; entered cooldown loop")
	}
	// Mark403PausedWithRecovery 复刻 SetError 字段效果 + 合并 F3 恢复键（tempUnschedulable=nil，
	// 由 lifecycle sweep 独家拥有恢复探测）。
	if err := f3Repo.Mark403PausedWithRecovery(ctx, account.ID, until, generation, reason, msg, nil); err != nil {
		slog.Warn("openai_403_f3_mark_failed", "account_id", account.ID, "error", err)
		if !noSetErrorFallback {
			s.handleAuthError(ctx, account, msg)
		}
		return
	}
	if !ok {
		// 无 until：冷却循环保持 ops 可见（sweep 续探；失败关闭不绕道既有错误链）。
		s.notifyAccountSchedulingBlocked(account, until, "openai_403_f3_cooldown")
	}
}

// isCloudflareBotBlockResponse reports Cloudflare's WAF bot-signature response
// (error code 1010). The upstream never reached the account API, so this is a
// request/edge-level failure and must not consume the account 403 strike budget.
func isCloudflareBotBlockResponse(body []byte) bool {
	normalized := strings.ToLower(strings.TrimSpace(string(body)))
	var payload any
	if json.Unmarshal(body, &payload) == nil {
		return containsCloudflareBotBlockCode(payload)
	}
	return strings.Contains(normalized, "error code: 1010")
}

func containsCloudflareBotBlockCode(value any) bool {
	switch node := value.(type) {
	case map[string]any:
		cloudflareError := false
		for key, child := range node {
			if strings.EqualFold(key, "cloudflare_error") {
				if is, ok := child.(bool); ok && is {
					cloudflareError = true
				}
			}
		}
		for key, child := range node {
			if strings.EqualFold(key, "error_name") {
				if name, ok := child.(string); ok && strings.EqualFold(strings.TrimSpace(name), "browser_signature_banned") {
					return true
				}
			}
			if cloudflareError && (strings.EqualFold(key, "code") || strings.EqualFold(key, "error_code")) {
				if isCloudflareBotBlockCode(child) {
					return true
				}
			}
			if containsCloudflareBotBlockCode(child) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if containsCloudflareBotBlockCode(child) {
				return true
			}
		}
	}
	return false
}

func isCloudflareBotBlockCode(value any) bool {
	switch code := value.(type) {
	case float64:
		return code == 1010
	case json.Number:
		return code == "1010"
	case string:
		return strings.TrimSpace(code) == "1010"
	default:
		return false
	}
}

// handleAntigravity403 处理 Antigravity 平台的 403 错误
// validation（需要验证）→ 永久 SetError（需人工去 Google 验证后恢复）
// violation（违规封号）→ 永久 SetError（需人工处理）
// generic（通用禁止）→ 永久 SetError
func (s *RateLimitService) handleAntigravity403(ctx context.Context, account *Account, upstreamMsg string, responseBody []byte) (shouldDisable bool) {
	fbType := classifyForbiddenType(string(responseBody))

	switch fbType {
	case forbiddenTypeValidation:
		// VALIDATION_REQUIRED: 永久禁用，需人工去 Google 验证后手动恢复
		msg := buildForbiddenErrorMessage(
			"Validation required (403):",
			upstreamMsg,
			responseBody,
			"account needs Google verification",
		)
		if validationURL := extractValidationURL(string(responseBody)); validationURL != "" {
			msg += " | validation_url: " + validationURL
		}
		s.handleAuthError(ctx, account, msg)
		return true

	case forbiddenTypeViolation:
		// 违规封号: 永久禁用，需人工处理
		msg := buildForbiddenErrorMessage(
			"Account violation (403):",
			upstreamMsg,
			responseBody,
			"terms of service violation",
		)
		s.handleAuthError(ctx, account, msg)
		return true

	default:
		// 通用 403: 保持原有行为
		msg := buildForbiddenErrorMessage(
			"Access forbidden (403):",
			upstreamMsg,
			responseBody,
			"account may be suspended or lack permissions",
		)
		s.handleAuthError(ctx, account, msg)
		return true
	}
}

// handleCustomErrorCode 处理自定义错误码，停止账号调度
func (s *RateLimitService) handleCustomErrorCode(ctx context.Context, account *Account, statusCode int, errorMsg string) {
	msg := "Custom error code " + strconv.Itoa(statusCode) + ": " + errorMsg
	s.notifyAccountSchedulingBlocked(account, time.Time{}, "custom_error_code")
	if err := s.accountRepo.SetError(ctx, account.ID, msg); err != nil {
		slog.Warn("account_set_error_failed", "account_id", account.ID, "status_code", statusCode, "error", err)
		return
	}
	slog.Warn("account_disabled_custom_error", "account_id", account.ID, "status_code", statusCode, "error", errorMsg)
}

// handle429 处理429限流错误
// 解析响应头获取重置时间，标记账号为限流状态
func (s *RateLimitService) handle429(ctx context.Context, account *Account, headers http.Header, responseBody []byte) {
	// OpenAI OAuth stays on the same account for the gateway's bounded retry
	// window. Persisting a rate-limit reset on the first 429 would make the next
	// retry ineligible and silently turn same-account recovery into a switch.
	if account != nil && isOpenAIOAuthAccount(account) && s.runtimeBlocker != nil {
		if checker, ok := s.runtimeBlocker.(interface {
			ShouldRetryOpenAIOAuth429(*Account, http.Header, []byte) bool
		}); ok && checker.ShouldRetryOpenAIOAuth429(account, headers, responseBody) {
			return
		}
	}
	// Spark 影子：限流/熔断状态 100% 由 QueryUsage(/wham/usage body 的 codex_bengalfox)驱动。
	// /responses 的 429 携带的 x-codex-*/usage_limit_reached 是 global codex 道(plan/spec §8),
	// 套到影子会把 spark 误耦合到 global 窗口——即便 spark 仍有配额也会被冷却到 global reset,
	// 单影子场景直接变成无可用账号(外审第8轮 P1)。整段跳过;影子的 codex_* 仅由 account_usage 的
	// QueryUsage→persistOpenAICodexProbeSnapshot 维护,枯竭由调度守卫处理。
	// T2 收窄（codebuddy-shadow-429 方案 §3）：该早退仅为 OpenAI 平台影子（Spark）设计；
	// CodeBuddy 影子（deepseek/zhipu/kimi/minimax）必须继续落入下方既有 429 冷却链
	// （CN 反应链未命中 → apply429FallbackRateLimit），否则 429 后零冷却（生产实证：
	// 影子账号吃 429 后 rate_limited_at / temp_unschedulable_* 全空）。Spark 行为不变
	// （含 notifyOpenAIAutoReset(parent)）。
	if account.IsShadow() && account.Platform == PlatformOpenAI {
		if account.ParentAccountID != nil {
			notifyOpenAIAutoReset(*account.ParentAccountID)
		}
		return
	}
	// 真实 Ollama Cloud 用量账号（credentials base_url 指向 ollama.com）的 429 由
	// ollama.com 的用量窗口驱动。其响应头不得被当作 OpenAI codex / Anthropic /
	// CN 限流来解析，故在国产供应商分支之前单独处理：先设置永不缩短的临时冷却，
	// 再调度异步 probe 学习真实重置点（详见 ratelimit_service_ollama_429.go）。
	if account != nil && IsOllamaCloudUsageAccount(account) {
		s.handleOllamaCloudUsage429(ctx, account, headers)
		return
	}
	// 国产供应商（kimi/zhipu/deepseek）的 429 走专用可恢复路径：余额不足 → 临时停调，
	// Coding Plan 窗口耗尽 → 冷却到快照重置点。未命中则继续默认 429 逻辑。
	// web 接入模式账号无 API 额度窗口，排除在 CN 429 冷却链之外（方案 §6）。
	// OpenCode Go（上游新增聚合平台）429 同口径走响应式入口，见
	// ratelimit_cn_providers.go（调用签名保持我方 3 参：(ctx, account, responseBody)）。
	if isCNCoolingEligible(account) || account.IsOpenCodeGo() {
		if s.applyCNProviderReactive429(ctx, account, responseBody) {
			return
		}
	}
	// 1. OpenAI 平台：优先尝试解析 x-codex-* 响应头（用于 rate_limit_exceeded）
	if account.Platform == PlatformOpenAI {
		persistOpenAI429PlanType(ctx, s.accountRepo, account, responseBody)
		s.persistOpenAICodexSnapshot(ctx, account, headers)
		notifyOpenAIAutoReset(account.ID)
		if resetAt := s.calculateOpenAI429ResetTime(headers); resetAt != nil {
			s.notifyAccountSchedulingBlocked(account, *resetAt, "429")
			if err := s.accountRepo.SetRateLimited(ctx, account.ID, *resetAt); err != nil {
				slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
				return
			}
			s.scheduleQuotaRecoveryProbe(ctx, account, *resetAt, recoveryModeEcho)
			slog.Info("openai_account_rate_limited", "account_id", account.ID, "reset_at", *resetAt)
			return
		}
	}

	// 2. Anthropic 平台：尝试解析 per-window 头（5h / 7d），选择实际触发的窗口
	if result := calculateAnthropic429ResetTime(headers); result != nil {
		s.notifyAccountSchedulingBlocked(account, result.resetAt, "429")
		if err := s.accountRepo.SetRateLimited(ctx, account.ID, result.resetAt); err != nil {
			slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
			return
		}

		// 更新 session window：优先使用 5h-reset 头精确计算，否则从 resetAt 反推
		windowEnd := result.resetAt
		if result.fiveHourReset != nil {
			windowEnd = *result.fiveHourReset
		}
		windowStart := windowEnd.Add(-5 * time.Hour)
		if err := s.accountRepo.UpdateSessionWindow(ctx, account.ID, &windowStart, &windowEnd, "rejected"); err != nil {
			slog.Warn("rate_limit_update_session_window_failed", "account_id", account.ID, "error", err)
		}

		s.scheduleQuotaRecoveryProbe(ctx, account, result.resetAt, recoveryModeEcho)
		slog.Info("anthropic_account_rate_limited", "account_id", account.ID, "reset_at", result.resetAt, "reset_in", time.Until(result.resetAt).Truncate(time.Second))
		return
	}

	// 3. 尝试从响应头解析重置时间（Anthropic 聚合头，向后兼容）
	resetTimestamp := headers.Get("anthropic-ratelimit-unified-reset")

	// 4. 如果响应头没有，尝试从响应体解析（OpenAI usage_limit_reached, Gemini）
	if resetTimestamp == "" {
		switch account.Platform {
		case PlatformOpenAI:
			// 尝试解析 OpenAI 的 usage_limit_reached 错误
			if resetAt := parseOpenAIRateLimitResetTime(responseBody); resetAt != nil {
				resetTime := time.Unix(*resetAt, 0)
				s.notifyAccountSchedulingBlocked(account, resetTime, "429")
				if err := s.accountRepo.SetRateLimited(ctx, account.ID, resetTime); err != nil {
					slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
					return
				}
				slog.Info("account_rate_limited", "account_id", account.ID, "platform", account.Platform, "reset_at", resetTime, "reset_in", time.Until(resetTime).Truncate(time.Second))
				return
			}
		case PlatformGemini, PlatformAntigravity:
			// 尝试解析 Gemini 格式（用于其他平台）
			if resetAt := ParseGeminiRateLimitResetTime(responseBody); resetAt != nil {
				resetTime := time.Unix(*resetAt, 0)
				s.notifyAccountSchedulingBlocked(account, resetTime, "429")
				if err := s.accountRepo.SetRateLimited(ctx, account.ID, resetTime); err != nil {
					slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
					return
				}
				slog.Info("account_rate_limited", "account_id", account.ID, "platform", account.Platform, "reset_at", resetTime, "reset_in", time.Until(resetTime).Truncate(time.Second))
				return
			}
		}

		// Anthropic 平台：没有限流重置时间的 429 可能是非真实限流（如 Extra usage required），
		// 不适合按 5h/7d 窗口长时间封禁；但完全不标记会导致账号永不冷却，
		// 调度器让每个请求反复撞同一批持续 429 的账号（failover 预算被白白烧掉，
		// 客户端稳定收到 429）。因此同样走可配置的秒级兜底回避，管理端可调大或关闭。
		if account.Platform == PlatformAnthropic {
			slog.Warn("rate_limit_429_no_reset_time",
				"account_id", account.ID,
				"platform", account.Platform,
				"reason", "no rate limit reset time in headers, likely not a real rate limit")
			s.apply429FallbackRateLimit(ctx, account, "anthropic_no_reset_time")
			return
		}

		// 其他平台：没有重置时间，使用可配置的秒级默认回避，避免误伤长时间不可调度。
		s.apply429FallbackRateLimit(ctx, account, "no_reset_time")
		return
	}

	// 解析Unix时间戳
	ts, err := strconv.ParseInt(resetTimestamp, 10, 64)
	if err != nil {
		slog.Warn("rate_limit_reset_parse_failed", "reset_timestamp", resetTimestamp, "error", err)
		s.apply429FallbackRateLimit(ctx, account, "reset_parse_failed")
		return
	}

	resetAt := time.Unix(ts, 0)

	// 标记限流状态
	s.notifyAccountSchedulingBlocked(account, resetAt, "429")
	if err := s.accountRepo.SetRateLimited(ctx, account.ID, resetAt); err != nil {
		slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
		return
	}

	// 根据重置时间反推5h窗口
	windowEnd := resetAt
	windowStart := resetAt.Add(-5 * time.Hour)
	if err := s.accountRepo.UpdateSessionWindow(ctx, account.ID, &windowStart, &windowEnd, "rejected"); err != nil {
		slog.Warn("rate_limit_update_session_window_failed", "account_id", account.ID, "error", err)
	}

	slog.Info("account_rate_limited", "account_id", account.ID, "reset_at", resetAt)
}

func (s *RateLimitService) apply429FallbackRateLimit(ctx context.Context, account *Account, reason string) {
	cooldown, enabled := s.get429FallbackCooldown(ctx, account)
	if !enabled {
		slog.Info("rate_limit_429_fallback_ignored", "account_id", account.ID, "platform", account.Platform, "reason", reason)
		return
	}

	resetAt := time.Now().Add(cooldown)
	slog.Warn("rate_limit_429_fallback_used", "account_id", account.ID, "platform", account.Platform, "reason", reason, "using_default", cooldown.String())
	s.notifyAccountSchedulingBlocked(account, resetAt, "429_fallback")
	if err := s.accountRepo.SetRateLimited(ctx, account.ID, resetAt); err != nil {
		slog.Warn("rate_limit_set_failed", "account_id", account.ID, "error", err)
	}
	s.scheduleQuotaRecoveryProbe(ctx, account, resetAt, recoveryModeNoEcho)
}

func (s *RateLimitService) get429FallbackCooldown(ctx context.Context, account *Account) (time.Duration, bool) {
	if s.settingService != nil {
		settings, err := s.settingService.GetRateLimit429CooldownSettings(ctx)
		if err == nil && settings != nil {
			if !settings.Enabled {
				return 0, false
			}
			seconds := clampRateLimit429CooldownSeconds(settings.CooldownSeconds)
			return time.Duration(seconds) * time.Second, true
		}
		slog.Warn("rate_limit_429_settings_read_failed", "account_id", account.ID, "error", err)
	}

	seconds := defaultRateLimit429CooldownSeconds
	seconds = clampRateLimit429CooldownSeconds(seconds)
	return time.Duration(seconds) * time.Second, true
}

func clampRateLimit429CooldownSeconds(seconds int) int {
	if seconds < 1 {
		return 1
	}
	if seconds > maxRateLimit429CooldownSeconds {
		return maxRateLimit429CooldownSeconds
	}
	return seconds
}

// calculateOpenAI429ResetTime 从 OpenAI 429 响应头计算正确的重置时间
// 返回 nil 表示无法从响应头中确定重置时间
func calculateOpenAI429ResetTime(headers http.Header) *time.Time {
	snapshot := ParseCodexRateLimitHeaders(headers)
	if snapshot == nil {
		return nil
	}

	normalized := snapshot.Normalize()
	if normalized == nil {
		return nil
	}

	now := time.Now()

	// 判断哪个限制被触发（used_percent >= 100）
	is7dExhausted := normalized.Used7dPercent != nil && *normalized.Used7dPercent >= 100
	is5hExhausted := normalized.Used5hPercent != nil && *normalized.Used5hPercent >= 100

	// 优先使用被触发限制的重置时间
	if is7dExhausted && normalized.Reset7dSeconds != nil {
		resetAt := now.Add(time.Duration(*normalized.Reset7dSeconds) * time.Second)
		slog.Info("openai_429_7d_limit_exhausted", "reset_after_seconds", *normalized.Reset7dSeconds, "reset_at", resetAt)
		return &resetAt
	}
	if is5hExhausted && normalized.Reset5hSeconds != nil {
		resetAt := now.Add(time.Duration(*normalized.Reset5hSeconds) * time.Second)
		slog.Info("openai_429_5h_limit_exhausted", "reset_after_seconds", *normalized.Reset5hSeconds, "reset_at", resetAt)
		return &resetAt
	}

	// 未达到100%时，reset-after 只代表窗口信息，不能证明账号配额耗尽。
	// 这类瞬时429必须回到可配置的兜底路径，避免未耗尽账号被长时间排除。
	return nil
}

func (s *RateLimitService) calculateOpenAI429ResetTime(headers http.Header) *time.Time {
	return calculateOpenAI429ResetTime(headers)
}

// anthropic429Result holds the parsed Anthropic 429 rate-limit information.
type anthropic429Result struct {
	resetAt       time.Time  // The correct reset time to use for SetRateLimited
	fiveHourReset *time.Time // 5h window reset timestamp (for session window calculation), nil if not available
}

type anthropicWindowLimit struct {
	window  string
	resetAt time.Time
	reason  string
}

func selectAnthropicExhaustedWindow(headers http.Header, now time.Time) *anthropicWindowLimit {
	reset5h, ok5hReset := parseAnthropicWindowReset(headers, "5h", now)
	reset7d, ok7dReset := parseAnthropicWindowReset(headers, "7d", now)

	exceeded5h := isAnthropic5hRejected(headers) || isAnthropicWindowExceeded(headers, "5h")
	exceeded7d := isAnthropicWindowExceeded(headers, "7d")

	if exceeded7d && ok7dReset {
		return &anthropicWindowLimit{
			window:  "7d",
			resetAt: reset7d,
			reason:  "anthropic_7d_window_exhausted",
		}
	}
	if exceeded5h && ok5hReset {
		return &anthropicWindowLimit{
			window:  "5h",
			resetAt: reset5h,
			reason:  "anthropic_5h_window_exhausted",
		}
	}
	return nil
}

func isAnthropic5hRejected(headers http.Header) bool {
	return isAnthropicWindowRejected(headers, "5h")
}

func isAnthropicWindowRejected(headers http.Header, window string) bool {
	return strings.EqualFold(strings.TrimSpace(headers.Get("anthropic-ratelimit-unified-"+window+"-status")), "rejected")
}

func parseAnthropicWindowReset(headers http.Header, window string, now time.Time) (time.Time, bool) {
	maxAge := 8 * 24 * time.Hour
	if window == "5h" {
		maxAge = 6 * time.Hour
	}
	return parseAnthropicResetTimestamp(headers.Get("anthropic-ratelimit-unified-"+window+"-reset"), now, maxAge)
}

// parseAnthropicResetTimestamp 解析 Anthropic reset 头的 Unix 时间戳（自动识别毫秒），
// 并校验落在 (now, now+maxAge] 的合理区间内。
func parseAnthropicResetTimestamp(raw string, now time.Time, maxAge time.Duration) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	if ts > 1e11 {
		ts = ts / 1000
	}
	resetAt := time.Unix(ts, 0)
	if !resetAt.After(now) || resetAt.After(now.Add(maxAge)) {
		return time.Time{}, false
	}
	return resetAt, true
}

func shouldPersistAnthropicWindowLimit(account *Account, limit *anthropicWindowLimit, now time.Time) bool {
	if account == nil || limit == nil || !limit.resetAt.After(now) {
		return false
	}
	if account.RateLimitResetAt == nil {
		return true
	}
	if !account.RateLimitResetAt.After(now) {
		return true
	}
	return limit.resetAt.After(*account.RateLimitResetAt)
}

func (s *RateLimitService) persistAnthropicExhaustedWindowLimit(ctx context.Context, account *Account, headers http.Header) bool {
	if s == nil || s.accountRepo == nil || account == nil {
		return false
	}
	now := time.Now()
	limit := selectAnthropicExhaustedWindow(headers, now)
	if limit == nil {
		return false
	}
	if !shouldPersistAnthropicWindowLimit(account, limit, now) {
		slog.Info("anthropic_window_rate_limit_kept",
			"account_id", account.ID,
			"window", limit.window,
			"reset_at", limit.resetAt,
			"existing_reset_at", account.RateLimitResetAt)
		return true
	}

	s.notifyAccountSchedulingBlocked(account, limit.resetAt, limit.reason)
	if err := s.accountRepo.SetRateLimited(ctx, account.ID, limit.resetAt); err != nil {
		slog.Warn("anthropic_window_rate_limit_set_failed",
			"account_id", account.ID,
			"window", limit.window,
			"reset_at", limit.resetAt,
			"error", err)
		return true
	}
	slog.Info("anthropic_window_rate_limited",
		"account_id", account.ID,
		"window", limit.window,
		"reset_at", limit.resetAt,
		"reset_in", time.Until(limit.resetAt).Truncate(time.Second))
	return true
}

const (
	anthropicFableWindowReason          = "anthropic_7d_oi_window_exhausted"
	anthropicFableCreditsRequiredReason = "anthropic_fable_credits_required"
)

// persistAnthropicFableCreditsRequired handles Anthropic's credits_required
// response for Fable. Although the upstream status is 429, this response only
// says that the organization cannot use Fable; marking the whole account rate
// limited would unnecessarily stop Sonnet, Opus, and Haiku scheduling.
func (s *RateLimitService) persistAnthropicFableCreditsRequired(ctx context.Context, account *Account, headers http.Header, responseBody []byte, requestedModel string) bool {
	if s == nil || s.accountRepo == nil || account == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(gjson.GetBytes(responseBody, "error.details.error_code").String()), "credits_required") {
		return false
	}

	model := strings.TrimSpace(gjson.GetBytes(responseBody, "error.details.model").String())
	if model == "" {
		model = strings.TrimSpace(requestedModel)
	}
	if !isAnthropicFableModel(model) {
		return false
	}

	now := time.Now()
	resetAt, ok := parseAnthropicResetTimestamp(headers.Get("anthropic-ratelimit-unified-reset"), now, 366*24*time.Hour)
	if !ok {
		cooldown, enabled := s.get429FallbackCooldown(ctx, account)
		if !enabled {
			slog.Info("anthropic_fable_credits_required_cooldown_ignored", "account_id", account.ID)
			return true
		}
		resetAt = now.Add(cooldown)
	}

	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, anthropicFableRateLimitKey, resetAt, anthropicFableCreditsRequiredReason); err != nil {
		slog.Warn("anthropic_fable_credits_required_rate_limit_set_failed",
			"account_id", account.ID,
			"scope", anthropicFableRateLimitKey,
			"reset_at", resetAt,
			"error", err)
		// The response is still known to be Fable-specific. Do not widen a
		// persistence failure into an account-level rate limit.
		return true
	}
	slog.Info("anthropic_fable_credits_required_model_rate_limited",
		"account_id", account.ID,
		"scope", anthropicFableRateLimitKey,
		"reset_at", resetAt,
		"reset_in", time.Until(resetAt).Truncate(time.Second))
	return true
}

// selectAnthropicFableWindowLimit parses the Anthropic 7d_oi per-model window
// headers (the Fable-only 7d window, e.g. anthropic-ratelimit-unified-7d_oi-*).
// Unlike 5h/7d, exhaustion of this window only limits the Fable model family —
// the account must stay schedulable for other models.
//
// The 7d_oi surpassed-threshold header carries a float ("1.0") rather than
// "true", so exhaustion is detected via status=rejected or utilization >= 1.0.
// When the 7d_oi reset header is missing, the aggregated
// anthropic-ratelimit-unified-reset is used (it mirrors the binding claim's
// reset when 7d_oi is the representative claim).
func selectAnthropicFableWindowLimit(headers http.Header, now time.Time) *anthropicWindowLimit {
	if !isAnthropicWindowRejected(headers, "7d_oi") && !isAnthropicWindowExceeded(headers, "7d_oi") {
		return nil
	}
	resetAt, ok := parseAnthropicWindowReset(headers, "7d_oi", now)
	if !ok {
		resetAt, ok = parseAnthropicAggregateReset(headers, now)
	}
	if !ok {
		return nil
	}
	return &anthropicWindowLimit{
		window:  "7d_oi",
		resetAt: resetAt,
		reason:  anthropicFableWindowReason,
	}
}

// parseAnthropicAggregateReset parses the aggregated
// anthropic-ratelimit-unified-reset header with the same sanity checks as the
// per-window variant (7d scale).
func parseAnthropicAggregateReset(headers http.Header, now time.Time) (time.Time, bool) {
	return parseAnthropicResetTimestamp(headers.Get("anthropic-ratelimit-unified-reset"), now, 8*24*time.Hour)
}

// persistAnthropicFableWindowLimit marks the Fable model family as rate limited
// when the 7d_oi window is exhausted. Returns true when the 7d_oi window was the
// (or a) trigger of this 429, so the caller must not fall through to logic that
// would mark the whole account as rate limited.
func (s *RateLimitService) persistAnthropicFableWindowLimit(ctx context.Context, account *Account, headers http.Header) bool {
	if s == nil || s.accountRepo == nil || account == nil {
		return false
	}
	now := time.Now()
	limit := selectAnthropicFableWindowLimit(headers, now)
	if limit == nil {
		return false
	}
	// 429 响应头本身携带最新的窗口用量（7d_oi utilization=1.0）。限流期内
	// Fable 请求不再调度到该账号，若不在此处采样，7d F 进度条会冻结在
	// 限流前的旧值直到窗口重置。
	s.samplePassiveUsageFromHeaders(ctx, account, headers)
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, anthropicFableRateLimitKey, limit.resetAt, limit.reason); err != nil {
		slog.Warn("anthropic_fable_window_rate_limit_set_failed",
			"account_id", account.ID,
			"scope", anthropicFableRateLimitKey,
			"reset_at", limit.resetAt,
			"error", err)
		return true
	}
	slog.Info("anthropic_fable_window_model_rate_limited",
		"account_id", account.ID,
		"scope", anthropicFableRateLimitKey,
		"reset_at", limit.resetAt,
		"reset_in", time.Until(limit.resetAt).Truncate(time.Second))
	return true
}

// tokenHarborFreeTierReasonPrefix 是 TokenHarbor 免费档模型级限流 reason 的权威前缀。
// 响应式免费层耗尽处理链已退役（D-QL-003A），该前缀仅由探测链与模型级候选判定消费：
//   - model_rate_limit.go ActiveTokenHarborFreeTierScopes（repository 候选粗筛复用）；
//   - account_health_recovery_probe_service.go tokenHarborFreeTierProbeMarker（探测写入）。
const tokenHarborFreeTierReasonPrefix = "tokenharbor_free_tier_exhausted"

// isTokenHarborUpstream 报告账号是否走 TokenHarbor 上游（凭据地址可验证，
// 不猜平台名：platform 可被误存，只有 base_url 是事实源）。
func isTokenHarborUpstream(account *Account) bool {
	if account == nil {
		return false
	}
	base := strings.ToLower(strings.TrimSpace(account.GetBaseURL()))
	if base == "" {
		base = strings.ToLower(strings.TrimSpace(account.GetOpenAIBaseURL()))
	}
	return strings.Contains(base, "tokenharbor.ai")
}

// isTokenHarborFreeTierExhausted 报告上游 429 正文是否为免费档滚动额度用光。
// 匹配词全部来自实据：用户生产报错全文（You've used this period's free
// allowance. Your next rolling 7-day period starts on ... / paid model '...' /
// "type":"free_tier_limit_reached"）与官方文档措辞（free allowance /
// free-tier allowance / rolling 7-day period / exhausted）。
// 普通忙碌文案（too many requests 等）不命中。
func isTokenHarborFreeTierExhausted(responseBody []byte) bool {
	if len(responseBody) == 0 {
		return false
	}
	lower := strings.ToLower(string(responseBody))
	// 上游机读类型码（生产实测原文），单独即可判定。
	if strings.Contains(lower, "free_tier_limit_reached") {
		return true
	}
	hasFreeTier := strings.Contains(lower, "free_tier") ||
		strings.Contains(lower, "free-tier") ||
		strings.Contains(lower, "free allowance")
	if !hasFreeTier {
		return false
	}
	return strings.Contains(lower, "allowance") ||
		strings.Contains(lower, "rolling") ||
		strings.Contains(lower, "exhausted") ||
		strings.Contains(lower, "period")
}

// tokenHarborPeriodStartPattern 匹配正文中的下个周期起点（生产实测原文：
// Your next rolling 7-day period starts on 7 Oct 2026 at 14:44 UTC）。
var tokenHarborPeriodStartPattern = regexp.MustCompile(`period starts on (\d{1,2} \w+ \d{4} at \d{1,2}:\d{2} UTC)`)

// parseTokenHarborPeriodStart 解析正文中的下个周期起点（UTC 明示）。
// 格式不符、过去时间、远超一个月（误解析守卫）均返回 false。
func parseTokenHarborPeriodStart(responseBody []byte, now time.Time) (time.Time, bool) {
	m := tokenHarborPeriodStartPattern.FindSubmatch(responseBody)
	if len(m) != 2 {
		return time.Time{}, false
	}
	for _, layout := range []string{"2 Jan 2006 at 15:04 UTC", "2 January 2006 at 15:04 UTC"} {
		if t, err := time.Parse(layout, string(m[1])); err == nil {
			if t.After(now) && t.Before(now.Add(31*24*time.Hour)) {
				return t, true
			}
			return time.Time{}, false
		}
	}
	return time.Time{}, false
}

// tokenHarborFreeTierResetAt 解析免费档用光 429 携带的精准恢复信号，优先级：
// 正文周期起点（本错误类的直接恢复时刻）> Retry-After 头（官方 rate-limits
// 文档明确承诺）> OpenAI 兼容正文重置戳。都没有时返回 false——调用方不得伪造
// now+7d（周期起点以正文为准，正文缺失即未知）。
func tokenHarborFreeTierResetAt(headers http.Header, responseBody []byte, now time.Time) (time.Time, bool) {
	if resetAt, ok := parseTokenHarborPeriodStart(responseBody, now); ok {
		return resetAt, true
	}
	if resetAt := parseRetryAfterResetTime(headers, now); resetAt != nil && resetAt.After(now) {
		return *resetAt, true
	}
	if resetUnix := parseOpenAIRateLimitResetTime(responseBody); resetUnix != nil {
		if resetAt := time.Unix(*resetUnix, 0); resetAt.After(now) {
			return resetAt, true
		}
	}
	return time.Time{}, false
}

// modelRateLimitPreciseResetRepository 是精确恢复信号标记（precise_reset）持久化所需的
// 窄仓库面。与 modelRateLimitObservationRepository 同理：刻意不并入宽泛的
// AccountRepository 接口，以免既有测试桩在编译期被迫实现。
type modelRateLimitPreciseResetRepository interface {
	SetModelRateLimitWithPreciseReset(ctx context.Context, id int64, scope string, resetAt time.Time, preciseReset bool, reason string) error
}

// setModelRateLimitWithPreciseReset 写入模型级限流并持久化 precise_reset 标记。
// 真实仓库恒实现该窄接口（*accountRepository）。不实现的仓库（仅测试替身）是装配缺陷，
// 明确失败关闭（E26/E9b 同款）——不允许退回旧 SetModelRateLimit 入口：回退会跳过
// precise_reset 持久化与初始 SET 的 meta 事件裁决，悄悄降低语义正确性。
//
// E8 #4：真实实现路径经仓库层 commitModelRateLimitSet 在 per-account 写锁保护下完成
// 「读 meta → 事件裁决 → 单语句写（条目+meta）」——初始 SET 与其他写入口共享同一
// `(事件时间, tie_breaker)` 裁决基线与提交模式（经 CommitModelRateLimitObservation 原子写，
// 不新增第二条提交路径）。per-account 写锁已下沉到仓库层（E38），由 commitModelRateLimitSet
// 全程持有，service 层不再重复加锁；锁语义与 ApplyModelRateLimitObservation 同款
// （同账号不同 model-key 的读改写串行化，防跨键互相覆盖），且与探测族写入口经同一仓库锁互斥。
func (s *RateLimitService) setModelRateLimitWithPreciseReset(ctx context.Context, id int64, scope string, resetAt time.Time, preciseReset bool, reason string) error {
	repo, ok := s.accountRepo.(modelRateLimitPreciseResetRepository)
	if !ok {
		return fmt.Errorf("model rate limit precise reset: account repository does not implement precise reset narrow interface")
	}
	// per-account 写锁已下沉到仓库层：委托 repo（经 commitModelRateLimitSet 全程持锁）即自动获得
	// 与探测族写入口的互斥，service 层无需再持锁。
	return repo.SetModelRateLimitWithPreciseReset(ctx, id, scope, resetAt, preciseReset, reason)
}

// calculateAnthropic429ResetTime parses Anthropic's per-window rate-limit headers
// to determine which window (5h or 7d) actually triggered the 429.
//
// Headers used:
//   - anthropic-ratelimit-unified-5h-utilization / anthropic-ratelimit-unified-5h-surpassed-threshold
//   - anthropic-ratelimit-unified-5h-reset
//   - anthropic-ratelimit-unified-7d-utilization / anthropic-ratelimit-unified-7d-surpassed-threshold
//   - anthropic-ratelimit-unified-7d-reset
//
// Returns nil when the per-window headers are absent (caller should fall back to
// the aggregated anthropic-ratelimit-unified-reset header).
func calculateAnthropic429ResetTime(headers http.Header) *anthropic429Result {
	reset5hStr := headers.Get("anthropic-ratelimit-unified-5h-reset")
	reset7dStr := headers.Get("anthropic-ratelimit-unified-7d-reset")

	if reset5hStr == "" && reset7dStr == "" {
		return nil
	}

	var reset5h, reset7d *time.Time
	if ts, err := strconv.ParseInt(reset5hStr, 10, 64); err == nil {
		t := time.Unix(ts, 0)
		reset5h = &t
	}
	if ts, err := strconv.ParseInt(reset7dStr, 10, 64); err == nil {
		t := time.Unix(ts, 0)
		reset7d = &t
	}

	is5hExceeded := isAnthropicWindowExceeded(headers, "5h")
	is7dExceeded := isAnthropicWindowExceeded(headers, "7d")

	slog.Info("anthropic_429_window_analysis",
		"is_5h_exceeded", is5hExceeded,
		"is_7d_exceeded", is7dExceeded,
		"reset_5h", reset5hStr,
		"reset_7d", reset7dStr,
	)

	// Select the correct reset time based on which window(s) are exceeded.
	var chosen *time.Time
	switch {
	case is5hExceeded && is7dExceeded:
		// Both exceeded → prefer 7d (longer cooldown), fall back to 5h
		chosen = reset7d
		if chosen == nil {
			chosen = reset5h
		}
	case is5hExceeded:
		chosen = reset5h
	case is7dExceeded:
		chosen = reset7d
	default:
		// Neither flag clearly exceeded — pick the sooner reset as best guess
		chosen = pickSooner(reset5h, reset7d)
	}

	if chosen == nil {
		return nil
	}
	return &anthropic429Result{resetAt: *chosen, fiveHourReset: reset5h}
}

// isAnthropicWindowExceeded checks whether a given Anthropic rate-limit window
// (e.g. "5h" or "7d") has been exceeded, using utilization and surpassed-threshold headers.
func isAnthropicWindowExceeded(headers http.Header, window string) bool {
	prefix := "anthropic-ratelimit-unified-" + window + "-"

	// Check surpassed-threshold first (most explicit signal)
	if st := headers.Get(prefix + "surpassed-threshold"); strings.EqualFold(st, "true") {
		return true
	}

	// Fall back to utilization >= 1.0
	if utilStr := headers.Get(prefix + "utilization"); utilStr != "" {
		if util, err := strconv.ParseFloat(utilStr, 64); err == nil && util >= 1.0-1e-9 {
			// Use a small epsilon to handle floating point: treat 0.9999999... as >= 1.0
			return true
		}
	}

	return false
}

// pickSooner returns whichever of the two time pointers is earlier.
// If only one is non-nil, it is returned. If both are nil, returns nil.
func pickSooner(a, b *time.Time) *time.Time {
	switch {
	case a != nil && b != nil:
		if a.Before(*b) {
			return a
		}
		return b
	case a != nil:
		return a
	default:
		return b
	}
}

func (s *RateLimitService) persistOpenAICodexSnapshot(ctx context.Context, account *Account, headers http.Header) {
	if s == nil || s.accountRepo == nil || account == nil || headers == nil {
		return
	}
	// spark 影子的 codex_* 仅由 QueryUsage(/wham/usage bengalfox 道)更新,不能被 /responses 的
	// x-codex-* 全局头快照污染(外审第7轮 P1,与 updateCodexUsageSnapshot 同口径)。
	if account.IsShadow() {
		return
	}
	snapshot := ParseCodexRateLimitHeaders(headers)
	if snapshot == nil {
		return
	}
	updates := buildCodexUsageExtraUpdates(snapshot, time.Now())
	if len(updates) == 0 {
		return
	}
	if err := s.accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
		slog.Warn("openai_codex_snapshot_persist_failed", "account_id", account.ID, "error", err)
		return
	}
	notifyOpenAIAutoReset(account.ID)
}

// parseOpenAIRateLimitResetTime 解析 OpenAI 兼容格式的 429 响应，返回重置时间的 Unix 时间戳
// OpenAI 的 usage_limit_reached 错误格式：
//
//	{
//	  "error": {
//	    "message": "The usage limit has been reached",
//	    "type": "usage_limit_reached",
//	    "resets_at": 1769404154,
//	    "resets_in_seconds": 133107
//	  }
//	}
func parseOpenAIRateLimitResetTime(body []byte) *int64 {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}

	errObj, ok := parsed["error"].(map[string]any)
	if !ok {
		return nil
	}

	// 检查是否为已知的账号用量限制类型。
	errType, _ := errObj["type"].(string)
	if errType != "usage_limit_reached" && errType != "rate_limit_exceeded" && errType != "GoUsageLimitError" {
		return nil
	}

	// 优先使用 resets_at（Unix 时间戳）
	if resetsAt, ok := errObj["resets_at"].(float64); ok {
		ts := int64(resetsAt)
		return &ts
	}
	if resetsAt, ok := errObj["resets_at"].(string); ok {
		if ts, err := strconv.ParseInt(resetsAt, 10, 64); err == nil {
			return &ts
		}
	}

	// 如果没有 resets_at，尝试使用 resets_in_seconds
	if resetsInSeconds, ok := errObj["resets_in_seconds"].(float64); ok {
		ts := time.Now().Unix() + int64(resetsInSeconds)
		return &ts
	}
	if resetsInSeconds, ok := errObj["resets_in_seconds"].(string); ok {
		if sec, err := strconv.ParseInt(resetsInSeconds, 10, 64); err == nil {
			ts := time.Now().Unix() + sec
			return &ts
		}
	}

	// OpenCode Go subscriptions expose the reset only in a human-readable message,
	// for example: "Weekly usage limit reached. Resets in 2 days."
	if errType == "GoUsageLimitError" {
		message, _ := errObj["message"].(string)
		if resetAfter := parseOpenCodeGoUsageLimitResetDuration(message); resetAfter > 0 {
			ts := time.Now().Add(resetAfter).Unix()
			return &ts
		}
	}

	return nil
}

func parseOpenCodeGoUsageLimitResetDuration(message string) time.Duration {
	resetPrefix := openCodeGoUsageLimitResetPattern.FindStringIndex(message)
	if resetPrefix == nil {
		return 0
	}

	remainder := message[resetPrefix[1]:]
	var total time.Duration
	for {
		remainder = strings.TrimSpace(remainder)
		matches := openCodeGoUsageLimitDurationPartPattern.FindStringSubmatchIndex(remainder)
		if matches == nil {
			break
		}

		value, err := strconv.ParseFloat(remainder[matches[2]:matches[3]], 64)
		if err != nil || value <= 0 {
			return 0
		}

		unit := openCodeGoUsageLimitDurationUnit(remainder[matches[4]:matches[5]])
		if unit <= 0 {
			return 0
		}

		const maxDuration = time.Duration(1<<63 - 1)
		if value >= float64(maxDuration)/float64(unit) {
			return 0
		}
		part := time.Duration(value * float64(unit))
		if part <= 0 || total > maxDuration-part {
			return 0
		}
		total += part
		remainder = remainder[matches[1]:]
	}

	return total
}

func openCodeGoUsageLimitDurationUnit(raw string) time.Duration {
	switch strings.ToLower(raw) {
	case "s", "sec", "secs", "second", "seconds":
		return time.Second
	case "m", "min", "mins", "minute", "minutes":
		return time.Minute
	case "h", "hr", "hrs", "hour", "hours":
		return time.Hour
	case "d", "day", "days":
		return 24 * time.Hour
	case "w", "week", "weeks":
		return 7 * 24 * time.Hour
	default:
		return 0
	}
}

func parseOpenAIRateLimitPlanType(body []byte) string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}

	errObj, ok := parsed["error"].(map[string]any)
	if !ok {
		return ""
	}

	errType, _ := errObj["type"].(string)
	if errType != "usage_limit_reached" && errType != "rate_limit_exceeded" {
		return ""
	}

	planType, _ := errObj["plan_type"].(string)
	return strings.ToLower(strings.TrimSpace(planType))
}

func persistOpenAI429PlanType(ctx context.Context, repo AccountRepository, account *Account, body []byte) {
	if repo == nil || account == nil || account.Platform != PlatformOpenAI {
		return
	}
	// spark 影子账号恒不持凭据:即便收到带 plan_type 的 429,也不能把 plan_type 写进影子 credentials
	// ——该路径走 repo.BulkUpdate 直写、不经 persistAccountCredentials 守卫(外审第7轮 P1)。
	// plan_type 由母账号在自己的请求上维护,影子跳过。
	if account.IsCredentialShadow() {
		return
	}

	planType := parseOpenAIRateLimitPlanType(body)
	if planType == "" {
		return
	}

	current := strings.TrimSpace(account.GetCredential("plan_type"))
	if strings.EqualFold(current, planType) {
		return
	}

	if _, err := repo.BulkUpdate(ctx, []int64{account.ID}, AccountBulkUpdate{
		Credentials: map[string]any{"plan_type": planType},
	}); err != nil {
		slog.Warn("openai_429_plan_type_sync_failed", "account_id", account.ID, "plan_type", planType, "error", err)
		return
	}

	if account.Credentials == nil {
		account.Credentials = make(map[string]any, 1)
	}
	account.Credentials["plan_type"] = planType
	slog.Info("openai_429_plan_type_synced", "account_id", account.ID, "previous_plan_type", current, "plan_type", planType)
}

// handle529 处理529过载错误
// 根据配置决定是否暂停账号调度及冷却时长
func (s *RateLimitService) handle529(ctx context.Context, account *Account) {
	var settings *OverloadCooldownSettings
	if s.settingService != nil {
		var err error
		settings, err = s.settingService.GetOverloadCooldownSettings(ctx)
		if err != nil {
			slog.Warn("overload_settings_read_failed", "account_id", account.ID, "error", err)
			settings = nil
		}
	}
	// 回退到配置文件
	if settings == nil {
		cooldown := s.cfg.RateLimit.OverloadCooldownMinutes
		if cooldown <= 0 {
			cooldown = 10
		}
		settings = &OverloadCooldownSettings{Enabled: true, CooldownMinutes: cooldown}
	}

	if !settings.Enabled {
		slog.Info("account_529_ignored", "account_id", account.ID, "reason", "overload_cooldown_disabled")
		return
	}

	cooldownMinutes := settings.CooldownMinutes
	if cooldownMinutes <= 0 {
		cooldownMinutes = 10
	}

	until := time.Now().Add(time.Duration(cooldownMinutes) * time.Minute)
	s.notifyAccountSchedulingBlocked(account, until, "529")
	if err := s.accountRepo.SetOverloaded(ctx, account.ID, until); err != nil {
		slog.Warn("overload_set_failed", "account_id", account.ID, "error", err)
		return
	}

	s.scheduleQuotaRecoveryProbe(ctx, account, until, recoveryModeOverload)
	slog.Info("account_overloaded", "account_id", account.ID, "until", until)
}

// UpdateSessionWindow 从成功响应更新5h窗口状态
func (s *RateLimitService) UpdateSessionWindow(ctx context.Context, account *Account, headers http.Header) {
	status := headers.Get("anthropic-ratelimit-unified-5h-status")
	if status == "" {
		return
	}

	// 检查是否需要初始化时间窗口
	// 对于 Setup Token 账号，首次成功请求时需要预测时间窗口
	var windowStart, windowEnd *time.Time
	needInitWindow := account.SessionWindowEnd == nil || time.Now().After(*account.SessionWindowEnd)

	// 优先使用响应头中的真实重置时间（比预测更准确）
	if resetStr := headers.Get("anthropic-ratelimit-unified-5h-reset"); resetStr != "" {
		if ts, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
			// 检测可能的毫秒时间戳（秒级约为 1e9，毫秒约为 1e12）
			if ts > 1e11 {
				slog.Warn("account_session_window_header_millis_detected", "account_id", account.ID, "raw_reset", resetStr)
				ts = ts / 1000
			}
			end := time.Unix(ts, 0)
			// 校验时间戳是否在合理范围内（不早于 5h 前，不晚于 7 天后）
			minAllowed := time.Now().Add(-5 * time.Hour)
			maxAllowed := time.Now().Add(7 * 24 * time.Hour)
			if end.Before(minAllowed) || end.After(maxAllowed) {
				slog.Warn("account_session_window_header_out_of_range", "account_id", account.ID, "raw_reset", resetStr, "parsed_end", end)
			} else if needInitWindow || account.SessionWindowEnd == nil || !end.Equal(*account.SessionWindowEnd) {
				// 窗口需要初始化，或者真实重置时间与已存储的不同，则更新
				start := end.Add(-5 * time.Hour)
				windowStart = &start
				windowEnd = &end
				slog.Info("account_session_window_from_header", "account_id", account.ID, "window_start", start, "window_end", end, "status", status)
			}
		} else {
			slog.Warn("account_session_window_header_parse_failed", "account_id", account.ID, "raw_reset", resetStr, "error", err)
		}
	}

	// 回退：如果没有真实重置时间且需要初始化窗口，使用预测
	if windowEnd == nil && needInitWindow && (status == "allowed" || status == "allowed_warning") {
		now := time.Now()
		start := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 0, 0, 0, now.Location())
		end := start.Add(5 * time.Hour)
		windowStart = &start
		windowEnd = &end
		slog.Info("account_session_window_initialized", "account_id", account.ID, "window_start", start, "window_end", end, "status", status)
	}

	// 窗口重置时清除旧的 utilization 和被动采样数据，避免残留上个窗口的数据
	if windowEnd != nil && needInitWindow {
		_ = s.accountRepo.UpdateExtra(ctx, account.ID, map[string]any{
			"session_window_utilization":      nil,
			"passive_usage_7d_utilization":    nil,
			"passive_usage_7d_reset":          nil,
			"passive_usage_7d_oi_utilization": nil,
			"passive_usage_7d_oi_reset":       nil,
			"passive_usage_sampled_at":        nil,
		})
	}

	if err := s.accountRepo.UpdateSessionWindow(ctx, account.ID, windowStart, windowEnd, status); err != nil {
		slog.Warn("session_window_update_failed", "account_id", account.ID, "error", err)
	}

	// 被动采样：从响应头收集 5h + 7d + 7d_oi utilization，合并为一次 DB 写入
	s.samplePassiveUsageFromHeaders(ctx, account, headers)

	// 如果状态为allowed且之前有限流，说明窗口已重置，清除限流状态
	if status == "allowed" && account.IsRateLimited() {
		if err := s.ClearRateLimit(ctx, account.ID); err != nil {
			slog.Warn("rate_limit_clear_failed", "account_id", account.ID, "error", err)
		}
	}
}

// samplePassiveUsageFromHeaders 从 Anthropic 响应头收集 5h/7d/7d_oi 的
// utilization 与 reset 被动采样数据，合并为一次 Extra 写入。无数据时不写。
func (s *RateLimitService) samplePassiveUsageFromHeaders(ctx context.Context, account *Account, headers http.Header) {
	extraUpdates := make(map[string]any, 6)
	// 5h utilization（0-1 小数），供 estimateSetupTokenUsage 使用
	if utilStr := headers.Get("anthropic-ratelimit-unified-5h-utilization"); utilStr != "" {
		if util, err := strconv.ParseFloat(utilStr, 64); err == nil {
			extraUpdates["session_window_utilization"] = util
		}
	}
	// 7d utilization（0-1 小数）
	if utilStr := headers.Get("anthropic-ratelimit-unified-7d-utilization"); utilStr != "" {
		if util, err := strconv.ParseFloat(utilStr, 64); err == nil {
			extraUpdates["passive_usage_7d_utilization"] = util
		}
	}
	// 7d reset timestamp
	if resetStr := headers.Get("anthropic-ratelimit-unified-7d-reset"); resetStr != "" {
		if ts, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
			if ts > 1e11 {
				ts = ts / 1000
			}
			extraUpdates["passive_usage_7d_reset"] = ts
		}
	}
	// 7d_oi (Fable 专属 7d 窗口) utilization（0-1 小数）
	if utilStr := headers.Get("anthropic-ratelimit-unified-7d_oi-utilization"); utilStr != "" {
		if util, err := strconv.ParseFloat(utilStr, 64); err == nil {
			extraUpdates["passive_usage_7d_oi_utilization"] = util
		}
	}
	// 7d_oi reset timestamp
	if resetStr := headers.Get("anthropic-ratelimit-unified-7d_oi-reset"); resetStr != "" {
		if ts, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
			if ts > 1e11 {
				ts = ts / 1000
			}
			extraUpdates["passive_usage_7d_oi_reset"] = ts
		}
	}
	if len(extraUpdates) > 0 {
		extraUpdates["passive_usage_sampled_at"] = time.Now().UTC().Format(time.RFC3339)
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, extraUpdates); err != nil {
			slog.Warn("passive_usage_update_failed", "account_id", account.ID, "error", err)
		}
	}
}

// ClearRateLimit 清除账号的限流状态
func (s *RateLimitService) ClearRateLimit(ctx context.Context, accountID int64) error {
	if err := s.accountRepo.ClearRateLimit(ctx, accountID); err != nil {
		return err
	}
	if err := s.accountRepo.ClearAntigravityQuotaScopes(ctx, accountID); err != nil {
		return err
	}
	if err := s.accountRepo.ClearModelRateLimits(ctx, accountID); err != nil {
		return err
	}
	// 清除限流时一并清理临时不可调度状态，避免周限/窗口重置后仍被本地临时状态阻断。
	if err := s.accountRepo.ClearTempUnschedulable(ctx, accountID); err != nil {
		return err
	}
	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.DeleteTempUnsched(ctx, accountID); err != nil {
			slog.Warn("temp_unsched_cache_delete_failed", "account_id", accountID, "error", err)
		}
	}
	s.ResetOpenAI403Counter(ctx, accountID)
	s.notifyAccountSchedulingBlockCleared(accountID)
	return nil
}

func (s *RateLimitService) ResetOpenAI403Counter(ctx context.Context, accountID int64) {
	if s == nil || s.openAI403CounterCache == nil || accountID <= 0 {
		return
	}
	if err := s.openAI403CounterCache.ResetOpenAI403Count(ctx, accountID); err != nil {
		slog.Warn("openai_403_reset_failed", "account_id", accountID, "error", err)
	}
}

// RecoverAccountState 按需恢复账号的可恢复运行时状态。
func (s *RateLimitService) RecoverAccountState(ctx context.Context, accountID int64, options AccountRecoveryOptions) (*SuccessfulTestRecoveryResult, error) {
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}

	result := &SuccessfulTestRecoveryResult{}
	if account.Status == StatusError {
		if err := s.accountRepo.ClearError(ctx, accountID); err != nil {
			return nil, err
		}
		result.ClearedError = true
		if options.InvalidateToken && s.tokenCacheInvalidator != nil && account.IsOAuth() {
			if invalidateErr := s.tokenCacheInvalidator.InvalidateToken(ctx, account); invalidateErr != nil {
				slog.Warn("recover_account_state_invalidate_token_failed", "account_id", accountID, "error", invalidateErr)
			}
		}
	}

	if hasRecoverableRuntimeState(account) {
		if err := s.ClearRateLimit(ctx, accountID); err != nil {
			return nil, err
		}
		result.ClearedRateLimit = true
	}
	if result.ClearedError || result.ClearedRateLimit {
		s.ResetOpenAI403Counter(ctx, accountID)
		if result.ClearedError && !result.ClearedRateLimit {
			s.notifyAccountSchedulingBlockCleared(accountID)
		}
	}

	return result, nil
}

// RecoverAccountAfterSuccessfulTest 将一次成功测试视为正常请求，
// 按需恢复 error / rate-limit / overload / temp-unsched / model-rate-limit 等运行时状态。
func (s *RateLimitService) RecoverAccountAfterSuccessfulTest(ctx context.Context, accountID int64) (*SuccessfulTestRecoveryResult, error) {
	return s.RecoverAccountState(ctx, accountID, AccountRecoveryOptions{})
}

func (s *RateLimitService) ClearTempUnschedulable(ctx context.Context, accountID int64) error {
	if err := s.accountRepo.ClearTempUnschedulable(ctx, accountID); err != nil {
		return err
	}
	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.DeleteTempUnsched(ctx, accountID); err != nil {
			slog.Warn("temp_unsched_cache_delete_failed", "account_id", accountID, "error", err)
		}
	}
	// 同时清除模型级别限流
	if err := s.accountRepo.ClearModelRateLimits(ctx, accountID); err != nil {
		slog.Warn("clear_model_rate_limits_on_temp_unsched_reset_failed", "account_id", accountID, "error", err)
	}
	s.notifyAccountSchedulingBlockCleared(accountID)
	return nil
}

func hasRecoverableRuntimeState(account *Account) bool {
	accountsnap := account.SnapshotExtra()
	if account == nil {
		return false
	}
	if account.RateLimitedAt != nil || account.RateLimitResetAt != nil || account.OverloadUntil != nil || account.TempUnschedulableUntil != nil {
		return true
	}
	if len(accountsnap) == 0 {
		return false
	}
	return hasNonEmptyMapValue(accountsnap, "model_rate_limits") ||
		hasNonEmptyMapValue(accountsnap, "antigravity_quota_scopes")
}

func hasNonEmptyMapValue(extra map[string]any, key string) bool {
	raw, ok := extra[key]
	if !ok || raw == nil {
		return false
	}
	switch typed := raw.(type) {
	case map[string]any:
		return len(typed) > 0
	case map[string]string:
		return len(typed) > 0
	case []any:
		return len(typed) > 0
	default:
		return true
	}
}

func (s *RateLimitService) GetTempUnschedStatus(ctx context.Context, accountID int64) (*TempUnschedState, error) {
	now := time.Now().Unix()
	if s.tempUnschedCache != nil {
		state, err := s.tempUnschedCache.GetTempUnsched(ctx, accountID)
		if err != nil {
			return nil, err
		}
		if state != nil && state.UntilUnix > now {
			return state, nil
		}
	}

	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if account.TempUnschedulableUntil == nil {
		return nil, nil
	}
	if account.TempUnschedulableUntil.Unix() <= now {
		return nil, nil
	}

	state := &TempUnschedState{
		UntilUnix: account.TempUnschedulableUntil.Unix(),
	}

	if account.TempUnschedulableReason != "" {
		var parsed TempUnschedState
		if err := json.Unmarshal([]byte(account.TempUnschedulableReason), &parsed); err == nil {
			if parsed.UntilUnix == 0 {
				parsed.UntilUnix = state.UntilUnix
			}
			state = &parsed
		} else {
			state.ErrorMessage = account.TempUnschedulableReason
		}
	}

	// Web 控制台额度链的停调状态**禁止回填 Redis**（方案 §4.4 不变式 2）：
	// 该来源的权威状态只在 DB；若此处回填，与并发探针的 DeleteTempUnsched 交错时
	// 会把旧状态重新写进缓存（GetTempUnschedStatus 优先读缓存 → 返回过期停调）。
	// 其余来源（401/403/429/人工规则/熔断）保持既有回填行为不变。
	if s.tempUnschedCache != nil && !IsWebConsoleQuotaTempUnschedReason(account.TempUnschedulableReason) {
		if err := s.tempUnschedCache.SetTempUnsched(ctx, accountID, state); err != nil {
			slog.Warn("temp_unsched_cache_set_failed", "account_id", accountID, "error", err)
		}
	}

	return state, nil
}

func (s *RateLimitService) HandleTempUnschedulable(ctx context.Context, account *Account, statusCode int, responseBody []byte, requestedModel ...string) bool {
	if account == nil {
		return false
	}
	if account.IsPoolMode() && !account.IsCustomErrorCodesEnabled() {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) {
		return false
	}
	ctx = withTempUnschedulableModel(ctx, requestedModel)
	return s.tryTempUnschedulable(ctx, account, statusCode, responseBody, firstRequestedModel(requestedModel))
}

func (s *RateLimitService) HandleOpenAIImageRateLimit(ctx context.Context, account *Account, statusCode int, headers http.Header, responseBody []byte) bool {
	if s == nil || account == nil || s.accountRepo == nil {
		return false
	}
	if account.Platform != PlatformOpenAI {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) {
		slog.Info("openai_image_rate_limit_skipped_by_error_code_policy", "account_id", account.ID, "status_code", statusCode)
		return false
	}
	if !isOpenAIImageRateLimitError(statusCode, responseBody) {
		return false
	}

	resetAt := openAIImageRateLimitResetAt(headers, responseBody)
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, openAIImageGenerationRateLimitKey, resetAt, openAIImageRateLimitReason); err != nil {
		slog.Warn("openai_image_rate_limit_set_model_rate_limit_failed", "account_id", account.ID, "scope", openAIImageGenerationRateLimitKey, "error", err)
		return true
	}
	slog.Info("openai_image_rate_limited", "account_id", account.ID, "scope", openAIImageGenerationRateLimitKey, "reset_at", resetAt, "reset_in", time.Until(resetAt).Truncate(time.Second))
	return true
}

// HandleOpenAICodexSparkRateLimit 将 Spark 独立配额窗口记录为模型级限流。
// Spark 的 x-codex-* 使用率和 reset 时间只代表 Spark 模型维度，不能写入账号级
// RateLimitResetAt，否则同一 OAuth 账号上的其他模型也会被错误停调。
func (s *RateLimitService) HandleOpenAICodexSparkRateLimit(ctx context.Context, account *Account, requestedModel string, statusCode int, headers http.Header, responseBody []byte) bool {
	if s == nil || account == nil || s.accountRepo == nil || statusCode != http.StatusTooManyRequests || !isOpenAIOAuthAccount(account) {
		return false
	}
	if !isCodexSparkModel(requestedModel) || !account.ShouldHandleErrorCode(statusCode) {
		return false
	}

	modelKey := normalizeCodexModel(modelRateLimitKeyForUpstreamModelNotFound(ctx, account, requestedModel))
	if modelKey == "" {
		return false
	}
	now := time.Now()
	disposition, resetAt := classifyOpenAIOAuth429(headers, responseBody)
	// Spark 只有明确耗尽 5h/7d 窗口时才能使用上游长 reset；普通瞬时 429
	// 即使携带全局 reset 头，也只能使用短时回避，避免错误冷却数天。
	if disposition != openAIOAuth429Quota5h && disposition != openAIOAuth429Quota7d {
		resetAt = nil
	}
	if resetAt == nil || !resetAt.After(now) {
		cooldown, ok := s.get429FallbackCooldown(ctx, account)
		if !ok || cooldown <= 0 {
			cooldown = time.Duration(defaultRateLimit429CooldownSeconds) * time.Second
		}
		reset := now.Add(cooldown)
		resetAt = &reset
	}
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, modelKey, *resetAt, openAICodexSparkRateLimitReason); err != nil {
		slog.Warn("openai_codex_spark_model_rate_limit_set_failed", "account_id", account.ID, "model", modelKey, "error", err)
	}
	slog.Info("openai_codex_spark_model_rate_limited", "account_id", account.ID, "model", modelKey, "reset_at", *resetAt)
	return true
}

func (s *RateLimitService) HandleOpenAIImageCapabilityLoss(ctx context.Context, account *Account, statusCode int, responseBody []byte) bool {
	if s == nil || account == nil || s.accountRepo == nil {
		return false
	}
	if account.Platform != PlatformOpenAI {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) {
		slog.Info("openai_image_capability_loss_skipped_by_error_code_policy", "account_id", account.ID, "status_code", statusCode)
		return false
	}
	if !isOpenAIImageCapabilityLossError(statusCode, responseBody) {
		return false
	}

	resetAt := time.Now().Add(openAIImageCapabilityLossCooldown)
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, openAIImageGenerationRateLimitKey, resetAt, openAIImageCapabilityLossReason); err != nil {
		slog.Warn("openai_image_capability_loss_set_model_rate_limit_failed", "account_id", account.ID, "scope", openAIImageGenerationRateLimitKey, "error", err)
		return true
	}
	slog.Info("openai_image_capability_lost", "account_id", account.ID, "scope", openAIImageGenerationRateLimitKey, "reset_at", resetAt, "reset_in", time.Until(resetAt).Truncate(time.Second))
	return true
}

// isOpenAIImageCapabilityLossError reports whether upstream rejected the
// image_generation tool choice that sub2api itself put into the request body.
// Only meaningful for self-built images requests, where tools always carries a
// matching image_generation entry — upstream saying otherwise means the account
// lost the capability.
func isOpenAIImageCapabilityLossError(statusCode int, body []byte) bool {
	if statusCode != http.StatusBadRequest || len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "image_generation") &&
		strings.Contains(lower, "not found in 'tools' parameter")
}

func isOpenAIImageRateLimitError(statusCode int, body []byte) bool {
	if statusCode != http.StatusTooManyRequests || len(body) == 0 {
		return false
	}
	lower := strings.ToLower(string(body))
	for _, marker := range []string{
		"for limit gpt-image",
		"input-images per min",
		"gpt-image-2-codex",
		"gpt-image",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func openAIImageRateLimitResetAt(headers http.Header, body []byte) time.Time {
	now := time.Now()
	if resetAt := parseRetryAfterResetTime(headers, now); resetAt != nil && resetAt.After(now) {
		return *resetAt
	}
	if resetAt := calculateOpenAI429ResetTime(headers); resetAt != nil && resetAt.After(now) {
		return *resetAt
	}
	if resetUnix := parseOpenAIRateLimitResetTime(body); resetUnix != nil {
		if resetAt := time.Unix(*resetUnix, 0); resetAt.After(now) {
			return resetAt
		}
	}
	if cooldown := parseOpenAIImageTryAgainCooldown(body); cooldown > 0 {
		return now.Add(cooldown)
	}
	return now.Add(openAIImageRateLimitDefaultCooldown)
}

func parseRetryAfterResetTime(headers http.Header, now time.Time) *time.Time {
	if headers == nil {
		return nil
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return nil
	}
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
		resetAt := now.Add(time.Duration(seconds * float64(time.Second)))
		return &resetAt
	}
	if parsed, err := http.ParseTime(raw); err == nil {
		return &parsed
	}
	return nil
}

func parseOpenAIImageTryAgainCooldown(body []byte) time.Duration {
	if len(body) == 0 {
		return 0
	}
	match := openAIImageTryAgainPattern.FindSubmatch(body)
	if len(match) != 3 {
		return 0
	}
	value, err := strconv.ParseFloat(string(match[1]), 64)
	if err != nil || value <= 0 {
		return 0
	}
	switch strings.ToLower(string(match[2])) {
	case "ms":
		return time.Duration(value * float64(time.Millisecond))
	case "s", "sec", "secs", "second", "seconds":
		return time.Duration(value * float64(time.Second))
	case "m", "min", "mins", "minute", "minutes":
		return time.Duration(value * float64(time.Minute))
	default:
		return 0
	}
}

const upstreamModelNotFoundCooldown = 30 * time.Minute
const upstreamModelNotFoundReason = "upstream_404_model_not_found"
const upstreamModelNotFound401Reason = "upstream_401_model_not_found"
const upstreamCodexPlanGatedModelCooldown = 30 * time.Minute
const upstreamCodexPlanGatedModelReason = "upstream_400_codex_plan_gated_model"
const tempUnschedBodyMaxBytes = 64 << 10
const tempUnschedMessageMaxBytes = 2048

// HandleUpstreamModelNotFound marks the requested model as temporarily
// unavailable on the account when the upstream deterministically reports it
// cannot serve that model: a 404 model-not-found, or the Codex 400 rejecting a
// plan-gated model on a ChatGPT OAuth account. Returning true tells the caller
// to fail the current attempt over to another account; the scheduler skips the
// (account, model) pair via IsSchedulableForModelWithContext until the
// cooldown expires, instead of re-selecting an account that can never serve
// the model.
func (s *RateLimitService) HandleUpstreamModelNotFound(ctx context.Context, account *Account, requestedModel string, statusCode int, responseBody []byte) bool {
	if s == nil || account == nil || s.accountRepo == nil {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) {
		return false
	}
	var cooldown time.Duration
	var reason string
	switch {
	case isUpstreamModelNotFoundError(statusCode, responseBody):
		cooldown, reason = upstreamModelNotFoundCooldown, upstreamModelNotFoundReason
	case statusCode == http.StatusUnauthorized && account.Type == AccountTypeAPIKey && account.IsOpenAICompatible() && isOpenAICompatibleModelNotFoundBody(responseBody):
		cooldown, reason = upstreamModelNotFoundCooldown, upstreamModelNotFound401Reason
	case isOpenAIOAuthAccount(account) && isOpenAICodexPlanGatedModelError(statusCode, responseBody):
		cooldown, reason = upstreamCodexPlanGatedModelCooldown, upstreamCodexPlanGatedModelReason
	default:
		return false
	}
	modelKey := modelRateLimitKeyForUpstreamModelNotFound(ctx, account, requestedModel)
	if modelKey == "" {
		return false
	}
	if shouldSkipCodexPlanGatedImageModelCooldown(ctx, reason, requestedModel, modelKey) {
		return true
	}
	resetAt := time.Now().Add(cooldown)
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, modelKey, resetAt, reason); err != nil {
		slog.Warn("upstream_model_not_found_set_model_rate_limit_failed", "account_id", account.ID, "model", modelKey, "reason", reason, "error", err)
		return true
	}
	slog.Info("upstream_model_not_found_model_rate_limited", "account_id", account.ID, "model", modelKey, "reason", reason, "reset_at", resetAt)
	return true
}

// shouldSkipCodexPlanGatedImageModelCooldown 判断这次 Codex plan-gated 400 是否
// 属于"图片模型被文本端点拒绝"。
//
// 这类错误是确定性的端点错配，不是账号能力缺失：同一账号通过 /v1/images/* 依然
// 能出图。在这里写 per-model 冷却，会让一次用错端点的请求把整个号池对正确的生图
// 端点下线（#4828）。
//
// 但请求本身就从 /v1/images/* 入站时不适用——那种情况下被拒说明账号确实不具备
// 该模型能力，冷却是必要的刹车：没有它，每个生图请求都会完整走一遍号池，对上游
// 形成无上界的 400 放大。
//
// 请求模型与最终冷却键都要判：冷却键走的是 account.GetMappedModel，账号可能把
// 文本别名映射到 gpt-image-*，只判请求模型会漏掉这种形态。
func shouldSkipCodexPlanGatedImageModelCooldown(ctx context.Context, reason, requestedModel, modelKey string) bool {
	if reason != upstreamCodexPlanGatedModelReason {
		return false
	}
	if OpenAIImagesEndpointFromContext(ctx) {
		return false
	}
	return IsGPTImageGenerationModel(requestedModel) || IsGPTImageGenerationModel(modelKey)
}

func modelRateLimitKeyForUpstreamModelNotFound(ctx context.Context, account *Account, requestedModel string) string {
	modelKey := strings.TrimSpace(requestedModel)
	if account == nil || modelKey == "" {
		return modelKey
	}
	if account.Platform == PlatformAntigravity {
		if resolved := strings.TrimSpace(resolveFinalAntigravityModelKey(ctx, account, modelKey)); resolved != "" {
			return resolved
		}
		return modelKey
	}
	if mapped := strings.TrimSpace(account.GetMappedModel(modelKey)); mapped != "" {
		return mapped
	}
	return modelKey
}

func firstRequestedModel(requestedModel []string) string {
	if len(requestedModel) == 0 {
		return ""
	}
	return strings.TrimSpace(requestedModel[0])
}

// tempUnschedRulesApply 决定本次错误是否交给临时不可调度规则处理。
// 401 默认留给认证错误处理；只有首条命中规则按模型级生效时，才由规则只冷却该模型。
func tempUnschedRulesApply(account *Account, statusCode int, responseBody []byte, modelKey string) bool {
	if statusCode != http.StatusUnauthorized {
		return true
	}
	matches := matchTempUnschedulableRules(account, statusCode, responseBody)
	return len(matches) > 0 && tempUnschedHitUsesModelScope(account, matches[0].rule, modelKey, statusCode, responseBody)
}

// tempUnschedHitUsesModelScope 决定一次命中是否按模型级冷却：凭据级 401 始终按账号处理，
// 其余由规则作用范围决定。
func tempUnschedHitUsesModelScope(account *Account, rule TempUnschedulableRule, modelKey string, statusCode int, responseBody []byte) bool {
	if statusCode == http.StatusUnauthorized && unauthorizedRequiresCredentialHandling(account, responseBody) {
		return false
	}
	return tempUnschedRuleUsesModelScope(rule, modelKey, statusCode)
}

// unauthorizedRequiresCredentialHandling 识别凭据级 401：OAuth 账号与 Spark 影子
// （失效缓存、刷新窗口、缺 refresh_token 停用），以及 OpenAI 明确的凭据失效
// （token_invalidated / token_revoked、{"detail":"Unauthorized"}）。
func unauthorizedRequiresCredentialHandling(account *Account, responseBody []byte) bool {
	if account == nil {
		return false
	}
	if account.Type == AccountTypeOAuth || account.IsShadow() {
		return true
	}
	if account.Platform != PlatformOpenAI {
		return false
	}
	switch extractUpstreamErrorCode(responseBody) {
	case "token_invalidated", "token_revoked":
		return true
	}
	return gjson.GetBytes(responseBody, "detail").String() == "Unauthorized"
}

// tempUnschedRuleUsesModelScope 决定一次命中按模型级冷却还是账号级暂停。
// 显式 scope 完全由规则决定；scope 为空时模型已知且非 401 走模型级。
// 模型未知时无法隔离，一律账号级。
func tempUnschedRuleUsesModelScope(rule TempUnschedulableRule, modelKey string, statusCode int) bool {
	if strings.TrimSpace(modelKey) == "" {
		return false
	}
	switch rule.Scope {
	case TempUnschedScopeAccount:
		return false
	case TempUnschedScopeModel:
		return true
	default:
		return statusCode != http.StatusUnauthorized
	}
}

type tempUnschedulableModelContextKey struct{}

func withTempUnschedulableModel(ctx context.Context, requestedModel []string) context.Context {
	model := firstRequestedModel(requestedModel)
	if model == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tempUnschedulableModelContextKey{}, model)
}

func tempUnschedulableModel(ctx context.Context, requestedModel []string) string {
	if model := firstRequestedModel(requestedModel); model != "" {
		return model
	}
	if ctx == nil {
		return ""
	}
	model, _ := ctx.Value(tempUnschedulableModelContextKey{}).(string)
	return strings.TrimSpace(model)
}

type tempUnschedulableRuleMatch struct {
	rule           TempUnschedulableRule
	ruleIndex      int
	matchedKeyword string
}

func matchTempUnschedulableRules(account *Account, statusCode int, responseBody []byte) []tempUnschedulableRuleMatch {
	if account == nil || !account.IsTempUnschedulableEnabled() || statusCode <= 0 || len(responseBody) == 0 {
		return nil
	}
	rules := account.GetTempUnschedulableRules()
	if len(rules) == 0 {
		return nil
	}
	body := responseBody
	if len(body) > tempUnschedBodyMaxBytes {
		body = body[:tempUnschedBodyMaxBytes]
	}
	bodyLower := strings.ToLower(string(body))
	matches := make([]tempUnschedulableRuleMatch, 0, 1)
	for idx, rule := range rules {
		if rule.ErrorCode != statusCode || len(rule.Keywords) == 0 {
			continue
		}
		matchedKeyword := matchTempUnschedKeyword(bodyLower, rule.Keywords)
		if matchedKeyword == "" {
			continue
		}
		matches = append(matches, tempUnschedulableRuleMatch{rule: rule, ruleIndex: idx, matchedKeyword: matchedKeyword})
	}
	return matches
}

func (s *RateLimitService) tryTempUnschedulable(ctx context.Context, account *Account, statusCode int, responseBody []byte, requestedModel ...string) bool {
	if account == nil {
		return false
	}
	if !account.IsTempUnschedulableEnabled() {
		return false
	}
	matches := matchTempUnschedulableRules(account, statusCode, responseBody)
	if len(matches) == 0 {
		return false
	}
	modelKey := tempUnschedulableModel(ctx, requestedModel)
	// 401 首次命中可临时不可调度（给 token 刷新窗口）；
	// 若历史上已因 401 进入过临时不可调度，则本次应升级为 error（返回 false 交由默认错误逻辑处理）。
	// Antigravity 跳过：其 401 由 applyErrorPolicy 的 temp_unschedulable_rules 自行控制，无需升级逻辑。
	// 模型级命中只冷却模型、不写账号级状态，不参与升级。
	if statusCode == http.StatusUnauthorized && account.Platform != PlatformAntigravity &&
		!tempUnschedHitUsesModelScope(account, matches[0].rule, modelKey, statusCode, responseBody) {
		reason := account.TempUnschedulableReason
		// 缓存可能没有 reason，从 DB 回退读取
		if reason == "" {
			if dbAcc, err := s.accountRepo.GetByID(ctx, account.ID); err == nil && dbAcc != nil {
				reason = dbAcc.TempUnschedulableReason
			}
		}
		if wasTempUnschedByStatusCode(reason, statusCode) {
			slog.Info("401_escalated_to_error", "account_id", account.ID,
				"reason", "previous temp-unschedulable was also 401")
			return false
		}
	}
	for _, match := range matches {
		if s.triggerTempUnschedulable(ctx, account, match.rule, match.ruleIndex, statusCode, match.matchedKeyword, responseBody, modelKey) {
			return true
		}
	}

	return false
}

func wasTempUnschedByStatusCode(reason string, statusCode int) bool {
	if statusCode <= 0 {
		return false
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return false
	}

	var state TempUnschedState
	if err := json.Unmarshal([]byte(reason), &state); err != nil {
		return false
	}
	return state.StatusCode == statusCode
}

func matchTempUnschedKeyword(bodyLower string, keywords []string) string {
	if bodyLower == "" {
		return ""
	}
	for _, keyword := range keywords {
		k := strings.TrimSpace(keyword)
		if k == "" {
			continue
		}
		if strings.Contains(bodyLower, strings.ToLower(k)) {
			return k
		}
	}
	return ""
}

func (s *RateLimitService) triggerTempUnschedulable(ctx context.Context, account *Account, rule TempUnschedulableRule, ruleIndex int, statusCode int, matchedKeyword string, responseBody []byte, requestedModel ...string) bool {
	if account == nil {
		return false
	}
	if rule.DurationMinutes <= 0 {
		return false
	}

	now := time.Now()
	until := now.Add(time.Duration(rule.DurationMinutes) * time.Minute)
	modelKey := firstRequestedModel(requestedModel)
	modelScoped := tempUnschedHitUsesModelScope(account, rule, modelKey, statusCode, responseBody)

	state := &TempUnschedState{
		UntilUnix:       until.Unix(),
		TriggeredAtUnix: now.Unix(),
		StatusCode:      statusCode,
		MatchedKeyword:  matchedKeyword,
		RuleIndex:       ruleIndex,
		ErrorMessage:    truncateTempUnschedMessage(responseBody, tempUnschedMessageMaxBytes),
		Scope:           TempUnschedScopeAccount,
	}
	if modelScoped {
		state.Scope = TempUnschedScopeModel
		state.Model = modelKey
	}

	reason := ""
	if raw, err := json.Marshal(state); err == nil {
		reason = string(raw)
	}
	if reason == "" {
		reason = strings.TrimSpace(state.ErrorMessage)
	}

	// Persist model-scoped hits under the model key so the scheduler excludes
	// only this (account, model) pair; every other hit pauses the whole account below.
	if modelScoped {
		if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, modelKey, until, reason); err != nil {
			slog.Warn("temp_unsched_model_rate_limit_set_failed", "account_id", account.ID, "model", modelKey, "error", err)
			// The rule matched, so fail over the current request even if persistence
			// failed; never widen a model-scoped failure into an account-wide block.
			return true
		}
		slog.Info("account_model_temp_unschedulable", "account_id", account.ID, "model", modelKey, "until", until, "rule_index", ruleIndex, "rule_scope", rule.Scope, "status_code", statusCode)
		return true
	}

	s.notifyAccountSchedulingBlocked(account, until, "temp_unschedulable")
	if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, until, reason); err != nil {
		slog.Warn("temp_unsched_set_failed", "account_id", account.ID, "error", err)
		return false
	}

	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.SetTempUnsched(ctx, account.ID, state); err != nil {
			slog.Warn("temp_unsched_cache_set_failed", "account_id", account.ID, "error", err)
		}
	}

	slog.Info("account_temp_unschedulable", "account_id", account.ID, "until", until, "rule_index", ruleIndex, "rule_scope", rule.Scope, "status_code", statusCode)
	return true
}

func truncateTempUnschedMessage(body []byte, maxBytes int) string {
	if maxBytes <= 0 || len(body) == 0 {
		return ""
	}
	if len(body) > maxBytes {
		body = body[:maxBytes]
	}
	return strings.TrimSpace(string(body))
}

// HandleStreamTimeout 处理流数据超时
// 根据系统设置决定是否标记账户为临时不可调度或错误状态
// 返回是否应该停止该账号的调度
func (s *RateLimitService) HandleStreamTimeout(ctx context.Context, account *Account, model string) bool {
	if account == nil {
		return false
	}

	// 获取系统设置
	if s.settingService == nil {
		slog.Warn("stream_timeout_setting_service_missing", "account_id", account.ID)
		return false
	}

	settings, err := s.settingService.GetStreamTimeoutSettings(ctx)
	if err != nil {
		slog.Warn("stream_timeout_get_settings_failed", "account_id", account.ID, "error", err)
		return false
	}

	if !settings.Enabled {
		return false
	}

	if settings.Action == StreamTimeoutActionNone {
		return false
	}

	// 增加超时计数
	var count int64 = 1
	if s.timeoutCounterCache != nil {
		count, err = s.timeoutCounterCache.IncrementTimeoutCount(ctx, account.ID, settings.ThresholdWindowMinutes)
		if err != nil {
			slog.Warn("stream_timeout_increment_count_failed", "account_id", account.ID, "error", err)
			// 继续处理，使用 count=1
			count = 1
		}
	}

	slog.Info("stream_timeout_count", "account_id", account.ID, "count", count, "threshold", settings.ThresholdCount, "window_minutes", settings.ThresholdWindowMinutes, "model", model)

	// 检查是否达到阈值
	if count < int64(settings.ThresholdCount) {
		return false
	}

	// 达到阈值，执行相应操作
	switch settings.Action {
	case StreamTimeoutActionTempUnsched:
		return s.triggerStreamTimeoutTempUnsched(ctx, account, settings, model)
	case StreamTimeoutActionError:
		return s.triggerStreamTimeoutError(ctx, account, model)
	default:
		return false
	}
}

// triggerStreamTimeoutTempUnsched 触发流超时临时不可调度
func (s *RateLimitService) triggerStreamTimeoutTempUnsched(ctx context.Context, account *Account, settings *StreamTimeoutSettings, model string) bool {
	now := time.Now()
	until := now.Add(time.Duration(settings.TempUnschedMinutes) * time.Minute)

	state := &TempUnschedState{
		UntilUnix:       until.Unix(),
		TriggeredAtUnix: now.Unix(),
		StatusCode:      0, // 超时没有状态码
		MatchedKeyword:  "stream_timeout",
		RuleIndex:       -1, // 表示系统级规则
		ErrorMessage:    "Stream data interval timeout for model: " + model,
	}

	reason := ""
	if raw, err := json.Marshal(state); err == nil {
		reason = string(raw)
	}
	if reason == "" {
		reason = state.ErrorMessage
	}

	s.notifyAccountSchedulingBlocked(account, until, "stream_timeout_temp_unschedulable")
	if err := s.accountRepo.SetTempUnschedulable(ctx, account.ID, until, reason); err != nil {
		slog.Warn("stream_timeout_set_temp_unsched_failed", "account_id", account.ID, "error", err)
		return false
	}

	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.SetTempUnsched(ctx, account.ID, state); err != nil {
			slog.Warn("stream_timeout_set_temp_unsched_cache_failed", "account_id", account.ID, "error", err)
		}
	}

	// 重置超时计数
	if s.timeoutCounterCache != nil {
		if err := s.timeoutCounterCache.ResetTimeoutCount(ctx, account.ID); err != nil {
			slog.Warn("stream_timeout_reset_count_failed", "account_id", account.ID, "error", err)
		}
	}

	slog.Info("stream_timeout_temp_unschedulable", "account_id", account.ID, "until", until, "model", model)
	return true
}

// triggerStreamTimeoutError 触发流超时错误状态
func (s *RateLimitService) triggerStreamTimeoutError(ctx context.Context, account *Account, model string) bool {
	errorMsg := "Stream data interval timeout (repeated failures) for model: " + model

	s.notifyAccountSchedulingBlocked(account, time.Time{}, "stream_timeout_error")
	if err := s.accountRepo.SetError(ctx, account.ID, errorMsg); err != nil {
		slog.Warn("stream_timeout_set_error_failed", "account_id", account.ID, "error", err)
		return false
	}

	// 重置超时计数
	if s.timeoutCounterCache != nil {
		if err := s.timeoutCounterCache.ResetTimeoutCount(ctx, account.ID); err != nil {
			slog.Warn("stream_timeout_reset_count_failed", "account_id", account.ID, "error", err)
		}
	}

	slog.Warn("stream_timeout_account_error", "account_id", account.ID, "model", model)
	return true
}

// ===========================================================================
// D2：探测链统一状态写入入口（ApplyModelRateLimitObservation）
// ===========================================================================

// modelRateLimitObservationRepository 是写入入口所需的窄仓库面（D）。刻意不并入
// 宽泛的 AccountRepository 接口，以免既有测试桩（嵌入 nil AccountRepository 的 mock）
// 在编译期被迫实现、运行时空接口 panic。仅真实的 *accountRepository 满足它。
type modelRateLimitObservationRepository interface {
	GetModelRateLimitEntry(ctx context.Context, id int64, scope string) (map[string]any, error)
	GetModelRateLimitMeta(ctx context.Context, id int64, scope string) (lastEventAt time.Time, revision int64, ok bool, err error)
	// CommitModelRateLimitObservation 在同一数据库写入（单语句/单事务）内提交状态条目
	// （clear=true 时清除该 scope，否则写入 entry）与 meta（last_event_at/revision）。
	// 任一部分失败两者都不变（E1 原子性）。
	CommitModelRateLimitObservation(ctx context.Context, id int64, scope string, entry map[string]any, clear bool, lastEventAt time.Time, revision int64) error
	// CommitModelRateLimitObservationIfVersion 额外要求当前 meta.last_event_at 原文等于
	// expectedLastEventAt（空串=期望无 meta）；applied=false 表示事件版本已被接管。
	CommitModelRateLimitObservationIfVersion(ctx context.Context, id int64, scope string, entry map[string]any, clear bool, lastEventAt time.Time, revision int64, expectedLastEventAt string) (bool, error)
	// WithModelRateLimitAccountLock 暴露 per-account 模型级限流写锁窄面（E38 下沉）：fn 在
	// 持锁期间执行，用于包裹多步读改写。锁已在仓库层实现，service 层不再重复持锁；锁不可重入，
	// CommitModelRateLimitObservation 本身绝不在此加锁。
	WithModelRateLimitAccountLock(ctx context.Context, accountID int64, fn func(ctx context.Context) error) error
}

// observationTxRepository 是写入口恢复路径所需的窄事务面（E20 #2）：将状态提交与同维告警
// 关闭收进同一 ent 事务。刻意不并入宽泛的 AccountRepository，仅暴露事务编排能力。
type observationTxRepository interface {
	// WithObservationTx 在恢复路径内开启（或参与已有）ent 事务：fn 内任一错误整体回滚。
	WithObservationTx(ctx context.Context, fn func(txCtx context.Context) error) error
}

// schedulerSnapshotSyncRepository 是写入口恢复路径提交后补做快照同步的窄面（E30 #1）：
// 事务内不预览未提交状态，故快照同步须等 WithObservationTx 成功返回后再做。刻意不并入
// 宽泛的 AccountRepository，仅真实 *accountRepository 满足。
type schedulerSnapshotSyncRepository interface {
	SyncSchedulerAccountSnapshot(ctx context.Context, accountID int64) error
}

// ModelRateLimitObservation 是探测链写入入口的入参（D）。EventTime 为权威事件时刻
// （完成时刻）；TieBreaker 为同刻精度碰撞的确定性比较键（0 表示由入口按记录 revision
// 递增分配）；AccountLevel 标记账号级维度（F，无模型键，与模型级互不掩盖）。
type ModelRateLimitObservation struct {
	EventTime    time.Time
	Outcome      ProbeOutcome
	ResetAt      time.Time
	Reason       string
	TieBreaker   int64
	AccountLevel bool
}

func (s *RateLimitService) observationRepo() modelRateLimitObservationRepository {
	if s == nil || s.accountRepo == nil {
		return nil
	}
	repo, ok := s.accountRepo.(modelRateLimitObservationRepository)
	if !ok {
		return nil
	}
	return repo
}

// ApplyModelRateLimitObservation 是唯一的状态事实写入入口（D）：
//   - 事件时间原子应用：严格更旧的事件整体 no-op（防旧探测成功清除新业务 429）；
//   - 同刻精度碰撞按 (event_time, tie_breaker) 确定性比较，与锁序/DB 序/重放序无关；
//   - 入站分类：Success→幂等清除该 scope（账号级 Success 只置 observed_at，不清除）；
//     FreeTier429→保留既有 reset_at/reason，仅置 observed_at（确认仍受限，不扩展）；
//     其余（5xx/超时/传输/其他 429/401/403/非免费档 429）→ 仅置 attempted_at，
//     不改状态、不动 observed_at、不扩展限流。
func (s *RateLimitService) ApplyModelRateLimitObservation(ctx context.Context, accountID int64, scope string, obs ModelRateLimitObservation) error {
	repo := s.observationRepo()
	if repo == nil {
		// 仓库未实现观测窄面：明确失败关闭，而非静默 no-op（E26/E9b 同款）。探测成功路径
		// 若照常清冻结/清状态但观测根本没写，会把读取/接线故障误判为健康——必须上抛错误。
		return fmt.Errorf("model rate limit observation: observation repository does not implement model rate limit observation narrow interface")
	}
	// per-account 写锁下沉（E38）：整个「读 meta → 裁决 → commit」区间在仓库层锁内串行，
	// 与业务 SET（commitModelRateLimitSet）互斥，防并发交错读同 revision 后后写者覆盖较新状态。
	// 锁不可重入：CommitModelRateLimitObservation 内部不加锁，锁只存在于此处与 commitModelRateLimitSet。
	return repo.WithModelRateLimitAccountLock(ctx, accountID, func(ctx context.Context) error {
		lastEventAt, rev, has, err := repo.GetModelRateLimitMeta(ctx, accountID, scope)
		if err != nil {
			return err
		}
		// 严格更旧 → 整体 no-op。
		if has && obs.EventTime.Before(lastEventAt) {
			return nil
		}
		// tie_breaker 比较键固定 (事件时间, tie_breaker)：调用方未给（0）时由入口分配
		// 单调递增入口顺序号 = rev+1，保证同刻碰撞确定性裁决、且与锁序/DB序/重放序无关。
		// 注意：默认 0 不可直接当作字面 0 参与比较，否则会恒判更旧而错误 no-op 正常新观测。
		effectiveTB := obs.TieBreaker
		if effectiveTB == 0 {
			effectiveTB = rev + 1
		}
		if has && obs.EventTime.Equal(lastEventAt) && effectiveTB <= rev {
			return nil
		}
		newRev := effectiveTB

		switch obs.Outcome {
		case ProbeOutcomeSuccess:
			if obs.AccountLevel {
				// 账号级成功：只记录 observed_at（无模型级条目可清除）。
				entry, err := repo.GetModelRateLimitEntry(ctx, accountID, scope)
				if err != nil {
					return err
				}
				if entry == nil {
					entry = map[string]any{}
				}
				entry[entryObservedAtKey] = obs.EventTime.UTC().Format(time.RFC3339Nano)
				// 账号级成功不存在模型级条目可清除，故 clear=false，仅写回条目并同时提交 meta。
				// 与同维告警关闭收进同一 ent 事务（E20 #2）：任一步失败整体回滚。
				if err := s.commitRecoveryAtomically(ctx, accountID, scope, obs.AccountLevel, func(txCtx context.Context) error {
					return repo.CommitModelRateLimitObservation(txCtx, accountID, scope, entry, false, obs.EventTime, newRev)
				}); err != nil {
					return err
				}
			} else {
				// 模型级成功：幂等清除该 scope（条目清除与 meta 推进同一次提交，原子）。
				// 与同维告警关闭收进同一 ent 事务（E20 #2）：任一步失败整体回滚。
				if err := s.commitRecoveryAtomically(ctx, accountID, scope, obs.AccountLevel, func(txCtx context.Context) error {
					return repo.CommitModelRateLimitObservation(txCtx, accountID, scope, nil, true, obs.EventTime, newRev)
				}); err != nil {
					return err
				}
			}
		case ProbeOutcomeFreeTier429:
			entry, err := repo.GetModelRateLimitEntry(ctx, accountID, scope)
			if err != nil {
				return err
			}
			if entry == nil {
				entry = map[string]any{}
			}
			// 确认仍受限：保留既有 reset_at/reason（不扩展），仅置 observed_at。
			// 条目整体读-改-写，故 precise_reset（精确恢复信号标记）一并保留，不被清除。
			if existing, ok := entry["rate_limit_reset_at"].(string); ok && strings.TrimSpace(existing) != "" {
				// 保留既有
			} else if !obs.ResetAt.IsZero() {
				entry["rate_limit_reset_at"] = obs.ResetAt.UTC().Format(time.RFC3339Nano)
			}
			if existing, ok := entry["reason"].(string); ok && strings.TrimSpace(existing) != "" {
				// 保留既有
			} else if strings.TrimSpace(obs.Reason) != "" {
				entry["reason"] = obs.Reason
			}
			entry[entryObservedAtKey] = obs.EventTime.UTC().Format(time.RFC3339Nano)
			if werr := repo.CommitModelRateLimitObservation(ctx, accountID, scope, entry, false, obs.EventTime, newRev); werr != nil {
				return werr
			}
		case ProbeOutcomeUnclassified:
			entry, err := repo.GetModelRateLimitEntry(ctx, accountID, scope)
			if err != nil {
				return err
			}
			if entry == nil {
				entry = map[string]any{}
			}
			entry[entryAttemptedAtKey] = obs.EventTime.UTC().Format(time.RFC3339Nano)
			if werr := repo.CommitModelRateLimitObservation(ctx, accountID, scope, entry, false, obs.EventTime, newRev); werr != nil {
				return werr
			}
		}
		return nil
	})
}

// commitRecoveryAtomically 将「状态提交」与「同维告警关闭」收进同一 ent 事务（E20 #2）。
// 沿 E9/E17 的 TxFromContext 窄面惯例：仓库须支持事务编排（observationTxRepository，
// 由 accountRepository 暴露）方能走原子恢复。缺该窄面是明确错误（E9b 同款失败关闭），
// 不进行任何写入——兜底退化会掩盖真实错误（如 wire 构造了未实现窄面的仓库时静默回到
// 非原子行为）。commit 与 resolve 任一失败整体回滚（状态不提交、告警不变）。
func (s *RateLimitService) commitRecoveryAtomically(ctx context.Context, accountID int64, scope string, accountLevel bool, commit func(txCtx context.Context) error) error {
	txRepo, ok := s.accountRepo.(observationTxRepository)
	if !ok {
		return fmt.Errorf("model rate limit recovery: observation repository does not support atomic recovery transaction")
	}
	// 窄面能力断言前移到事务之前：缺失时事务尚未开启、commit 闭包未执行、无任何状态写入，
	// 此时明确失败关闭（E9b 同款口径）是合法的——调用方可安全拿到 error 关闭。若把该能力
	// 缺失误放到提交之后，则会与「提交后同步失败」混淆；而实际上此处是仓库装配错误，应在
	// 任何写入之前判定。
	syncRepo, ok := s.accountRepo.(schedulerSnapshotSyncRepository)
	if !ok {
		return fmt.Errorf("model rate limit recovery: account repository does not implement scheduler snapshot sync narrow interface")
	}
	if err := txRepo.WithObservationTx(ctx, func(txCtx context.Context) error {
		if err := commit(txCtx); err != nil {
			return err
		}
		return s.resolveFreshnessAlertOnRecovery(txCtx, accountID, scope, accountLevel)
	}); err != nil {
		return err
	}
	// 事务已确认提交、恢复已成功。提交后快照同步失败不得 return error：调用方
	// (probeOneTokenHarbor) 会把 error 当作「观测提交失败」，进而把实际已恢复成功的条目
	// 改写为 Unclassified——冻结上界不清除、R2 失败计数错增、调度缓存与权威状态分裂。因此
	// 快照同步错误在此仅可观测，不得改变探测结论（调用方必须走成功路径：清冻结上界、计成功）。
	if err := syncRepo.SyncSchedulerAccountSnapshot(ctx, accountID); err != nil {
		slog.Warn("model_rate_limit_recovery_snapshot_sync_failed",
			"account_id", accountID,
			"scope", scope,
			"error", err,
		)
	}
	return nil
}

// GetModelRateLimitObservation 读取某 scope 的写入条目（供 stale 告警/观测，F）。
func (s *RateLimitService) GetModelRateLimitObservation(ctx context.Context, accountID int64, scope string) (map[string]any, error) {
	repo := s.observationRepo()
	if repo == nil {
		// 仓库未实现观测窄面：明确失败关闭，而非返回「无观测健康态」（E26/E9b 同款）。
		// 读取故障不得被误判为健康。
		return nil, fmt.Errorf("model rate limit observation: observation repository does not implement model rate limit observation narrow interface")
	}
	return repo.GetModelRateLimitEntry(ctx, accountID, scope)
}
