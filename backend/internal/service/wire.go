package service

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/pkg/antigravity"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/google/wire"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func ProvideGrokOAuthService(proxyRepo ProxyRepository, oauthClient GrokOAuthClient, cfg *config.Config, redisClient *redis.Client) *GrokOAuthService {
	svc := NewGrokOAuthService(proxyRepo, oauthClient, cfg)
	// wire.go is depguard-exempt for redis; construct the Redis session store here.
	if redisClient != nil {
		svc = svc.WithSessionStore(xai.NewRedisSessionStore(redisClient))
	}
	return svc
}

// ProvideOpenAIGatewayService 在构造 OpenAIGatewayService 后注入账号级 RPM 缓存。
// 构造器签名保持不变（大量测试直接调用），RPM 缓存通过本 provider 在 wire 组装时补入。
func ProvideOpenAIGatewayService(
	accountRepo AccountRepository,
	usageLogRepo UsageLogRepository,
	usageBillingRepo UsageBillingRepository,
	userRepo UserRepository,
	userSubRepo UserSubscriptionRepository,
	userGroupRateRepo UserGroupRateRepository,
	cache GatewayCache,
	cfg *config.Config,
	schedulerSnapshot *SchedulerSnapshotService,
	concurrencyService *ConcurrencyService,
	billingService *BillingService,
	rateLimitService *RateLimitService,
	billingCacheService *BillingCacheService,
	httpUpstream HTTPUpstream,
	deferredService *DeferredService,
	openAITokenProvider *OpenAITokenProvider,
	grokTokenProvider *GrokTokenProvider,
	resolver *ModelPricingResolver,
	channelService *ChannelService,
	balanceNotifyService *BalanceNotifyService,
	settingService *SettingService,
	userPlatformQuotaRepo UserPlatformQuotaRepository,
	rpmCache RPMCache,
	visionRouting *VisionRoutingService,
	capability *AccountModelCapabilityService,
	cursorExecution *CursorExecutionService,
) *OpenAIGatewayService {
	svc := NewOpenAIGatewayService(
		accountRepo,
		usageLogRepo,
		usageBillingRepo,
		userRepo,
		userSubRepo,
		userGroupRateRepo,
		cache,
		cfg,
		schedulerSnapshot,
		concurrencyService,
		billingService,
		rateLimitService,
		billingCacheService,
		httpUpstream,
		deferredService,
		openAITokenProvider,
		grokTokenProvider,
		resolver,
		channelService,
		balanceNotifyService,
		settingService,
		userPlatformQuotaRepo,
		visionRouting,
		cursorExecution,
	)
	svc.rpmCache = rpmCache
	// 终审 P1-A（派发单 Vision-S1 §3.4）：绑定账号级视觉能力查询，使调度
	// RequireVision 的 vision_not_supported 排除与读错失败关闭在生产生效，
	// 不再恒为 unknown 放行（假实现）。
	if capability != nil {
		SetOpenAIAccountVisionCapabilityLookup(capability.ModelSupportsVisionInput)
	}
	// Cursor 供给此前从不写 HTTP 续轮归属，导致 /v1/responses 带 previous_response_id 必然 400。
	// 构造顺序决定只能反注入：执行部件先建、网关后建并持其引用，此处把网关的登记实现挂回执行部件
	// （与 QuotaKeyService.SetAutoEntry 同型：唯一 wrapper 里一次性设置，不在别处重复注入）。
	if cursorExecution != nil {
		cursorExecution.SetHTTPResponseOwnerBinder(svc.BindHTTPResponseOwnerFromContext)
		// 账号额度耗尽回调此前在生产从未装配（全仓仅测试调用），导致 cursor 账号
		// 撞到当日额度上限后只换号不停号、一直留在候选池被反复选中（用户可见症状：
		// 请求持续打到同一批耗尽账号，池里仍有额度的账号反而轮询不到）。
		// 此处注入唯一的停调原语：直接把账号置为临时不可调度，冷却到期自动回池。
		// 与换号链的 IsCursorQuotaExhaustedReason 分支是"双保险"——前者在 Execute
		// 当场停号（同请求内即生效），后者覆盖 handler 侧换号时的统一停号入口。
		cursorExecution.SetAccountExhaustedHandler(svc.tempUnscheduleCursorAccountExhausted)
		// 限流停调（2026-11-06 拆包）：EndStream 的 ERROR_PRO_USER_RATE_LIMIT_EXCEEDED
		// 此前复用额度耗尽回调，被当成"当日额度耗尽"停到次日 8:05。生产实证 02:28 一次
		// 429 让单码 15 个账号在 1 秒内全部被摘出候选池，而该码当天零条「今日额度已用完」
		// 记录——这是"后台显示 15 个可用号、实际一个都调不出来"的直接成因。限流独立走
		// 2 分钟短冷却，绝不再动按日停调。
		cursorExecution.SetAccountRateLimitedHandler(svc.tempUnscheduleCursorAccountRateLimited)
		// 拒钥永久停用（A4）：上游明确拒付此密钥（过期/额度耗尽）时，走独立拒钥回调
		// 把账号置为临时不可调度——与额度耗尽/限流同型，但 reason 为 cursor_key_rejected，
		// 换号链据此识别「拒钥」终态。装配形状照既有三个 cursor 回调一致。
		cursorExecution.SetAccountKeyRejectedHandler(svc.tempUndisableCursorCredential)
		// 参数拒绝（上游抽风）后台恢复探测：只在确实换号时排程，用户请求不等待。
		// 与上面三个 cursor 回调同型，但复用账号恢复探测通道而非停号原语。
		cursorExecution.SetAccountRejectProbeHandler(svc.scheduleCursorParameterRejectProbe)
	}
	return svc
}

// scheduleCursorParameterRejectProbe 是 CursorExecutionService 的「参数拒绝后台探测」回调实现。
//
// 只用装配层持有的 accountRepo，执行层不碰仓储。类型断言取窄面 accountRecoveryRepository
// （与 RateLimitService.registerAccountScopedStop 同口径），实际排程复用
// RegisterCursorParameterRejectProbe：写 probe_due_at=now + transient transport 分量，
// 由现有 15s RunRecoveryChannel 扫描执行并自动回池；leader 锁 / 单账号锁 / 并发上限
// 全部沿用现有通道，不新增高频轮询，不打爆上游。
func (s *OpenAIGatewayService) scheduleCursorParameterRejectProbe(ctx context.Context, accountID int64, reason string) error {
	if s == nil || s.accountRepo == nil || accountID <= 0 {
		return nil
	}
	repo, ok := s.accountRepo.(accountRecoveryRepository)
	if !ok {
		return fmt.Errorf("account repository does not support recovery probe (account %d)", accountID)
	}
	return RegisterCursorParameterRejectProbe(ctx, repo, accountID, reason)
}

// ProvideCursorAutoEntryService 构造唯一的额度 lookup 解析/写入服务（§25.14-A 缺项 6）。
//
// 固定现有生产依赖与地址配置：不让 Wire 解析裸 string 或任意 HTTPDoer；httpDoer=nil
// 表示沿用服务内部既有的 180s 超时 + 跳过 TLS 校验客户端（与取证一致），lookup 基址取
// 既有默认值。解密器与 QuotaKeyService 同源（同一 NewCredcryptEncryptor 口径）。
func ProvideCursorAutoEntryService(
	settings SettingRepository,
	quotaKeys QuotaKeyRepository,
	enc QuotaKeyEncryptor,
	client *dbent.Client,
) *CursorAutoEntryService {
	return NewCursorAutoEntryService(settings, quotaKeys, enc, client, nil, "")
}

// ProvideQuotaKeyEncryptor 提供唯一的激活码加密器（QuotaKeyService / autoEntry /
// Cursor 执行部件共用同一实例，口径不变）。
func ProvideQuotaKeyEncryptor() QuotaKeyEncryptor { return NewCredcryptEncryptor() }

// ProvideQuotaKeyService 构造唯一的拉号/额度服务（§25.14-A 缺项 5）。
//
// provider 使用既有 repo、加密器、真实 ShareAI 客户端、ent 与同一个 autoEntry 实例；
// SetAutoEntry 只在此唯一 wrapper 配置一次（不在别处重复注入）。Cursor 的旧 setter
// 已按 §24.2 删除，此处不复活任何旧装配。
func ProvideQuotaKeyService(
	quotaKeys QuotaKeyRepository,
	enc QuotaKeyEncryptor,
	client *dbent.Client,
	autoEntry *CursorAutoEntryService,
	upstreamRegistry QuotaUpstreamRegistry,
	authCache APIKeyAuthCacheInvalidator,
	cfg *config.Config,
) (*QuotaKeyService, error) {
	// KC-17B：把生产装配从"直接绑 shareAI 客户端"改成"绑分派器"。
	// 分派器持有 shareAI 与 kn-cy 两个具体实现，按 quota_keys.upstream_key 选路。
	// 加密器 enc 复用装配里已注入的同一实例（不新建第二个加密器）。
	shareAI, err := NewShareAIUpstreamClient(enc)
	if err != nil {
		return nil, err
	}
	knCy, err := NewKnCyQuotaKeyUpstreamClient(NewKnCyClient(""), enc)
	if err != nil {
		return nil, err
	}
	upstream, err := NewUpstreamDispatchingClient(shareAI, knCy)
	if err != nil {
		return nil, err
	}
	// 构造闭环保留：NewQuotaKeyService 内部会按 upstream 类型断言——若为分派器则
	// 解开取真正的 shareAI 客户端回填 SetDeviceResolver（打破循环依赖），行为不变。
	svc := NewQuotaKeyService(quotaKeys, enc, upstream, client)
	svc.SetAutoEntry(autoEntry)
	// KC-24：注入上游注册表，使 Create 能校验上游标识存在性（非空 upstream_key
	// 必须存在且未软删，否则失败关闭，绝不静默落成 shareai）。
	svc.SetUpstreamRegistry(upstreamRegistry)
	// QKG-B9：注入分组认证缓存失效器（APIKeyService 实现 APIKeyAuthCacheInvalidator），
	// 使激活码白名单改动后即时失效受影响分组的认证缓存，避免准入最长滞后一个缓存 TTL。
	svc.SetAuthCacheInvalidator(authCache)
	// 强制增补（QKG-B9 卡外核实缺陷）：注入 runMode，使 Simple 模式下 composite 分组
	// 不可绑定的守卫在生产真正生效（否则 runMode 恒为空、守卫成死代码）。cfg 取自 wire
	// 已有的 config provider，不新造配置来源。
	svc.SetRunMode(cfg.RunMode)
	return svc, nil
}

// ProvideCursorExecutionService 构造 Cursor 平台的**唯一**执行部件（§24.2-2 / §24.2-3）。
//
// 装配顺序由依赖图保证：唯一 QuotaKeyService（同时作为 deviceId 解析器）与凭证仓储 /
// 加密器先就绪，再构造执行部件，最后由各网关构造注入**同一实例**；
// reconciler 只在网关之后构造，绝不反注入执行部件。
//
// transport 复用进程级节点解析器单例（站点级、非凭证，与旧装配同一表达式），
// 不新增节点解析器实例，也没有"未装配时另建默认转发器"的回退分支。
func ProvideCursorExecutionService(
	quotaKeys QuotaKeyRepository,
	enc QuotaKeyEncryptor,
	deviceIDs CursorDeviceIDResolver,
	rdb *redis.Client,
) (*CursorExecutionService, error) {
	forwarder := NewCursorUpstreamForwarder(WithCursorUpstreamNodes(cursorUpstreamNodesSingleton()))
	// 2026-11-22 用户裁定：会话释放前保存可恢复快照（Redis，4 小时），
	// 客户端工具结果回来时可重建续跑。rdb 为 nil 时降级为不写快照（fail closed：
	// 恢复不可用，但会话释放行为与既有完全一致）。
	var opts []CursorExecutionOption
	if rdb != nil {
		opts = append(opts, WithCursorSessionSnapshots(newCursorSessionSnapshotRedisStore(rdb)))
	}
	svc, err := NewCursorExecutionService(quotaKeys, enc, deviceIDs, forwarder, opts...)
	if err != nil {
		return nil, err
	}
	return svc, nil
}

// BuildInfo contains build information
type BuildInfo struct {
	Version   string
	BuildType string
}

// ProvidePricingService creates and initializes PricingService
func ProvidePricingService(cfg *config.Config, remoteClient PricingRemoteClient) (*PricingService, error) {
	svc := NewPricingService(cfg, remoteClient)
	if err := svc.Initialize(); err != nil {
		// Pricing service initialization failure should not block startup, use fallback prices
		println("[Service] Warning: Pricing service initialization failed:", err.Error())
	}
	return svc, nil
}

// ProvideCustomModelPricingService creates and starts the global custom pricing layer.
func ProvideCustomModelPricingService(repo CustomModelPricingRepository) *CustomModelPricingService {
	svc := NewCustomModelPricingService(repo)
	svc.Start()
	return svc
}

// ProvideUpdateService creates UpdateService with BuildInfo
func ProvideUpdateService(cache UpdateCache, githubClient GitHubReleaseClient, buildInfo BuildInfo) *UpdateService {
	return NewUpdateService(cache, githubClient, buildInfo.Version, buildInfo.BuildType)
}

// ProvideEmailQueueService creates EmailQueueService with default worker count
func ProvideEmailQueueService(emailService *EmailService) *EmailQueueService {
	return NewEmailQueueService(emailService, 3)
}

// ProvideAuthService wires the optional captcha providers into AuthService while
// keeping NewAuthService's public constructor compatible with existing tests.
func ProvideAuthService(
	entClient *dbent.Client,
	userRepo UserRepository,
	redeemRepo RedeemCodeRepository,
	refreshTokenCache RefreshTokenCache,
	cfg *config.Config,
	settingService *SettingService,
	emailService *EmailService,
	turnstileService *TurnstileService,
	tencentCaptchaService *TencentCaptchaService,
	aliyunCaptchaService *AliyunCaptchaService,
	emailQueueService *EmailQueueService,
	promoService *PromoService,
	defaultSubAssigner DefaultSubscriptionAssigner,
	affiliateService *AffiliateService,
	userPlatformQuotaRepo UserPlatformQuotaRepository,
) *AuthService {
	svc := NewAuthService(
		entClient,
		userRepo,
		redeemRepo,
		refreshTokenCache,
		cfg,
		settingService,
		emailService,
		turnstileService,
		emailQueueService,
		promoService,
		defaultSubAssigner,
		affiliateService,
		userPlatformQuotaRepo,
	)
	svc.SetTencentCaptchaService(tencentCaptchaService)
	svc.SetAliyunCaptchaService(aliyunCaptchaService)
	return svc
}

// ProvideOAuthRefreshAPI creates OAuthRefreshAPI with the default lock TTL.
func ProvideOAuthRefreshAPI(accountRepo AccountRepository, tokenCache GeminiTokenCache) *OAuthRefreshAPI {
	return NewOAuthRefreshAPI(accountRepo, tokenCache)
}

func ProvideBatchImageModelPricingResolver(resolver *ModelPricingResolver) *BatchImageModelPricingResolver {
	return &BatchImageModelPricingResolver{Resolver: resolver}
}

func ProvideBatchImageCleanupService(repo BatchImageRepository, accountRepo AccountRepository, cfg *config.Config) *BatchImageCleanupService {
	svc := NewBatchImageCleanupService(repo, accountRepo, cfg)
	svc.Start()
	return svc
}

// ProvideOpenAIOAuthService creates OpenAIOAuthService with privacy/account enrichment support.
func ProvideOpenAIOAuthService(
	proxyRepo ProxyRepository,
	oauthClient OpenAIOAuthClient,
	privacyClientFactory PrivacyClientFactory,
) *OpenAIOAuthService {
	svc := NewOpenAIOAuthService(proxyRepo, oauthClient)
	svc.SetPrivacyClientFactory(privacyClientFactory)
	return svc
}

// ProvideWebPlatformAutoLoginService 构造网页平台自动登录服务（service 层 provider）。
// 构造依赖与 handler/wire.go 既有用法一致（AutoLoginStoreAdapter(adminService) +
// httpUpstream + cfg），上移到 service 层后由 TokenRefreshService 与 handler 共享
// 同一实例，避免重复创建。
func ProvideWebPlatformAutoLoginService(adminService AdminService, httpUpstream HTTPUpstream, cfg *config.Config) *WebPlatformAutoLoginService {
	return NewWebPlatformAutoLoginService(NewAdminAutoLoginStoreAdapter(adminService), httpUpstream, cfg)
}

// ProvideTokenRefreshService creates and starts TokenRefreshService
func ProvideTokenRefreshService(
	accountRepo AccountRepository,
	oauthService *OAuthService,
	openaiOAuthService *OpenAIOAuthService,
	geminiOAuthService *GeminiOAuthService,
	antigravityOAuthService *AntigravityOAuthService,
	codeBuddyOAuthService *CodeBuddyOAuthService,
	grokOAuthService *GrokOAuthService,
	cacheInvalidator TokenCacheInvalidator,
	schedulerCache SchedulerCache,
	cfg *config.Config,
	tempUnschedCache TempUnschedCache,
	privacyClientFactory PrivacyClientFactory,
	proxyRepo ProxyRepository,
	refreshAPI *OAuthRefreshAPI,
	runtimeBlocker AccountRuntimeBlocker,
) *TokenRefreshService {
	svc := NewTokenRefreshService(accountRepo, oauthService, openaiOAuthService, geminiOAuthService, antigravityOAuthService, codeBuddyOAuthService, cacheInvalidator, schedulerCache, cfg, tempUnschedCache, grokOAuthService)
	// 注入 OpenAI privacy opt-out 依赖
	svc.SetPrivacyDeps(privacyClientFactory, proxyRepo)
	// 注入统一 OAuth 刷新 API（消除 TokenRefreshService 与 TokenProvider 之间的竞争条件）
	svc.SetRefreshAPI(refreshAPI)
	// 调用侧显式注入后台刷新策略，避免策略漂移
	svc.SetRefreshPolicy(DefaultBackgroundRefreshPolicy())
	svc.SetAccountRuntimeBlocker(runtimeBlocker)
	svc.Start()
	return svc
}

// ProvideClaudeTokenProvider creates ClaudeTokenProvider with OAuthRefreshAPI injection
func ProvideClaudeTokenProvider(
	accountRepo AccountRepository,
	tokenCache GeminiTokenCache,
	oauthService *OAuthService,
	refreshAPI *OAuthRefreshAPI,
) *ClaudeTokenProvider {
	p := NewClaudeTokenProvider(accountRepo, tokenCache, oauthService)
	executor := NewClaudeTokenRefresher(oauthService)
	p.SetRefreshAPI(refreshAPI, executor)
	p.SetRefreshPolicy(ClaudeProviderRefreshPolicy())
	return p
}

// ProvideOpenAITokenProvider creates OpenAITokenProvider with OAuthRefreshAPI injection
func ProvideOpenAITokenProvider(
	accountRepo AccountRepository,
	tokenCache GeminiTokenCache,
	openaiOAuthService *OpenAIOAuthService,
	refreshAPI *OAuthRefreshAPI,
) *OpenAITokenProvider {
	p := NewOpenAITokenProvider(accountRepo, tokenCache, openaiOAuthService)
	executor := NewOpenAITokenRefresher(openaiOAuthService, accountRepo)
	p.SetRefreshAPI(refreshAPI, executor)
	p.SetRefreshPolicy(OpenAIProviderRefreshPolicy())
	return p
}

// ProvidePluginManager preserves account-directory wiring when regenerating Wire.
func ProvidePluginManager(repo PluginRepository, encryptor SecretEncryptor, cfg *config.Config, hostInfo PluginHostInfo, kvStore PluginKVStore, gateway *OpenAIGatewayService) *PluginManager {
	manager := NewPluginManager(repo, encryptor, cfg, hostInfo, kvStore)
	manager.SetAccountDirectory(gateway)
	return manager
}

// ProvideOpenAIQuotaService wires the OpenAI quota query/reset service.
// It depends on the OpenAI token provider for refreshed access tokens and the
// privacy client factory for the impersonated upstream HTTP client.
func ProvideOpenAIQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	tokenProvider *OpenAITokenProvider,
	privacyClientFactory PrivacyClientFactory,
	referralClient OpenAIReferralClient,
	openAIGatewayService *OpenAIGatewayService,
) *OpenAIQuotaService {
	service := NewOpenAIQuotaService(accountRepo, proxyRepo, tokenProvider, privacyClientFactory, referralClient)
	service.agentIdentityWS = openAIGatewayService
	return service
}

// ProvideOpenAIQuotaAutoResetService 启动账号级自动用卡队列与补偿扫描。
func ProvideOpenAIQuotaAutoResetService(
	accountRepo AccountRepository,
	quotaService *OpenAIQuotaService,
	rateLimitService *RateLimitService,
	idempotency *IdempotencyCoordinator,
	audit *AuditLogService,
	settingService *SettingService,
	leaderLock LeaderLockCache,
) *OpenAIQuotaAutoResetService {
	service := NewOpenAIQuotaAutoResetService(
		accountRepo,
		quotaService,
		rateLimitService,
		idempotency,
		audit,
		settingService,
		leaderLock,
	)
	service.Start()
	return service
}

func ProvideAccountUsageService(
	accountRepo AccountRepository,
	usageLogRepo UsageLogRepository,
	usageFetcher ClaudeUsageFetcher,
	geminiQuotaService *GeminiQuotaService,
	antigravityQuotaFetcher *AntigravityQuotaFetcher,
	grokQuotaFetcher *GrokQuotaFetcher,
	grokQuotaService *GrokQuotaService,
	openAIQuotaService *OpenAIQuotaService,
	museQuotaFetcher *MuseQuotaFetcher,
	cache *UsageCache,
	identityCache IdentityCache,
	tlsFPProfileService *TLSFingerprintProfileService,
	openAIGatewayService *OpenAIGatewayService,
) *AccountUsageService {
	service := NewAccountUsageService(
		accountRepo,
		usageLogRepo,
		usageFetcher,
		geminiQuotaService,
		antigravityQuotaFetcher,
		grokQuotaFetcher,
		grokQuotaService,
		openAIQuotaService,
		museQuotaFetcher,
		cache,
		identityCache,
		tlsFPProfileService,
	)
	service.agentIdentityWS = openAIGatewayService
	return service
}

func ProvideAccountTestService(
	accountRepo AccountRepository,
	geminiTokenProvider *GeminiTokenProvider,
	claudeTokenProvider *ClaudeTokenProvider,
	grokTokenProvider *GrokTokenProvider,
	antigravityGatewayService *AntigravityGatewayService,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
	tlsFPProfileService *TLSFingerprintProfileService,
	openAIGatewayService *OpenAIGatewayService,
	settingService *SettingService,
	pluginManager *PluginManager,
) *AccountTestService {
	service := NewAccountTestService(
		accountRepo,
		geminiTokenProvider,
		claudeTokenProvider,
		grokTokenProvider,
		antigravityGatewayService,
		httpUpstream,
		cfg,
		tlsFPProfileService,
	)
	service.agentIdentityWS = openAIGatewayService
	service.SetOpenAIGatewayService(openAIGatewayService)
	service.SetSettingService(settingService)
	service.SetPluginManager(pluginManager)
	return service
}

func ProvideGrokQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	tokenProvider *GrokTokenProvider,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
	usageLogRepo UsageLogRepository,
	settingService *SettingService,
) *GrokQuotaService {
	service := NewGrokQuotaService(accountRepo, proxyRepo, tokenProvider, httpUpstream, cfg, usageLogRepo)
	service.SetSettingService(settingService)
	return service
}

// ProvideCNProviderQuotaService 构造国产供应商 Coding Plan 额度探测服务。
//
// 阿里 Token Plan 分支只读官方接口（官方 quota-config / usage / 席位额度），
// 不按本仓调用日志实算 Credits ⇒ 不需要 usage_logs 读取器，构造参数里也没有它。
func ProvideCNProviderQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
) *CNProviderQuotaService {
	return NewCNProviderQuotaService(accountRepo, proxyRepo, httpUpstream, cfg)
}

// ProvideCNProviderBalanceService 构造国产供应商余额探测服务。
func ProvideCNProviderBalanceService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
) *CNProviderBalanceService {
	return NewCNProviderBalanceService(accountRepo, proxyRepo, httpUpstream, cfg)
}

// ProvideWebConsoleQuotaService 构造 Web 控制台额度采集服务（compshare/longcat）。
func ProvideWebConsoleQuotaService(
	accountRepo AccountRepository,
	cfg *config.Config,
	tempUnschedCache TempUnschedCache,
) *WebConsoleQuotaService {
	svc := NewWebConsoleQuotaService(accountRepo, cfg)
	// 方案 §4.4 不变式 3/4：所属权写入/清除真实生效后必须让 Redis 停调缓存失效。
	// 缓存为可选依赖（nil 时服务内部跳过），故直接赋值，不做 nil 分支。
	svc.SetTempUnschedCache(tempUnschedCache)
	return svc
}

// ProvideWebConsoleAuthService 构造 Web 控制台交互登录编排服务。
// helper 按 local_captcha_helper 配置构造；base_url 为空时 helper 为 nil，
// 交互登录入口返回 not configured（与既有 handler 层装配口径一致）。
func ProvideWebConsoleAuthService(
	quota *WebConsoleQuotaService,
	repo AccountRepository,
	cfg *config.Config,
) *WebConsoleAuthService {
	var helper LocalCaptchaHelperWebAuth
	if cfg != nil {
		helper = NewLocalCaptchaHelperWebAuthClient(LocalCaptchaHelperConfig{
			BaseURL: cfg.LocalCaptchaHelper.BaseURL,
			APIKey:  cfg.LocalCaptchaHelper.APIKey,
			Timeout: cfg.LocalCaptchaHelper.Timeout,
		})
	}
	return NewWebConsoleAuthService(quota, helper, repo)
}

// ProvideWebConsoleRemoteLoginService 构造服务端登录会话编排（扫码 / 短信 / 滑块）。
//
// 与本机 helper 通道（ProvideWebConsoleAuthService）并存：本服务是常规路径，
// 不依赖用户在电脑上装任何东西；helper 通道保留给强风控场景兜底。
func ProvideWebConsoleRemoteLoginService(
	quota *WebConsoleQuotaService,
	repo AccountRepository,
	cfg *config.Config,
) *WebConsoleRemoteLoginService {
	return NewWebConsoleRemoteLoginService(repo, quota, cfg, nil)
}

// cnQuotaAlertStoreAdapter 把 OpsService 适配为 CNQuotaLifecycleService 的
// QuotaAlertStore 窄面（方法集直接满足接口，不新增载体）。
type cnQuotaAlertStoreAdapter struct {
	ops *OpsService
}

func (a cnQuotaAlertStoreAdapter) CreateAlertEvent(ctx context.Context, event *OpsAlertEvent) (*OpsAlertEvent, error) {
	return a.ops.CreateAlertEvent(ctx, event)
}

func (a cnQuotaAlertStoreAdapter) GetActiveQuotaAlert(ctx context.Context, dims map[string]any) (*OpsAlertEvent, error) {
	return a.ops.GetActiveQuotaAlert(ctx, dims)
}

func (a cnQuotaAlertStoreAdapter) ResolveQuotaAlertOnRecovery(ctx context.Context, dims map[string]any) error {
	return a.ops.ResolveQuotaAlertOnRecovery(ctx, dims)
}

// cnQuotaSnapshotRefresherAdapter 把 CNProviderQuotaService 适配为恢复后快照刷新
// 窄面（QuotaSnapshotRefresher）：QueryUsageForAccount 内部按 base_url 分发 TH
// （Pass/用量 CSV）/ Kira（dashboard 用量）/ kimi/zhipu/volcano coding plan 各链，
// 快照落库逻辑复用各分支既有实现，此处只做转发。
type cnQuotaSnapshotRefresherAdapter struct {
	quotaService *CNProviderQuotaService
}

func (a cnQuotaSnapshotRefresherAdapter) RefreshCNQuotaSnapshot(ctx context.Context, account *Account) error {
	_, err := a.quotaService.QueryUsageForAccount(ctx, account)
	return err
}

// ProvideCNQuotaLifecycleService 构造并启动 TH/Kira 额度耗尽状态机（方案
// th-kira-quota-lifecycle §4.1，派发单 D-QL-006 收口装配）：
//   - 告警走 OpsService（QuotaAlertStore 窄面，复用 OpsAlertEvent 载体）；
//   - 快照刷新接 D-QL-004 导出的 Kira/TH 快照探测链（可选，恢复闭环时刷新）；
//   - Start() 启动 5 分钟恢复确认 ticker（照 account_expiry_service 装配模式）；
//   - 回注 rateLimitService.SetCNQuotaLifecycle 完成响应式 402/429 入口接线。
//     不能作为 RateLimitService 构造参数注入：OpsService 依赖 GatewayService →
//     RateLimitService，构造参数会成环，照 ProvideFreshnessAlertService 回注先例。
//   - 清理挂 provideCleanup（cleanupQuotaLifecycle），照 CNProviderBalanceCheckService 同款。
func ProvideCNQuotaLifecycleService(
	accountRepo AccountRepository,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
	opsService *OpsService,
	quotaService *CNProviderQuotaService,
	rateLimitService *RateLimitService,
) *CNQuotaLifecycleService {
	var alerts QuotaAlertStore
	if opsService != nil {
		alerts = cnQuotaAlertStoreAdapter{ops: opsService}
	}
	svc := NewCNQuotaLifecycleService(accountRepo, httpUpstream, cfg, alerts)
	if quotaService != nil {
		svc.SetQuotaSnapshotRefresher(cnQuotaSnapshotRefresherAdapter{quotaService: quotaService})
	}
	// D-QL-002 响应式入口接线：注入后 402/429 停调语义全量移交状态机；
	// 未注入（测试直构）时入口只落 cn_balance_low 信号标记并告警。
	if rateLimitService != nil {
		// 三振计数注入（方案 §3.3：2xx 恢复清 error 并清零三振计数）：把
		// RateLimitService 持有的 openAI403CounterCache 回注 lifecycle（生产中先前
		// 漏装配导致 http403Counter 恒 nil、2xx 恢复不清零三振计数）。未装配 cache
		// 时跳过（nil 安全，不影响恢复闭环）。选最小改动：复用 RateLimitService 只读
		// 访问器 OpenAI403CounterCache()，不加新 Provide 入参（避免 wire 图重建）。
		if c := rateLimitService.OpenAI403CounterCache(); c != nil {
			svc.SetQuota403CounterCache(c)
		}
		rateLimitService.SetCNQuotaLifecycle(svc)
	}
	svc.Start()
	return svc
}

// ProvideCNProviderBalanceCheckService 构造并启动周期余额/额度检测任务。
// payg 账号探余额（低余额停调）；coding plan 账号探 5h/weekly 滚动窗口
// （落 extra 快照供调度阈值评估自动停调）。
// 间隔取自 gateway.cn_providers.balance_check_interval_minutes；<=0 或关闭时不启动。
// quotaLifecycle 为 TH/Kira 耗尽状态机交接窄面（D-QL-006 装配注入）：周期探测刷新
// 快照后，耗尽信号经 SetQuotaLifecycleHandover 上交状态机确认探针/停调/告警。
func ProvideCNProviderBalanceCheckService(
	accountRepo AccountRepository,
	balanceService *CNProviderBalanceService,
	quotaService *CNProviderQuotaService,
	rateLimitService *RateLimitService,
	httpUpstream HTTPUpstream,
	proxyRepo ProxyRepository,
	cfg *config.Config,
	monitorService *ChannelMonitorService,
	quotaLifecycle *CNQuotaLifecycleService,
	webConsoleQuotaService *WebConsoleQuotaService,
) *CNProviderBalanceCheckService {
	minutes := 10
	if cfg != nil && cfg.Gateway.CNProviders.BalanceCheckIntervalMinutes > 0 {
		minutes = cfg.Gateway.CNProviders.BalanceCheckIntervalMinutes
	}
	svc := NewCNProviderBalanceCheckService(accountRepo, balanceService, quotaService, rateLimitService, httpUpstream, proxyRepo, cfg, time.Duration(minutes)*time.Minute)
	// E39：账号余额恢复成功后触发关联渠道维陈旧收敛（窄面注入，最佳努力）。
	svc.SetChannelFreshnessRefresher(monitorService)
	// 方案 §4.2：周期探测的 Kira/TH 耗尽信号交接额度耗尽状态机（未注入时仅刷新快照，
	// 信号由响应式 402/429 入口兜底）。
	svc.SetQuotaLifecycleHandover(quotaLifecycle)
	// D-TH-04：周期链与手动探针链共用同一 TH 探测实例（同一 6h 会话缓存，
	// 登录次数减半；懒装配分支因已注入不再触发）。
	svc.SetTokenHarborPassService(quotaService.THPassService())
	// Web 控制台额度采集链注入（compshare/longcat）。
	if webConsoleQuotaService != nil {
		svc.SetWebConsoleQuotaService(webConsoleQuotaService)
	}
	svc.Start()
	return svc
}

// ProvideCodeBuddyQuotaService 构造 CodeBuddy 配额/模型服务（计费快照、每日签到、动态模型列表）。
func ProvideCodeBuddyQuotaService(
	accountRepo AccountRepository,
	proxyRepo ProxyRepository,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
) *CodeBuddyQuotaService {
	return NewCodeBuddyQuotaService(accountRepo, proxyRepo, httpUpstream, cfg)
}

// ProvideCodeBuddyQuotaCheckService 构造并启动 CodeBuddy 周期额度检测任务。
// 间隔取自 gateway.codebuddy.quota_check_interval_minutes；<=0 或关闭时不启动。
func ProvideCodeBuddyQuotaCheckService(
	accountRepo AccountRepository,
	quotaService *CodeBuddyQuotaService,
	rateLimitSvc *RateLimitService,
	cfg *config.Config,
) *CodeBuddyQuotaCheckService {
	minutes := 30
	if cfg != nil && cfg.Gateway.CodeBuddy.QuotaCheckIntervalMinutes > 0 {
		minutes = cfg.Gateway.CodeBuddy.QuotaCheckIntervalMinutes
	}
	svc := NewCodeBuddyQuotaCheckService(accountRepo, quotaService, rateLimitSvc, cfg, time.Duration(minutes)*time.Minute)
	svc.Start()
	return svc
}

// ProvideGeminiTokenProvider creates GeminiTokenProvider with OAuthRefreshAPI injection
func ProvideGeminiTokenProvider(
	accountRepo AccountRepository,
	tokenCache GeminiTokenCache,
	geminiOAuthService *GeminiOAuthService,
	refreshAPI *OAuthRefreshAPI,
) *GeminiTokenProvider {
	p := NewGeminiTokenProvider(accountRepo, tokenCache, geminiOAuthService)
	executor := NewGeminiTokenRefresher(geminiOAuthService)
	p.SetRefreshAPI(refreshAPI, executor)
	p.SetRefreshPolicy(GeminiProviderRefreshPolicy())
	return p
}

// ProvideAntigravityTokenProvider creates AntigravityTokenProvider with OAuthRefreshAPI injection
func ProvideAntigravityTokenProvider(
	accountRepo AccountRepository,
	tokenCache GeminiTokenCache,
	antigravityOAuthService *AntigravityOAuthService,
	refreshAPI *OAuthRefreshAPI,
	tempUnschedCache TempUnschedCache,
) *AntigravityTokenProvider {
	p := NewAntigravityTokenProvider(accountRepo, tokenCache, antigravityOAuthService)
	executor := NewAntigravityTokenRefresher(antigravityOAuthService)
	p.SetRefreshAPI(refreshAPI, executor)
	p.SetRefreshPolicy(AntigravityProviderRefreshPolicy())
	p.SetTempUnschedCache(tempUnschedCache)
	return p
}

// ProvideGrokTokenProvider creates GrokTokenProvider with OAuthRefreshAPI injection.
func ProvideGrokTokenProvider(
	accountRepo AccountRepository,
	tokenCache GeminiTokenCache,
	grokOAuthService *GrokOAuthService,
	refreshAPI *OAuthRefreshAPI,
	tempUnschedCache TempUnschedCache,
) *GrokTokenProvider {
	p := NewGrokTokenProvider(accountRepo, tokenCache)
	executor := NewGrokTokenRefresher(grokOAuthService)
	p.SetRefreshAPI(refreshAPI, executor)
	p.SetRefreshPolicy(GrokProviderRefreshPolicy())
	p.SetTempUnschedCache(tempUnschedCache)
	return p
}

// ProvideDashboardAggregationService 创建并启动仪表盘聚合服务
//
// 收口 U4 接线点：注入 usage_risk 保留期协调所需的清理器（同一 DB 事务内清理风险表 + 源日志）
// 与保留期契约 gate（从 SettingService 读取全局开关 + 风险保留天数）。两者均未注入时，
// maybeCleanupRetention 退化为仅清理源日志（风险表 reports/rollup 无限累积）。
//
// 上游 v0.2.15 追加 settingRepo 入参（settings.request_retention_days 读面），与上述 U4 接线
// 语义正交，二者合并保留：settingRepo 注入服务字段，settingService/usageRiskCleaner 收口风险清理。
func ProvideDashboardAggregationService(repo DashboardAggregationRepository, timingWheel *TimingWheelService, lockCache LeaderLockCache, db *sql.DB, cfg *config.Config, settingRepo SettingRepository, settingService *SettingService, usageRiskCleaner usageRiskRetentionCleaner) *DashboardAggregationService {
	svc := NewDashboardAggregationService(repo, timingWheel, cfg)
	svc.settingRepo = settingRepo
	svc.SetLeaderLock(lockCache, db)
	if usageRiskCleaner != nil {
		svc.SetUsageRiskRetentionCleaner(usageRiskCleaner)
	}
	svc.SetUsageRiskRetentionGate(func(ctx context.Context) (int, error) {
		if settingService == nil {
			return 0, fmt.Errorf("settingService 未注入，无法读取 usage_risk 保留期策略")
		}
		p, err := settingService.LoadUsageRiskPolicy(ctx)
		if err != nil {
			return 0, fmt.Errorf("读取 usage_risk 保留期策略失败: %w", err)
		}
		// 解耦：不再消费 p.Enabled；只要策略可读即返回风险保留期天数，
		// 风险 TTL 独立于分析开关（保留期绑定校验由 settings/启动重验把关）。
		return p.RetentionDays, nil
	})
	svc.Start()
	return svc
}

// ProvideUsageCleanupService 创建并启动使用记录清理任务服务
func ProvideUsageCleanupService(repo UsageCleanupRepository, timingWheel *TimingWheelService, dashboardAgg *DashboardAggregationService, cfg *config.Config) *UsageCleanupService {
	svc := NewUsageCleanupService(repo, timingWheel, dashboardAgg, cfg)
	svc.Start()
	return svc
}

// ProvideAccountExpiryService creates and starts AccountExpiryService.
func ProvideAccountExpiryService(accountRepo AccountRepository) *AccountExpiryService {
	svc := NewAccountExpiryService(accountRepo, time.Minute)
	svc.Start()
	return svc
}

// ProvideOpenAICodexVersionSyncService creates and starts OpenAICodexVersionSyncService.
// 出站 Codex 身份的版本号靠它跟随官方发布，无需为了跟版本而发新版本；面板可关闭。
func ProvideOpenAICodexVersionSyncService(
	settingRepo SettingRepository,
	settingService *SettingService,
	githubClient GitHubReleaseClient,
) *OpenAICodexVersionSyncService {
	svc := NewOpenAICodexVersionSyncService(settingRepo, settingService, githubClient, openAICodexVersionSyncInterval)
	svc.Start()
	return svc
}

// ProvideClaudeCodeVersionSyncService creates and starts ClaudeCodeVersionSyncService.
// 出站 Claude Code 身份的版本号靠它跟随官方发布，无需为了跟版本而发新版本；面板可关闭。
func ProvideClaudeCodeVersionSyncService(
	settingRepo SettingRepository,
	settingService *SettingService,
	githubClient GitHubReleaseClient,
) *ClaudeCodeVersionSyncService {
	svc := NewClaudeCodeVersionSyncService(settingRepo, settingService, githubClient, claudeCodeVersionSyncInterval)
	svc.Start()
	return svc
}

// ProvideProxyExpiryService creates and starts ProxyExpiryService.
func ProvideProxyExpiryService(proxyRepo ProxyRepository) *ProxyExpiryService {
	svc := NewProxyExpiryService(proxyRepo, time.Minute)
	svc.Start()
	return svc
}

// ProvideWelfareBalanceExpiryService creates and starts WelfareBalanceExpiryService.
func ProvideWelfareBalanceExpiryService(welfareRepo WelfareRepository) *WelfareBalanceExpiryService {
	svc := NewWelfareBalanceExpiryService(welfareRepo, time.Minute)
	svc.Start()
	return svc
}

// ProvideSubscriptionExpiryService creates and starts SubscriptionExpiryService.
func ProvideSubscriptionExpiryService(userSubRepo UserSubscriptionRepository, settingRepo SettingRepository, notificationEmailService *NotificationEmailService, lockCache LeaderLockCache, db *sql.DB) *SubscriptionExpiryService {
	svc := NewSubscriptionExpiryService(userSubRepo, time.Minute)
	svc.SetSettingRepository(settingRepo)
	svc.SetNotificationEmailService(notificationEmailService)
	svc.SetLeaderLock(lockCache, db)
	svc.Start()
	return svc
}

// ProvideTimingWheelService creates and starts TimingWheelService
func ProvideTimingWheelService() (*TimingWheelService, error) {
	svc, err := NewTimingWheelService()
	if err != nil {
		return nil, err
	}
	svc.Start()
	return svc, nil
}

// ProvideDeferredService creates and starts DeferredService
func ProvideDeferredService(accountRepo AccountRepository, timingWheel *TimingWheelService) *DeferredService {
	svc := NewDeferredService(accountRepo, timingWheel, 10*time.Second)
	svc.Start()
	return svc
}

// ProvideConcurrencyService creates ConcurrencyService and starts slot cleanup worker.
func ProvideConcurrencyService(cache ConcurrencyCache, accountRepo AccountRepository, cfg *config.Config) *ConcurrencyService {
	svc := NewConcurrencyService(cache)
	if err := svc.CleanupStaleProcessSlots(context.Background()); err != nil {
		logger.LegacyPrintf("service.concurrency", "Warning: startup cleanup stale process slots failed: %v", err)
	}
	if cfg != nil {
		svc.SetAccountLoadBatchCacheTTL(time.Duration(cfg.Gateway.Scheduling.LoadBatchCacheTTLMS) * time.Millisecond)
		svc.StartSlotCleanupWorker(accountRepo, cfg.Gateway.Scheduling.SlotCleanupInterval)
	}
	return svc
}

// ProvideUserMessageQueueService 创建用户消息串行队列服务并启动清理 worker
func ProvideUserMessageQueueService(cache UserMsgQueueCache, rpmCache RPMCache, cfg *config.Config) *UserMessageQueueService {
	svc := NewUserMessageQueueService(cache, rpmCache, &cfg.Gateway.UserMessageQueue)
	if cfg.Gateway.UserMessageQueue.CleanupIntervalSeconds > 0 {
		svc.StartCleanupWorker(time.Duration(cfg.Gateway.UserMessageQueue.CleanupIntervalSeconds) * time.Second)
	}
	return svc
}

// ProvideSchedulerSnapshotService creates and starts SchedulerSnapshotService.
func ProvideSchedulerSnapshotService(
	cache SchedulerCache,
	outboxRepo SchedulerOutboxRepository,
	accountRepo AccountRepository,
	groupRepo GroupRepository,
	cfg *config.Config,
) *SchedulerSnapshotService {
	svc := NewSchedulerSnapshotService(cache, outboxRepo, accountRepo, groupRepo, cfg)
	svc.Start()
	return svc
}

// ProvideRateLimitService creates RateLimitService with optional dependencies.
func ProvideRateLimitService(
	accountRepo AccountRepository,
	usageRepo UsageLogRepository,
	cfg *config.Config,
	geminiQuotaService *GeminiQuotaService,
	tempUnschedCache TempUnschedCache,
	timeoutCounterCache TimeoutCounterCache,
	openAI403CounterCache OpenAI403CounterCache,
	settingService *SettingService,
	tokenCacheInvalidator TokenCacheInvalidator,
	opsRepo OpsRepository,
	ollamaCloudUsage *OllamaCloudUsageService,
) *RateLimitService {
	svc := NewRateLimitService(accountRepo, usageRepo, cfg, geminiQuotaService, tempUnschedCache)
	if healthCache, ok := tempUnschedCache.(OpenAIAPIKeyHealthCache); ok {
		svc.SetOpenAIAPIKeyHealthCache(healthCache)
	}
	svc.SetTimeoutCounterCache(timeoutCounterCache)
	svc.SetOpenAI403CounterCache(openAI403CounterCache)
	svc.SetSettingService(settingService)
	svc.SetOpsRepository(opsRepo)
	svc.SetTokenCacheInvalidator(tokenCacheInvalidator)
	svc.SetOllamaCloudUsageProbeScheduler(ollamaCloudUsage)
	return svc
}

// ProvideAccountHealthRecoveryProbeService creates and starts the optional
// health-breaker probe-based recovery sweep. The loop runs continuously and
// re-reads settings.probe.enabled every tick, so toggling the switch in admin
// settings takes effect within one interval without a restart. When the switch is
// off the loop is alive but performs no work (RunOnce returns early).
func ProvideAccountHealthRecoveryProbeService(
	accountRepo AccountRepository,
	httpUpstream HTTPUpstream,
	cfg *config.Config,
	rateLimitService *RateLimitService,
	settingService *SettingService,
	tlsFPProfileService *TLSFingerprintProfileService,
	freshnessAlerts *FreshnessAlertService,
	monitorService *ChannelMonitorService,
	cursorExecution *CursorExecutionService,
	lockCache LeaderLockCache,
	balanceProbe *AccountBalanceProbeService,
	antigravityQuota *AntigravityQuotaFetcher,
	antigravityTokens *AntigravityTokenProvider,
	cursorEntry *CursorAutoEntryService,
) *AccountHealthRecoveryProbeService {
	svc := NewAccountHealthRecoveryProbeService(accountRecoveryProbeRepoAdapter{AccountRepository: accountRepo}, httpUpstream, cfg, rateLimitService, settingService, tlsFPProfileService)
	// D4 双向接线：探测调度器是账号侧冻结上界的唯一来源（阈值公式读它），也是陈旧评估的
	// 触发方（候选集合即当前异常候选）。
	rateLimitService.SetFreshnessBoundsProvider(svc)
	svc.SetFreshnessAlertService(freshnessAlerts)
	// E39：账号恢复成功后触发关联渠道维陈旧收敛（窄面注入，最佳努力）。
	svc.SetChannelFreshnessRefresher(monitorService)
	// A5 卡：将站内既有 cursor 探针执行部件注入到恢复探针服务，使其能驱动 Connect
	// 会话型探针（复用该服务既有的 SetFreshnessAlertService / SetChannelFreshnessRefresher
	// 可选注入形态；构造器签名保持不变，既有测试一行不改）。
	svc.SetCursorExecutionService(cursorExecution)
	// 批1：通用恢复通道依赖（Redis-only 跨副本锁 + 三条路径共用的账号锁；
	// 底层真实额度查询入口）。未注入时通道失败关闭，不会误判恢复。
	svc.SetRecoveryProbeDependencies(lockCache, balanceProbe, antigravityQuota, antigravityTokens, cursorEntry)
	svc.Start(context.Background())
	return svc
}

// ProvideFreshnessAlertService 构造状态新鲜度陈旧告警服务（D4 工作项 3）。
// 复用既有 OpsAlertEvent 载体（不新增通知链路）；账号侧读面与冻结上界经 RateLimitService
// 取得（后者由探测调度器注入），渠道档位经 ChannelMonitorService.DeriveChannelStatus 推导。
// 回写接线：恢复关闭钩子挂到唯一状态写入口，渠道评估挂到既有检测周期——两者均为只接线。
func ProvideFreshnessAlertService(
	opsService *OpsService,
	rateLimitService *RateLimitService,
	monitorService *ChannelMonitorService,
) *FreshnessAlertService {
	svc := NewFreshnessAlertService(opsService, rateLimitService, rateLimitService, monitorService)
	// 恢复关闭钩子（D4）：写入入口恢复迁移同一状态变更内关闭对应维度 firing 告警。旧链
	// （FreshnessAlertService 的恢复关闭方法）已归零——此处注入适配闭包，用既有导出 helper
	// 组 dims，直接调用 OpsService 不受监控开关门禁约束的恢复关闭窄面
	// ResolveFreshnessAlertOnRecovery（监控关闭时恢复事务不因功能开关回滚，方案 v20:235）。
	rateLimitService.SetFreshnessAlertResolver(func(ctx context.Context, accountID int64, scope string, accountLevel bool) error {
		if accountLevel {
			return opsService.ResolveFreshnessAlertOnRecovery(ctx, FreshnessAccountLevelDims(accountID))
		}
		return opsService.ResolveFreshnessAlertOnRecovery(ctx, FreshnessAccountModelDims(accountID, scope))
	})
	monitorService.SetFreshnessAlertService(svc)
	return svc
}

// ProvideOpsMetricsCollector creates and starts OpsMetricsCollector.
func ProvideOpsMetricsCollector(
	opsRepo OpsRepository,
	settingRepo SettingRepository,
	accountRepo AccountRepository,
	concurrencyService *ConcurrencyService,
	db *sql.DB,
	redisClient *redis.Client,
	cfg *config.Config,
) *OpsMetricsCollector {
	collector := NewOpsMetricsCollector(opsRepo, settingRepo, accountRepo, concurrencyService, db, redisClient, cfg)
	collector.Start()
	return collector
}

// ProvideOpsAggregationService creates and starts OpsAggregationService (hourly/daily pre-aggregation).
func ProvideOpsAggregationService(
	opsRepo OpsRepository,
	settingRepo SettingRepository,
	db *sql.DB,
	redisClient *redis.Client,
	cfg *config.Config,
) *OpsAggregationService {
	svc := NewOpsAggregationService(opsRepo, settingRepo, db, redisClient, cfg)
	svc.Start()
	return svc
}

// ProvideOpsAlertEvaluatorService creates and starts OpsAlertEvaluatorService.
func ProvideOpsAlertEvaluatorService(
	opsService *OpsService,
	opsRepo OpsRepository,
	emailService *EmailService,
	redisClient *redis.Client,
	cfg *config.Config,
	proxyRepo ProxyRepository,
) *OpsAlertEvaluatorService {
	svc := NewOpsAlertEvaluatorService(opsService, opsRepo, emailService, redisClient, cfg, proxyRepo)
	svc.Start()
	return svc
}

// ProvideOpsCleanupService creates and starts OpsCleanupService (cron scheduled).
// channelMonitorSvc 让维护任务（聚合 + 历史/聚合软删）跟随 ops 清理 cron 一起跑，
// 共享 leader lock + heartbeat。
// settingRepo 让 cleanup service 自己读 ops_advanced_settings.data_retention 覆盖 cfg；
// opsService 用来反向注入 cleanup hook，以便 UI 改清理设置时能 Reload cron。
func ProvideOpsCleanupService(
	opsRepo OpsRepository,
	db *sql.DB,
	redisClient *redis.Client,
	cfg *config.Config,
	channelMonitorSvc *ChannelMonitorService,
	settingRepo SettingRepository,
	opsService *OpsService,
) *OpsCleanupService {
	svc := NewOpsCleanupService(opsRepo, db, redisClient, cfg, channelMonitorSvc, settingRepo)
	svc.Start()
	if opsService != nil {
		opsService.SetCleanupReloader(svc)
	}
	return svc
}

func ProvideOpsSystemLogSink(opsRepo OpsRepository) *OpsSystemLogSink {
	sink := NewOpsSystemLogSink(opsRepo)
	sink.Start()
	logger.SetSink(sink)
	return sink
}

// ProvideAuditLogService 创建操作审计日志服务并启动异步写入与保留期清理协程。
// 停止逻辑挂在 cmd/server 的 provideCleanup。
func ProvideAuditLogService(repo AuditLogRepository, settingService *SettingService) *AuditLogService {
	svc := NewAuditLogService(repo, settingService)
	svc.Start()
	return svc
}

// ProvideQuotaKeySweeper 构造并启动过期激活码清扫器（方案 §3.1 / §4.3，C7）。
// 周期将 expires_at < now 的激活码标 expired；只改 status 维度、不触碰 accounts、
// 不做拉号/删除/补池。opsRepo 用于写 job 心跳（照 ops_cleanup 同型），
// entClient 用于开启每轮事务（UpdateStatusFields 需要 *ent.Tx）。
func ProvideQuotaKeySweeper(repo QuotaKeyRepository, opsRepo OpsRepository, entClient *dbent.Client) *QuotaKeySweeper {
	svc := NewQuotaKeySweeper(repo, opsRepo, entClient)
	svc.Start()
	return svc
}

// ProvideQuotaKeyReconciler 构造并启动周期 reconciler（补池持久源，方案 §13）。
// 每轮枚举允许模型 M → 比对水位 → 低于阈值按差额调 PullAccountsForModel 补池：
// 复用 QuotaKeyService 的拉号状态机（advisory 互斥域 + ≤15 停限 + §13.3 分组挂载），
// reconciler 不新造计数查询 / 不新造锁 / 不并行拉号。
func ProvideQuotaKeyReconciler(repo QuotaKeyRepository, puller *QuotaKeyService, autoEntry *CursorAutoEntryService, opsRepo OpsRepository, gateway *GatewayService, channel *ChannelService, resolver *CompositeRouteResolver) *QuotaKeyReconciler {
	svc := NewQuotaKeyReconciler(repo, puller, opsRepo)
	// C12-v2：在既有装配点一行注入反向引用，使软删提交后（DeleteWithAccounts）能唤醒
	// reconciler 重判水位。不新造机制、不并行拉号。
	puller.SetReconciler(svc)
	// §25.19 第2项：注入来源额度观测窄面（须在 Start() 之前，否则首轮恒跳过余额刷新）。
	svc.SetUsageObserver(autoEntry)
	// D9：注入码级停调窄面——激活码额度见底时把名下账号一起停到最近的码级恢复点。
	// 复用已装配的 puller（*QuotaKeyService 持有 ent client），不新增装配入参。
	svc.SetAccountStopSink(puller)
	// D4/D5：补池口径切到"拉号额度驱动"（用户裁定 2026-11-06："有拉取额度就拉，
	// 不要考虑那么多"）。旧口径"池级总量 < 10 才拉"的总量用 accounts.schedulable 算，
	// 额度耗尽/被上游挡住的号在表里依然 schedulable，于是池子永远达标、永远不补号
	// （2026-11-06 08:25—11:20 生产实测：三小时零拉号，码 10/11 手里 0 个号也不补）。
	svc.SetPullByBudget(true)
	// F1：注入生产用模型水位提供方（C11 接入点），使 reconciler 枚举模型→比对水位→
	// 按差额触发 PullAccountsForModel 补池。ent client 直接取拉号服务已装配的实例，
	// 不新增装配入参、不新造机制；但为接入来源额度观测（§25.19 第2项），本函数已新增
	// autoEntry 入参，需重新 go generate 生成 wire_gen。
	if puller != nil && puller.client != nil {
		// F1（裁定 1）：注入配置源，使 ListAllowedModels 的交集左操作数取"配置勾选模型"。
		w := NewQuotaKeyModelWater(puller.client, puller.autoEntry)
		// §18.4 W：注入真实路由/渠道/网关依赖，使水位走真实门（路由/端点/渠道/账号额度），
		// 而非退化为粗交集口径。三依赖由 wire 统一装配，禁止可选依赖导致静默跳过路由。
		// 经类型断言调用具体实现的 setter（不污染窄面接口，避免破坏既有测试替身）。
		if mw, ok := w.(*quotaKeyModelWater); ok {
			mw.SetRoutingDependencies(gateway, channel, resolver)
			// KC-26：注入上游分派器，使 ListCandidateKeys 能按激活码的 upstream_key
			// 取每码目标账号数（shareai=5 / kn-cy=1），未知上游失败关闭。
			mw.upstream = puller.upstream
		}
		svc.SetModelWaterProvider(w)
	}
	svc.Start()
	return svc
}

// ProvideCursorAccountRetentionService 创建 Cursor 账号/流水定期清理服务并启动周期清理协程（C10）。
// 停止逻辑挂在 cmd/server 的 provideCleanup（同 AuditLogService 装配模式）。
func ProvideCursorAccountRetentionService(usageCleanupRepo UsageCleanupRepository, db *sql.DB, settingService *SettingService, opsRepo OpsRepository) *CursorAccountRetentionService {
	svc := NewCursorAccountRetentionService(usageCleanupRepo, db, settingService, opsRepo)
	svc.Start()
	return svc
}

func buildIdempotencyConfig(cfg *config.Config) IdempotencyConfig {
	idempotencyCfg := DefaultIdempotencyConfig()
	if cfg != nil {
		if cfg.Idempotency.DefaultTTLSeconds > 0 {
			idempotencyCfg.DefaultTTL = time.Duration(cfg.Idempotency.DefaultTTLSeconds) * time.Second
		}
		if cfg.Idempotency.SystemOperationTTLSeconds > 0 {
			idempotencyCfg.SystemOperationTTL = time.Duration(cfg.Idempotency.SystemOperationTTLSeconds) * time.Second
		}
		if cfg.Idempotency.ProcessingTimeoutSeconds > 0 {
			idempotencyCfg.ProcessingTimeout = time.Duration(cfg.Idempotency.ProcessingTimeoutSeconds) * time.Second
		}
		if cfg.Idempotency.FailedRetryBackoffSeconds > 0 {
			idempotencyCfg.FailedRetryBackoff = time.Duration(cfg.Idempotency.FailedRetryBackoffSeconds) * time.Second
		}
		if cfg.Idempotency.MaxStoredResponseLen > 0 {
			idempotencyCfg.MaxStoredResponseLen = cfg.Idempotency.MaxStoredResponseLen
		}
		idempotencyCfg.ObserveOnly = cfg.Idempotency.ObserveOnly
	}
	return idempotencyCfg
}

func ProvideIdempotencyCoordinator(repo IdempotencyRepository, cfg *config.Config) *IdempotencyCoordinator {
	coordinator := NewIdempotencyCoordinator(repo, buildIdempotencyConfig(cfg))
	SetDefaultIdempotencyCoordinator(coordinator)
	return coordinator
}

func ProvideSystemOperationLockService(repo IdempotencyRepository, cfg *config.Config) *SystemOperationLockService {
	return NewSystemOperationLockService(repo, buildIdempotencyConfig(cfg))
}

func ProvideIdempotencyCleanupService(repo IdempotencyRepository, cfg *config.Config) *IdempotencyCleanupService {
	svc := NewIdempotencyCleanupService(repo, cfg)
	svc.Start()
	return svc
}

// ProvideGeminiCachedContentService creates GeminiCachedContentService and starts its mutation recovery loop.
func ProvideGeminiCachedContentService(repo GeminiCachedContentRepository, compat *GeminiMessagesCompatService, cfg *config.Config) *GeminiCachedContentService {
	svc := NewGeminiCachedContentService(repo, compat, cfg)
	svc.Start()
	return svc
}

// ProvideScheduledTestService creates ScheduledTestService.
func ProvideScheduledTestService(
	planRepo ScheduledTestPlanRepository,
	resultRepo ScheduledTestResultRepository,
) *ScheduledTestService {
	return NewScheduledTestService(planRepo, resultRepo)
}

// ProvideScheduledTestRunnerService creates and starts ScheduledTestRunnerService.
func ProvideScheduledTestRunnerService(
	planRepo ScheduledTestPlanRepository,
	scheduledSvc *ScheduledTestService,
	accountTestSvc *AccountTestService,
	rateLimitSvc *RateLimitService,
	cfg *config.Config,
) *ScheduledTestRunnerService {
	svc := NewScheduledTestRunnerService(planRepo, scheduledSvc, accountTestSvc, rateLimitSvc, cfg)
	svc.Start()
	return svc
}

// ProvideOpsScheduledReportService creates and starts OpsScheduledReportService.
func ProvideOpsScheduledReportService(
	opsService *OpsService,
	userService *UserService,
	emailService *EmailService,
	redisClient *redis.Client,
	cfg *config.Config,
) *OpsScheduledReportService {
	svc := NewOpsScheduledReportService(opsService, userService, emailService, redisClient, cfg)
	svc.Start()
	return svc
}

// ProvideAPIKeyAuthCacheInvalidator 提供 API Key 认证缓存失效能力
func ProvideAPIKeyAuthCacheInvalidator(apiKeyService *APIKeyService) APIKeyAuthCacheInvalidator {
	// Start Pub/Sub subscriber for L1 cache invalidation across instances
	apiKeyService.StartAuthCacheInvalidationSubscriber(context.Background())
	return apiKeyService
}

// ProvideImageStorageSettingService 构造异步生图对象存储的后台设置服务。
//
// config.yaml 里的 image_storage 作为回落：后台从未保存过设置时沿用它，
// 使升级前已通过配置文件开启该功能的部署不被打断。
func ProvideImageStorageSettingService(
	settingRepo SettingRepository,
	encryptor SecretEncryptor,
	backup *BackupService,
	factory ImageStorageFactory,
	cfg *config.Config,
) *ImageStorageSettingService {
	if cfg.ImageStorage.Enabled && !cfg.ImageStorage.Active() {
		// 列出具体缺失的键。若这些键其实已在环境变量里设过，说明它们没被读进来，
		// 请确认 setDefaults 中已为其注册默认值（见 config.setEnvReachableDefaults）。
		logger.L().Warn("image_storage.enabled is true in config but object storage is not fully configured; configure it in the admin UI or complete the config file",
			zap.Strings("missing_keys", cfg.ImageStorage.MissingCredentialKeys()))
	}
	settings := NewImageStorageSettingService(settingRepo, encryptor, backup, factory, cfg.ImageStorage)
	// 公告图片配置守卫（R4-2）：经 setter 注入 BackupService，复用 SetLeaderLock 模式。
	backup.SetS3ChangeGuard(settings.GuardBackupS3Change, settings.InvalidateResolverCache)
	return settings
}

// ProvideImageTaskService 构造异步图片任务服务。
//
// 对象存储是异步图片任务的启用前提：仅当开关打开且凭证齐全时功能才可用，否则整体禁用
// （handler 返回 404，不创建任务、不写 Redis），从而避免大 base64 结果撑爆 Redis。
// 启用状态由 settings 服务在运行时解析，因此后台改开关后无需重启即可生效。
func ProvideImageTaskService(store ImageTaskStore, settings *ImageStorageSettingService) *ImageTaskService {
	return NewImageTaskServiceWithResolver(store, settings.Resolver(), defaultImageTaskTTL, defaultImageTaskExecutionTimeout)
}

// ProvideAnnouncementService 构造公告服务，注入公告图片存储临界区（方案 3.2(b)）。
// 生产注入 settings.WithAnnouncementStorage 方法值；上传/删除全程持同一把互斥锁。
func ProvideAnnouncementService(
	announcementRepo AnnouncementRepository,
	readRepo AnnouncementReadRepository,
	userRepo UserRepository,
	userSubRepo UserSubscriptionRepository,
	settings *ImageStorageSettingService,
) *AnnouncementService {
	return NewAnnouncementService(announcementRepo, readRepo, userRepo, userSubRepo, settings.WithAnnouncementStorage)
}

// ProvideBackupService creates and starts BackupService
func ProvideBackupService(
	settingRepo SettingRepository,
	cfg *config.Config,
	encryptor SecretEncryptor,
	storeFactory BackupObjectStoreFactory,
	dumper DBDumper,
	lockCache LeaderLockCache,
	db *sql.DB,
) *BackupService {
	svc := NewBackupService(settingRepo, cfg, encryptor, storeFactory, dumper)
	svc.SetLeaderLock(lockCache, db)
	svc.Start()
	return svc
}

// ProvideOpsService constructs OpsService and wires the SettingService-backed quota
// auto-pause cache sink. Mirrors the SetCleanupReloader pattern: OpsService doesn't
// hold a *SettingService reference, but wire injects a tiny callback so writes to
// ops_advanced_settings immediately propagate into the scheduler hot-path cache.
func ProvideOpsService(
	opsRepo OpsRepository,
	settingRepo SettingRepository,
	cfg *config.Config,
	accountRepo AccountRepository,
	userRepo UserRepository,
	concurrencyService *ConcurrencyService,
	gatewayService *GatewayService,
	openAIGatewayService *OpenAIGatewayService,
	geminiCompatService *GeminiMessagesCompatService,
	antigravityGatewayService *AntigravityGatewayService,
	systemLogSink *OpsSystemLogSink,
	settingService *SettingService,
	authCacheInvalidationWorker *AuthCacheInvalidationWorker,
	apiKeyService *APIKeyService,
) *OpsService {
	svc := NewOpsService(
		opsRepo,
		settingRepo,
		cfg,
		accountRepo,
		userRepo,
		concurrencyService,
		gatewayService,
		openAIGatewayService,
		geminiCompatService,
		antigravityGatewayService,
		systemLogSink,
	)
	if settingService != nil {
		svc.SetOpenAIQuotaAutoPauseSettingsSink(settingService.SetOpenAIQuotaAutoPauseSettings)
		// Optional warm-up so the first scheduled request after process start observes
		// a populated cache rather than zero defaults. Best-effort, sync-bounded.
		settingService.WarmOpenAIQuotaAutoPauseSettings(context.Background())
	}
	svc.authCacheInvalidationWorker = authCacheInvalidationWorker
	svc.apiKeyService = apiKeyService
	svc.StartRuntimeSettingsRefresh(context.Background())
	return svc
}

// ProvideOpsIngressRejectAggregator starts the bounded security aggregation
// runtime and attaches it to OpsService, which is the middleware recorder.
func ProvideOpsIngressRejectAggregator(opsRepo OpsRepository, opsService *OpsService) *OpsIngressRejectAggregator {
	repo, ok := opsRepo.(OpsIngressRejectRepository)
	if !ok {
		return nil
	}
	aggregator := NewOpsIngressRejectAggregator(repo)
	aggregator.Start()
	opsService.SetIngressRejectAggregator(aggregator)
	return aggregator
}

// ProvideSettingService wires SettingService with group reader and proxy repo.
func ProvideSettingService(settingRepo SettingRepository, groupRepo GroupRepository, proxyRepo ProxyRepository, cfg *config.Config) (*SettingService, error) {
	svc := NewSettingService(settingRepo, cfg)
	svc.SetDefaultSubscriptionGroupReader(groupRepo)
	svc.SetProxyRepository(proxyRepo)
	if err := svc.LoadForwardedClientIPSettings(context.Background()); err != nil {
		logger.LegacyPrintf("service.setting", "Warning: load forwarded client IP settings failed: %v", err)
	}
	if err := svc.MigrateOpenAIAllowClaudeCodeCodexPluginSetting(context.Background()); err != nil {
		logger.LegacyPrintf("service.setting", "Warning: migrate openai allow Claude Code Codex plugin setting failed: %v", err)
	}
	if err := svc.MigrateCodexBodyFingerprintToSignals(context.Background()); err != nil {
		logger.LegacyPrintf("service.setting", "Warning: migrate codex body fingerprint to signals failed: %v", err)
	}
	if err := svc.MigrateGrokDefaultTextModel(context.Background()); err != nil {
		logger.LegacyPrintf("service.setting", "Warning: migrate Grok default text model failed: %v", err)
	}
	if err := svc.MigrateOpenAIAPIKeyHealthBreakerProbeEnabled(context.Background()); err != nil {
		return nil, fmt.Errorf("provide setting service: %w", err)
	}
	antigravity.SetUserAgentVersionResolver(svc.GetAntigravityUserAgentVersion)
	// enforceCodexIdentityHeaders 是所有 Codex 出站路径共用的纯函数收口点，拿不到 ctx，
	// 故注入无参解析器；解析器内部自带 60s TTL 缓存，热路径不触库。
	SetCodexCanonicalUserAgentResolver(func() string {
		return svc.GetOpenAICodexCanonicalUserAgent(context.Background())
	})
	// Claude CLI 伪装版本号同理：运行期解析（面板手动值 → 后台同步值 → 内置基线），
	// 解析器内部自带 60s TTL 缓存，热路径不触库。
	claude.SetCLIVersionResolver(func() string {
		return svc.GetClaudeCodeClientVersion(context.Background())
	})
	return svc, nil
}

// ProvideBillingCacheService wires BillingCacheService with its RPM dependencies.
func ProvideBillingCacheService(
	cache BillingCache,
	userRepo UserRepository,
	subRepo UserSubscriptionRepository,
	apiKeyRepo APIKeyRepository,
	rpmCache UserRPMCache,
	rateRepo UserGroupRateRepository,
	cfg *config.Config,
	userPlatformQuotaRepo UserPlatformQuotaRepository,
) *BillingCacheService {
	return NewBillingCacheService(cache, userRepo, subRepo, apiKeyRepo, rpmCache, rateRepo, cfg, userPlatformQuotaRepo)
}

// ProvideAPIKeyService wires APIKeyService and connects rate-limit cache invalidation.
func ProvideAPIKeyService(
	apiKeyRepo APIKeyRepository,
	userRepo UserRepository,
	groupRepo GroupRepository,
	userSubRepo UserSubscriptionRepository,
	userGroupRateRepo UserGroupRateRepository,
	cache APIKeyCache,
	cfg *config.Config,
	billingCacheService *BillingCacheService,
	concurrencyService *ConcurrencyService,
) *APIKeyService {
	svc := NewAPIKeyService(apiKeyRepo, userRepo, groupRepo, userSubRepo, userGroupRateRepo, cache, cfg)
	svc.SetRateLimitCacheInvalidator(billingCacheService)
	svc.SetConcurrencyService(concurrencyService)
	return svc
}

// ProvideXianyuWorkerService 创建闲鱼 Worker 控制面服务。
func ProvideXianyuWorkerService(
	control XianyuControlRepository,
	encryptor SecretEncryptor,
) *XianyuWorkerService {
	return NewXianyuWorkerService(control, encryptor)
}

// ProvideXianyuAlertService 创建闲鱼告警服务。
func ProvideXianyuAlertService(
	control *XianyuControlService,
	settingStore XianyuSettingStore,
	notify *NotificationEmailService,
) *XianyuAlertService {
	return NewXianyuAlertService(control, settingStore, notify)
}

// ProvideXianyuSyncService 创建闲鱼后台同步服务（健康检查 + 商品同步 + 自动绑定 + 告警巡检）。
func ProvideXianyuSyncService(
	control *XianyuControlService,
	worker *XianyuWorkerService,
	alert *XianyuAlertService,
	db *sql.DB,
	setting XianyuDeliverySettingReader,
) *XianyuSyncService {
	svc := NewXianyuSyncService(control, worker, alert, db, setting)
	svc.Start()
	return svc
}

var xianyuSyncService *XianyuSyncService

// ProvideXianyuReconcileService 创建闲鱼发货对账任务（启动即建水位线基线，历史豁免）。
func ProvideXianyuReconcileService(
	control *XianyuControlService,
	worker *XianyuWorkerService,
	state XianyuDeliveryStateUpdater,
	claimRepo XianyuDeliveryRepository,
	workerDelivery XianyuWorkerDeliveryRepository,
	poolLookup XianyuControlRepository,
	redeemRepo RedeemCodeRepository,
	settingStore XianyuSettingStore,
	alert *XianyuAlertService,
) *XianyuReconcileService {
	svc := NewXianyuReconcileService(control, worker, state, claimRepo, workerDelivery, poolLookup, redeemRepo, settingStore, alert)
	svc.Start()
	return svc
}

// ProvideXianyuSettingStore adapts the broader setting repository to the
// xianyu control plane's read/write contract.
func ProvideXianyuSettingStore(repo SettingRepository) XianyuSettingStore {
	return repo
}

// provideServerBaseURL 构造"本系统服务器对内地址"字符串，供 promo intel 等内部调用自身 API。
func ProvideServerBaseURL(cfg *config.Config) string {
	return "http://localhost:" + strconv.Itoa(cfg.Server.Port)
}

// ProvideXianyuExposureService 创建闲鱼曝光助手服务（cron 定时分析 + 企业微信推送）。
// 仓库实现由 wire 从 repository 包注入（接口类型在 service 包定义）。
func ProvideXianyuExposureService(
	control *XianyuControlService,
	worker *XianyuWorkerService,
	factsRepo XianyuExposureFactsStore,
	orderCounter XianyuExposureOrderCounter,
	redisClient *redis.Client,
) *XianyuExposureService {
	svc := NewXianyuExposureService(
		factsRepo,
		orderCounter,
		control, // XianyuExposureSettingsReader via GetSettings
		worker,  // XianyuExposureWorkerClient via SearchKeyword/GetItemDetail
		control, // XianyuExposureProductLister via ListProducts
		redisClient,
	)
	svc.Start()
	return svc
}

// ProvideSystemUserReader 将 UserRepository 暴露为 SystemUserReader（启动校验用）。
func ProvideSystemUserReader(repo UserRepository) SystemUserReader {
	return repo
}

// ProvideXianyuDeliveryService 创建闲鱼发货服务，并执行启动校验。
func ProvideXianyuDeliveryService(
	repo XianyuDeliveryRepository,
	control XianyuControlRepository,
	stateUpdater XianyuDeliveryStateUpdater,
	workerDelivery XianyuWorkerDeliveryRepository,
	refunds XianyuRefundEventRepository,
	clawback XianyuRedeemClawback,
	cfg *config.Config,
	setting XianyuDeliverySettingReader,
	workerSvc *XianyuWorkerService,
	users SystemUserReader,
) (*XianyuDeliveryService, error) {
	svc := NewXianyuDeliveryService(repo, control, stateUpdater, workerDelivery, refunds, clawback, cfg, setting, workerSvc)
	if err := svc.ValidateStartup(context.Background(), users); err != nil {
		return nil, err
	}
	return svc, nil
}

// ProvideXianyuControlService 创建闲鱼控制面服务，并执行旧 item_pools 一次性迁移。
func ProvideXianyuControlService(
	control XianyuControlRepository,
	claimRepo XianyuDeliveryRepository,
	stateRepo XianyuDeliveryStateUpdater,
	listRepo XianyuDeliveryListRepository,
	encryptor SecretEncryptor,
	delivery *XianyuDeliveryService,
	worker *XianyuWorkerService,
	setting XianyuDeliverySettingReader,
	settingStore XianyuSettingStore,
	db *sql.DB,
) (*XianyuControlService, error) {
	migration := NewXianyuLegacyMigration(db, control, encryptor)
	if err := migration.Migrate(context.Background(), config.LoadXianyuLegacyItemPools()); err != nil {
		// 迁移失败时启动失败关闭，不进入半迁移状态。
		return nil, fmt.Errorf("xianyu legacy item_pools migration: %w", err)
	}
	controlService := NewXianyuControlService(control, claimRepo, stateRepo, listRepo, encryptor, delivery, worker, setting, settingStore, nil)
	xianyuSyncService = NewXianyuSyncService(controlService, worker, nil, db, setting)
	controlService.sync = xianyuSyncService
	return controlService, nil
}

// ProvideCodeBuddyDirectOrigin 把 gateway.codebuddy.direct_origin 配置投影为 map，
// 供 NewCodeBuddyOAuthService 注入。独立 provider 让 wire 能为该 map 类型解析依赖：
// 若 NewCodeBuddyOAuthService 的该参数被漏传/缺 provider，wire 重生成会**显式报错**
// 而非静默丢弃（消除 OAuth 侧直连包装悄悄失效的陷阱）。
func ProvideCodeBuddyDirectOrigin(cfg *config.Config) map[string]config.CodeBuddyDirectOriginConfig {
	return cfg.Gateway.CodeBuddy.DirectOrigin
}

// ProviderSet is the Wire provider set for all services
var ProviderSet = wire.NewSet(
	// Core services
	ProvideWebPlatformAutoLoginService,
	ProvideAuthService,
	NewPasskeyService,
	NewUserService,
	ProvideAPIKeyService,
	ProvideAPIKeyAuthCacheInvalidator,
	ProvideAuthCacheInvalidationWorker,
	NewGroupService,
	ProvideCustomModelPricingService,
	NewPricingAdminService,
	NewCompositeRouteResolver,
	NewAccountService,
	NewProxyService,
	NewRedeemService,
	ProvideXianyuWorkerService,
	ProvideXianyuDeliveryService,
	ProvideXianyuControlService,
	ProvideXianyuAlertService,
	ProvideXianyuSyncService,
	ProvideXianyuReconcileService,
	ProvideXianyuExposureService,
	ProvideServerBaseURL,
	ProvideAccountHealthRecoveryProbeService,
	ProvideXianyuSettingStore,
	ProvideSystemUserReader,
	wire.Bind(new(XianyuDeliverySettingReader), new(*SettingService)),
	wire.Bind(new(XianyuRedeemClawback), new(*RedeemService)),
	NewPromoService,
	NewUsageService,
	NewDashboardService,
	ProvidePricingService,
	NewBillingService,
	ProvideBillingCacheService,
	ProvideAnnouncementService,
	NewAdminService,
	NewGatewayService,
	ProvideOpenAIGatewayService,
	ProvideCursorExecutionService,
	ProvideCursorAutoEntryService,
	ProvideQuotaKeyEncryptor,
	ProvideQuotaKeyService,
	// 设备解析器就是唯一的 QuotaKeyService（与取号/出站同源三分支，§25.14-A）。
	wire.Bind(new(CursorDeviceIDResolver), new(*QuotaKeyService)),
	ProvideImageStorageSettingService,
	ProvideImageTaskService,
	ProvideBatchImageModelPricingResolver,
	NewBatchImagePublicService,
	NewBatchImageDownloadService,
	ProvideBatchImageCleanupService,
	ProvideBatchImageWorkerRuntime,
	wire.Bind(new(AccountRuntimeBlocker), new(*OpenAIGatewayService)),
	NewOAuthService,
	ProvideClaudeResetCreditService,
	ProvideOpenAIOAuthService,
	ProvideGrokOAuthService,
	wire.Bind(new(GrokOAuthTokenService), new(*GrokOAuthService)),
	NewGeminiOAuthService,
	ProvideGeminiCachedContentService,
	NewGeminiQuotaService,
	NewCompositeTokenCacheInvalidator,
	wire.Bind(new(TokenCacheInvalidator), new(*CompositeTokenCacheInvalidator)),
	NewAntigravityOAuthService,
	NewCodeBuddyOAuthService,
	ProvideCodeBuddyDirectOrigin,
	ProvideOAuthRefreshAPI,
	ProvideGeminiTokenProvider,
	NewGeminiMessagesCompatService,
	ProvideAntigravityTokenProvider,
	ProvideGrokTokenProvider,
	ProvideOpenAITokenProvider,
	ProvideOpenAIQuotaService,
	ProvideOpenAIQuotaAutoResetService,
	ProvideGrokQuotaService,
	ProvideCNProviderQuotaService,
	ProvideCNProviderBalanceService,
	ProvideCNQuotaLifecycleService,
	ProvideWebConsoleQuotaService,
	ProvideWebConsoleAuthService,
	ProvideWebConsoleRemoteLoginService,
	ProvideCNProviderBalanceCheckService,
	ProvideCodeBuddyQuotaService,
	ProvideCodeBuddyQuotaCheckService,
	ProvideAccountBalanceProbeCheckService,
	ProvideClaudeTokenProvider, NewAntigravityGatewayService,
	ProvideRateLimitService,
	ProvideAccountUsageService,
	ProvideAccountTestService,
	ProvideAccountBalanceProbeService,
	ProvideUpstreamBillingProbeService,
	ProvideOllamaCloudUsageService,
	ProvideOpenCodeGoUsageService,
	ProvideSettingService,
	NewDataManagementService,
	ProvideBackupService,
	ProvideOpsSystemLogSink,
	ProvideOpsService,
	ProvideOpsIngressRejectAggregator,
	ProvideAuditLogService,
	ProvideQuotaKeySweeper,
	ProvideQuotaKeyReconciler,
	ProvideCursorAccountRetentionService,
	ProvideOpsMetricsCollector,
	ProvideOpsAggregationService,
	ProvideOpsAlertEvaluatorService,
	ProvideOpsCleanupService,
	ProvideOpsScheduledReportService,
	NewEmailService,
	NewNotificationEmailService,
	ProvideEmailQueueService,
	NewTurnstileService,
	NewTencentCaptchaService,
	NewAliyunCaptchaService,
	NewSubscriptionService,
	wire.Bind(new(DefaultSubscriptionAssigner), new(*SubscriptionService)),
	ProvideConcurrencyService,
	ProvideUserMessageQueueService,
	NewUsageRecordWorkerPool,
	ProvideSchedulerSnapshotService,
	NewIdentityService,
	NewCRSSyncService,
	ProvideUpdateService,
	ProvideTokenRefreshService,
	wire.Bind(new(GrokOAuthReconciler), new(*TokenRefreshService)),
	ProvideAccountExpiryService,
	ProvideOpenAICodexVersionSyncService,
	ProvideClaudeCodeVersionSyncService,
	ProvideProxyExpiryService,
	ProvideSubscriptionExpiryService,
	ProvideWelfareBalanceExpiryService,
	ProvideTimingWheelService,
	// 派发单 CR-D 缺项 1：usageRiskRetentionCleaner 为包内私有接口，不再直接登记；
	// 由 cmd/server 的唯一 wrapper（provideDashboardAggregationService）调用本 provider。
	ProvideUsageCleanupService,
	ProvideDeferredService,
	NewAntigravityQuotaFetcher,
	NewMuseQuotaFetcher,
	NewGrokQuotaFetcher,
	NewUserAttributeService,
	NewUsageCache,
	NewTotpService,
	NewErrorPassthroughService,
	NewTLSFingerprintProfileService,
	ProvidePluginManager,
	NewDigestSessionStore,
	ProvideIdempotencyCoordinator,
	ProvideSystemOperationLockService,
	ProvideIdempotencyCleanupService,
	ProvideScheduledTestService,
	ProvideScheduledTestRunnerService,
	NewGroupCapacityService,
	NewChannelService,
	wire.Bind(new(ChannelCacheInvalidator), new(*ChannelService)),
	NewModelPricingResolver,
	NewModelPlazaService,
	NewContentModerationService,
	NewAffiliateService,
	ProvidePaymentConfigService,
	ProvidePaymentService,
	ProvidePaymentOrderExpiryService,
	ProvideBalanceNotifyService,
	ProvideChannelMonitorService,
	// 派发单 CR-D 缺项 2：把现有 *ChannelMonitorService 绑定到 E39 渠道维陈旧收敛窄面，
	// 复用同一 monitor 实例（不另构造 monitor）。
	wire.Bind(new(ChannelFreshnessRefresher), new(*ChannelMonitorService)),
	// 派发单 CR-D 缺项 3：登记已存在的 *FreshnessAlertService provider（D4 工作项 3），
	// 依赖（opsService / rateLimitService / monitorService）全部取自现有实例，不复制实现。
	ProvideFreshnessAlertService,
	ProvideChannelMonitorRunner,
	NewChannelMonitorQuotaFetcher,
	ProvideChannelMonitorV2Service,
	ProvideChannelMonitorV2Aggregator,
	ProvideChannelMonitorProbeWorker,
	NewChannelMonitorRequestTemplateService,
	ProvideUserPlatformQuotaUsageFlusher,
	ProvidePromoIntelService,

	// 视觉能力检测 / 分流配置（docs-local/capability-routing-plan.md §3.5/§3.7；派发单 F3 接线）
	NewAccountModelCapabilityService,
	ProvideVisionDetectService,
	NewVisionRoutingService,
	NewGroupModelCatalogReader,
)

// ProvideVisionDetectService 构造检测服务并接上平台侧 usage 落库（终审 P2-7：
// 检测流量记 usage_logs 不经 wire setter，须以 provider 表达，避免 wire_gen
// 再生成时丢失 SetUsageLogRepository 调用）。
func ProvideVisionDetectService(
	accountRepo AccountRepository,
	capability *AccountModelCapabilityService,
	usageLogRepo UsageLogRepository,
) *VisionDetectService {
	svc := NewVisionDetectService(accountRepo, capability)
	svc.SetUsageLogRepository(usageLogRepo)
	return svc
}

// ProvideUserPlatformQuotaUsageFlusher 创建并启动 UserPlatformQuotaUsageFlusher。
func ProvideUserPlatformQuotaUsageFlusher(cfg *config.Config, cache BillingCache, quotaRepo UserPlatformQuotaRepository, tw *TimingWheelService) *UserPlatformQuotaUsageFlusher {
	svc := NewUserPlatformQuotaUsageFlusher(cfg, cache, quotaRepo, tw)
	svc.Start()
	return svc
}

// PromoIntelAPIKeySource 是 promo intel self 模式需要的 API Key 读取面
// （由 APIKeyRepository 的实体仓储实现）。
type PromoIntelAPIKeySource interface {
	ListAdminAPIKeys(ctx context.Context) ([]AdminAPIKeyRef, error)
	GetAPIKeyByID(ctx context.Context, id int64) (string, error)
}

// ProvidePromoIntelService 构造并启动优惠情报轮询循环（leader lock 防多实例重复）。
// self 模式经 apiKeyLister 读取管理员 API Key 明文、经 serverBaseURL 走本系统中转网关。
func ProvidePromoIntelService(
	repo PromoIntelRepository,
	settings SettingRepository,
	cfg *config.Config,
	lockCache LeaderLockCache,
	db *sql.DB,
	apiKeyRepo APIKeyRepository,
	serverBaseURL string,
) *PromoIntelService {
	var promoCfg *config.PromoIntelConfig
	if cfg != nil {
		promoCfg = &cfg.PromoIntel
	}
	var apiKeyLister APIKeyLister
	if l, ok := apiKeyRepo.(APIKeyLister); ok {
		apiKeyLister = l
	}
	svc := NewPromoIntelService(repo, settings, promoCfg, apiKeyLister, serverBaseURL)
	svc.SetLeaderLock(lockCache, db)
	svc.Start()
	return svc
}

// ProvidePaymentConfigService wraps NewPaymentConfigService to accept the named
// payment.EncryptionKey type instead of raw []byte, avoiding Wire ambiguity.
func ProvidePaymentConfigService(entClient *dbent.Client, settingRepo SettingRepository, key payment.EncryptionKey) *PaymentConfigService {
	return NewPaymentConfigService(entClient, settingRepo, []byte(key))
}

// ProvideBalanceNotifyService creates BalanceNotifyService
func ProvideBalanceNotifyService(emailService *EmailService, settingRepo SettingRepository, accountRepo AccountRepository, notificationEmailService *NotificationEmailService) *BalanceNotifyService {
	svc := NewBalanceNotifyService(emailService, settingRepo, accountRepo)
	svc.SetNotificationEmailService(notificationEmailService)
	return svc
}

// ProvidePaymentService creates PaymentService and attaches notification email delivery.
func ProvidePaymentService(entClient *dbent.Client, registry *payment.Registry, loadBalancer payment.LoadBalancer, redeemService *RedeemService, subscriptionSvc *SubscriptionService, configService *PaymentConfigService, userRepo UserRepository, groupRepo GroupRepository, affiliateService *AffiliateService, notificationEmailService *NotificationEmailService) *PaymentService {
	svc := NewPaymentService(entClient, registry, loadBalancer, redeemService, subscriptionSvc, configService, userRepo, groupRepo, affiliateService)
	svc.SetNotificationEmailService(notificationEmailService)
	return svc
}

// ProvidePaymentOrderExpiryService creates and starts PaymentOrderExpiryService.
func ProvidePaymentOrderExpiryService(paymentSvc *PaymentService, lockCache LeaderLockCache, db *sql.DB) *PaymentOrderExpiryService {
	svc := NewPaymentOrderExpiryService(paymentSvc, 60*time.Second)
	svc.SetLeaderLock(lockCache, db)
	svc.Start()
	return svc
}

// ProvideChannelMonitorService 创建渠道监控服务（CRUD + RunCheck + 用户视图聚合）。
// 加密器复用 wire 中已注入的 SecretEncryptor（AES-256-GCM）。
// settingService gates RunCheck via channel_monitor_enabled + channel_monitor_mode.
//
// D3b 接线：经 SetAccountAnomalySource 注入 D2 账号异常源（停调 / 模型级限流持久事实），
// 使 DeriveChannelStatus 在运行时真正由账号侧持久事实推导渠道档位（只接线，不改 D2 语义）。
func ProvideChannelMonitorService(
	repo ChannelMonitorRepository,
	encryptor SecretEncryptor,
	settingService *SettingService,
	accountRepo AccountRepository,
) *ChannelMonitorService {
	svc := NewChannelMonitorService(repo, encryptor)
	svc.SetRuntimeReader(settingService)
	svc.SetAccountAnomalySource(NewChannelAccountAnomalySource(repo, accountRepo))
	return svc
}

// ProvideChannelMonitorRunner 创建并启动渠道监控调度器。
// 通过 SetScheduler 注入回 service 后再 Start，确保启动时加载所有 enabled monitor，
// 后续 CRUD 也能即时同步任务表。Runner.Stop 由 cleanup function 调用。
// settingService 用于 runner 每次 fire 读取功能开关。
// quotaFetcher（账号侧用量聚合）也在此注入：accountUsage/CN 服务在 wire 图中
// 晚于 channelMonitorService 构造，走 setter 注入避免调整既有构造顺序。
func ProvideChannelMonitorRunner(
	svc *ChannelMonitorService,
	settingService *SettingService,
	quotaFetcher *ChannelMonitorQuotaFetcher,
) *ChannelMonitorRunner {
	r := NewChannelMonitorRunner(svc, settingService)
	if svc != nil {
		// Ensure runtime reader is set even if ProvideChannelMonitorService
		// was constructed without settings (tests / alternate providers).
		svc.SetRuntimeReader(settingService)
		svc.SetScheduler(r)
		svc.SetQuotaFetcher(quotaFetcher)
	}
	r.Start()
	return r
}

// ProvideChannelMonitorV2Service wires settings for user-facing privacy flags
// (e.g. hide RPM/TPM throughput) and the account/group repositories required by the
// C3 catalog derivation (so on-sale channels with no business traffic surface in the
// display matrix via probe / no-data states).
func ProvideChannelMonitorV2Service(repo ChannelMonitorV2Repository, settingService *SettingService, accountRepo AccountRepository, groupRepo GroupRepository) *ChannelMonitorV2Service {
	svc := NewChannelMonitorV2Service(repo)
	svc.SetRuntimeReader(settingService)
	svc.SetAccountRepository(accountRepo)
	svc.SetGroupRepository(groupRepo)
	return svc
}

// ProvideChannelMonitorV2Aggregator starts the passive minute-rollup worker.
// Aggregation only runs when channel_monitor_enabled=true and mode=v2 (and V2 config enabled).
// Set CHANNEL_MONITOR_V2_DISABLE_AGGREGATOR=1 to skip Start (local demo with seeded facts).
func ProvideChannelMonitorV2Aggregator(repo ChannelMonitorV2Repository, db *sql.DB, settingService *SettingService) *ChannelMonitorV2Aggregator {
	aggregator := NewChannelMonitorV2Aggregator(repo, db, settingService)
	if os.Getenv("CHANNEL_MONITOR_V2_DISABLE_AGGREGATOR") == "1" {
		return aggregator
	}
	aggregator.Start()
	return aggregator
}

// ProvideClaudeResetCreditService wires the Claude reset query and, with the
// idempotency store and Redis leases, manual redemption.
func ProvideClaudeResetCreditService(accounts AccountRepository, tokens *ClaudeTokenProvider, proxies ProxyRepository, settings *SettingService, idem *IdempotencyCoordinator, locks LeaderLockCache) *ClaudeResetCreditService {
	s := NewClaudeResetCreditService(accounts, tokens, proxies, settings)
	s.ConfigureRedemption(idem, locks)
	return s
}
