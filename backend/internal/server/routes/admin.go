// Package routes provides HTTP route registration and handlers.
package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// RegisterAdminRoutes 注册管理员路由
func RegisterAdminRoutes(
	v1 *gin.RouterGroup,
	h *handler.Handlers,
	adminAuth middleware.AdminAuthMiddleware,
	auditLog middleware.AuditLogMiddleware,
	stepUpAuth middleware.StepUpAuthMiddleware,
	settingService *service.SettingService,
	panelRateLimiter *middleware.PanelRateLimiter,
) {
	// 插件 UI 使用短时能力 URL，仅提供经过安装校验的静态资源。
	v1.GET("/plugin-ui/:token/*path", h.Admin.Plugin.ServeUIAsset)

	admin := v1.Group("/admin")
	admin.Use(gin.HandlerFunc(adminAuth))
	// 面板全局按用户限流（默认管理员豁免，可在系统设置中关闭豁免）
	admin.Use(panelRateLimiter.Global())
	// 审计中间件挂在认证之后：所有管理面变更类操作 + 敏感读取入审计日志
	admin.Use(gin.HandlerFunc(auditLog))
	admin.Use(middleware.AdminComplianceGuard(settingService))
	{
		// 部署与运营合规确认
		registerAdminComplianceRoutes(admin, h)

		// 仪表盘
		registerDashboardRoutes(admin, h)

		// 用户管理
		registerUserManagementRoutes(admin, h)

		// 分组管理
		registerGroupRoutes(admin, h)

		// 账号管理
		registerAccountRoutes(admin, h, stepUpAuth)

		// 伪装配置的模板目录（独立静态前缀，gin 路由树不允许与 :id 同级）
		registerIdentityDisguiseRoutes(admin, h)

		// Cockpit 备份导入 preview/commit（B1c，方案 §1.4-1.8）：复用 admin 边界 + 审计；
		// Heavy 限流属 preview 专属资源边界（方案 §1.5/验收表），commit 走既有 admin 基础限流。
		// 不新造权限/限流/指标机制；nil 守卫仅防御未注入情形。
		if h.Admin.CockpitImport != nil {
			cockpitImport := admin.Group("/accounts/cockpit-import")
			cockpitImport.POST("/commit", h.Admin.CockpitImport.CommitCockpitImport)
			preview := cockpitImport.Group("")
			preview.Use(panelRateLimiter.Heavy())
			preview.POST("/preview", h.Admin.CockpitImport.PreviewCockpitImport)
		}

		// 公告管理
		registerAnnouncementRoutes(admin, h)

		// OpenAI OAuth
		registerOpenAIOAuthRoutes(admin, h)

		// Gemini OAuth
		registerGeminiOAuthRoutes(admin, h)

		// Antigravity OAuth
		registerAntigravityOAuthRoutes(admin, h)

		// CodeBuddy OAuth（腾讯代码助手）
		registerCodeBuddyOAuthRoutes(admin, h)

		// Grok OAuth
		registerGrokOAuthRoutes(admin, h)

		// 国产供应商（kimi/zhipu/deepseek）额度与余额
		registerCNProviderRoutes(admin, h)

		// 代理管理
		registerProxyRoutes(admin, h, stepUpAuth)

		// 卡密管理
		registerRedeemCodeRoutes(admin, h)

		// 优惠码管理
		registerPromoCodeRoutes(admin, h)

		// 系统设置
		registerSettingsRoutes(admin, h)

		// 数据管理
		registerDataManagementRoutes(admin, h, stepUpAuth)

		// 数据库备份恢复
		registerBackupRoutes(admin, h, stepUpAuth)

		// 运维监控（Ops）
		registerOpsRoutes(admin, h)

		// 系统管理
		registerSystemRoutes(admin, h)

		// 订阅管理
		registerSubscriptionRoutes(admin, h)

		// 使用记录管理
		registerUsageRoutes(admin, h)

		// 用户属性管理
		registerUserAttributeRoutes(admin, h)

		// 错误透传规则管理
		registerErrorPassthroughRoutes(admin, h)

		// TLS 指纹模板管理
		registerTLSFingerprintProfileRoutes(admin, h)

		// 本地进程插件管理
		registerPluginRoutes(admin, h, stepUpAuth)

		// API Key 管理
		registerAdminAPIKeyRoutes(admin, h)

		// 定时测试计划
		registerScheduledTestRoutes(admin, h)

		// 渠道管理
		registerChannelRoutes(admin, h)

		// 价格管理中心
		registerPricingRoutes(admin, h)

		// 模型广场官方参考价（管理端维护展示用官方价）
		registerModelPlazaAdminRoutes(admin, h)

		// 渠道监控
		registerChannelMonitorRoutes(admin, h, settingService)

		// 优惠情报
		registerPromoIntelRoutes(admin, h)
		registerChannelMonitorV2Routes(admin, h, settingService)

		// 风控中心
		registerContentModerationRoutes(admin, h)

		// 独立提示词输入审计
		registerPromptAuditRoutes(admin, h)

		// 邀请返利（专属用户管理）
		registerAffiliateRoutes(admin, h)

		// 操作审计日志
		registerAuditLogRoutes(admin, h, stepUpAuth)

		// 激活码（quota key）管理面（§4.4，8 端点）
		registerQuotaKeyRoutes(admin, h, stepUpAuth)

		// 上游条目（quota_upstreams）管理面（KC-18B）
		registerQuotaUpstreamRoutes(admin, h, stepUpAuth)

		// 异常调用分析（防中转商薅羊毛）admin 路由
		registerUsageRiskRoutes(admin, h)

		// 闲鱼发货控制面
		registerXianyuAdminRoutes(admin, h)

		// D3: 闲管家（开放平台 ERP）admin 凭证配置入口
		registerXianguanjiaConfigRoutes(admin, h)

		// D4d: 闲管家 admin 卡种管理 + 批量推仓入口
		registerXianguanjiaPoolRoutes(admin, h)

		// D6e: 闲管家 admin 货源模式凭证配置入口
		registerXianguanjiaSupplyRoutes(admin, h)
	}
}

// registerXianguanjiaPoolRoutes 注册闲管家 admin 卡种/推仓端点（D4d）：
//
//	POST /admin/xianguanjia/pool/kind  建卡种（body {name, category_id?}，返回 kind_id）
//	GET  /admin/xianguanjia/pool/kind  返回当前 kind_id（未设置时 0）
//	POST /admin/xianguanjia/pool/push  批量推仓（body {kind_id, cards:[{card_no,card_pwd}]}）
//
// handler 未接线（如部分部署）时整组不注册，避免空指针。
func registerXianguanjiaPoolRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.Admin == nil || h.Admin.XianguanjiaPool == nil {
		return
	}
	xgj := admin.Group("/xianguanjia")
	{
		xgj.POST("/pool/kind", h.Admin.XianguanjiaPool.KindCreate)
		xgj.GET("/pool/kind", h.Admin.XianguanjiaPool.KindGet)
		xgj.POST("/pool/push", h.Admin.XianguanjiaPool.PoolPush)
	}
}

// registerXianguanjiaConfigRoutes 注册闲管家 admin 配置端点（D3）：
//
//	GET  /admin/xianguanjia/config        脱敏读取（secret 只回末 4 位）
//	PUT  /admin/xianguanjia/config        保存（app_secret 加密落库，status 置 active）
//	POST /admin/xianguanjia/health-check  官方签名探活，更新 health_status/last_checked_at
//
// handler 未接线（如部分部署）时整组不注册，避免空指针。
func registerXianguanjiaConfigRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.Admin == nil || h.Admin.XianguanjiaConfig == nil {
		return
	}
	xgj := admin.Group("/xianguanjia")
	{
		xgj.GET("/config", h.Admin.XianguanjiaConfig.Get)
		xgj.PUT("/config", h.Admin.XianguanjiaConfig.Put)
		xgj.POST("/health-check", h.Admin.XianguanjiaConfig.HealthCheck)
	}
}

// registerXianguanjiaSupplyRoutes 注册闲管家 admin 货源模式凭证配置端点（D6e）：
//
//	GET  /admin/xianguanjia/supply-config  脱敏读取（两个 secret 只回末 4 位）
//	PUT  /admin/xianguanjia/supply-config  保存货源授权凭证（留空保留原值）
//
// handler 未接线（如部分部署）时整组不注册，避免空指针。
func registerXianguanjiaSupplyRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.Admin == nil || h.Admin.XianguanjiaSupply == nil {
		return
	}
	xgj := admin.Group("/xianguanjia")
	{
		xgj.GET("/supply-config", h.Admin.XianguanjiaSupply.Get)
		xgj.PUT("/supply-config", h.Admin.XianguanjiaSupply.Put)
	}
}

// registerUsageRiskRoutes 注册异常调用分析 admin 路由（派发单 U5）。
// 仅新增以下端点，不增删改任何既有路由：
//
//	GET  /admin/usage-risk/reports
//	GET  /admin/usage-risk/reports/:report_id
//	POST /admin/usage-risk/reports/:report_id/status
//	GET  /admin/usage-risk/run-status
//	GET  /admin/usage-risk/settings
//	PUT  /admin/usage-risk/settings
//
// 守卫 nil：usage_risk_* 服务由 U4b 并行提供，未注入时本组不注册，避免空指针。
func registerUsageRiskRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.Admin == nil || h.Admin.UsageRisk == nil {
		return
	}
	ur := h.Admin.UsageRisk
	grp := admin.Group("/usage-risk")
	{
		grp.GET("/reports", ur.ListReports)
		grp.GET("/reports/:report_id", ur.GetReport)
		grp.POST("/reports/:report_id/status", ur.UpdateStatus)
		grp.GET("/run-status", ur.GetRunStatus)
		grp.GET("/settings", ur.GetSettings)
		grp.PUT("/settings", ur.PutSettings)
	}
}

func registerXianyuAdminRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.Admin == nil || h.Admin.Xianyu == nil {
		return
	}
	// 仅显式授权（xianyu_delivery.manage）的管理员可见可操作。
	xianyu := admin.Group("/xianyu")
	xianyu.Use(xianyuManageGuard(h.Admin.Xianyu))
	{
		xianyu.GET("/access", h.Admin.Xianyu.Access)
		xianyu.GET("/overview", h.Admin.Xianyu.Overview)
		xianyu.GET("/worker-configs", h.Admin.Xianyu.WorkerConfigs)
		xianyu.POST("/worker-configs", h.Admin.Xianyu.SaveWorkerConfig)
		xianyu.PUT("/worker-configs/:id", h.Admin.Xianyu.SaveWorkerConfig)
		xianyu.GET("/delivery-template", h.Admin.Xianyu.GetDeliveryTemplate)
		xianyu.PUT("/delivery-template", h.Admin.Xianyu.UpdateDeliveryTemplate)
		xianyu.DELETE("/item-pools/:id", h.Admin.Xianyu.DeleteItemPool)
		xianyu.DELETE("/binding-rules/:id", h.Admin.Xianyu.DeleteBindingRule)

		xianyu.GET("/accounts", h.Admin.Xianyu.Accounts)
		xianyu.POST("/accounts/sync", h.Admin.Xianyu.SyncAccounts)
		xianyu.POST("/accounts/enable", h.Admin.Xianyu.EnableAccount)
		xianyu.POST("/accounts/disable", h.Admin.Xianyu.DisableAccount)
		xianyu.POST("/accounts/refresh-cookie", h.Admin.Xianyu.RefreshCookie)
		xianyu.POST("/accounts/clear-credentials", h.Admin.Xianyu.ClearCredentials)
		xianyu.PUT("/accounts/remark/:id", h.Admin.Xianyu.UpdateAccountRemark)
		xianyu.POST("/accounts/login-session", h.Admin.Xianyu.CreateLoginSession)
		xianyu.GET("/accounts/login-session/:session_id", h.Admin.Xianyu.QueryLoginSession)

		xianyu.GET("/products", h.Admin.Xianyu.Products)
		xianyu.POST("/products/sync", h.Admin.Xianyu.SyncProducts)
		xianyu.POST("/products/bind", h.Admin.Xianyu.BindProduct)
		xianyu.POST("/products/spec-binding", h.Admin.Xianyu.CreateProductSpecBinding)

		xianyu.GET("/binding-rules", h.Admin.Xianyu.BindingRules)
		xianyu.POST("/binding-rules", h.Admin.Xianyu.SaveBindingRule)
		xianyu.PUT("/binding-rules/:id", h.Admin.Xianyu.SaveBindingRule)

		xianyu.GET("/item-pools", h.Admin.Xianyu.ItemPools)
		xianyu.POST("/item-pools", h.Admin.Xianyu.SaveItemPool)
		xianyu.PUT("/item-pools/:id", h.Admin.Xianyu.SaveItemPool)
		xianyu.POST("/item-pools/:id/stock", h.Admin.Xianyu.StockItemPool)

		xianyu.GET("/deliveries", h.Admin.Xianyu.Deliveries)
		xianyu.POST("/deliveries/resend", h.Admin.Xianyu.ResendDelivery)
		xianyu.POST("/deliveries/mark-sent", h.Admin.Xianyu.MarkDeliverySent)
		xianyu.GET("/worker-deliveries", h.Admin.Xianyu.WorkerDeliveries)

		xianyu.GET("/settings", h.Admin.Xianyu.GetSettings)
		xianyu.PUT("/settings", h.Admin.Xianyu.SaveSettings)

		xianyu.POST("/products/:id/title-suggestion", h.Admin.Xianyu.TitleSuggestion)
		xianyu.POST("/exposure/test-push", h.Admin.Xianyu.TestExposurePush)

		xianyu.POST("/health/check", h.Admin.Xianyu.CheckHealth)
	}
}

// xianyuManageGuard 校验当前管理员可管理闲鱼发货；管理员角色默认授权。
func xianyuManageGuard(h *admin.XianyuAdminHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if h == nil {
			response.ErrorFrom(c, service.ErrXianyuForbidden)
			c.Abort()
			return
		}
		if !h.CanManage(c) {
			response.ErrorFrom(c, service.ErrXianyuForbidden)
			c.Abort()
			return
		}
		c.Next()
	}
}

func registerPromptAuditRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	promptAudit := admin.Group("/prompt-audit")
	{
		promptAudit.GET("/config", h.Admin.PromptAudit.GetConfig)
		promptAudit.PUT("/config", h.Admin.PromptAudit.UpdateConfig)
		promptAudit.POST("/endpoints/probe", h.Admin.PromptAudit.ProbeEndpoint)
		promptAudit.GET("/runtime", h.Admin.PromptAudit.GetRuntime)
		promptAudit.GET("/events", h.Admin.PromptAudit.ListEvents)
		promptAudit.GET("/events/:id", h.Admin.PromptAudit.GetEvent)
		promptAudit.DELETE("/events/:id", h.Admin.PromptAudit.DeleteEvent)
		promptAudit.POST("/events/batch-delete", h.Admin.PromptAudit.BatchDelete)
		promptAudit.POST("/events/delete-preview", h.Admin.PromptAudit.DeletePreview)
		promptAudit.POST("/events/delete-by-filter", h.Admin.PromptAudit.DeleteByFilter)
	}
}

func registerAuditLogRoutes(admin *gin.RouterGroup, h *handler.Handlers, _ middleware.StepUpAuthMiddleware) {
	auditLogs := admin.Group("/audit-logs")
	{
		auditLogs.GET("", h.Admin.AuditLog.List)
		auditLogs.GET("/:id", h.Admin.AuditLog.Get)
		// 清空需现场 TOTP 校验（在 handler 内强制），不复用 step-up sudo 窗口
		auditLogs.POST("/clear", h.Admin.AuditLog.Clear)
	}
}

// registerQuotaUpstreamRoutes 注册上游条目（quota_upstreams）管理端点（KC-18B）：
//
//	GET /admin/quota_upstreams        列表（标识 + 显示名 + 类型 + 续费 URL）
//	PUT /admin/quota_upstreams/:key   编辑显示名（标识与类型不可改）
//
// handler 未接线（如部分部署）时整组不注册，避免空指针（与 registerQuotaKeyRoutes 同风格）。
func registerQuotaUpstreamRoutes(admin *gin.RouterGroup, h *handler.Handlers, _ middleware.StepUpAuthMiddleware) {
	if h == nil || h.Admin == nil || h.Admin.QuotaUpstream == nil {
		return
	}
	up := admin.Group("/quota_upstreams")
	{
		up.GET("", h.Admin.QuotaUpstream.List)
		up.PUT("/:key", h.Admin.QuotaUpstream.Update)
	}
}

// registerQuotaKeyRoutes 注册激活码（quota key）管理端点（§4.4，8 端点）：
//
//	GET    /admin/quota_keys                     列表（仅 code_masked，不返原文）
//	POST   /admin/quota_keys                     创建（接原文一次 → 加密落库）
//	GET    /admin/quota_keys/:id                 详情（脱敏 status + 账号分页）
//	PUT    /admin/quota_keys/:id                 编辑（code/expires_at/notes，status 不可改）
//	DELETE /admin/quota_keys/:id                 软删激活码及其账号（DeleteWithAccounts 唯一路径）
//	POST   /admin/quota_keys/:id/refresh         手动拉号
//	POST   /admin/quota_keys/:id/clear_exhausted 解除 exhausted
//	POST   /admin/quota_keys/:id/models/sync-upstream 同步上游实供模型清单预览
//	POST   /admin/quota_keys/:id/status            启用 / 停用（仅 active ↔ disabled）
//	POST   /admin/quota_keys/sweep_expired       手动触发一轮到期清扫
//
// handler 未接线（如部分部署）时整组不注册，避免空指针。
func registerQuotaKeyRoutes(admin *gin.RouterGroup, h *handler.Handlers, _ middleware.StepUpAuthMiddleware) {
	if h == nil || h.Admin == nil || h.Admin.QuotaKey == nil {
		return
	}
	qk := admin.Group("/quota_keys")
	{
		// 每日额度实测统计（D2 统计设计）：回答"每码每天 400 被几个号烧光"与
		// "每个号每天多少额度"。静态路径必须注册在 /:id 之前，否则会被当成 id 解析。
		qk.GET("/daily_stats", h.Admin.QuotaKey.DailyStats)
		qk.GET("", h.Admin.QuotaKey.List)
		qk.GET("/:id", h.Admin.QuotaKey.Get)
		qk.POST("", h.Admin.QuotaKey.Create)
		qk.PUT("/:id", h.Admin.QuotaKey.Update)
		qk.DELETE("/:id", h.Admin.QuotaKey.Delete)
		qk.POST("/:id/refresh", h.Admin.QuotaKey.RefreshAccounts)
		qk.POST("/:id/clear_exhausted", h.Admin.QuotaKey.ClearExhausted)
		qk.POST("/:id/probe_quota", h.Admin.QuotaKey.ProbeQuota)
		qk.POST("/:id/models/sync-upstream", h.Admin.QuotaKey.SyncUpstreamModels)
		qk.POST("/:id/status", h.Admin.QuotaKey.SetStatus)
		// 静态子路径置于 :id 通配之后注册（与既有 accounts 路由同型），由 gin
		// 静态优先匹配，sweep_expired 不会被 :id 吞掉。
		qk.POST("/sweep_expired", h.Admin.QuotaKey.SweepExpired)
	}
}

func registerAdminComplianceRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	compliance := admin.Group("/compliance")
	{
		compliance.GET("", h.Admin.Compliance.GetStatus)
		compliance.POST("/accept", h.Admin.Compliance.Accept)
	}
}

func registerContentModerationRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	risk := admin.Group("/risk-control")
	{
		risk.GET("/config", h.Admin.ContentModeration.GetConfig)
		risk.PUT("/config", h.Admin.ContentModeration.UpdateConfig)
		risk.POST("/api-keys/test", h.Admin.ContentModeration.TestAPIKeys)
		risk.GET("/status", h.Admin.ContentModeration.GetStatus)
		risk.GET("/logs", h.Admin.ContentModeration.ListLogs)
		risk.POST("/users/:user_id/unban", h.Admin.ContentModeration.UnbanUser)
		risk.DELETE("/hashes", h.Admin.ContentModeration.DeleteFlaggedHash)
		risk.DELETE("/hashes/all", h.Admin.ContentModeration.ClearFlaggedHashes)
	}
}

func registerAdminAPIKeyRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	apiKeys := admin.Group("/api-keys")
	{
		apiKeys.PUT("/:id", h.Admin.APIKey.UpdateGroup)
	}
}

func registerOpsRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	ops := admin.Group("/ops")
	{
		// Realtime ops signals
		ops.GET("/concurrency", h.Admin.Ops.GetConcurrencyStats)
		ops.GET("/user-concurrency", h.Admin.Ops.GetUserConcurrencyStats)
		ops.GET("/account-availability", h.Admin.Ops.GetAccountAvailability)
		ops.GET("/realtime-traffic", h.Admin.Ops.GetRealtimeTrafficSummary)

		// Alerts (rules + events)
		ops.GET("/alert-rules", h.Admin.Ops.ListAlertRules)
		ops.POST("/alert-rules", h.Admin.Ops.CreateAlertRule)
		ops.PUT("/alert-rules/:id", h.Admin.Ops.UpdateAlertRule)
		ops.DELETE("/alert-rules/:id", h.Admin.Ops.DeleteAlertRule)
		ops.GET("/alert-events", h.Admin.Ops.ListAlertEvents)
		ops.GET("/alert-events/:id", h.Admin.Ops.GetAlertEvent)
		ops.PUT("/alert-events/:id/status", h.Admin.Ops.UpdateAlertEventStatus)
		ops.POST("/alert-silences", h.Admin.Ops.CreateAlertSilence)

		// Email notification config (DB-backed)
		ops.GET("/email-notification/config", h.Admin.Ops.GetEmailNotificationConfig)
		ops.PUT("/email-notification/config", h.Admin.Ops.UpdateEmailNotificationConfig)

		// Runtime settings (DB-backed)
		runtime := ops.Group("/runtime")
		{
			runtime.GET("/alert", h.Admin.Ops.GetAlertRuntimeSettings)
			runtime.PUT("/alert", h.Admin.Ops.UpdateAlertRuntimeSettings)
			runtime.GET("/logging", h.Admin.Ops.GetRuntimeLogConfig)
			runtime.PUT("/logging", h.Admin.Ops.UpdateRuntimeLogConfig)
			runtime.POST("/logging/reset", h.Admin.Ops.ResetRuntimeLogConfig)
		}

		// Advanced settings (DB-backed)
		ops.GET("/advanced-settings", h.Admin.Ops.GetAdvancedSettings)
		ops.PUT("/advanced-settings", h.Admin.Ops.UpdateAdvancedSettings)

		// Settings group (DB-backed)
		settings := ops.Group("/settings")
		{
			settings.GET("/metric-thresholds", h.Admin.Ops.GetMetricThresholds)
			settings.PUT("/metric-thresholds", h.Admin.Ops.UpdateMetricThresholds)
		}

		// WebSocket realtime (QPS/TPS)
		ws := ops.Group("/ws")
		{
			ws.GET("/qps", h.Admin.Ops.QPSWSHandler)
		}

		// Error logs (legacy)
		ops.GET("/errors", h.Admin.Ops.GetErrorLogs)
		ops.GET("/errors/:id", h.Admin.Ops.GetErrorLogByID)
		ops.PUT("/errors/:id/resolve", h.Admin.Ops.UpdateErrorResolution)

		// Request errors (client-visible failures)
		ops.GET("/request-errors", h.Admin.Ops.ListRequestErrors)
		ops.GET("/request-errors/:id", h.Admin.Ops.GetRequestError)
		ops.GET("/request-errors/:id/upstream-errors", h.Admin.Ops.ListRequestErrorUpstreamErrors)
		ops.PUT("/request-errors/:id/resolve", h.Admin.Ops.ResolveRequestError)

		// Bounded ingress-admission rejection aggregates.
		ops.GET("/ingress-rejections", h.Admin.Ops.ListIngressRejects)
		ops.GET("/ingress-rejections/health", h.Admin.Ops.GetIngressRejectHealth)
		ops.GET("/auth-cache-invalidation/health", h.Admin.Ops.GetAuthCacheInvalidationHealth)

		// Upstream errors (independent upstream failures)
		ops.GET("/upstream-errors", h.Admin.Ops.ListUpstreamErrors)
		ops.GET("/upstream-errors/:id", h.Admin.Ops.GetUpstreamError)
		ops.PUT("/upstream-errors/:id/resolve", h.Admin.Ops.ResolveUpstreamError)

		// Request drilldown (success + error)
		ops.GET("/requests", h.Admin.Ops.ListRequestDetails)

		// Indexed system logs
		ops.GET("/system-logs", h.Admin.Ops.ListSystemLogs)
		ops.POST("/system-logs/cleanup", h.Admin.Ops.CleanupSystemLogs)
		ops.GET("/system-logs/health", h.Admin.Ops.GetSystemLogIngestionHealth)

		// Dashboard (vNext - raw path for MVP)
		ops.GET("/dashboard/snapshot-v2", h.Admin.Ops.GetDashboardSnapshotV2)
		ops.GET("/dashboard/overview", h.Admin.Ops.GetDashboardOverview)
		ops.GET("/dashboard/throughput-trend", h.Admin.Ops.GetDashboardThroughputTrend)
		ops.GET("/dashboard/latency-histogram", h.Admin.Ops.GetDashboardLatencyHistogram)
		ops.GET("/dashboard/error-trend", h.Admin.Ops.GetDashboardErrorTrend)
		ops.GET("/dashboard/error-distribution", h.Admin.Ops.GetDashboardErrorDistribution)
		ops.GET("/dashboard/openai-token-stats", h.Admin.Ops.GetDashboardOpenAITokenStats)
	}
}

func registerDashboardRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	dashboard := admin.Group("/dashboard")
	{
		dashboard.GET("/snapshot-v2", h.Admin.Dashboard.GetSnapshotV2)
		dashboard.GET("/stats", h.Admin.Dashboard.GetStats)
		dashboard.GET("/realtime", h.Admin.Dashboard.GetRealtimeMetrics)
		dashboard.GET("/trend", h.Admin.Dashboard.GetUsageTrend)
		dashboard.GET("/models", h.Admin.Dashboard.GetModelStats)
		dashboard.GET("/groups", h.Admin.Dashboard.GetGroupStats)
		dashboard.GET("/api-keys-trend", h.Admin.Dashboard.GetAPIKeyUsageTrend)
		dashboard.GET("/users-trend", h.Admin.Dashboard.GetUserUsageTrend)
		dashboard.GET("/users-ranking", h.Admin.Dashboard.GetUserSpendingRanking)
		dashboard.POST("/users-usage", h.Admin.Dashboard.GetBatchUsersUsage)
		dashboard.POST("/api-keys-usage", h.Admin.Dashboard.GetBatchAPIKeysUsage)
		dashboard.GET("/user-breakdown", h.Admin.Dashboard.GetUserBreakdown)
		dashboard.POST("/aggregation/backfill", h.Admin.Dashboard.BackfillAggregation)
	}
}

func registerUserManagementRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	users := admin.Group("/users")
	{
		users.GET("", h.Admin.User.List)
		users.GET("/:id", h.Admin.User.GetByID)
		users.POST("/:id/auth-identities", h.Admin.User.BindAuthIdentity)
		users.POST("", h.Admin.User.Create)
		users.PUT("/:id", h.Admin.User.Update)
		users.DELETE("/:id", h.Admin.User.Delete)
		users.POST("/:id/balance", h.Admin.User.UpdateBalance)
		users.GET("/:id/api-keys", h.Admin.User.GetUserAPIKeys)
		users.GET("/:id/usage", h.Admin.User.GetUserUsage)
		users.GET("/:id/balance-history", h.Admin.User.GetBalanceHistory)
		users.POST("/:id/replace-group", h.Admin.User.ReplaceGroup)
		users.GET("/:id/rpm-status", h.Admin.User.GetUserRPMStatus)
		users.POST("/batch-concurrency", h.Admin.User.BatchUpdateConcurrency)
		users.POST("/batch-limits", h.Admin.User.BatchUpdateLimits)
		users.GET("/:id/platform-quotas", h.Admin.User.GetUserPlatformQuotas)
		users.PUT("/:id/platform-quotas", h.Admin.User.UpdateUserPlatformQuotas)
		users.POST("/:id/platform-quotas/reset", h.Admin.User.ResetUserPlatformQuotaWindow)

		// User attribute values
		users.GET("/:id/attributes", h.Admin.UserAttribute.GetUserAttributes)
		users.PUT("/:id/attributes", h.Admin.UserAttribute.UpdateUserAttributes)
	}
}

func registerGroupRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	groups := admin.Group("/groups")
	{
		groups.GET("", h.Admin.Group.List)
		groups.GET("/all", h.Admin.Group.GetAll)
		groups.GET("/usage-summary", h.Admin.Group.GetUsageSummary)
		groups.GET("/capacity-summary", h.Admin.Group.GetCapacitySummary)
		groups.GET("/live-capability", h.Admin.Group.GetLiveCapability)
		groups.PUT("/sort-order", h.Admin.Group.UpdateSortOrder)
		groups.GET("/:id/model-allowlist-candidates", h.Admin.Group.GetGroupModelAllowlistCandidates)
		groups.GET("/:id/composite-routes", h.Admin.Group.ListCompositeRoutes)
		groups.POST("/:id/composite-routes", h.Admin.Group.CreateCompositeRoute)
		groups.POST("/:id/composite-routes/preview", h.Admin.Group.PreviewCompositeRoute)
		groups.PUT("/:id/composite-routes/:route_id", h.Admin.Group.UpdateCompositeRoute)
		groups.DELETE("/:id/composite-routes/:route_id", h.Admin.Group.DeleteCompositeRoute)
		groups.GET("/:id", h.Admin.Group.GetByID)
		groups.POST("", h.Admin.Group.Create)
		groups.POST("/:id/duplicate", h.Admin.Group.Duplicate)
		groups.PUT("/:id", h.Admin.Group.Update)
		groups.DELETE("/:id", h.Admin.Group.Delete)
		groups.GET("/:id/stats", h.Admin.Group.GetStats)
		groups.GET("/:id/rate-multipliers", h.Admin.Group.GetGroupRateMultipliers)
		groups.PUT("/:id/rate-multipliers", h.Admin.Group.BatchSetGroupRateMultipliers)
		groups.DELETE("/:id/rate-multipliers", h.Admin.Group.ClearGroupRateMultipliers)
		groups.PUT("/:id/rpm-overrides", h.Admin.Group.BatchSetGroupRPMOverrides)
		groups.DELETE("/:id/rpm-overrides", h.Admin.Group.ClearGroupRPMOverrides)
		groups.GET("/:id/api-keys", h.Admin.Group.GetGroupAPIKeys)
	}
}

// registerIdentityDisguiseRoutes 注册伪装配置（identity disguise）的模板目录接口。
//
// 独立静态前缀（不进 /accounts 组）：gin v1.9 的路由树不允许静态段与 :id 参数
// 同级（注册即 panic），而账号级读写接口在 /accounts/:id/identity-disguise。
func registerIdentityDisguiseRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	identityDisguise := admin.Group("/identity-disguise")
	{
		identityDisguise.GET("/profiles", h.Admin.Account.GetIdentityDisguiseProfiles)
	}
}

func registerAccountRoutes(admin *gin.RouterGroup, h *handler.Handlers, stepUpAuth middleware.StepUpAuthMiddleware) {
	accounts := admin.Group("/accounts")
	{
		accounts.GET("", h.Admin.Account.List)
		accounts.GET("/upstream-billing-rates", h.Admin.Account.GetUpstreamBillingRates)
		accounts.GET("/upstream-billing-probe/settings", h.Admin.Account.GetUpstreamBillingProbeSettings)
		accounts.PUT("/upstream-billing-probe/settings", h.Admin.Account.UpdateUpstreamBillingProbeSettings)
		accounts.POST("/upstream-billing-probe/batch", h.Admin.Account.ProbeUpstreamBillingBatch)
		accounts.GET("/ollama-cloud-usage/settings", h.Admin.Account.GetOllamaCloudUsageSettings)
		accounts.PUT("/ollama-cloud-usage/settings", h.Admin.Account.UpdateOllamaCloudUsageSettings)
		accounts.GET("/opencode-go-usage/settings", h.Admin.Account.GetOpenCodeGoUsageSettings)
		accounts.PUT("/opencode-go-usage/settings", h.Admin.Account.UpdateOpenCodeGoUsageSettings)
		accounts.GET("/:id", h.Admin.Account.GetByID)
		accounts.GET("/:id/claude/reset-credits", h.Admin.Account.ClaudeResetCredits)
		// Same protection as the Codex reset-quota route (admin auth, audit, compliance guard).
		accounts.POST("/:id/claude/reset-credits/redeem", h.Admin.Account.RedeemClaudeResetCredit)
		accounts.POST("", h.Admin.Account.Create)
		accounts.POST("/:id/duplicate", h.Admin.Account.Duplicate)
		accounts.POST("/check-mixed-channel", h.Admin.Account.CheckMixedChannel)
		accounts.POST("/import/codex-session", h.Admin.Account.ImportCodexSession)
		accounts.POST("/sync/crs", h.Admin.Account.SyncFromCRS)
		accounts.POST("/sync/crs/preview", h.Admin.Account.PreviewFromCRS)
		accounts.PUT("/:id", h.Admin.Account.Update)
		accounts.GET("/:id/grok-media-eligibility", h.Admin.Account.GetGrokMediaEligibility)
		accounts.PUT("/:id/grok-media-eligibility", h.Admin.Account.UpdateGrokMediaEligibility)
		// 伪装配置（identity disguise）：账号级读写挂在 accounts 组下。
		// 注：模板目录接口不在此处 —— gin v1.9 的路由树不允许静态段与 :id 参数
		// 同级（会 panic），故挂在 admin 根的独立前缀下（见下方 identityDisguise 组）。
		accounts.GET("/:id/identity-disguise", h.Admin.Account.GetAccountIdentityDisguise)
		accounts.PUT("/:id/identity-disguise", h.Admin.Account.UpdateAccountIdentityDisguise)
		accounts.PUT("/:id/upstream-billing-probe", h.Admin.Account.SetUpstreamBillingProbeEnabled)
		accounts.POST("/:id/upstream-billing-probe", h.Admin.Account.ProbeUpstreamBilling)
		accounts.POST("/:id/request-size-scope", h.Admin.Account.SetRequestSizeScope)
		// Web 控制台额度上游（compshare/longcat）：
		// 手动探测、发起本地浏览器交互登录、轮询登录状态。
		// 路径与前端 `frontend/src/api/admin/cnProviders.ts` 冻结契约一致（/admin/accounts/:id/...）。
		accounts.POST("/:id/web-console-quota/probe", h.Admin.CNProvider.ProbeWebConsoleQuota)
		accounts.POST("/:id/web-console-auth/start", h.Admin.CNProvider.StartWebConsoleAuth)
		accounts.GET("/:id/web-console-auth/:sessionId", h.Admin.CNProvider.GetWebConsoleAuthStatus)
		// 服务端登录会话（扫码 / 短信 / 滑块）：画面与操作全在服务端完成，
		// 不要求用户本机安装 helper。与上面 web-console-auth/*（本机弹窗）并存。
		accounts.POST("/:id/web-console-login/start", h.Admin.CNProvider.StartWebConsoleLogin)
		accounts.GET("/:id/web-console-login/:sessionId/frame", h.Admin.CNProvider.GetWebConsoleLoginFrame)
		accounts.POST("/:id/web-console-login/:sessionId/action", h.Admin.CNProvider.PostWebConsoleLoginAction)
		accounts.POST("/:id/web-console-login/:sessionId/finish", h.Admin.CNProvider.FinishWebConsoleLogin)
		accounts.DELETE("/:id/web-console-login/:sessionId", h.Admin.CNProvider.DeleteWebConsoleLogin)
		accounts.GET("/:id/ollama-cloud-usage", h.Admin.Account.GetOllamaCloudUsage)
		accounts.PUT("/:id/ollama-cloud-usage/session", h.Admin.Account.SaveOllamaCloudUsageSession)
		accounts.DELETE("/:id/ollama-cloud-usage/session", h.Admin.Account.DeleteOllamaCloudUsageSession)
		accounts.PUT("/:id/ollama-cloud-usage/auto-refresh", h.Admin.Account.SetOllamaCloudUsageAutoRefresh)
		accounts.POST("/:id/ollama-cloud-usage/refresh", h.Admin.Account.RefreshOllamaCloudUsage)
		accounts.GET("/:id/opencode-go-usage", h.Admin.Account.GetOpenCodeGoUsage)
		accounts.PUT("/:id/opencode-go-usage/auto-refresh", h.Admin.Account.SetOpenCodeGoUsageAutoRefresh)
		accounts.POST("/:id/opencode-go-usage/refresh", h.Admin.Account.RefreshOpenCodeGoUsage)
		accounts.DELETE("/:id", h.Admin.Account.Delete)
		accounts.POST("/:id/test", h.Admin.Account.Test)
		accounts.POST("/validate-web-credentials", h.Admin.Account.ValidateWebCredentials)
		accounts.POST("/:id/recover-state", h.Admin.Account.RecoverState)
		accounts.POST("/:id/refresh", h.Admin.Account.Refresh)
		accounts.POST("/:id/apply-oauth-credentials", h.Admin.Account.ApplyOAuthCredentials)
		accounts.POST("/:id/set-privacy", h.Admin.Account.SetPrivacy)
		accounts.POST("/:id/refresh-tier", h.Admin.Account.RefreshTier)
		accounts.GET("/:id/stats", h.Admin.Account.GetStats)
		accounts.POST("/:id/clear-error", h.Admin.Account.ClearError)
		accounts.POST("/:id/revert-proxy-fallback", h.Admin.Account.RevertProxyFallback)
		accounts.GET("/:id/usage", h.Admin.Account.GetUsage)
		accounts.GET("/:id/devin-quota-history", h.Admin.Account.GetDevinQuotaHistory)
		accounts.GET("/:id/today-stats", h.Admin.Account.GetTodayStats)
		accounts.POST("/usage/batch", h.Admin.Account.GetBatchUsage)
		accounts.POST("/today-stats/batch", h.Admin.Account.GetBatchTodayStats)
		accounts.POST("/:id/clear-rate-limit", h.Admin.Account.ClearRateLimit)
		accounts.POST("/:id/reset-quota", h.Admin.Account.ResetQuota)
		accounts.GET("/:id/temp-unschedulable", h.Admin.Account.GetTempUnschedulable)
		// D4：状态新鲜度三维观测透传（账号+模型 / 账号级：时间戳 + 有效阈值 + 告警状态）
		accounts.GET("/:id/freshness", h.Admin.Account.GetAccountFreshness)
		accounts.DELETE("/:id/temp-unschedulable", h.Admin.Account.ClearTempUnschedulable)
		accounts.POST("/:id/schedulable", h.Admin.Account.SetSchedulable)
		accounts.POST("/models/sync-upstream-preview", h.Admin.Account.SyncUpstreamModelsPreview)
		accounts.GET("/:id/models", h.Admin.Account.GetAvailableModels)
		accounts.POST("/:id/models/sync-upstream", h.Admin.Account.SyncUpstreamModels)
		accounts.POST("/:id/models/sync-volcano-plan", h.Admin.Account.SyncVolcanoPlanModels)
		accounts.POST("/batch", h.Admin.Account.BatchCreate)
		// 平台归并迁移会改写账号凭证三字段（platform/access_mode/migrated_from_platform），
		// 与账号导出同级敏感——要求 step-up 2FA
		accounts.POST("/platform-migration", gin.HandlerFunc(stepUpAuth), h.Admin.Account.RunPlatformMigration)
		// 账号导出泄露上游凭证原文——要求 step-up 2FA
		accounts.GET("/data", gin.HandlerFunc(stepUpAuth), h.Admin.Account.ExportData)
		accounts.POST("/data", h.Admin.Account.ImportData)
		accounts.POST("/batch-update-credentials", h.Admin.Account.BatchUpdateCredentials)
		accounts.POST("/batch-refresh-tier", h.Admin.Account.BatchRefreshTier)
		accounts.POST("/bulk-update", h.Admin.Account.BulkUpdate)
		accounts.POST("/batch-delete", h.Admin.Account.BatchDelete)
		accounts.POST("/batch-clear-error", h.Admin.Account.BatchClearError)
		accounts.POST("/batch-refresh", h.Admin.Account.BatchRefresh)

		// 视觉能力检测 / 覆盖（docs-local/capability-routing-plan.md §3.5/§3.8）
		accounts.POST("/:id/vision-capability/detect", h.Admin.VisionCapability.Detect)
		accounts.POST("/vision-capability/detect", h.Admin.VisionCapability.DetectBatch)
		accounts.PUT("/:id/vision-capability", h.Admin.VisionCapability.Override)

		// 网页版平台登录入口：deepseek 密码登录 / zhipu·kimi 手机号短信码登录
		accounts.POST("/web-login-password", h.Admin.Account.WebLoginPassword)
		accounts.POST("/web-login-sms", h.Admin.Account.WebLoginSMS)
		// deepseek 邮箱验证码注册自动接入（deepseek-email-register-plan.md §1.2）
		accounts.POST("/web-register-email-code", h.Admin.Account.WebRegisterEmailCode)
		accounts.POST("/web-register", h.Admin.Account.WebRegister)
		accounts.POST("/web-login-challenge/start", h.Admin.Account.WebLoginChallengeStart)
		accounts.GET("/web-login-challenge/:session_id/status", h.Admin.Account.WebLoginChallengeStatus)
		accounts.POST("/web-login-challenge/:session_id/consume", h.Admin.Account.WebLoginChallengeConsume)

		// Antigravity 默认模型映射
		accounts.GET("/antigravity/default-model-mapping", h.Admin.Account.GetAntigravityDefaultModelMapping)

		// Spark 影子账号
		accounts.POST("/:id/shadow", h.Admin.OpenAIOAuth.CreateShadow)
		// 影子账号摘要列表（含 spark/codebuddy 维度；影子按平台筛选的普通列表不可见）
		accounts.GET("/:id/shadows", h.Admin.Account.ListShadows)

		// Claude OAuth routes
		accounts.POST("/generate-auth-url", h.Admin.OAuth.GenerateAuthURL)
		accounts.POST("/generate-setup-token-url", h.Admin.OAuth.GenerateSetupTokenURL)
		accounts.POST("/exchange-code", h.Admin.OAuth.ExchangeCode)
		accounts.POST("/exchange-setup-token-code", h.Admin.OAuth.ExchangeSetupTokenCode)
		accounts.POST("/cookie-auth", h.Admin.OAuth.CookieAuth)
		accounts.POST("/setup-token-cookie-auth", h.Admin.OAuth.SetupTokenCookieAuth)
	}
}

func registerAnnouncementRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	announcements := admin.Group("/announcements")
	{
		announcements.GET("", h.Admin.Announcement.List)
		announcements.POST("", h.Admin.Announcement.Create)
		announcements.GET("/:id", h.Admin.Announcement.GetByID)
		announcements.PUT("/:id", h.Admin.Announcement.Update)
		announcements.DELETE("/:id", h.Admin.Announcement.Delete)
		announcements.POST("/:id/upload-image", h.Admin.Announcement.UploadImage)
		announcements.GET("/:id/read-status", h.Admin.Announcement.ListReadStatus)
	}
}

func registerOpenAIOAuthRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	openai := admin.Group("/openai")
	{
		openai.POST("/generate-auth-url", h.Admin.OpenAIOAuth.GenerateAuthURL)
		openai.POST("/exchange-code", h.Admin.OpenAIOAuth.ExchangeCode)
		openai.POST("/refresh-token", h.Admin.OpenAIOAuth.RefreshToken)
		openai.POST("/accounts/:id/refresh", h.Admin.OpenAIOAuth.RefreshAccountToken)
		openai.POST("/create-from-oauth", h.Admin.OpenAIOAuth.CreateAccountFromOAuth)
		openai.POST("/create-from-codex-pat", h.Admin.OpenAIOAuth.CreateAccountFromCodexPAT)
		openai.GET("/accounts/:id/quota", h.Admin.OpenAIOAuth.QueryQuota)
		openai.POST("/accounts/:id/quota/refresh", h.Admin.OpenAIOAuth.RefreshQuota)
		openai.POST("/accounts/:id/reset-quota", h.Admin.OpenAIOAuth.ResetQuota)
		openai.POST("/accounts/:id/referrals/refresh", h.Admin.OpenAIOAuth.RefreshReferrals)
		openai.POST("/accounts/:id/referrals/invite", h.Admin.OpenAIOAuth.SendReferralInvite)
	}
}

func registerGeminiOAuthRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	gemini := admin.Group("/gemini")
	{
		gemini.POST("/oauth/auth-url", h.Admin.GeminiOAuth.GenerateAuthURL)
		gemini.POST("/oauth/exchange-code", h.Admin.GeminiOAuth.ExchangeCode)
		gemini.GET("/oauth/capabilities", h.Admin.GeminiOAuth.GetCapabilities)
	}
}

func registerAntigravityOAuthRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	antigravity := admin.Group("/antigravity")
	{
		antigravity.POST("/oauth/auth-url", h.Admin.AntigravityOAuth.GenerateAuthURL)
		antigravity.POST("/oauth/exchange-code", h.Admin.AntigravityOAuth.ExchangeCode)
		antigravity.POST("/oauth/refresh-token", h.Admin.AntigravityOAuth.RefreshToken)
	}
}

// registerCodeBuddyOAuthRoutes 注册 CodeBuddy（腾讯代码助手）OAuth 三步登录端点。
func registerCodeBuddyOAuthRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	codebuddy := admin.Group("/codebuddy")
	{
		codebuddy.POST("/oauth/auth-url", h.Admin.CodeBuddyOAuth.GenerateAuthURL)
		codebuddy.POST("/oauth/poll", h.Admin.CodeBuddyOAuth.PollToken)
		codebuddy.POST("/oauth/refresh-token", h.Admin.CodeBuddyOAuth.RefreshToken)
	}
}

func registerGrokOAuthRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	grok := admin.Group("/grok")
	{
		grok.GET("/oauth/capabilities", h.Admin.GrokOAuth.GetCapabilities)
		grok.POST("/oauth/auth-url", h.Admin.GrokOAuth.GenerateAuthURL)
		grok.POST("/oauth/exchange-code", h.Admin.GrokOAuth.ExchangeCode)
		grok.POST("/oauth/refresh-token", h.Admin.GrokOAuth.RefreshToken)
		grok.POST("/oauth/sso-token", h.Admin.GrokOAuth.ValidateSSOToken)
		grok.POST("/oauth/password", h.Admin.GrokOAuth.AuthorizePassword)
		grok.POST("/oauth/create-from-oauth", h.Admin.GrokOAuth.CreateAccountFromOAuth)
		grok.POST("/sso-to-oauth", h.Admin.GrokOAuth.CreateAccountsFromSSO)
		grok.POST("/oauth/reconcile", h.Admin.GrokOAuth.ReconcileOAuthAccounts)
		grok.POST("/accounts/:id/refresh", h.Admin.GrokOAuth.RefreshAccountToken)
		grok.GET("/accounts/:id/quota", h.Admin.GrokOAuth.QueryQuota)
		grok.POST("/accounts/:id/reset-quota", h.Admin.GrokOAuth.ResetQuota)
		grok.GET("/runtime-sanity", h.Admin.GrokOAuth.RuntimeSanity)
	}
}

// registerCNProviderRoutes 注册国产供应商（kimi/zhipu/deepseek）的额度与余额查询端点。
func registerCNProviderRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	cn := admin.Group("/cn-providers")
	{
		// Coding Plan 滚动窗口用量（kimi/zhipu coding 账号）。
		cn.GET("/accounts/:id/quota", h.Admin.CNProvider.QueryQuota)
		// payg 账号余额（kimi/deepseek；zhipu 无余额端点）。
		cn.GET("/accounts/:id/balance", h.Admin.CNProvider.QueryBalance)
	}
}

func registerProxyRoutes(admin *gin.RouterGroup, h *handler.Handlers, stepUpAuth middleware.StepUpAuthMiddleware) {
	proxies := admin.Group("/proxies")
	{
		proxies.GET("", h.Admin.Proxy.List)
		proxies.GET("/all", h.Admin.Proxy.GetAll)
		// 代理导出泄露账号密码原文——要求 step-up 2FA
		proxies.GET("/data", gin.HandlerFunc(stepUpAuth), h.Admin.Proxy.ExportData)
		proxies.POST("/data", h.Admin.Proxy.ImportData)
		proxies.GET("/:id", h.Admin.Proxy.GetByID)
		proxies.POST("", h.Admin.Proxy.Create)
		proxies.PUT("/:id", h.Admin.Proxy.Update)
		proxies.DELETE("/:id", h.Admin.Proxy.Delete)
		proxies.POST("/:id/test", h.Admin.Proxy.Test)
		proxies.POST("/:id/quality-check", h.Admin.Proxy.CheckQuality)
		proxies.GET("/:id/stats", h.Admin.Proxy.GetStats)
		proxies.GET("/:id/accounts", h.Admin.Proxy.GetProxyAccounts)
		proxies.POST("/batch-delete", h.Admin.Proxy.BatchDelete)
		proxies.POST("/batch", h.Admin.Proxy.BatchCreate)
	}
}

func registerRedeemCodeRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	codes := admin.Group("/redeem-codes")
	{
		codes.GET("", h.Admin.Redeem.List)
		codes.GET("/stats", h.Admin.Redeem.GetStats)
		codes.GET("/values", h.Admin.Redeem.ListValues)
		codes.GET("/export", h.Admin.Redeem.Export)
		codes.GET("/:id", h.Admin.Redeem.GetByID)
		codes.POST("/create-and-redeem", h.Admin.Redeem.CreateAndRedeem)
		codes.POST("/generate", h.Admin.Redeem.Generate)
		codes.GET("/welfare-batches", h.Admin.Redeem.ListWelfareBatches)
		codes.POST("/welfare-batches", h.Admin.Redeem.GenerateWelfareBatch)
		codes.GET("/welfare-batches/:id/codes", h.Admin.Redeem.ListWelfareBatchCodes)
		codes.DELETE("/:id", h.Admin.Redeem.Delete)
		codes.POST("/batch-delete", h.Admin.Redeem.BatchDelete)
		codes.POST("/batch-update", h.Admin.Redeem.BatchUpdate)
		codes.POST("/:id/expire", h.Admin.Redeem.Expire)
	}
}

func registerPromoCodeRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	promoCodes := admin.Group("/promo-codes")
	{
		promoCodes.GET("", h.Admin.Promo.List)
		promoCodes.GET("/:id", h.Admin.Promo.GetByID)
		promoCodes.POST("", h.Admin.Promo.Create)
		promoCodes.PUT("/:id", h.Admin.Promo.Update)
		promoCodes.DELETE("/:id", h.Admin.Promo.Delete)
		promoCodes.GET("/:id/usages", h.Admin.Promo.GetUsages)
	}
}

func registerSettingsRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	adminSettings := admin.Group("/settings")
	{
		adminSettings.GET("", h.Admin.Setting.GetSettings)
		adminSettings.PUT("", h.Admin.Setting.UpdateSettings)
		adminSettings.POST("/test-smtp", h.Admin.Setting.TestSMTPConnection)
		adminSettings.POST("/send-test-email", h.Admin.Setting.SendTestEmail)
		adminSettings.GET("/email-templates", h.Admin.Setting.ListEmailTemplates)
		adminSettings.POST("/email-template-preview", h.Admin.Setting.PreviewEmailTemplate)
		adminSettings.GET("/email-templates/:event/:locale", h.Admin.Setting.GetEmailTemplate)
		adminSettings.PUT("/email-templates/:event/:locale", h.Admin.Setting.UpdateEmailTemplate)
		adminSettings.POST("/email-templates/:event/:locale/restore-official", h.Admin.Setting.RestoreOfficialEmailTemplate)
		// Admin API Key 管理
		adminSettings.GET("/admin-api-key", h.Admin.Setting.GetAdminAPIKey)
		adminSettings.POST("/admin-api-key/regenerate", h.Admin.Setting.RegenerateAdminAPIKey)
		adminSettings.DELETE("/admin-api-key", h.Admin.Setting.DeleteAdminAPIKey)
		// 529过载冷却配置
		adminSettings.GET("/overload-cooldown", h.Admin.Setting.GetOverloadCooldownSettings)
		adminSettings.PUT("/overload-cooldown", h.Admin.Setting.UpdateOverloadCooldownSettings)
		// 429默认回避配置
		adminSettings.GET("/rate-limit-429-cooldown", h.Admin.Setting.GetRateLimit429CooldownSettings)
		adminSettings.PUT("/rate-limit-429-cooldown", h.Admin.Setting.UpdateRateLimit429CooldownSettings)
		// OpenAI OAuth image-tool unavailable cooldown configuration
		adminSettings.GET("/openai-images-oauth-unavailable-cooldown", h.Admin.Setting.GetOpenAIImagesOAuthUnavailableCooldownSettings)
		adminSettings.PUT("/openai-images-oauth-unavailable-cooldown", h.Admin.Setting.UpdateOpenAIImagesOAuthUnavailableCooldownSettings)
		// 面板 API 限流配置
		adminSettings.GET("/panel-rate-limit", h.Admin.Setting.GetPanelRateLimitSettings)
		adminSettings.PUT("/panel-rate-limit", h.Admin.Setting.UpdatePanelRateLimitSettings)
		// 流超时处理配置
		adminSettings.GET("/stream-timeout", h.Admin.Setting.GetStreamTimeoutSettings)
		adminSettings.PUT("/stream-timeout", h.Admin.Setting.UpdateStreamTimeoutSettings)
		// 请求整流器配置
		adminSettings.GET("/rectifier", h.Admin.Setting.GetRectifierSettings)
		adminSettings.PUT("/rectifier", h.Admin.Setting.UpdateRectifierSettings)
		// Beta 策略配置
		adminSettings.GET("/beta-policy", h.Admin.Setting.GetBetaPolicySettings)
		adminSettings.PUT("/beta-policy", h.Admin.Setting.UpdateBetaPolicySettings)
		// Web Search 模拟配置
		adminSettings.GET("/web-search-emulation", h.Admin.Setting.GetWebSearchEmulationConfig)
		adminSettings.PUT("/web-search-emulation", h.Admin.Setting.UpdateWebSearchEmulationConfig)
		adminSettings.POST("/web-search-emulation/test", h.Admin.Setting.TestWebSearchEmulation)
		adminSettings.POST("/web-search-emulation/reset-usage", h.Admin.Setting.ResetWebSearchUsage)
	}
}

func registerDataManagementRoutes(admin *gin.RouterGroup, h *handler.Handlers, stepUpAuth middleware.StepUpAuthMiddleware) {
	dataManagement := admin.Group("/data-management")
	{
		dataManagement.GET("/agent/health", h.Admin.DataManagement.GetAgentHealth)
		dataManagement.GET("/config", h.Admin.DataManagement.GetConfig)
		dataManagement.PUT("/config", h.Admin.DataManagement.UpdateConfig)
		dataManagement.GET("/sources/:source_type/profiles", h.Admin.DataManagement.ListSourceProfiles)
		dataManagement.POST("/sources/:source_type/profiles", h.Admin.DataManagement.CreateSourceProfile)
		dataManagement.PUT("/sources/:source_type/profiles/:profile_id", h.Admin.DataManagement.UpdateSourceProfile)
		dataManagement.DELETE("/sources/:source_type/profiles/:profile_id", h.Admin.DataManagement.DeleteSourceProfile)
		dataManagement.POST("/sources/:source_type/profiles/:profile_id/activate", h.Admin.DataManagement.SetActiveSourceProfile)
		dataManagement.POST("/s3/test", h.Admin.DataManagement.TestS3)
		dataManagement.GET("/s3/profiles", h.Admin.DataManagement.ListS3Profiles)
		// 修改 S3 目标可将数据备份外泄——要求 step-up 2FA
		dataManagement.POST("/s3/profiles", gin.HandlerFunc(stepUpAuth), h.Admin.DataManagement.CreateS3Profile)
		dataManagement.PUT("/s3/profiles/:profile_id", gin.HandlerFunc(stepUpAuth), h.Admin.DataManagement.UpdateS3Profile)
		dataManagement.DELETE("/s3/profiles/:profile_id", h.Admin.DataManagement.DeleteS3Profile)
		dataManagement.POST("/s3/profiles/:profile_id/activate", gin.HandlerFunc(stepUpAuth), h.Admin.DataManagement.SetActiveS3Profile)
		dataManagement.POST("/backups", gin.HandlerFunc(stepUpAuth), h.Admin.DataManagement.CreateBackupJob)
		dataManagement.GET("/backups", h.Admin.DataManagement.ListBackupJobs)
		dataManagement.GET("/backups/:job_id", h.Admin.DataManagement.GetBackupJob)
	}
}

func registerBackupRoutes(admin *gin.RouterGroup, h *handler.Handlers, stepUpAuth middleware.StepUpAuthMiddleware) {
	backup := admin.Group("/backups")
	{
		// S3 存储配置
		backup.GET("/s3-config", h.Admin.Backup.GetS3Config)
		// 修改 S3 目标可将数据库备份外泄——要求 step-up 2FA
		backup.PUT("/s3-config", gin.HandlerFunc(stepUpAuth), h.Admin.Backup.UpdateS3Config)
		backup.POST("/s3-config/test", h.Admin.Backup.TestS3Connection)

		// 异步生图对象存储配置（与备份共用 S3 客户端，可直接复用备份凭证）
		backup.GET("/image-storage", h.Admin.Backup.GetImageStorageConfig)
		// 同 S3 配置：改写对象存储目标可将生成内容导向外部账号——要求 step-up 2FA
		backup.PUT("/image-storage", gin.HandlerFunc(stepUpAuth), h.Admin.Backup.UpdateImageStorageConfig)
		backup.POST("/image-storage/test", h.Admin.Backup.TestImageStorageConnection)

		// 定时备份配置
		backup.GET("/schedule", h.Admin.Backup.GetSchedule)
		backup.PUT("/schedule", h.Admin.Backup.UpdateSchedule)

		// 备份操作
		backup.POST("", gin.HandlerFunc(stepUpAuth), h.Admin.Backup.CreateBackup)
		backup.GET("", h.Admin.Backup.ListBackups)
		backup.GET("/:id", h.Admin.Backup.GetBackup)
		backup.DELETE("/:id", h.Admin.Backup.DeleteBackup)
		// 备份下载链接可直接取走整库数据——要求 step-up 2FA
		backup.GET("/:id/download-url", gin.HandlerFunc(stepUpAuth), h.Admin.Backup.GetDownloadURL)

		// 恢复操作：整库覆盖可回滚安全设置（含 step-up 开关本身）——要求 step-up 2FA
		backup.POST("/:id/restore", gin.HandlerFunc(stepUpAuth), h.Admin.Backup.RestoreBackup)
	}
}

func registerSystemRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	system := admin.Group("/system")
	{
		system.GET("/version", h.Admin.System.GetVersion)
		system.GET("/check-updates", h.Admin.System.CheckUpdates)
		system.GET("/rollback-versions", h.Admin.System.GetRollbackVersions)
		system.POST("/update", h.Admin.System.PerformUpdate)
		system.POST("/rollback", h.Admin.System.Rollback)
		system.POST("/restart", h.Admin.System.RestartService)
	}
}

func registerSubscriptionRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	subscriptions := admin.Group("/subscriptions")
	{
		subscriptions.GET("", h.Admin.Subscription.List)
		subscriptions.GET("/:id", h.Admin.Subscription.GetByID)
		subscriptions.GET("/:id/progress", h.Admin.Subscription.GetProgress)
		subscriptions.POST("/assign", h.Admin.Subscription.Assign)
		subscriptions.POST("/bulk-assign", h.Admin.Subscription.BulkAssign)
		subscriptions.POST("/bulk-action", h.Admin.Subscription.BulkAction)
		subscriptions.POST("/:id/extend", h.Admin.Subscription.Extend)
		subscriptions.POST("/:id/reset-quota", h.Admin.Subscription.ResetQuota)
		subscriptions.POST("/:id/revoke", h.Admin.Subscription.Revoke)
		subscriptions.POST("/:id/restore", h.Admin.Subscription.Restore)
		subscriptions.DELETE("/:id", h.Admin.Subscription.Revoke)
	}

	// 分组下的订阅列表
	admin.GET("/groups/:id/subscriptions", h.Admin.Subscription.ListByGroup)

	// 用户下的订阅列表
	admin.GET("/users/:id/subscriptions", h.Admin.Subscription.ListByUser)
}

func registerUsageRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	usage := admin.Group("/usage")
	{
		usage.GET("", h.Admin.Usage.List)
		usage.GET("/stats", h.Admin.Usage.Stats)
		usage.GET("/search-users", h.Admin.Usage.SearchUsers)
		usage.GET("/search-api-keys", h.Admin.Usage.SearchAPIKeys)
		usage.GET("/cleanup-tasks", h.Admin.Usage.ListCleanupTasks)
		usage.POST("/cleanup-tasks", h.Admin.Usage.CreateCleanupTask)
		usage.POST("/cleanup-tasks/:id/cancel", h.Admin.Usage.CancelCleanupTask)
	}
}

func registerUserAttributeRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	attrs := admin.Group("/user-attributes")
	{
		attrs.GET("", h.Admin.UserAttribute.ListDefinitions)
		attrs.POST("", h.Admin.UserAttribute.CreateDefinition)
		attrs.POST("/batch", h.Admin.UserAttribute.GetBatchUserAttributes)
		attrs.PUT("/reorder", h.Admin.UserAttribute.ReorderDefinitions)
		attrs.PUT("/:id", h.Admin.UserAttribute.UpdateDefinition)
		attrs.DELETE("/:id", h.Admin.UserAttribute.DeleteDefinition)
	}
}

func registerScheduledTestRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	plans := admin.Group("/scheduled-test-plans")
	{
		plans.POST("", h.Admin.ScheduledTest.Create)
		plans.PUT("/:id", h.Admin.ScheduledTest.Update)
		plans.DELETE("/:id", h.Admin.ScheduledTest.Delete)
		plans.GET("/:id/results", h.Admin.ScheduledTest.ListResults)
	}
	// Nested under accounts
	admin.GET("/accounts/:id/scheduled-test-plans", h.Admin.ScheduledTest.ListByAccount)
}

func registerErrorPassthroughRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	rules := admin.Group("/error-passthrough-rules")
	{
		rules.GET("", h.Admin.ErrorPassthrough.List)
		rules.GET("/:id", h.Admin.ErrorPassthrough.GetByID)
		rules.POST("", h.Admin.ErrorPassthrough.Create)
		rules.PUT("/:id", h.Admin.ErrorPassthrough.Update)
		rules.DELETE("/:id", h.Admin.ErrorPassthrough.Delete)
	}
}

func registerTLSFingerprintProfileRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	profiles := admin.Group("/tls-fingerprint-profiles")
	{
		profiles.GET("", h.Admin.TLSFingerprintProfile.List)
		profiles.GET("/:id", h.Admin.TLSFingerprintProfile.GetByID)
		profiles.POST("", h.Admin.TLSFingerprintProfile.Create)
		profiles.PUT("/:id", h.Admin.TLSFingerprintProfile.Update)
		profiles.DELETE("/:id", h.Admin.TLSFingerprintProfile.Delete)
	}
}

func registerPluginRoutes(admin *gin.RouterGroup, h *handler.Handlers, stepUpAuth middleware.StepUpAuthMiddleware) {
	plugins := admin.Group("/plugins")
	{
		plugins.GET("", h.Admin.Plugin.List)
		plugins.GET("/:id", h.Admin.Plugin.Get)
		plugins.POST("/upload", gin.HandlerFunc(stepUpAuth), h.Admin.Plugin.Upload)
		plugins.POST("/:id/enable", gin.HandlerFunc(stepUpAuth), h.Admin.Plugin.Enable)
		plugins.POST("/:id/disable", gin.HandlerFunc(stepUpAuth), h.Admin.Plugin.Disable)
		plugins.DELETE("/:id", gin.HandlerFunc(stepUpAuth), h.Admin.Plugin.Delete)
		plugins.GET("/:id/config", h.Admin.Plugin.GetConfig)
		plugins.GET("/:id/status", h.Admin.Plugin.Status)
		plugins.PUT("/:id/config", gin.HandlerFunc(stepUpAuth), h.Admin.Plugin.SaveConfig)
		plugins.POST("/:id/test", gin.HandlerFunc(stepUpAuth), h.Admin.Plugin.Test)
		plugins.POST("/:id/ui-session", h.Admin.Plugin.CreateUISession)
	}
}

func registerChannelRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	channels := admin.Group("/channels")
	{
		channels.GET("", h.Admin.Channel.List)
		channels.GET("/model-pricing", h.Admin.Channel.GetModelDefaultPricing)
		channels.GET("/pricing/sync-models", h.Admin.Channel.SyncPricingModels)
		channels.GET("/:id", h.Admin.Channel.GetByID)
		channels.POST("", h.Admin.Channel.Create)
		channels.PUT("/:id", h.Admin.Channel.Update)
		channels.DELETE("/:id", h.Admin.Channel.Delete)
	}
}

// registerPricingRoutes 价格管理中心：状态/手动同步/目录/未覆盖扫描/试算/自定义价格 CRUD。
// 写操作由 admin 组审计中间件自动留痕。
func registerPricingRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.Admin == nil || h.Admin.Pricing == nil {
		return
	}
	pricing := admin.Group("/pricing")
	{
		pricing.GET("/status", h.Admin.Pricing.GetStatus)
		pricing.POST("/sync", h.Admin.Pricing.SyncNow)
		pricing.GET("/catalog", h.Admin.Pricing.GetCatalog)
		pricing.GET("/uncovered", h.Admin.Pricing.GetUncovered)
		pricing.GET("/preview", h.Admin.Pricing.GetPreview)
		pricing.GET("/cost-basis", h.ModelPlaza.GetPricingCostBasis)
		pricing.PUT("/cost-basis", h.ModelPlaza.SavePricingCostBasis)
		pricing.POST("/experiment/start", h.ModelPlaza.StartPricingCostExperiment)
		pricing.GET("/experiment/status", h.ModelPlaza.GetPricingCostExperimentState)
		pricing.GET("/custom", h.Admin.Pricing.ListCustom)
		pricing.GET("/custom/:id", h.Admin.Pricing.GetCustom)
		pricing.POST("/custom", h.Admin.Pricing.CreateCustom)
		pricing.PUT("/custom/:id", h.Admin.Pricing.UpdateCustom)
		pricing.DELETE("/custom/:id", h.Admin.Pricing.DeleteCustom)
	}
}

// registerPromoIntelRoutes 优惠情报管理端路由：资讯源 CRUD/立即抓取、
// 情报列表/分诊、每日简报、整理模型设置与连通性测试。
func registerPromoIntelRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	guard := h.Admin.PromoIntel.FeatureGuard()
	intel := admin.Group("/promo-intel")
	intel.Use(guard)
	{
		intel.GET("/sources", h.Admin.PromoIntel.ListSources)
		intel.POST("/sources", h.Admin.PromoIntel.CreateSource)
		intel.PUT("/sources/:id", h.Admin.PromoIntel.UpdateSource)
		intel.DELETE("/sources/:id", h.Admin.PromoIntel.DeleteSource)
		intel.POST("/sources/:id/fetch", h.Admin.PromoIntel.FetchSourceNow)

		intel.GET("/items", h.Admin.PromoIntel.ListItems)
		intel.PUT("/items/:id/status", h.Admin.PromoIntel.UpdateItemStatus)
		intel.GET("/briefing", h.Admin.PromoIntel.GetBriefing)

		intel.GET("/settings", h.Admin.PromoIntel.GetSettings)
		intel.PUT("/settings", h.Admin.PromoIntel.UpdateSettings)
		intel.POST("/settings/test", h.Admin.PromoIntel.TestSettings)
		intel.GET("/api-keys", h.Admin.PromoIntel.ListAPIKeys)
	}
}

func registerChannelMonitorRoutes(admin *gin.RouterGroup, h *handler.Handlers, settingService *service.SettingService) {
	guard := channelMonitorAdminFeatureGuard(settingService)
	monitors := admin.Group("/channel-monitors")
	monitors.Use(guard)
	{
		monitors.GET("", h.Admin.ChannelMonitor.List)
		monitors.POST("", h.Admin.ChannelMonitor.Create)
		monitors.GET("/:id", h.Admin.ChannelMonitor.Get)
		monitors.POST("/:id/duplicate", h.Admin.ChannelMonitor.Duplicate)
		monitors.PUT("/:id", h.Admin.ChannelMonitor.Update)
		monitors.DELETE("/:id", h.Admin.ChannelMonitor.Delete)
		monitors.POST("/:id/run", h.Admin.ChannelMonitor.Run)
		monitors.GET("/:id/history", h.Admin.ChannelMonitor.History)
	}

	templates := admin.Group("/channel-monitor-templates")
	templates.Use(guard)
	{
		templates.GET("", h.Admin.ChannelMonitorTemplate.List)
		templates.POST("", h.Admin.ChannelMonitorTemplate.Create)
		templates.GET("/:id", h.Admin.ChannelMonitorTemplate.Get)
		templates.PUT("/:id", h.Admin.ChannelMonitorTemplate.Update)
		templates.DELETE("/:id", h.Admin.ChannelMonitorTemplate.Delete)
		templates.GET("/:id/monitors", h.Admin.ChannelMonitorTemplate.AssociatedMonitors)
		templates.POST("/:id/apply", h.Admin.ChannelMonitorTemplate.Apply)
	}
}

// registerAffiliateRoutes 注册邀请返利的管理端路由（专属用户配置）
func registerAffiliateRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	affiliates := admin.Group("/affiliates")
	{
		affiliates.GET("/invites", h.Admin.Affiliate.ListInviteRecords)
		affiliates.GET("/rebates", h.Admin.Affiliate.ListRebateRecords)
		affiliates.GET("/transfers", h.Admin.Affiliate.ListTransferRecords)

		users := affiliates.Group("/users")
		{
			users.GET("", h.Admin.Affiliate.ListUsers)
			users.GET("/lookup", h.Admin.Affiliate.LookupUsers)
			users.POST("/batch-rate", h.Admin.Affiliate.BatchSetRate)
			users.GET("/:user_id/overview", h.Admin.Affiliate.GetUserOverview)
			users.POST("/:user_id/withdraw", h.Admin.Affiliate.WithdrawQuota)
			users.PUT("/:user_id", h.Admin.Affiliate.UpdateUserSettings)
			users.DELETE("/:user_id", h.Admin.Affiliate.ClearUserSettings)
		}
	}
}

func registerChannelMonitorV2Routes(admin *gin.RouterGroup, h *handler.Handlers, settingService *service.SettingService) {
	// Config GET/PUT: feature enabled only (operators can prepare V2 before flipping mode).
	// Read/matrix endpoints: require mode=v2 so V1 deployments do not serve passive data.
	featureGuard := channelMonitorAdminFeatureGuard(settingService)
	modeV2Guard := channelMonitorModeV2Guard(settingService)

	monitor := admin.Group("/channel-monitor-v2")
	{
		config := monitor.Group("")
		config.Use(featureGuard)
		{
			config.GET("/config", h.ChannelMonitorV2.GetConfig)
			config.PUT("/config", h.ChannelMonitorV2.UpdateConfig)
		}
		reads := monitor.Group("")
		reads.Use(modeV2Guard)
		{
			reads.GET("/dimensions", h.ChannelMonitorV2.Dimensions)
			reads.GET("/snapshot", h.ChannelMonitorV2.AdminSnapshot)
			reads.GET("/models", h.ChannelMonitorV2.AdminModels)
			reads.GET("/matrix", h.ChannelMonitorV2.AdminMatrix)
			reads.GET("/errors", h.ChannelMonitorV2.Errors)
			reads.GET("/users", h.ChannelMonitorV2.AdminUsers)
		}
	}
}

func channelMonitorAdminFeatureGuard(settingService *service.SettingService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if settingService != nil && settingService.GetChannelMonitorRuntime(c.Request.Context()).Enabled {
			c.Next()
			return
		}
		response.ErrorFrom(c, service.ErrChannelMonitorDisabled)
		c.Abort()
	}
}

// channelMonitorModeV2Guard requires feature enabled and channel_monitor_mode=v2.
func channelMonitorModeV2Guard(settingService *service.SettingService) gin.HandlerFunc {
	return func(c *gin.Context) {
		if settingService == nil {
			response.ErrorFrom(c, service.ErrChannelMonitorDisabled)
			c.Abort()
			return
		}
		rt := settingService.GetChannelMonitorRuntime(c.Request.Context())
		if !rt.Enabled {
			response.ErrorFrom(c, service.ErrChannelMonitorDisabled)
			c.Abort()
			return
		}
		if !rt.PassiveAggregationAllowed() {
			response.ErrorFrom(c, service.ErrChannelMonitorModeMismatch)
			c.Abort()
			return
		}
		c.Next()
	}
}

// registerModelPlazaAdminRoutes 模型广场官方参考价覆盖（仅展示，不影响计费）。
func registerModelPlazaAdminRoutes(admin *gin.RouterGroup, h *handler.Handlers) {
	if h == nil || h.ModelPlaza == nil {
		return
	}
	plaza := admin.Group("/model-plaza")
	{
		plaza.GET("/official-pricing", h.ModelPlaza.GetOfficialPricingOverrides)
		plaza.PUT("/official-pricing", h.ModelPlaza.SaveOfficialPricingOverrides)
	}
}
