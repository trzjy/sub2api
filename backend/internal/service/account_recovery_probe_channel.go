package service

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

const (
	accountRecoveryLeaderLockKey = "recovery:probe:leader"
	// accountRecoveryLeaderTTL 覆盖单轮预算（300s）+ 余量。
	accountRecoveryLeaderTTL = 360 * time.Second
	// accountRecoveryRoundBudget 是单轮墙钟预算；用完停止派发新探测。
	accountRecoveryRoundBudget = 300 * time.Second
	// accountRecoveryLockContentionDelay 是争锁失败时 probe_due_at 的确定重排间隔。
	accountRecoveryLockContentionDelay = 60 * time.Second
	// accountRecoveryChannelConcurrency 是新通道的总并发上限。
	accountRecoveryChannelConcurrency = 8
	// accountRecoveryCursorConcurrency 是 cursor 账号的专属并发上限：cursor 额度查询
	// 最长 180s，单独限额，避免长查询叠加打满上游；与总量上限彼此独立。
	accountRecoveryCursorConcurrency = 4
)

// accountRecoveryProbeLockTTL 覆盖单账号临界区上界并留余量：
//   - cursor 额度查询 225s；
//   - 余额快照持久化；
//   - CodeBuddy / Web Console 探测 TimeoutSeconds + 10s（HTTP grace）。
//
// 默认 330s，可由装配期推导通过 SetRecoveryAccountLockTTL 覆盖。
var accountRecoveryProbeLockTTL = 330 * time.Second

// SetRecoveryAccountLockTTL 在 d>0 时覆盖账号探测锁 TTL，供装配期推导注入。
func SetRecoveryAccountLockTTL(d time.Duration) {
	if d > 0 {
		accountRecoveryProbeLockTTL = d
	}
}

// RunRecoveryChannel 是批1 的通用恢复通道：按 probe_due_at 取候选，逐账号加锁，
// 按 extra 分量执行额度/实际调用探测，成功后按分量代际清除。
//
// 与既有 marker sweep 并行运行但**同账号互斥**（同一把 Redis 账号锁）。
func (p *AccountHealthRecoveryProbeService) RunRecoveryChannel(ctx context.Context) {
	if p == nil || p.accountRepo == nil {
		return
	}
	// 协调后端不可用 → 失败关闭，本轮不探测。
	owner := newRecoveryLockOwner()
	leader, err := tryAcquireRedisLeaderLock(ctx, p.recoveryLock, accountRecoveryLeaderLockKey, owner, accountRecoveryLeaderTTL)
	if err != nil || !leader {
		if err != nil {
			logger.L().Warn("account_recovery_channel_lock_unavailable", zap.Error(err))
		}
		return
	}
	defer releaseRecoveryLock(p.recoveryLock, accountRecoveryLeaderLockKey, owner)

	roundCtx, cancel := context.WithTimeout(ctx, accountRecoveryRoundBudget)
	defer cancel()

	candidates, err := p.accountRepo.ListProbeDueAccounts(roundCtx, time.Now(), accountHealthProbeCandidateLimit)
	if err != nil {
		logger.L().Warn("account_recovery_channel_list_failed", zap.Error(err))
		return
	}
	if len(candidates) == 0 {
		return
	}

	// 派活的人不排队：循环只做非阻塞派发，名额由每个探测 goroutine 自己去领。
	// totalSem 控总量，cursorSem 只约束 cursor；两者独立，cursor 探满不挡别的号。
	totalSem := make(chan struct{}, accountRecoveryChannelConcurrency)
	cursorSem := make(chan struct{}, accountRecoveryCursorConcurrency)
	var wg sync.WaitGroup
	for _, acc := range candidates {
		if roundCtx.Err() != nil {
			break
		}
		acc := acc
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-roundCtx.Done():
				return
			case totalSem <- struct{}{}:
			}
			defer func() { <-totalSem }()
			if acc.Platform == PlatformCursor {
				select {
				case <-roundCtx.Done():
					return
				case cursorSem <- struct{}{}:
				}
				defer func() { <-cursorSem }()
			}
			p.probeRecoveryAccount(roundCtx, acc, owner)
		}()
	}
	wg.Wait()
}

// probeRecoveryAccount 对单个账号执行到期的探测分量。
func (p *AccountHealthRecoveryProbeService) probeRecoveryAccount(ctx context.Context, acc *Account, owner string) {
	if acc == nil {
		return
	}
	now := time.Now()
	quotaGen, quotaDue, _, quotaKind, hasQuota := acc.RecoveryProbeComponent(recoveryProbeComponentQuota)
	transportGen, transportDue, transportMode, _, hasTransport := acc.RecoveryProbeComponent(recoveryProbeComponentTransport)
	quotaDueNow := hasQuota && !quotaDue.After(now)
	transportDueNow := hasTransport && !transportDue.After(now)
	if !quotaDueNow && !transportDueNow {
		return
	}

	lockKey := fmt.Sprintf("recovery:probe:%d", acc.ID)
	locked, err := tryAcquireRedisLeaderLock(ctx, p.recoveryLock, lockKey, owner, accountRecoveryProbeLockTTL)
	if err != nil || !locked {
		// 争锁或锁后端不可用：确定重排，不探测。
		newDue := now.Add(accountRecoveryLockContentionDelay)
		if quotaDueNow {
			p.rescheduleComponent(ctx, acc.ID, recoveryProbeComponentQuota, quotaGen, newDue)
		}
		if transportDueNow {
			p.rescheduleComponent(ctx, acc.ID, recoveryProbeComponentTransport, transportGen, newDue)
		}
		return
	}
	defer releaseRecoveryLock(p.recoveryLock, lockKey, owner)

	if quotaDueNow {
		p.runQuotaComponent(ctx, acc, quotaGen, quotaKind)
	}
	if transportDueNow {
		p.runTransportComponent(ctx, acc, transportGen, transportMode)
	}
}

func (p *AccountHealthRecoveryProbeService) runQuotaComponent(ctx context.Context, acc *Account, gen int64, kind string) {
	ok, diag, err := p.probeQuotaComponentWithDiag(ctx, acc, kind)
	switch {
	case err != nil:
		// 构造阶段失败：补一条仅枚举、脱敏的 warn；原 error 记录与续期逐字不变。
		p.logRecoveryProbeFailureWarn(acc, recoveryProbeComponentQuota, "kind", kind, diag)
		logger.L().Info("account_recovery_quota_probe_uncertain",
			zap.Int64("account_id", acc.ID), zap.Error(err))
		p.rescheduleComponent(ctx, acc.ID, recoveryProbeComponentQuota, gen, time.Now().Add(recoveryQuotaProbeCadence))
	case ok:
		if cleared, cerr := p.accountRepo.ClearRecoveryProbeComponent(ctx, acc.ID, recoveryProbeComponentQuota, gen); cerr != nil {
			logger.L().Warn("account_recovery_clear_failed", zap.Int64("account_id", acc.ID), zap.Error(cerr))
		} else if !cleared {
			logger.L().Info("account_recovery_clear_generation_takenover", zap.Int64("account_id", acc.ID))
		} else {
			p.afterRecovered(acc.ID)
		}
	default:
		// 只有数据面失败带出的分类才记 warn；专用额度观测失败（如 balance 502 的
		// Valid:true + Error）无数据面 diag，保持空分类、不新造分类、不记新日志。
		if diag != "" {
			p.logRecoveryProbeFailureWarn(acc, recoveryProbeComponentQuota, "kind", kind, diag)
		}
		p.rescheduleComponent(ctx, acc.ID, recoveryProbeComponentQuota, gen, time.Now().Add(recoveryQuotaProbeCadence))
	}
}

func (p *AccountHealthRecoveryProbeService) runTransportComponent(ctx context.Context, acc *Account, gen int64, mode string) {
	ok, diag, err := p.probeRecoveryUpstreamWithDiag(ctx, acc)
	cadence := recoveryUnavailableCadence
	if mode == recoveryModeTransient {
		cadence = recoveryTransientCadence
	}
	switch {
	case err != nil:
		// 构造阶段失败（no_model/build_error/invalid_url）：额外补一条仅枚举、脱敏的
		// warn；原 Info(zap.Error(err)) 是已知遗留泄漏口，本轮不改，续期逐字不变。
		p.logRecoveryProbeFailureWarn(acc, recoveryProbeComponentTransport, "mode", mode, diag)
		logger.L().Info("account_recovery_transport_probe_uncertain",
			zap.Int64("account_id", acc.ID), zap.Error(err))
		p.rescheduleComponent(ctx, acc.ID, recoveryProbeComponentTransport, gen, time.Now().Add(cadence))
	case ok:
		if cleared, cerr := p.accountRepo.ClearRecoveryProbeComponent(ctx, acc.ID, recoveryProbeComponentTransport, gen); cerr != nil {
			logger.L().Warn("account_recovery_clear_failed", zap.Int64("account_id", acc.ID), zap.Error(cerr))
		} else if !cleared {
			logger.L().Info("account_recovery_clear_generation_takenover", zap.Int64("account_id", acc.ID))
		} else {
			p.afterRecovered(acc.ID)
		}
	default:
		p.logRecoveryProbeFailureWarn(acc, recoveryProbeComponentTransport, "mode", mode, diag)
		p.rescheduleComponent(ctx, acc.ID, recoveryProbeComponentTransport, gen, time.Now().Add(cadence))
	}
}

// logRecoveryProbeFailureWarn 记一条只含枚举的运维面板可见 warn。
// message 必须自带分类枚举（面板只渲染 row.message，分类只放结构化字段管理员看不到）；
// 结构化字段只放归一化白名单值与分类，不写响应体、错误文案、凭据、带 key URL、attempt
// 或代际号。
func (p *AccountHealthRecoveryProbeService) logRecoveryProbeFailureWarn(acc *Account, component, enumField, enumValue string, diag probeFailureClass) {
	// 显式排除的路径（Cursor Connect AgentRun、专用额度观测如 balance/antigravity/cursor key）
	// 不产出本诊断，diag 为空 → 静默，不得把空值转成 unknown warn（违背方案日志边界）。
	// 既有 uncertain/续期行为由调用方各自保留，本 helper 只负责"有诊断才记"。
	if diag == "" {
		return
	}
	class := string(diag)
	logger.L().Warn("recovery probe failed: "+class,
		zap.Int64("account_id", acc.ID),
		zap.String("component", component),
		zap.String(enumField, normalizeProbeDiagnosticEnum(enumValue)),
		zap.String("diagnostic_class", class),
		zap.String("result", "probe_not_ok"))
}

// probeRecoveryUpstreamWithDiag 在通用数据面链路上取 B 卡 Detailed 入口的失败诊断分类；
// 专用链路（Cursor Connect 会话型 / codebuddy / devin）与传输未配置仍走既有 probeUpstream，
// 探测分派、请求形状与次数逐字不变（这些链路不产出诊断分类）。
//
// Cursor 必须按形态二分，不能按 Platform 一刀切：Cursor Connect 会话型走原生 AgentRun
// （不产出本诊断，排除）；Cursor APIKey 反代型落回共享数据面（forced Chat Completions），
// 会产出诊断，必须走 Detailed 并保留与转发同源的 forced-CC 判据。
func (p *AccountHealthRecoveryProbeService) probeRecoveryUpstreamWithDiag(ctx context.Context, acc *Account) (bool, probeFailureClass, error) {
	if p.httpUpstream == nil || p.cfg == nil || acc == nil ||
		isCodeBuddyPlatformAccount(acc) || isCodeBuddyShadowAccount(acc) ||
		acc.Platform == PlatformDevin ||
		(acc.Platform == PlatformCursor && acc.IsCursorConnectSessionAccount()) {
		ok, err := p.probeUpstream(ctx, acc)
		return ok, "", err
	}
	forceChatCompletions := false
	if acc.Platform == PlatformCursor {
		// 与 probeCursorUpstream 的 OpenAI 兼容型分支同源判据，逐字复用转发侧 SSOT。
		forceChatCompletions = shouldForwardOpenAIResponsesViaRawChatCompletions(acc)
	}
	return p.probeUpstreamDataPlaneWithProtocolForModelDetailed(ctx, acc, "", forceChatCompletions)
}

// probeQuotaComponent 按 kind 执行额度探测（既有签名被既有测试直接调用，保持薄包装）。
//   - quota：底层真实额度查询（balance_probe / antigravity / cursor key）；
//   - actual：实际数据面调用；
//   - both：两项都做、都成功才算成功（R2）。
func (p *AccountHealthRecoveryProbeService) probeQuotaComponent(ctx context.Context, acc *Account, kind string) (bool, error) {
	ok, _, err := p.probeQuotaComponentWithDiag(ctx, acc, kind)
	return ok, err
}

// probeQuotaComponentWithDiag 与薄包装共用同一实现，额外沿调用链带出数据面失败分类；
// (bool, error) 与请求次数逐字不变。
func (p *AccountHealthRecoveryProbeService) probeQuotaComponentWithDiag(ctx context.Context, acc *Account, kind string) (bool, probeFailureClass, error) {
	if kind == recoveryKindActual || kind == "" {
		return p.probeRecoveryUpstreamWithDiag(ctx, acc)
	}
	quotaOK, diag, err := p.probeQuotaSignalWithDiag(ctx, acc)
	if err != nil {
		return false, diag, err
	}
	if kind != recoveryKindBoth {
		return quotaOK, diag, nil
	}
	if !quotaOK {
		// 短路保留 probeQuotaSignal 已获得的 diag：数据面失败有分类，专用额度观测无分类。
		return false, diag, nil
	}
	return p.probeRecoveryUpstreamWithDiag(ctx, acc)
}

// probeQuotaSignal 保持既有签名，薄包装丢弃 diag。
func (p *AccountHealthRecoveryProbeService) probeQuotaSignal(ctx context.Context, acc *Account) (bool, error) {
	ok, _, err := p.probeQuotaSignalWithDiag(ctx, acc)
	return ok, err
}

func (p *AccountHealthRecoveryProbeService) probeQuotaSignalWithDiag(ctx context.Context, acc *Account) (bool, probeFailureClass, error) {
	if acc.BalanceProbeConfig().Enabled {
		if p.balanceProbe == nil {
			return false, "", fmt.Errorf("balance probe service is not wired")
		}
		res, err := p.balanceProbe.Query(ctx, acc.ID)
		if err != nil {
			return false, "", err
		}
		if res == nil {
			return false, "", fmt.Errorf("balance probe returned nil result")
		}
		// 专用额度观测失败无数据面 diag：保持空分类，不新造分类。
		return res.Success && res.Valid && res.Remaining != nil && *res.Remaining > 0, "", nil
	}
	switch {
	case acc.Platform == PlatformAntigravity:
		if p.antigravityQuota == nil || p.antigravityTokens == nil {
			return false, "", fmt.Errorf("antigravity quota probe is not wired")
		}
		proxyURL := ""
		if acc.Proxy != nil {
			proxyURL = acc.Proxy.URL()
		}
		// 账号级停调由账号任一真实用户额度 bucket 证明；模型级恢复会单独传入精确 scope。
		ok, err := p.antigravityQuota.ProbeUserQuota(ctx, acc, proxyURL, "", p.antigravityTokens)
		return ok, "", err
	case acc.Platform == PlatformCursor && acc.QuotaKeyID != nil && *acc.QuotaKeyID > 0:
		if p.cursorEntry == nil {
			return false, "", fmt.Errorf("cursor quota probe is not wired")
		}
		info, err := p.cursorEntry.ProbeKeyQuota(ctx, *acc.QuotaKeyID)
		if err != nil {
			return false, "", err
		}
		ok, err := cursorQuotaObservationAvailable(info)
		return ok, "", err
	}
	// 无额度入口：退化为实际调用（用户裁定 5）。
	return p.probeRecoveryUpstreamWithDiag(ctx, acc)
}

func cursorQuotaObservationAvailable(info *KeyQuotaLookupInfo) (bool, error) {
	if info == nil {
		return false, fmt.Errorf("cursor quota observation is nil")
	}
	if info.Unit != "" && info.Unit != "usd_cent" {
		return false, fmt.Errorf("cursor quota observation has unknown unit %q", info.Unit)
	}
	if info.Unit == "usd_cent" && info.TodayRemainingCent == nil {
		return false, fmt.Errorf("cursor quota observation missing today_remaining")
	}
	snapshot := QuotaKeyUsageSnapshot{
		Total:              &info.Max,
		Used:               &info.Used,
		TodayRemainingCent: info.TodayRemainingCent,
		Unit:               info.Unit,
	}
	return !QuotaKeyUsageExhausted(snapshot), nil
}

func (p *AccountHealthRecoveryProbeService) rescheduleComponent(ctx context.Context, accountID int64, component string, gen int64, due time.Time) {
	if p == nil || p.accountRepo == nil {
		return
	}
	if _, err := p.accountRepo.RescheduleRecoveryProbeComponent(ctx, accountID, component, gen, due); err != nil {
		logger.L().Warn("account_recovery_reschedule_failed",
			zap.Int64("account_id", accountID), zap.String("component", component), zap.Error(err))
	}
}

// afterRecovered 复用既有恢复后副作用（冻结上界、渠道陈旧收敛）。
func (p *AccountHealthRecoveryProbeService) afterRecovered(accountID int64) {
	p.clearCandidateBound(accountID, "")
	if p.channelFreshness != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.channelFreshness.RefreshChannelFreshnessForAccount(ctx, accountID); err != nil {
			logger.L().Warn("account_recovery_channel_freshness_refresh_failed",
				zap.Int64("account_id", accountID), zap.Error(err))
		}
	}
	logger.L().Info("account_recovery_probe_recovered", zap.Int64("account_id", accountID))
}

// accountRecoveryProbeRepoAdapter 把 AccountRepository 适配为探测服务需要的窄接口。
//
// 为什么用适配器而不是把三个方法加进 AccountRepository 大接口：大接口有十余个测试桩，
// 加方法会让所有桩被迫实现探测原语；探测原语只在恢复通道使用，运行时用类型断言取用，
// 未实现时失败关闭（不探测）。
type accountRecoveryProbeRepoAdapter struct {
	AccountRepository
}

func (a accountRecoveryProbeRepoAdapter) ListProbeDueAccounts(ctx context.Context, now time.Time, limit int) ([]*Account, error) {
	if repo, ok := a.AccountRepository.(interface {
		ListProbeDueAccounts(ctx context.Context, now time.Time, limit int) ([]*Account, error)
	}); ok {
		return repo.ListProbeDueAccounts(ctx, now, limit)
	}
	return nil, ErrRecoveryLockUnavailable
}

func (a accountRecoveryProbeRepoAdapter) ClearRecoveryProbeComponent(ctx context.Context, accountID int64, component string, expectedGen int64) (bool, error) {
	if repo, ok := a.AccountRepository.(interface {
		ClearRecoveryProbeComponent(ctx context.Context, accountID int64, component string, expectedGen int64) (bool, error)
	}); ok {
		return repo.ClearRecoveryProbeComponent(ctx, accountID, component, expectedGen)
	}
	return false, ErrRecoveryLockUnavailable
}

func (a accountRecoveryProbeRepoAdapter) RescheduleRecoveryProbeComponent(ctx context.Context, accountID int64, component string, expectedGen int64, newDue time.Time) (bool, error) {
	if repo, ok := a.AccountRepository.(interface {
		RescheduleRecoveryProbeComponent(ctx context.Context, accountID int64, component string, expectedGen int64, newDue time.Time) (bool, error)
	}); ok {
		return repo.RescheduleRecoveryProbeComponent(ctx, accountID, component, expectedGen, newDue)
	}
	return false, ErrRecoveryLockUnavailable
}

func (a accountRecoveryProbeRepoAdapter) ListModelRateLimitProbeDue(ctx context.Context, now time.Time, limit int) ([]ModelProbeTask, error) {
	if repo, ok := a.AccountRepository.(interface {
		ListModelRateLimitProbeDue(ctx context.Context, now time.Time, limit int) ([]ModelProbeTask, error)
	}); ok {
		return repo.ListModelRateLimitProbeDue(ctx, now, limit)
	}
	return nil, ErrRecoveryLockUnavailable
}

func (a accountRecoveryProbeRepoAdapter) PatchModelRateLimitEntry(ctx context.Context, accountID int64, scope string, expectedGen int64, patch ModelProbePatch) (bool, error) {
	if repo, ok := a.AccountRepository.(interface {
		PatchModelRateLimitEntry(ctx context.Context, accountID int64, scope string, expectedGen int64, patch ModelProbePatch) (bool, error)
	}); ok {
		return repo.PatchModelRateLimitEntry(ctx, accountID, scope, expectedGen, patch)
	}
	return false, ErrRecoveryLockUnavailable
}

// acquireAccountProbeLock 获取账号级探测锁（三条探测路径共用）。
//
// 未注入恢复锁时（单实例部署或未接线）退回“无锁执行”，保持既有 marker 路径
// 的可用性；一旦注入了 Redis 锁，则争锁失败/后端不可用都返回 ok=false，
// 调用方本轮跳过该账号（批1-1）。
func (p *AccountHealthRecoveryProbeService) acquireAccountProbeLock(ctx context.Context, accountID int64, owner string) (func(), bool, error) {
	if p == nil || p.recoveryLock == nil {
		return func() {}, true, nil
	}
	key := fmt.Sprintf("recovery:probe:%d", accountID)
	ok, err := tryAcquireRedisLeaderLock(ctx, p.recoveryLock, key, owner, accountRecoveryProbeLockTTL)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	return func() { releaseRecoveryLock(p.recoveryLock, key, owner) }, true, nil
}
