//go:build unit

package service

// CNQuotaLifecycleService 单测（派发单 D-QL-001）。
//
// 覆盖：状态机四态迁移（确认耗尽/恢复/仍耗尽/不确定）、告警 fire/resolve、
// 失败关闭（探测失败绝不恢复、状态不变 + 保持停调）、恢复时间来源优先级
// （上游响应内 > 面板快照 > 未知兜底循环）、5 分钟循环节距、非管辖账号 no-op、
// TH/Kira 确认探针分类与请求形状。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/stretchr/testify/require"
)

// ---------- 固定时钟与夹具 ----------

var quotaLifecycleBase = time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)

func quotaLifecycleClock() func() time.Time {
	return func() time.Time { return quotaLifecycleBase }
}

func newQuotaLifecycleTHAccount(id int64) *Account {
	return &Account{
		ID: id, Platform: PlatformOther, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"api_key":       "sk-th-test",
			"base_url":      "https://tokenharbor.ai/v1",
			"model_mapping": map[string]any{"glm-test": "raw-model"},
		},
		Extra: map[string]any{
			TokenHarborPassSnapshotExtraKey: map[string]any{
				"has_pass":       true,
				"pass_name":      "Agent Pass",
				"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339), // 订阅续期日（≈28 天），不参与恢复判定
				"reset_at":       quotaLifecycleBase.Add(7 * 24 * time.Hour).UTC().Format(time.RFC3339),  // free-tier 真实额度周期重置时刻
				"plan_exhausted": true,
				"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
			},
		},
	}
}

func newQuotaLifecycleKiraAccount(id int64) *Account {
	return &Account{
		ID: id, Platform: PlatformOther, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"api_key":  "kira-test",
			"kira_jwt": "jwt-test",
			"base_url": "https://kiraai.vn/api/v1",
		},
		Extra: map[string]any{},
	}
}

// newQuotaLifecycleKiraAccountFullFreePool 构造显式模型映射全部为 kira- 前缀的 Kira
// 账号（免费池专号）：kiraMappingFreePoolOnly 应返回 true。
func newQuotaLifecycleKiraAccountFullFreePool(id int64) *Account {
	a := newQuotaLifecycleKiraAccount(id)
	a.Credentials["model_mapping"] = map[string]any{
		"kira-3.5-flash":     "kira-3.5-flash",
		"kira-4-flash":       "kira-4-flash",
		"kira-reasoner-mini": "kira-reasoner-mini",
	}
	return a
}

// newQuotaLifecycleKiraAccountMixedMapping 构造显式模型映射含非 kira- 前缀值的 Kira
// 账号：kiraMappingFreePoolOnly 应返回 false。
func newQuotaLifecycleKiraAccountMixedMapping(id int64) *Account {
	a := newQuotaLifecycleKiraAccount(id)
	a.Credentials["model_mapping"] = map[string]any{
		"kira-3.5-flash": "kira-3.5-flash",
		"qwen-3.8-flash": "qwen-3.8-flash",
	}
	return a
}

// newQuotaLifecycleDeepseekAccount 构造非 Kira 平台账号（deepseek）：base_url 非
// kiraai.vn，accountIsKiraBaseURL=false，落入非 Kira 分支。
func newQuotaLifecycleDeepseekAccount(id int64) *Account {
	return &Account{
		ID: id, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"api_key": "ds-test",
		},
		Extra: map[string]any{},
	}
}

// setFreshKiraVND 写入新鲜 VND 付费余额（cnQuotaLifecycleProviderOf=Kira 时平衡键路径）。
func setFreshKiraVND(account *Account, balance float64) {
	account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = balance
	account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] =
		quotaLifecycleBase.UTC().Format(time.RFC3339)
}

// ---------- fakes ----------

type quotaParkedRecord struct {
	until  time.Time
	reason string
}

type quotaLifecycleFakeRepo struct {
	AccountRepository
	mu         sync.Mutex
	accounts   map[int64]*Account
	parked     map[int64]quotaParkedRecord
	clearCalls int
	// 401 转交认证失败链的落点计数（G1-R2）。
	setErrorCalls int
	lastError     string
	// probeDueWrites 记录每次 lifecycle 状态写入落库的 probe_due_at（RFC3339 串）。
	// 用途：边沿触发「immediate due 至多一次/冻结代际」的可观测计数证据（并发/重启
	// 场景下断言 immediate 值只被写入一次）。
	probeDueWrites []string
	// updateExtraErr 注入持久化失败（检查单 #3）：非 nil 时 UpdateExtra 直接返回该
	// 错误且不落任何键，用于断言「落库失败 ⇒ 本次推进不成立」。
	updateExtraErr error
	// F3 恢复链内存态（单测用，镜像生产 SQL 语义）。
	f3Records    map[int64]*http403RecoveryRecord
	f3GenCounter map[int64]int64
	f3GlobalRev  map[int64]int64
	f3ClearCalls int
}

func newQuotaLifecycleFakeRepo(accounts ...*Account) *quotaLifecycleFakeRepo {
	r := &quotaLifecycleFakeRepo{
		accounts:     make(map[int64]*Account),
		parked:       make(map[int64]quotaParkedRecord),
		f3Records:    make(map[int64]*http403RecoveryRecord),
		f3GenCounter: make(map[int64]int64),
		f3GlobalRev:  make(map[int64]int64),
	}
	for _, a := range accounts {
		r.accounts[a.ID] = a
	}
	return r
}

func (r *quotaLifecycleFakeRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	a, ok := r.accounts[id]
	if !ok {
		return nil, errors.New("account not found")
	}
	return a, nil
}

func (r *quotaLifecycleFakeRepo) ListTempUnschedulableAccounts(_ context.Context, now time.Time, limit int) ([]*Account, error) {
	var out []*Account
	for _, a := range r.accounts {
		if rec, ok := r.parked[a.ID]; ok && rec.until.After(now) {
			out = append(out, a)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (r *quotaLifecycleFakeRepo) SetTempUnschedulable(_ context.Context, id int64, until time.Time, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.parked[id] = quotaParkedRecord{until: until, reason: reason}
	if a, ok := r.accounts[id]; ok {
		a.TempUnschedulableUntil = &until
		a.TempUnschedulableReason = reason
	}
	return nil
}

func (r *quotaLifecycleFakeRepo) ClearTempUnschedulable(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearCalls++
	delete(r.parked, id)
	if a, ok := r.accounts[id]; ok {
		a.TempUnschedulableUntil = nil
		a.TempUnschedulableReason = ""
	}
	return nil
}

// SetError 认证失败链原语（401 转交落点）：镜像生产 status=error + error_message +
// schedulable=false 字段效果，供 402 冻结 401 转交断言。
func (r *quotaLifecycleFakeRepo) SetError(_ context.Context, id int64, errorMsg string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setErrorCalls++
	r.lastError = errorMsg
	if a, ok := r.accounts[id]; ok {
		a.Status = StatusError
		a.ErrorMessage = errorMsg
		a.Schedulable = false
	}
	return nil
}

// ShortenTempUnschedulableIfOwned 实现 F4 受控缩短原语（派发单 C1-a-r3）：单条条件
// 缩短，镜像生产 SQL 的四条硬约束——① until>newUntil 且 reason 以 ownedReasonPrefix
// 前缀开头才缩短；② 非前缀拥有不动；③ newUntil>=现有 until 时 no-op（不延长）；
// ④ 不改 reason、不清除其他字段。返回是否实际缩短。
func (r *quotaLifecycleFakeRepo) ShortenTempUnschedulableIfOwned(_ context.Context, id int64, newUntil time.Time, ownedReasonPrefix string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.parked[id]
	if !ok {
		return false, nil
	}
	if !rec.until.After(newUntil) || !strings.HasPrefix(rec.reason, ownedReasonPrefix) {
		return false, nil
	}
	r.parked[id] = quotaParkedRecord{until: newUntil, reason: rec.reason}
	if a, ok := r.accounts[id]; ok {
		u := newUntil
		a.TempUnschedulableUntil = &u
		// 约束 ④：reason 不变。
	}
	return true, nil
}

func (r *quotaLifecycleFakeRepo) UpdateExtra(_ context.Context, id int64, updates map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateExtraErr != nil {
		return r.updateExtraErr
	}
	a, ok := r.accounts[id]
	if !ok {
		return errors.New("account not found")
	}
	// 经 MergeExtra 走 account 自身 RWMutex 写边界，与生产读方 SnapshotExtra()
	// 的 RLock 处于同一锁边界，消除 -race 下 concurrent map 读写竞态（派发单
	// RACE-R2：写端原 a.Extra[k] = v 无锁直写 → 收进同一锁边界）。
	a.MergeExtra(updates)
	if raw, ok := updates[cnQuotaLifecycleExtraKey]; ok {
		if m, ok := raw.(map[string]any); ok {
			if due, ok := m["probe_due_at"].(string); ok {
				r.probeDueWrites = append(r.probeDueWrites, due)
			}
		}
	}
	return nil
}

// probeDueWriteCount 返回 probe_due_at 被写入为 want 的次数（边沿触发计数证据）。
func (r *quotaLifecycleFakeRepo) probeDueWriteCount(want string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	for _, v := range r.probeDueWrites {
		if v == want {
			n++
		}
	}
	return n
}

// updateExtraWrites 返回已落库的 probe_due_at 写入总次数（注入失败路径下该计数不增）。
func (r *quotaLifecycleFakeRepo) probeDueWriteTotal() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.probeDueWrites)
}

// setUpdateExtraErr 切换 UpdateExtra 的失败注入（nil = 恢复正常写入）。
func (r *quotaLifecycleFakeRepo) setUpdateExtraErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateExtraErr = err
}

func (r *quotaLifecycleFakeRepo) parkedUntil(id int64) (time.Time, bool) {
	rec, ok := r.parked[id]
	return rec.until, ok
}

func (r *quotaLifecycleFakeRepo) parkedReason(id int64) string {
	return r.parked[id].reason
}

// ---- http403RecoveryRepo 窄面实现（单测内存态，镜像生产 SQL 的 CAS 三条件语义） ----

func (r *quotaLifecycleFakeRepo) AllocHTTP403Generation(_ context.Context, accountID int64) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.f3GenCounter[accountID]++
	return r.f3GenCounter[accountID], nil
}

func (r *quotaLifecycleFakeRepo) Mark403PausedWithRecovery(_ context.Context, accountID int64, until time.Time, generation int64, reason string, errorMsg string, tempUnschedulable *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.accounts[accountID]
	if !ok {
		return errors.New("account not found")
	}
	a.Status = StatusError
	a.ErrorMessage = errorMsg
	a.Schedulable = false
	if tempUnschedulable != nil {
		u := *tempUnschedulable
		a.TempUnschedulableUntil = &u
		a.TempUnschedulableReason = http403RecoveryTempUnschedulableReasonPrefix + reason
	}
	r.f3GlobalRev[accountID]++
	r.f3Records[accountID] = &http403RecoveryRecord{
		Until:         until.UTC().Format(time.RFC3339),
		Generation:    generation,
		Reason:        reason,
		Owner:         http403RecoveryOwnerF3,
		StateRevision: r.f3GlobalRev[accountID],
	}
	// 经 MergeExtra 走 account 自身 RWMutex 写边界，与 SnapshotExtra 的 RLock
	// 同一锁边界（派发单 RACE-R2：同形态夹具写收口）。
	a.MergeExtra(map[string]any{
		http403RecoveryExtraKey: map[string]any{
			"until":          until.UTC().Format(time.RFC3339),
			"generation":     generation,
			"reason":         reason,
			"owner":          http403RecoveryOwnerF3,
			"state_revision": r.f3GlobalRev[accountID],
		},
		schedStateRevisionExtraKey: r.f3GlobalRev[accountID],
	})
	return nil
}

func (r *quotaLifecycleFakeRepo) ClearHTTP403RecoveryIfOwned(_ context.Context, accountID int64, generation int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.f3Records[accountID]
	if !ok {
		return false, nil
	}
	global := r.f3GlobalRev[accountID]
	if rec.Generation != generation || rec.Owner != http403RecoveryOwnerF3 || rec.StateRevision != global {
		return false, nil
	}
	delete(r.f3Records, accountID)
	r.f3GlobalRev[accountID]++
	r.f3ClearCalls++
	if a := r.accounts[accountID]; a != nil {
		a.Status = StatusActive
		a.ErrorMessage = ""
		a.Schedulable = true
		// 经 MutateExtra 走 account 自身 RWMutex 写边界（删键+置键原子，同锁边界）。
		a.MutateExtra(func(extra map[string]any) {
			delete(extra, http403RecoveryExtraKey)
			extra[schedStateRevisionExtraKey] = r.f3GlobalRev[accountID]
		})
	}
	return true, nil
}

func (r *quotaLifecycleFakeRepo) TransitionHTTP403RecoveryTo(_ context.Context, accountID int64, generation int64, target HTTP403TransitionTarget) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.f3Records[accountID]
	if !ok {
		return false, nil
	}
	global := r.f3GlobalRev[accountID]
	if rec.Generation != generation || rec.Owner != http403RecoveryOwnerF3 || rec.StateRevision != global {
		return false, nil
	}
	delete(r.f3Records, accountID)
	r.f3GlobalRev[accountID]++
	if a := r.accounts[accountID]; a != nil {
		a.Status = target.Status
		a.ErrorMessage = target.ErrorMessage
		a.Schedulable = target.Schedulable
		if target.TempUnschedulableUntil != nil {
			u := *target.TempUnschedulableUntil
			a.TempUnschedulableUntil = &u
		} else if strings.HasPrefix(a.TempUnschedulableReason, http403RecoveryTempUnschedulableReasonPrefix) {
			a.TempUnschedulableUntil = nil
		}
		if target.TempUnschedulableReason != nil {
			a.TempUnschedulableReason = *target.TempUnschedulableReason
		} else if strings.HasPrefix(a.TempUnschedulableReason, http403RecoveryTempUnschedulableReasonPrefix) {
			a.TempUnschedulableReason = ""
		}
		// 经 MutateExtra 走 account 自身 RWMutex 写边界（同锁边界收口）。
		a.MutateExtra(func(extra map[string]any) {
			delete(extra, http403RecoveryExtraKey)
			extra[schedStateRevisionExtraKey] = r.f3GlobalRev[accountID]
		})
	}
	return true, nil
}

func (r *quotaLifecycleFakeRepo) ListHTTP403RecoveryDueAccounts(_ context.Context, now time.Time, limit int) ([]*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 {
		limit = 200
	}
	type due struct {
		id    int64
		until time.Time
	}
	var ds []due
	for id, rec := range r.f3Records {
		t, err := time.Parse(time.RFC3339, rec.Until)
		if err != nil {
			continue
		}
		if !t.After(now) {
			ds = append(ds, due{id: id, until: t})
		}
	}
	sort.Slice(ds, func(i, j int) bool {
		if ds[i].until.Equal(ds[j].until) {
			return ds[i].id < ds[j].id
		}
		return ds[i].until.Before(ds[j].until)
	})
	var out []*Account
	for _, d := range ds {
		if a, ok := r.accounts[d.id]; ok {
			out = append(out, a)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (r *quotaLifecycleFakeRepo) UpdateHTTP403RecoveryUntil(_ context.Context, accountID int64, generation int64, newUntil time.Time, reason string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.f3Records[accountID]
	if !ok {
		return false, nil
	}
	global := r.f3GlobalRev[accountID]
	if rec.Generation != generation || rec.Owner != http403RecoveryOwnerF3 || rec.StateRevision != global {
		return false, nil
	}
	r.f3GlobalRev[accountID]++
	rec.Until = newUntil.UTC().Format(time.RFC3339)
	rec.Reason = reason
	rec.StateRevision = r.f3GlobalRev[accountID]
	if a := r.accounts[accountID]; a != nil {
		// 经 MergeExtra 走 account 自身 RWMutex 写边界（同锁边界收口）。
		a.MergeExtra(map[string]any{
			http403RecoveryExtraKey: map[string]any{
				"until":          rec.Until,
				"generation":     rec.Generation,
				"reason":         rec.Reason,
				"owner":          rec.Owner,
				"state_revision": rec.StateRevision,
			},
			schedStateRevisionExtraKey: r.f3GlobalRev[accountID],
		})
	}
	return true, nil
}

func (r *quotaLifecycleFakeRepo) RemoveHTTP403RecoveryRecord(_ context.Context, accountID int64, generation int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.f3Records[accountID]
	if !ok || rec.Generation != generation {
		return false, nil
	}
	delete(r.f3Records, accountID)
	r.f3GlobalRev[accountID]++
	if a := r.accounts[accountID]; a != nil {
		// 经 MutateExtra 走 account 自身 RWMutex 写边界（删键+置键原子，同锁边界收口）。
		a.MutateExtra(func(extra map[string]any) {
			delete(extra, http403RecoveryExtraKey)
			extra[schedStateRevisionExtraKey] = r.f3GlobalRev[accountID]
		})
	}
	return true, nil
}

func (r *quotaLifecycleFakeRepo) ListLegacyHTTP403ErrorAccounts(_ context.Context, limit int) ([]*Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 {
		limit = 200
	}
	const prefix = "Access forbidden (403):"
	var ids []int64
	for id, a := range r.accounts {
		if a.Status == StatusError && strings.HasPrefix(a.ErrorMessage, prefix) {
			if _, has := r.f3Records[id]; has {
				continue
			}
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []*Account
	for _, id := range ids {
		if a, ok := r.accounts[id]; ok {
			out = append(out, a)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

type fakeQuotaAlertStore struct {
	mu     sync.Mutex
	events []*OpsAlertEvent
	nextID int64
}

func (f *fakeQuotaAlertStore) CreateAlertEvent(_ context.Context, e *OpsAlertEvent) (*OpsAlertEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	cp := *e
	cp.ID = f.nextID
	if cp.FiredAt.IsZero() {
		cp.FiredAt = time.Now()
	}
	f.events = append(f.events, &cp)
	return &cp, nil
}

func (f *fakeQuotaAlertStore) GetActiveQuotaAlert(_ context.Context, dims map[string]any) (*OpsAlertEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ev := range f.events {
		if ev.Status == OpsAlertStatusFiring && dimensionsMatch(ev.Dimensions, dims) {
			return ev, nil
		}
	}
	return nil, nil
}

func (f *fakeQuotaAlertStore) ResolveQuotaAlertOnRecovery(_ context.Context, dims map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ev := range f.events {
		if ev.Status == OpsAlertStatusFiring && dimensionsMatch(ev.Dimensions, dims) {
			now := time.Now()
			ev.Status = OpsAlertStatusResolved
			ev.ResolvedAt = &now
			return nil
		}
	}
	return nil
}

func (f *fakeQuotaAlertStore) firingEvents(dims map[string]any) []*OpsAlertEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*OpsAlertEvent
	for _, ev := range f.events {
		if ev.Status == OpsAlertStatusFiring && dimensionsMatch(ev.Dimensions, dims) {
			out = append(out, ev)
		}
	}
	return out
}

func (f *fakeQuotaAlertStore) resolvedEvents(dims map[string]any) []*OpsAlertEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*OpsAlertEvent
	for _, ev := range f.events {
		if ev.Status == OpsAlertStatusResolved && dimensionsMatch(ev.Dimensions, dims) {
			out = append(out, ev)
		}
	}
	return out
}

func quotaAlertDimsFor(accountID int64) map[string]any {
	return map[string]any{freshnessDimKind: quotaExhaustedAlertKind, freshnessDimAccountID: accountID}
}

type fakeQuotaSnapshotRefresher struct {
	mu    sync.Mutex
	calls int
}

func (f *fakeQuotaSnapshotRefresher) RefreshCNQuotaSnapshot(_ context.Context, _ *Account) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return nil
}

// newQuotaLifecycleTestService 组装被测服务（探针默认走 override，计数可控）。
type quotaProbeController struct {
	mu      sync.Mutex
	outcome quotaProbeOutcome
	err     error
	calls   int
	// completionClass / completionCalls：402 冻结到期探针（完成级 ping）的注入响应
	// 类别与调用计数（G1-R2）。空类别默认 = 仍 402（保持冻结，与既有 G1 基线一致）。
	completionClass f3ProbeResponseClass
	completionCalls int
}

func (c *quotaProbeController) probe(_ context.Context, _ *Account) (quotaProbeOutcome, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.outcome, c.err
}

// completionProbe 完成级到期探针替身（只用于 402 来源冻结；维度冻结走 probe）。
func (c *quotaProbeController) completionProbe(_ context.Context, _ *Account) (f3ProbeResponseClass, int, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completionCalls++
	cls := c.completionClass
	if cls == "" {
		cls = f3ProbeQuota402
	}
	switch cls {
	case f3ProbeRecovered2xx:
		return cls, http.StatusOK, []byte("{}"), nil
	case f3ProbeAuth401:
		return cls, http.StatusUnauthorized, []byte(`{"error":{"message":"invalid api key"}}`), nil
	case f3ProbeTransient:
		return cls, http.StatusServiceUnavailable, nil, errors.New("simulated transport failure")
	default:
		return cls, http.StatusPaymentRequired, []byte(`{"error":{"message":"insufficient VND"}}`), nil
	}
}

func (c *quotaProbeController) setCompletionClass(cls f3ProbeResponseClass) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.completionClass = cls
}

func newQuotaLifecycleTestService(repo *quotaLifecycleFakeRepo, alerts *fakeQuotaAlertStore, probe *quotaProbeController) *CNQuotaLifecycleService {
	svc := NewCNQuotaLifecycleService(repo, &recordingHTTPUpstream{}, &config.Config{}, alerts)
	svc.SetQuotaLifecycleClock(quotaLifecycleClock())
	svc.SetQuotaProbeOverride(probe.probe)
	svc.SetQuotaCompletionProbeOverride(probe.completionProbe)
	return svc
}

// ---------- 入口：确认耗尽 ----------

// 确认探针属实 → 停调至官方恢复时间（TH free-tier reset_at，非订阅续期日 renews_at）+ fire 告警 + 状态落库。
func TestQuotaLifecycleOnUpstreamConfirmedParksToOfficialRecoveryAndFiresAlert(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	err := svc.OnUpstreamQuotaExhausted(context.Background(), account, "Your Pass allowance for this period is used")
	require.NoError(t, err)

	// 1) 确认探针恰好一次。
	require.Equal(t, 1, probe.calls)
	// 2) 停调到期 = 官方恢复时间（th_pass_snapshot.reset_at，非订阅续期日 renews_at），非滚动冷却。
	until, ok := repo.parkedUntil(207)
	require.True(t, ok, "confirmed exhaustion must park the account")
	resetAt, _ := time.Parse(time.RFC3339, quotaLifecycleBase.Add(7*24*time.Hour).UTC().Format(time.RFC3339))
	require.Equal(t, resetAt, until)
	require.True(t, strings.HasPrefix(repo.parkedReason(207), cnQuotaExhaustedReasonPrefix))
	// 3) 告警 fire（kind=quota_exhausted，账号级维度）且恰好一条。
	fired := alerts.firingEvents(quotaAlertDimsFor(207))
	require.Len(t, fired, 1)
	require.Equal(t, OpsAlertStatusFiring, fired[0].Status)
	require.Equal(t, quotaAlertSeverity, fired[0].Severity)
	// 4) 状态落库：exhausted + recovery_at=reset_at（非 renews_at）+ 来源 snapshot。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
	require.Equal(t, resetAt.UTC().Format(time.RFC3339), st.RecoveryAt)
	require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
	require.Equal(t, cnQuotaLifecycleProbeExhausted, st.LastProbeOutcome)
}

// 确认探针成功（瞬时信号）→ 不停调不告警，保持现状。
func TestQuotaLifecycleOnUpstreamProbeRecoveredNoStateChange(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeRecovered}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	err := svc.OnUpstreamQuotaExhausted(context.Background(), account, "Your Pass allowance for this period is used")
	require.NoError(t, err)

	_, parked := repo.parkedUntil(207)
	require.False(t, parked, "transient signal must not park")
	require.Empty(t, alerts.events, "transient signal must not fire alert")
	_, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.False(t, ok, "transient signal must not persist lifecycle state")
}

// 探测不确定 → 失败关闭：不动现状态（绝不停调也绝不恢复）+ fire 告警 + 进 5 分钟循环。
func TestQuotaLifecycleOnUpstreamUncertainFailsClosed(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeUncertain, err: errors.New("transport timeout")}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	err := svc.OnUpstreamQuotaExhausted(context.Background(), account, "")
	require.NoError(t, err)

	// 失败关闭：状态不变——未停调（不 Set 也不 Clear）。
	_, parked := repo.parkedUntil(207)
	require.False(t, parked, "uncertain probe must not park the account")
	require.Zero(t, repo.clearCalls)
	// 告警 fire。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
	// 状态登记 uncertain，进入 5 分钟循环（进程内跟踪）。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateUncertain, st.State)
	require.Equal(t, cnQuotaLifecycleProbeUncertain, st.LastProbeOutcome)
	svc.mu.Lock()
	_, tracked := svc.tracked[207]
	svc.mu.Unlock()
	require.True(t, tracked, "uncertain account must enter the 5-minute loop")
}

// ---------- sweep：恢复 / 仍耗尽 / 不确定 ----------

// 到期确认探针成功 → 清停调 + resolve 告警 + 刷新快照 + 状态墓碑。
func TestQuotaLifecycleSweepRecoveredClearsParkResolvesAlertRefreshesSnapshot(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	past := quotaLifecycleBase.Add(-time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state": cnQuotaLifecycleStateExhausted, "recovery_at": past.UTC().Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, quotaLifecycleBase.Add(24*time.Hour), cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	require.NoError(t, alerts.ResolveQuotaAlertOnRecovery(context.Background(), quotaAlertDimsFor(207))) // no-op 预热
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: past,
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeRecovered}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)
	refresher := &fakeQuotaSnapshotRefresher{}
	svc.SetQuotaSnapshotRefresher(refresher)

	err = svc.RunRecoverySweep(context.Background())
	require.NoError(t, err)

	// 1) 清停调。
	require.Equal(t, 1, repo.clearCalls)
	_, parked := repo.parkedUntil(207)
	require.False(t, parked)
	// 2) 告警 resolve。
	require.Len(t, alerts.resolvedEvents(quotaAlertDimsFor(207)), 1)
	require.Empty(t, alerts.firingEvents(quotaAlertDimsFor(207)))
	// 3) 快照刷新。
	require.Equal(t, 1, refresher.calls)
	// 4) 状态墓碑 recovered。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateRecovered, st.State)
	require.Equal(t, cnQuotaLifecycleProbeRecovered, st.LastProbeOutcome)
}

// 到期确认探针仍耗尽 → 保持停调（park 已过期则按 L4 续停）+ 告警保持 firing。
func TestQuotaLifecycleSweepStillExhaustedKeepsParked(t *testing.T) {
	account := newQuotaLifecycleKiraAccount(208)
	past := quotaLifecycleBase.Add(-time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state": cnQuotaLifecycleStateExhausted, "recovery_at": past.UTC().Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(208), FiredAt: past,
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)
	// 候选来自此前不确定循环的进程内跟踪（park 已过期的续停场景）。
	svc.track(208)

	err = svc.RunRecoverySweep(context.Background())
	require.NoError(t, err)

	// 1) 不清除停调，反而按每日重置续停。
	require.Zero(t, repo.clearCalls)
	until, ok := repo.parkedUntil(208)
	require.True(t, ok, "still-exhausted must (re-)park until next daily reset")
	require.Equal(t, kiraNextDailyReset(quotaLifecycleBase), until)
	// 2) 告警保持 firing（未 resolve）。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(208)), 1)
	require.Empty(t, alerts.resolvedEvents(quotaAlertDimsFor(208)))
	// 3) 状态仍是 exhausted，探针结果落库。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
	require.Equal(t, cnQuotaLifecycleProbeExhausted, st.LastProbeOutcome)
}

// 探测失败路径（sweep 侧不确定）→ 失败关闭：状态不变 + 保持停调，绝不恢复。
func TestQuotaLifecycleSweepProbeFailureNeverRecovers(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	past := quotaLifecycleBase.Add(-time.Hour)
	future := quotaLifecycleBase.Add(24 * time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state": cnQuotaLifecycleStateExhausted, "recovery_at": past.UTC().Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, future, cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: past,
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeUncertain, err: errors.New("upstream 5xx")}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	err = svc.RunRecoverySweep(context.Background())
	require.NoError(t, err)

	// 失败关闭：状态不变 + 保持停调（停调到期不被缩短也不被清除）。
	require.Zero(t, repo.clearCalls, "probe failure must never recover the account")
	until, parked := repo.parkedUntil(207)
	require.True(t, parked, "probe failure must keep the account parked")
	require.Equal(t, future, until)
	// 告警保持 firing。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
	require.Empty(t, alerts.resolvedEvents(quotaAlertDimsFor(207)))
	// 探针结果登记 uncertain，5 分钟后再次确认。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleProbeUncertain, st.LastProbeOutcome)
}

// ---------- 恢复时间来源优先级（L4） ----------

func TestQuotaLifecycleRecoveryTimeSourcePriority(t *testing.T) {
	upstreamReset := quotaLifecycleBase.Add(48 * time.Hour).UTC().Format(time.RFC3339)

	t.Run("upstream message beats TH snapshot", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		msg := "Your Pass allowance for this period is used; resets at " + upstreamReset
		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, msg))

		until, ok := repo.parkedUntil(207)
		require.True(t, ok)
		want, _ := time.Parse(time.RFC3339, upstreamReset)
		require.Equal(t, want, until, "upstream response reset time must win over panel snapshot")
		st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.Equal(t, cnQuotaRecoverySourceUpstream, st.RecoverySource)
	})

	t.Run("TH snapshot reset_at when no upstream time", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, "Your Pass allowance for this period is used"))

		until, ok := repo.parkedUntil(207)
		require.True(t, ok)
		want, _ := time.Parse(time.RFC3339, quotaLifecycleBase.Add(7*24*time.Hour).UTC().Format(time.RFC3339))
		require.Equal(t, want, until)
		st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
	})

	t.Run("TH without reset_at registers unknown and uses far-future placeholder", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		delete(account.Extra, TokenHarborPassSnapshotExtraKey) // 无 th_pass_snapshot（无 reset_at → 免费链 7 天滚动无精确时刻）
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, ""))

		until, ok := repo.parkedUntil(207)
		require.True(t, ok)
		require.Equal(t, quotaLifecycleBase.Add(quotaLifecycleUnknownRecoveryPlaceholder), until,
			"unknown recovery time must use the far-future placeholder")
		st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.Equal(t, "", st.RecoveryAt, "unknown recovery time must be registered as unknown")
		require.Equal(t, cnQuotaRecoverySourceUnknown, st.RecoverySource)
	})

	t.Run("Kira daily reset in Vietnam timezone", func(t *testing.T) {
		account := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, "Insufficient VND wallet balance (0 VND remaining)"))

		until, ok := repo.parkedUntil(208)
		require.True(t, ok)
		require.Equal(t, kiraNextDailyReset(quotaLifecycleBase), until,
			"Kira free pool must park until next daily reset (Vietnam timezone)")
		st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
	})

	t.Run("Kira upstream message time beats daily reset", func(t *testing.T) {
		account := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, "quota exhausted, resets at "+upstreamReset))

		until, ok := repo.parkedUntil(208)
		require.True(t, ok)
		want, _ := time.Parse(time.RFC3339, upstreamReset)
		require.Equal(t, want, until)
		st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.Equal(t, cnQuotaRecoverySourceUpstream, st.RecoverySource)
	})
}

// ---------- TH 恢复来源 = free-tier reset_at（D-QLM-007 §1）----------

// TH 快照 reset_at 含未来值 → recovery_at=reset_at、source=snapshot（不采用 renews_at）。
func TestQuotaLifecycleTHResetAtFutureParksToResetAt(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, "Your Pass allowance for this period is used"))

	until, ok := repo.parkedUntil(207)
	require.True(t, ok)
	want, _ := time.Parse(time.RFC3339, quotaLifecycleBase.Add(7*24*time.Hour).UTC().Format(time.RFC3339))
	require.Equal(t, want, until, "TH recovery must use free-tier reset_at, not subscription renews_at")
	st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.Equal(t, want.UTC().Format(time.RFC3339), st.RecoveryAt)
	require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
}

// TH 快照 reset_at 已过期且 plan_exhausted=true → 登记 unknown，走 5 分钟兜底循环。
func TestQuotaLifecycleTHResetAtExpiredFallsToUnknown(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	expired := quotaLifecycleBase.Add(-time.Hour)
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"pass_name":      "Agent Pass",
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       expired.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, "Your Pass allowance for this period is used"))

	until, ok := repo.parkedUntil(207)
	require.True(t, ok)
	require.Equal(t, quotaLifecycleBase.Add(quotaLifecycleUnknownRecoveryPlaceholder), until,
		"expired reset_at with plan_exhausted must fall to the unknown far-future placeholder")
	st, _ := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.Equal(t, "", st.RecoveryAt, "expired reset_at must register unknown recovery time")
	require.Equal(t, cnQuotaRecoverySourceUnknown, st.RecoverySource)
}

// ---------- TH 存量收敛（D-QLM-007 §2）----------

// 存量收敛（cur 早于新 reset_at，D-QLM-012 §2 单调守卫下仅此形态才收敛）：
// 账号 extra 已存 renewsAt 口径的 recovery_at 且早于新快照 reset_at，刷新后
// 快照带 plan_exhausted=true + 新 reset_at，则 recovery_at 被改写为 reset_at。
func TestQuotaLifecycleTHStockRecoveryConvergesRenewsAtToResetAt(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	// 模拟线上存量：历史按 renewsAt 写入的 recovery_at（早于新窗口 reset_at）。
	oldRenewsAt := quotaLifecycleBase.Add(3 * 24 * time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":              cnQuotaLifecycleStateExhausted,
		"recovery_at":        oldRenewsAt.UTC().Format(time.RFC3339),
		"recovery_source":    cnQuotaRecoverySourceSnapshot,
		"last_probe_at":      quotaLifecycleBase.Format(time.RFC3339),
		"last_probe_outcome": cnQuotaLifecycleProbeExhausted,
		"updated_at":         quotaLifecycleBase.Format(time.RFC3339),
	}
	// 刷新后快照带 plan_exhausted=true + 新 reset_at（7 天窗口，比残留值晚）。
	newResetAt := quotaLifecycleBase.Add(7 * 24 * time.Hour)
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"pass_name":      "Agent Pass",
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       newResetAt.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	svc.convergeTHStockRecovery(context.Background(), account)

	// 既存的 renewsAt 口径 recovery_at 必须被收敛到最新 reset_at。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.NotEqual(t, oldRenewsAt.UTC().Format(time.RFC3339), st.RecoveryAt,
		"stale renewsAt-based recovery_at must be overwritten")
	require.Equal(t, newResetAt.UTC().Format(time.RFC3339), st.RecoveryAt,
		"recovery_at must converge from old renewsAt to the latest reset_at")
	require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
}

// 存量收敛边界：plan_exhausted=true 且 reset_at 已过期，且 lifecycle 残留的
// recovery_at 本身也已过期（或为空）→ 无残留可清，维持现状语义不变
// （不把过期 reset_at 写回 recovery_at，残留已过期时 unknown 循环本就按期推进）。
func TestQuotaLifecycleTHStockRecoverySkipsExpiredResetAt(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	expiredResidual := quotaLifecycleBase.Add(-time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":       cnQuotaLifecycleStateExhausted,
		"recovery_at": expiredResidual.UTC().Format(time.RFC3339),
		"updated_at":  quotaLifecycleBase.Format(time.RFC3339),
	}
	expired := quotaLifecycleBase.Add(-time.Hour)
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"reset_at":       expired.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
	}
	repo := newQuotaLifecycleFakeRepo(account)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	svc.convergeTHStockRecovery(context.Background(), account)

	// 过期 reset_at 且残留 recovery_at 本身已过期：无残留可清，recovery_at 保持
	// 不变（维持现状语义，交由 unknown 兜底循环）。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, expiredResidual.UTC().Format(time.RFC3339), st.RecoveryAt,
		"expired reset_at must not be written back as recovery_at")
}

// 存量收敛回归（D-QLM-016 d）：reset_at 已过期/缺失但 lifecycle 残留未来的
// recovery_at → converge 对 repo 零写入（写侧清理已删除，残留由 sweep 读侧判定
// 推进，见 TestQuotaLifecycleSweepProbesTHResidualMismatch...）。
func TestQuotaLifecycleTHStockRecoveryExpiredResetAtWritesNothing(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	// 残留：旧口径 renewsAt（≈28 天后，在未来）。
	oldRenewsAt := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":       cnQuotaLifecycleStateExhausted,
		"recovery_at": oldRenewsAt.UTC().Format(time.RFC3339),
		"updated_at":  quotaLifecycleBase.Format(time.RFC3339),
	}
	// 快照：plan_exhausted=true 但 reset_at 已过期。
	expired := quotaLifecycleBase.Add(-time.Hour)
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"reset_at":       expired.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
	}
	repo := newQuotaLifecycleFakeRepo(account)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	svc.convergeTHStockRecovery(context.Background(), account)

	// 零写入回归断言：残留 recovery_at 原样保留、repo 与内存一致、无 unknown 改写。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, oldRenewsAt.UTC().Format(time.RFC3339), st.RecoveryAt,
		"converge must not clear the residual recovery_at (zero-write on expired reset_at)")
	require.Equal(t, oldRenewsAt.UTC().Format(time.RFC3339), repo.accounts[207].Extra[cnQuotaLifecycleExtraKey].(map[string]any)["recovery_at"],
		"converge must write nothing to the repo on expired reset_at")
}

// 存量收敛守卫（D-QLM-012 §2 单调）：cur recovery_at 已晚于快照 reset_at →
// 不改写（官方 reset_at 随窗口单调递增，cur 更晚只可能是并发旧快照后写）。
func TestQuotaLifecycleTHStockRecoveryNeverRollsBackLaterRecovery(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	// cur：确认路径已写入的新官方恢复时间（比刷新链旧快照的 reset_at 晚）。
	curRecoveryAt := quotaLifecycleBase.Add(14 * 24 * time.Hour)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":       cnQuotaLifecycleStateExhausted,
		"recovery_at": curRecoveryAt.UTC().Format(time.RFC3339),
		"updated_at":  quotaLifecycleBase.Format(time.RFC3339),
	}
	// 并发旧快照：reset_at 早于 cur。
	oldResetAt := quotaLifecycleBase.Add(7 * 24 * time.Hour)
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"reset_at":       oldResetAt.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
	}
	repo := newQuotaLifecycleFakeRepo(account)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	svc.convergeTHStockRecovery(context.Background(), account)

	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, curRecoveryAt.UTC().Format(time.RFC3339), st.RecoveryAt,
		"later recovery_at must never be rolled back to an older snapshot reset_at")
}

// ---------- 5 分钟循环节距 ----------

func TestQuotaLifecycleSweepUnknownRecoveryLoopCadence(t *testing.T) {
	build := func(t *testing.T, lastProbeAt time.Time) (*CNQuotaLifecycleService, *quotaProbeController, *quotaLifecycleFakeRepo) {
		t.Helper()
		account := newQuotaLifecycleTHAccount(207)
		delete(account.Extra, TokenHarborPassSnapshotExtraKey)
		account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
			"state":         cnQuotaLifecycleStateExhausted,
			"recovery_at":   "", // 恢复时间未知 → 5 分钟兜底循环
			"last_probe_at": lastProbeAt.UTC().Format(time.RFC3339),
		}
		repo := newQuotaLifecycleFakeRepo(account)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207,
			quotaLifecycleBase.Add(quotaLifecycleUnknownRecoveryPlaceholder), cnQuotaExhaustedReasonPrefix))
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeUncertain, err: errors.New("still uncertain")}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)
		return svc, probe, repo
	}

	t.Run("probes after 5 minutes elapsed", func(t *testing.T) {
		svc, probe, _ := build(t, quotaLifecycleBase.Add(-6*time.Minute))
		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls, "unknown-recovery accounts must be re-probed every 5 minutes")
	})

	t.Run("skips within 5 minutes of last probe", func(t *testing.T) {
		svc, probe, _ := build(t, quotaLifecycleBase.Add(-time.Minute))
		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Zero(t, probe.calls, "must not re-probe within the 5-minute cadence")
	})

	t.Run("skips when official recovery time is still in the future", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
			"state":       cnQuotaLifecycleStateExhausted,
			"recovery_at": quotaLifecycleBase.Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}
		repo := newQuotaLifecycleFakeRepo(account)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, quotaLifecycleBase.Add(24*time.Hour), cnQuotaExhaustedReasonPrefix))
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Zero(t, probe.calls, "must not probe before the official recovery time")
		require.Zero(t, repo.clearCalls)
	})
}

// sweep 读侧矛盾判定六向断言（D-QLM-016 a/b/c + D-QLM-017 来源允许清单收窄 +
// D-QLM-018 第三形态 + D-QLM-021 第三形态去 pe 前提）：lifecycle 残留未来
// recovery_at（旧口径 renewsAt 存量）且快照侧 reset_at 呈矛盾形态之一 → 快照与
// 恢复时间自相矛盾，probeDue=false 仍被 sweep 选中探针（unknown 确认循环可达）。
// 矛盾形态：reset_at 已过期（016，要求 pe=true）或停调时刻晚于未来 reset_at
// （018/021，时间矛盾独立成立、pe 值不作前提）；来源按显式允许清单只认 snapshot
// （旧 renewsAt 存量唯一来源）——upstream（L4 最权威）与未知来源（如 "mystery"，
// 覆盖任意未知/未来新增 RecoverySource）不触发；pe=false 不触发的是第一/二形态
// （过期 reset_at 负控，021）；cur 早于未来 reset_at 属 converge 正常收敛域，
// 不触发。
func TestQuotaLifecycleSweepProbesTHResidualMismatch(t *testing.T) {
	// newResidualAccount 构造「残留未来 recovery_at + 过期 reset_at」的停调 TH 账号；
	// 供 018 用例经 overrideResetAt/overrideRecoveryAt 覆写为矛盾第三形态。
	newResidualAccount := func(id int64, source string, planExhausted bool) *Account {
		account := newQuotaLifecycleTHAccount(id)
		account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
			"state":           cnQuotaLifecycleStateExhausted,
			"recovery_at":     quotaLifecycleBase.Add(28 * 24 * time.Hour).UTC().Format(time.RFC3339),
			"recovery_source": source,
			"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
		}
		account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
			"has_pass":       true,
			"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
			"reset_at":       quotaLifecycleBase.Add(-time.Hour).UTC().Format(time.RFC3339),
			"plan_exhausted": planExhausted,
			"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
		}
		return account
	}
	// newFutureResetAccount 构造「停调晚于未来 reset_at」形态（D-QLM-018）：残留
	// recovery_at=cur、快照 reset_at=resetAt 均可指定，reset_at 在未来。
	newFutureResetAccount := func(id int64, source string, planExhausted bool, cur, resetAt time.Time) *Account {
		account := newResidualAccount(id, source, planExhausted)
		lc := account.Extra[cnQuotaLifecycleExtraKey].(map[string]any)
		lc["recovery_at"] = cur.UTC().Format(time.RFC3339)
		snap := account.Extra[TokenHarborPassSnapshotExtraKey].(map[string]any)
		snap["reset_at"] = resetAt.UTC().Format(time.RFC3339)
		return account
	}
	park := func(repo *quotaLifecycleFakeRepo) {
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207,
			quotaLifecycleBase.Add(28*24*time.Hour), cnQuotaExhaustedReasonPrefix))
	}

	t.Run("residual future recovery with expired reset_at is probed", func(t *testing.T) {
		account := newResidualAccount(207, cnQuotaRecoverySourceSnapshot, true)
		repo := newQuotaLifecycleFakeRepo(account)
		park(repo)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		// 前置：残留形态下 probeDue 确为 false，选中只能来自读侧矛盾判定。
		st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.True(t, ok)
		require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval),
			"probeDue must be false while residual recovery_at is in the future")

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls, "snapshot/lifecycle contradiction must reach the confirmation probe")
		require.Equal(t, 1, repo.clearCalls, "recovered probe closes the loop by clearing the park")
	})

	t.Run("future_reset_at_with_later_parked_recovery_is_probed", func(t *testing.T) {
		// D-QLM-018 第三形态：停调到期点（renewsAt 旧口径，+28d）晚于官方未来
		// reset_at（+6d，生产实证 2026-10-08）→ 矛盾成立，探针触发。
		account := newFutureResetAccount(207, cnQuotaRecoverySourceSnapshot, true,
			quotaLifecycleBase.Add(28*24*time.Hour), quotaLifecycleBase.Add(6*24*time.Hour))
		repo := newQuotaLifecycleFakeRepo(account)
		park(repo)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		// 前置：probeDue=false（残留 recovery_at 在未来），选中只能来自读侧第三形态。
		st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.True(t, ok)
		require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls, "parked recovery later than a future reset_at is a contradiction and must reach the probe")
		require.Equal(t, 1, repo.clearCalls, "recovered probe closes the loop by clearing the park")
	})

	t.Run("upstream source is not triggered", func(t *testing.T) {
		account := newResidualAccount(207, cnQuotaRecoverySourceUpstream, true)
		repo := newQuotaLifecycleFakeRepo(account)
		park(repo)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Zero(t, probe.calls, "upstream-sourced recovery_at must keep its own deadline semantics")
		require.Zero(t, repo.clearCalls)
	})

	t.Run("unknown source is not triggered", func(t *testing.T) {
		// D-QLM-017：来源允许清单收窄为显式 snapshot 后，任意未知/未来新增
		// RecoverySource 一律不触发残留判定（fail-closed）。
		account := newResidualAccount(207, "mystery", true)
		repo := newQuotaLifecycleFakeRepo(account)
		park(repo)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Zero(t, probe.calls, "unknown-sourced recovery_at must not trigger the residual mismatch gate")
		require.Zero(t, repo.clearCalls)
	})

	t.Run("plan_exhausted_false_with_later_parked_is_probed", func(t *testing.T) {
		// D-QLM-021：第三形态以时间矛盾独立成立（pe 值不作前提）——pe=false +
		// cur > reset_at（停调晚于官方口径）→ 触发探针（生产实证 2026-10-08
		// 第二轮 4 账号形态：官方已恢复 pe=false 但停调挂旧口径）。
		account := newFutureResetAccount(207, cnQuotaRecoverySourceSnapshot, false,
			quotaLifecycleBase.Add(28*24*time.Hour), quotaLifecycleBase.Add(6*24*time.Hour))
		repo := newQuotaLifecycleFakeRepo(account)
		park(repo)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		// 前置：probeDue=false（残留 recovery_at 在未来），选中只能来自读侧第三形态。
		st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.True(t, ok)
		require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls, "later parked than reset_at is a time contradiction regardless of plan_exhausted")
		require.Equal(t, 1, repo.clearCalls, "recovered probe closes the loop by clearing the park")
	})

	t.Run("plan_exhausted_false_with_expired_reset_at_is_probed", func(t *testing.T) {
		// D-QLM-021-r2：pe=false + reset_at 已过期（官方说健康、窗口已滚、停调
		// 挂旧口径未来值）是最纯的时间矛盾，经第三形态独立触发探针。
		account := newResidualAccount(207, cnQuotaRecoverySourceSnapshot, false)
		repo := newQuotaLifecycleFakeRepo(account)
		park(repo)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls, "pe=false with expired reset_at is the purest time contradiction for the third form")
		require.Equal(t, 1, repo.clearCalls, "recovered probe closes the loop by clearing the park")
	})

	t.Run("earlier_parked_recovery_is_not_probed", func(t *testing.T) {
		// D-QLM-018 负控：cur（+1d）早于未来 reset_at（+6d）属 converge 正常收敛
		// 域，不算矛盾，不触发读侧判定。
		account := newFutureResetAccount(207, cnQuotaRecoverySourceSnapshot, true,
			quotaLifecycleBase.Add(1*24*time.Hour), quotaLifecycleBase.Add(6*24*time.Hour))
		repo := newQuotaLifecycleFakeRepo(account)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207,
			quotaLifecycleBase.Add(1*24*time.Hour), cnQuotaExhaustedReasonPrefix))
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Zero(t, probe.calls, "parked recovery earlier than a future reset_at is converge's normal domain, not a contradiction")
		require.Zero(t, repo.clearCalls)
	})
}

// ---------- 读侧残留命中后的定向断言（D-QLM-017 §2 a/b）----------

// 读侧矛盾判定命中后的两条定向断言（D-QLM-017，不改生产代码）：
// a. 探针仍耗尽 → 按 resolveRecoveryTime 解析值重停（temp_unschedulable 更新）
//
//	且 lifecycle 写入可达的下一次确认时间；
//
// b. 探针返回错误 → 失败关闭：保持原停调不变、告警保持 firing、确认循环不丢
//
//	（读侧矛盾证据仍在，下一轮 sweep 再次探针）。生产 sweepProbeAccount 不确定
//	分支按既有契约返回 nil（错误仅告警日志，见 TestQuotaLifecycleSweepProbeFailureNeverRecovers
//	的 NoError 断言），故此处断言失败关闭不变量而非函数错误返回。
func TestQuotaLifecycleSweepResidualHitStillExhaustedAndProbeError(t *testing.T) {
	// newResidualTHAccount 构造「读侧矛盾」残留形态的停调 TH 账号：lifecycle 挂着
	// 未来的 residualRecoveryAt（来源 snapshot，旧口径存量），快照侧
	// plan_exhausted=true 且 reset_at 已过期。
	newResidualTHAccount := func(id int64, residualRecoveryAt time.Time) *Account {
		account := newQuotaLifecycleTHAccount(id)
		account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
			"state":           cnQuotaLifecycleStateExhausted,
			"recovery_at":     residualRecoveryAt.UTC().Format(time.RFC3339),
			"recovery_source": cnQuotaRecoverySourceSnapshot,
			"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
		}
		account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
			"has_pass":       true,
			"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
			"reset_at":       quotaLifecycleBase.Add(-time.Hour).UTC().Format(time.RFC3339),
			"plan_exhausted": true,
			"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
		}
		return account
	}
	precreateFiringAlert := func(t *testing.T, alerts *fakeQuotaAlertStore) {
		t.Helper()
		_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
			Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: quotaLifecycleBase.Add(-time.Hour),
		})
		require.NoError(t, err)
	}

	t.Run("still exhausted re-parks to resolved placeholder and keeps next confirmation reachable", func(t *testing.T) {
		// 残留取 +2d（≈28 天存量已部分流逝，仍在未来）：远期占位（+7d）晚于残留
		// 停调点，「仍耗尽」续停分支才会实际改写 temp_unschedulable。
		residual := quotaLifecycleBase.Add(2 * 24 * time.Hour)
		account := newResidualTHAccount(207, residual)
		repo := newQuotaLifecycleFakeRepo(account)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
		alerts := &fakeQuotaAlertStore{}
		precreateFiringAlert(t, alerts)
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		// 前置：probeDue=false，探针选中只能来自读侧矛盾判定。
		st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.True(t, ok)
		require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls)

		// a1) temp_unschedulable 按 resolveRecoveryTime 解析值重停：读侧命中场景
		// reset_at 已过期 → 解析落 unknown → 远期占位（base+7d）。
		until, ok := repo.parkedUntil(207)
		require.True(t, ok, "still-exhausted after residual hit must re-park")
		require.Equal(t, quotaLifecycleBase.Add(quotaLifecycleUnknownRecoveryPlaceholder), until)
		// a2) lifecycle 登记 unknown（recovery_at 空），下一次确认时间可达：
		// 节距内不重探，+5min 兜底循环按期推进。
		st, ok = cnQuotaLifecycleStateFromExtra(account.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
		require.Equal(t, "", st.RecoveryAt, "unknown resolution must register empty recovery_at")
		require.Equal(t, cnQuotaRecoverySourceUnknown, st.RecoverySource)
		require.Equal(t, cnQuotaLifecycleProbeExhausted, st.LastProbeOutcome)
		require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))
		require.True(t, st.probeDue(quotaLifecycleBase.Add(quotaLifecycleSweepInterval), quotaLifecycleSweepInterval),
			"lifecycle must carry a reachable next confirmation time (5-minute cadence)")
		// 告警保持 firing。
		require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
		require.Empty(t, alerts.resolvedEvents(quotaAlertDimsFor(207)))
	})

	t.Run("probe error fail-closed keeps park, alert and confirmation loop", func(t *testing.T) {
		// 经典残留形态（≈28 天存量，仍在未来）。
		residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
		account := newResidualTHAccount(207, residual)
		repo := newQuotaLifecycleFakeRepo(account)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
		alerts := &fakeQuotaAlertStore{}
		precreateFiringAlert(t, alerts)
		probe := &quotaProbeController{outcome: quotaProbeUncertain, err: errors.New("probe transport down")}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 1, probe.calls)

		// b1) 失败关闭：保持原停调不变（不清除、不缩短、不延长）。
		require.Zero(t, repo.clearCalls)
		until, ok := repo.parkedUntil(207)
		require.True(t, ok)
		require.Equal(t, residual, until)
		// b2) 告警保持 firing。
		require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
		require.Empty(t, alerts.resolvedEvents(quotaAlertDimsFor(207)))
		// b3) 状态仅登记 uncertain，残留 recovery_at/source 原样保留。
		st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
		require.Equal(t, residual.UTC().Format(time.RFC3339), st.RecoveryAt)
		require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
		require.Equal(t, cnQuotaLifecycleProbeUncertain, st.LastProbeOutcome)
		// b4) 确认循环不丢：矛盾证据（未来 recovery_at + 过期 reset_at）未被失败
		// 关闭抹掉，下一轮 sweep 仍命中读侧判定、再次探针。
		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, 2, probe.calls, "fail-closed must not lose the confirmation loop")
		require.Zero(t, repo.clearCalls)
	})
}

// ---------- 读侧第三形态端到端收敛（D-QLM-018）----------

// 端到端（D-QLM-018）：gate 第三形态触发 + 探针返回 exhausted → 收敛经由探针
// 而非写侧：lifecycle recovery_at 被改写为 snap.ResetAt（confirmExhausted 链路
// 按 resolveRecoveryTime 取未来 reset_at，来源 snapshot）、temp_unschedulable
// parkedUntil 同步到 reset_at；converge 写侧对 cur>reset_at 形态零写入（守卫
// 保留，gate 零写入）。探针返回 recovered 时闭环清停调（表驱动正态已覆盖
// clearCalls，这里锁定 exhausted 主形态的收敛落点）。
func TestQuotaLifecycleSweepThirdFormConvergesViaProbe(t *testing.T) {
	resetAt := quotaLifecycleBase.Add(6 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     quotaLifecycleBase.Add(28 * 24 * time.Hour).UTC().Format(time.RFC3339), // renewsAt 旧口径存量
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       resetAt.UTC().Format(time.RFC3339), // 未来 reset_at（生产实证形态）
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207,
		quotaLifecycleBase.Add(28*24*time.Hour), cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	// 前置：probeDue=false，命中只能来自读侧第三形态。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))

	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls)

	// 收敛落点：lifecycle recovery_at 改写为 snap.ResetAt、来源 snapshot。
	st, ok = cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, resetAt.UTC().Format(time.RFC3339), st.RecoveryAt,
		"confirmation probe must rewrite recovery_at to the official reset_at")
	require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
	require.Equal(t, cnQuotaLifecycleProbeExhausted, st.LastProbeOutcome)
	// lifecycle 停调口径同步：st.parkedUntil（由 recovery_at 还原）已收敛到官方
	// reset_at——这一改写只有探针路径能完成（converge 单调守卫对 cur>reset_at
	// 零写入），证明收敛经由探针而非写侧。
	lcUntil := st.parkedUntil()
	require.NotNil(t, lcUntil)
	require.Equal(t, resetAt.UTC().Format(time.RFC3339), lcUntil.UTC().Format(time.RFC3339))
	// F4 受控缩短（派发单 C1-a-r3）：仍耗尽且 lifecycle 拥有该 until，账号级 until
	// (+28d) 晚于官方 reset_at(+6d) → 缩短原语把 until 收敛到 reset_at（过度暂停收敛，
	// 替代旧「只延长不缩短」的过度停调安全侧）。
	until, ok := repo.parkedUntil(207)
	require.True(t, ok, "probe-exhausted must keep the account parked")
	require.Equal(t, resetAt, until, "F4 shorten must converge the over-parked until to the official reset_at")
	// 告警保持 firing（仍耗尽）。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
	require.Empty(t, alerts.resolvedEvents(quotaAlertDimsFor(207)))
}

// 失败关闭（D-QLM-018，与 017 同口径）：gate 第三形态触发 + 探针错误 → 停调
// 保持、告警保持 firing、确认循环三保持。
func TestQuotaLifecycleSweepThirdFormProbeErrorFailClosed(t *testing.T) {
	residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     residual.UTC().Format(time.RFC3339),
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       quotaLifecycleBase.Add(6 * 24 * time.Hour).UTC().Format(time.RFC3339), // 未来 reset_at，cur 晚于它
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: quotaLifecycleBase.Add(-time.Hour),
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeUncertain, err: errors.New("probe transport down")}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls)

	// 保持一：停调原样（不清除、不缩短、不延长）。
	require.Zero(t, repo.clearCalls)
	until, ok := repo.parkedUntil(207)
	require.True(t, ok)
	require.Equal(t, residual, until)
	// 保持二：告警保持 firing。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
	require.Empty(t, alerts.resolvedEvents(quotaAlertDimsFor(207)))
	// 保持三：确认循环不丢——第三形态矛盾证据未被失败关闭抹掉，下一轮 sweep
	// 再次探针。
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 2, probe.calls, "fail-closed must not lose the confirmation loop")
	require.Zero(t, repo.clearCalls)
}

// ---------- 第三形态恢复闭环连续时间推进（D-QLM-019）----------

// setOutcome 运行中切换探针返回值（连续时间线需要两次 sweep 不同结果）。
func (c *quotaProbeController) setOutcome(o quotaProbeOutcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcome = o
}

// 端到端闭环（D-QLM-019）：第三形态第一次探针把 recovery_at 收敛到 reset_at 后，
// 连续推进时钟到 reset_at 到期，验证「probeDue → probe → recovered → 清停调 +
// resolve 告警 + recovered 墓碑」全链闭环（sweepCandidates 持久候选发现 +
// sweepProbeAccount recovered 分支）。
func TestQuotaLifecycleSweepThirdFormRecoveryClosure(t *testing.T) {
	resetAt := quotaLifecycleBase.Add(6 * 24 * time.Hour)
	residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     residual.UTC().Format(time.RFC3339), // renewsAt 旧口径存量
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       resetAt.UTC().Format(time.RFC3339), // 未来 reset_at（第三形态矛盾证据）
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: quotaLifecycleBase.Add(-time.Hour),
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)
	clock := quotaLifecycleBase
	svc.SetQuotaLifecycleClock(func() time.Time { return clock })

	// --- t0 第一次 sweep：gate 第三形态触发，recovery_at 收敛到 reset_at ---
	// 前置：probeDue=false，选中只能来自读侧第三形态。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))

	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls, "third-form contradiction must reach the probe at t0")
	st, ok = cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, resetAt.UTC().Format(time.RFC3339), st.RecoveryAt,
		"first probe must converge recovery_at to the official reset_at")
	require.Equal(t, cnQuotaRecoverySourceSnapshot, st.RecoverySource)
	// F4 受控缩短（派发单 C1-a-r3）：t0 探针仍耗尽且 lifecycle 拥有该 until，账号级
	// until(+28d) 晚于官方 reset_at(+6d) → 缩短原语把 until 收敛到 reset_at（而非
	// 只延长不缩短）。
	until, ok := repo.parkedUntil(207)
	require.True(t, ok)
	require.Equal(t, resetAt, until, "F4 shorten must converge the over-parked until to the official reset_at")
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)

	// --- F4 受控缩短后的闭环（派发单 C1-a-r3）---
	// t0 把过度停调 until(+28d) 收敛到官方 reset_at(+6d) 后，账号在 reset_at 自然
	// 到期——矛盾由缩短消解，不再产生探针、不再过度续停（旧「recovered 探针清停调」
	// 闭环节被缩短替代；recovered 清除闭环由 TestQuotaLifecycleSweepThirdForm
	// PlanExhaustedFalseRecoveryClosure 覆盖）。
	clock = resetAt.Add(time.Minute) // reset_at 到期后
	// 矛盾门已消解：账号级 until(=reset_at) 不再晚于 reset_at。
	require.False(t, svc.sweepTHResidualRecoveryDue(account, st, clock),
		"F4 shorten at t0 already resolved the time contradiction; the gate must no longer trip")
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	// 缩短后的 until 已到期 → 账号退出停调候选，不再产生探针（无过度续停、无 spurious probe）。
	require.Equal(t, 1, probe.calls, "F4 shorten resolved the over-park; no further probe after reset_at")
	require.NotNil(t, account.TempUnschedulableUntil, "park record still present")
	require.False(t, account.TempUnschedulableUntil.After(clock),
		"shortened until must have naturally expired at reset_at (F4 resolves the over-park)")
	// 告警仍 firing（上游仍耗尽，仅停调窗口到期；后续探针确认恢复由既有 recovered 路径负责）。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
}

// 端到端闭环（D-QLM-021）：第三形态去掉 pe 前提后的生产实证第二轮形态——快照
// plan_exhausted=false（官方 free-tier 已恢复）+ 停调挂旧口径未来 recovery_at
// + reset_at 在未来（cur > reset_at）→ gate 以时间矛盾独立触发探针；探针返回
// recovered → 断言清停调 + 告警 resolve + state=recovered 墓碑（镜像 019 主用例
// 断言集）。
func TestQuotaLifecycleSweepThirdFormPlanExhaustedFalseRecoveryClosure(t *testing.T) {
	resetAt := quotaLifecycleBase.Add(12 * 24 * time.Hour)
	residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     residual.UTC().Format(time.RFC3339), // renewsAt 旧口径存量，晚于 reset_at
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       resetAt.UTC().Format(time.RFC3339), // 未来 reset_at，cur 晚于它
		"plan_exhausted": false,                              // 官方已恢复（生产实证第二轮 4 账号形态）
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: quotaLifecycleBase.Add(-time.Hour),
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeRecovered}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	// 前置：probeDue=false（残留 recovery_at 在未来），选中只能来自读侧第三形态
	//（pe=false 下的时间矛盾）。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))
	require.True(t, svc.sweepTHResidualRecoveryDue(account, st, quotaLifecycleBase),
		"pe=false with cur later than reset_at must trigger the third form via time contradiction")

	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls, "time contradiction with pe=false must reach the confirmation probe")
	// 闭环一：清停调。
	require.Equal(t, 1, repo.clearCalls, "recovered probe must clear the temp-unschedulable park")
	_, parked := repo.parkedUntil(207)
	require.False(t, parked, "closure must remove the park record")
	// 闭环二：告警 resolve。
	require.Empty(t, alerts.firingEvents(quotaAlertDimsFor(207)))
	require.Len(t, alerts.resolvedEvents(quotaAlertDimsFor(207)), 1)
	// 闭环三：recovered 墓碑。
	st, ok = cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateRecovered, st.State)
	require.Equal(t, cnQuotaLifecycleProbeRecovered, st.LastProbeOutcome)
}

// 分支覆盖（D-QLM-019）：同型初态，reset_at 到期时探针仍返回 exhausted → 快照
// reset_at 已过期，resolveRecoveryTime 落 unknown → 远期占位续停 + source=unknown
// + recovery_at 登记空；告警保持 firing，5 分钟兜底循环不丢（probe.calls 继续递增）。
func TestQuotaLifecycleSweepThirdFormStillExhaustedReParksAndKeepsLoop(t *testing.T) {
	resetAt := quotaLifecycleBase.Add(6 * 24 * time.Hour)
	residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     residual.UTC().Format(time.RFC3339),
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       resetAt.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	_, err := alerts.CreateAlertEvent(context.Background(), &OpsAlertEvent{
		Status: OpsAlertStatusFiring, Severity: quotaAlertSeverity, Dimensions: quotaAlertDimsFor(207), FiredAt: quotaLifecycleBase.Add(-time.Hour),
	})
	require.NoError(t, err)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)
	clock := quotaLifecycleBase
	svc.SetQuotaLifecycleClock(func() time.Time { return clock })

	// t0 第一次 sweep：矛盾第三形态 + 仍耗尽 → F4 受控缩短（派发单 C1-a-r3）把过度
	// 停调 until(+28d) 收敛到官方 reset_at(+6d)；recovery_at 同步收敛到 reset_at。
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls)
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, resetAt.UTC().Format(time.RFC3339), st.RecoveryAt)
	until, ok := repo.parkedUntil(207)
	require.True(t, ok, "F4 shorten must leave the park record")
	require.Equal(t, resetAt, until, "F4 shorten must converge the over-parked until to the official reset_at")

	// 缩短后矛盾消解：账号级 until(=reset_at) 不再晚于 reset_at，矛盾门关闭。
	require.False(t, svc.sweepTHResidualRecoveryDue(account, st, quotaLifecycleBase),
		"F4 shorten collapsed until to reset_at; the time contradiction must be resolved")

	// F4 缩短的闭环（派发单 C1-a-r3）：缩短后的 until 在 reset_at 自然到期，账号退出
	// 停调候选，不再产生探针（无过度续停、无 spurious probe）；矛盾门亦不再成立；
	// 告警保持 firing（上游仍耗尽，仅停调窗口到期）。
	clock = resetAt.Add(time.Minute) // reset_at 到期后
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls, "expired shortened until must drop out of parked candidates (no spurious probe)")
	require.False(t, svc.sweepTHResidualRecoveryDue(account, st, clock),
		"F4 shortened until no longer exceeds reset_at; contradiction gate must be false")
	require.NotNil(t, account.TempUnschedulableUntil, "park record still present")
	require.False(t, account.TempUnschedulableUntil.After(clock),
		"shortened until must have naturally expired at reset_at (F4 resolves the over-park)")
	// 告警保持 firing（上游仍耗尽、未恢复；仅停调窗口自然到期）。
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
}

// ---------- 非管辖账号 ----------

func TestQuotaLifecycleNonManagedAccountNoOp(t *testing.T) {
	account := &Account{
		ID: 999, Platform: PlatformKimi, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{"api_key": "sk-kimi", "base_url": "https://api.moonshot.cn/v1"},
		Extra:       map[string]any{},
	}
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account, "quota exceeded"))
	require.Zero(t, probe.calls, "non-managed accounts must not be probed")
	_, parked := repo.parkedUntil(999)
	require.False(t, parked)
	require.Empty(t, alerts.events)
}

// ---------- TH 确认探针分类与请求形状 ----------

type quotaCaptureUpstream struct {
	mu         sync.Mutex
	statusCode int
	body       string
	err        error
	lastPath   string
	lastURL    string
	lastHeader http.Header
	lastBody   string
	lastAuth   string
	doCalls    int
	tlsCalls   int
}

func (u *quotaCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.doCalls++
	return u.serve(req)
}

func (u *quotaCaptureUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.tlsCalls++
	return u.serve(req)
}

func (u *quotaCaptureUpstream) serve(req *http.Request) (*http.Response, error) {
	if u.err != nil {
		return nil, u.err
	}
	u.lastPath = req.URL.Path
	u.lastURL = req.URL.String()
	u.lastHeader = req.Header.Clone()
	u.lastAuth = req.Header.Get("Authorization")
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		u.lastBody = string(raw)
	}
	return &http.Response{
		StatusCode: u.statusCode,
		Body:       io.NopCloser(strings.NewReader(u.body)),
		Header:     make(http.Header),
	}, nil
}

func TestQuotaLifecycleTokenHarborProbeClassification(t *testing.T) {
	account := newQuotaLifecycleTHAccount(207)
	cfg := &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}}

	t.Run("request shape is max_tokens=1 ping on raw model", func(t *testing.T) {
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: "{}"}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		outcome, err := svc.probeTokenHarborExhaustion(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, quotaProbeRecovered, outcome)
		require.Equal(t, 1, upstream.tlsCalls)
		require.True(t, strings.HasSuffix(upstream.lastPath, "/chat/completions"))
		require.Equal(t, "Bearer sk-th-test", upstream.lastAuth)
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(upstream.lastBody), &body))
		require.Equal(t, float64(1), body["max_tokens"], "confirmation probe must be a max_tokens=1 ping")
		require.Equal(t, "raw-model", body["model"], "probe must use the raw (reverse-mapped) model")
	})

	t.Run("402 confirms exhausted", func(t *testing.T) {
		upstream := &quotaCaptureUpstream{statusCode: http.StatusPaymentRequired, body: `{"error":{"message":"Your Pass allowance for this period is used"}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		outcome, err := svc.probeTokenHarborExhaustion(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, quotaProbeExhausted, outcome)
	})

	t.Run("free-tier 429 confirms exhausted", func(t *testing.T) {
		upstream := &quotaCaptureUpstream{statusCode: http.StatusTooManyRequests, body: `{"error":{"type":"free_tier_limit_reached"}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		outcome, err := svc.probeTokenHarborExhaustion(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, quotaProbeExhausted, outcome)
	})

	t.Run("5xx and 401 are uncertain (fail-closed)", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code int
			body string
		}{
			{"5xx", http.StatusInternalServerError, `{}`},
			{"401", http.StatusUnauthorized, `{}`},
			{"plain 429", http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`},
		} {
			upstream := &quotaCaptureUpstream{statusCode: tc.code, body: tc.body}
			svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
			outcome, _ := svc.probeTokenHarborExhaustion(context.Background(), account)
			require.Equal(t, quotaProbeUncertain, outcome, tc.name)
		}
	})

	t.Run("transport error is uncertain", func(t *testing.T) {
		upstream := &quotaCaptureUpstream{err: errors.New("connection refused")}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		outcome, err := svc.probeTokenHarborExhaustion(context.Background(), account)
		require.Error(t, err)
		require.Equal(t, quotaProbeUncertain, outcome)
	})
}

// ---------- Kira 确认探针分类 ----------

func TestQuotaLifecycleKiraProbeClassification(t *testing.T) {
	account := newQuotaLifecycleKiraAccount(208)
	cfg := &config.Config{}

	t.Run("free pool headroom + fresh VND>0 means recovered", func(t *testing.T) {
		// 余额三态契约：account.Extra 写入新鲜 VND 付费余额 >0（付费池未耗尽）。
		// 免费池有余量 + 付费池新鲜未耗尽 → 确属恢复（Recovered）。
		account := newQuotaLifecycleKiraAccount(208)
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = 5000.0
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] = quotaLifecycleBase.UTC().Format(time.RFC3339)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK,
			body: `{"summary":{"tokensUsedToday":1000,"freeDailyLimit":6000000,"vndBalance":0}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		svc.SetQuotaLifecycleClock(func() time.Time { return quotaLifecycleBase })
		outcome, err := svc.probeKiraExhaustion(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, quotaProbeRecovered, outcome)
	})

	t.Run("free pool headroom but VND unknown means uncertain (no fresh evidence)", func(t *testing.T) {
		// F1/D1：免费池有余量但 VND 余额无新鲜证据（Extra 缺键/过期）→ 不得结论
		// Recovered（fail-closed）。避免 VND=0 被误判为已恢复而永不停调。
		account := newQuotaLifecycleKiraAccount(208)
		// 不写入 VND 余额键 → ResolveKiraVNDBalanceState 为 unknown。
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK,
			body: `{"summary":{"tokensUsedToday":1000,"freeDailyLimit":6000000,"vndBalance":0}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		svc.SetQuotaLifecycleClock(func() time.Time { return quotaLifecycleBase })
		outcome, err := svc.probeKiraExhaustion(context.Background(), account)
		require.Error(t, err)
		require.Equal(t, quotaProbeUncertain, outcome,
			"free pool headroom with unknown VND must not conclude Recovered")
	})

	// 9 格判定表（§0.2(1)）：free remaining + VND fresh≤0 ⇒ **Uncertain**
	// （既不冻结也不恢复；旧口径此处判 Exhausted 已被再裁定推翻）。
	t.Run("free pool headroom but fresh VND=0 means uncertain (grid: remaining x fresh<=0)", func(t *testing.T) {
		account := newQuotaLifecycleKiraAccount(208)
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = 0.0
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] = quotaLifecycleBase.UTC().Format(time.RFC3339)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK,
			body: `{"summary":{"tokensUsedToday":1000,"freeDailyLimit":6000000,"vndBalance":0}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		svc.SetQuotaLifecycleClock(func() time.Time { return quotaLifecycleBase })
		outcome, err := svc.probeKiraExhaustion(context.Background(), account)
		require.Error(t, err)
		require.Equal(t, quotaProbeUncertain, outcome,
			"free remaining + fresh VND<=0 must be Uncertain (neither freeze nor recover)")
	})

	// 9 格判定表：free exhausted + VND fresh≤0 ⇒ Exhausted。
	t.Run("free pool exhausted + fresh VND=0 confirms exhausted (grid: exhausted x fresh<=0)", func(t *testing.T) {
		account := newQuotaLifecycleKiraAccount(208)
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = 0.0
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] = quotaLifecycleBase.UTC().Format(time.RFC3339)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK,
			body: `{"summary":{"tokensUsedToday":6000000,"freeDailyLimit":6000000,"vndBalance":0}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		svc.SetQuotaLifecycleClock(func() time.Time { return quotaLifecycleBase })
		outcome, err := svc.probeKiraExhaustion(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, quotaProbeExhausted, outcome)
	})

	// 9 格判定表：free exhausted + VND fresh>0 ⇒ **Recovered**（修复现状
	// used>=limit 无视 VND>0 直接 Exhausted 的违规）。
	t.Run("free pool exhausted but fresh VND>0 means recovered (grid: exhausted x fresh>0)", func(t *testing.T) {
		account := newQuotaLifecycleKiraAccount(208)
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = 5000.0
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] = quotaLifecycleBase.UTC().Format(time.RFC3339)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK,
			body: `{"summary":{"tokensUsedToday":6000000,"freeDailyLimit":6000000,"vndBalance":0}}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		svc.SetQuotaLifecycleClock(func() time.Time { return quotaLifecycleBase })
		outcome, err := svc.probeKiraExhaustion(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, quotaProbeRecovered, outcome,
			"fresh VND>0 is the sole Recovered evidence regardless of free-pool shape")
	})

	// free unknown 格（usage GET 解析失败/缺分母）：VND fresh>0 ⇒ Recovered。
	t.Run("usage parse failure with fresh VND>0 means recovered (grid: unknown x fresh>0)", func(t *testing.T) {
		account := newQuotaLifecycleKiraAccount(208)
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = 5000.0
		account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] = quotaLifecycleBase.UTC().Format(time.RFC3339)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: `{"unexpected":true}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		svc.SetQuotaLifecycleClock(func() time.Time { return quotaLifecycleBase })
		outcome, err := svc.probeKiraExhaustion(context.Background(), account)
		// 结论为 Recovered，同时如实回传 usage 解析失败原因（供日志可观测）。
		require.Error(t, err)
		require.Equal(t, quotaProbeRecovered, outcome)
	})

	t.Run("missing summary is uncertain", func(t *testing.T) {
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: `{"unexpected":true}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		outcome, _ := svc.probeKiraExhaustion(context.Background(), account)
		require.Equal(t, quotaProbeUncertain, outcome)
	})

	t.Run("non-2xx is uncertain (fail-closed)", func(t *testing.T) {
		upstream := &quotaCaptureUpstream{statusCode: http.StatusInternalServerError, body: `{}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(account), upstream, cfg, nil)
		outcome, _ := svc.probeKiraExhaustion(context.Background(), account)
		require.Equal(t, quotaProbeUncertain, outcome)
	})
}

// ---------- F2 结构化作用域矩阵 + 402 账号级权威冻结 ----------

func TestClassifyQuotaExhaustionScopeMatrix(t *testing.T) {
	kira := newQuotaLifecycleKiraAccount(208)
	nonKira := newQuotaLifecycleTHAccount(207) // TH 非 Kira

	t.Run("kira 402 = account (authoritative freeze)", func(t *testing.T) {
		require.Equal(t, QuotaScopeAccount, ClassifyQuotaExhaustionScope(kira, 402, quotaLifecycleBase))
	})
	t.Run("non-Kira 402 = model (probe-confirm)", func(t *testing.T) {
		require.Equal(t, QuotaScopeModel, ClassifyQuotaExhaustionScope(nonKira, 402, quotaLifecycleBase))
	})
	t.Run("429 = model (no account-wide freeze)", func(t *testing.T) {
		require.Equal(t, QuotaScopeModel, ClassifyQuotaExhaustionScope(kira, 429, quotaLifecycleBase))
		require.Equal(t, QuotaScopeModel, ClassifyQuotaExhaustionScope(nonKira, 429, quotaLifecycleBase))
	})
	t.Run("kira 502/504 only account when fresh VND<=0, else unknown", func(t *testing.T) {
		recent := quotaLifecycleBase.Add(-time.Minute)
		kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 0.0
		kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = recent.UTC().Format(time.RFC3339)
		require.Equal(t, QuotaScopeAccount, ClassifyQuotaExhaustionScope(kira, 502, quotaLifecycleBase),
			"kira 502/504 with fresh VND=0 warrants account freeze")
		// 清除 VND 键 → unknown（不得把通用 5xx 泛化为账号冻结）。
		delete(kira.Extra, cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance))
		delete(kira.Extra, cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated))
		require.Equal(t, QuotaScopeUnknown, ClassifyQuotaExhaustionScope(kira, 504, quotaLifecycleBase))
	})
	t.Run("non-Kira 502/504 = unknown", func(t *testing.T) {
		require.Equal(t, QuotaScopeUnknown, ClassifyQuotaExhaustionScope(nonKira, 502, quotaLifecycleBase))
	})
}

// ---------- KA-1：mapping-aware 冻结判定（状态矩阵 + 副作用） ----------

// TestKA1ClassifyQuotaExhaustionScopeMappingAwareMatrix 表驱动状态矩阵（派发单 Done
// when #2）：逐格唯一期望值，先锁定未修改分支再验证新分支。每格独立 fresh 账号实例，
// 避免 VND 态跨格泄漏。
func TestKA1ClassifyQuotaExhaustionScopeMappingAwareMatrix(t *testing.T) {
	cases := []struct {
		name     string
		makeAcct func() *Account
		status   int
		vnd      string // "gt0" | "le0" | "missing"
		want     QuotaExhaustionScope
	}{
		// 1-3：402 + 全 kira-* 映射 → Model（fresh 态不影响，mapping-aware 短路）。
		{"1: 402 full-kira-* fresh>0 -> Model", func() *Account { return newQuotaLifecycleKiraAccountFullFreePool(301) }, 402, "gt0", QuotaScopeModel},
		{"2: 402 full-kira-* fresh<=0 -> Model", func() *Account { return newQuotaLifecycleKiraAccountFullFreePool(302) }, 402, "le0", QuotaScopeModel},
		{"3: 402 full-kira-* missing -> Model", func() *Account { return newQuotaLifecycleKiraAccountFullFreePool(303) }, 402, "missing", QuotaScopeModel},
		// 4：402 + 混合映射（含非 kira-*）→ Account。
		{"4: 402 mixed fresh<=0 -> Account", func() *Account { return newQuotaLifecycleKiraAccountMixedMapping(304) }, 402, "le0", QuotaScopeAccount},
		// 5：402 + 空映射 → Account（fail-safe 维持现状）。
		{"5: 402 empty-mapping fresh<=0 -> Account", func() *Account { return newQuotaLifecycleKiraAccount(305) }, 402, "le0", QuotaScopeAccount},
		// 6-7：502/504 + 全 kira-* 映射 → Unknown（不整号转换）。
		{"6: 502 full-kira-* fresh<=0 -> Unknown", func() *Account { return newQuotaLifecycleKiraAccountFullFreePool(306) }, 502, "le0", QuotaScopeUnknown},
		{"7: 504 full-kira-* fresh<=0 -> Unknown", func() *Account { return newQuotaLifecycleKiraAccountFullFreePool(307) }, 504, "le0", QuotaScopeUnknown},
		// 8：502 + 混合映射 + 新鲜 VND≤0 → Account（VND 三态佐证维持现状）。
		{"8: 502 mixed fresh<=0 -> Account", func() *Account { return newQuotaLifecycleKiraAccountMixedMapping(308) }, 502, "le0", QuotaScopeAccount},
		// 9：504 + 空映射 + 缺 VND → Unknown。
		{"9: 504 empty-mapping missing -> Unknown", func() *Account { return newQuotaLifecycleKiraAccount(309) }, 504, "missing", QuotaScopeUnknown},
		// 10-11：TH base_url（非 Kira）→ 402=Model / 502=Unknown。
		{"10: 402 TH base_url -> Model", func() *Account { return newQuotaLifecycleTHAccount(310) }, 402, "", QuotaScopeModel},
		{"11: 502 TH base_url -> Unknown", func() *Account { return newQuotaLifecycleTHAccount(311) }, 502, "", QuotaScopeUnknown},
		// 12-13：deepseek（非 Kira 平台）→ 402=Model / 504=Unknown。
		{"12: 402 deepseek -> Model", func() *Account { return newQuotaLifecycleDeepseekAccount(312) }, 402, "", QuotaScopeModel},
		{"13: 504 deepseek -> Unknown", func() *Account { return newQuotaLifecycleDeepseekAccount(313) }, 504, "", QuotaScopeUnknown},
		// 14：429 + 全 kira-* 映射 → Model（429 不触发账号级冻结）。
		{"14: 429 full-kira-* -> Model", func() *Account { return newQuotaLifecycleKiraAccountFullFreePool(314) }, 429, "", QuotaScopeModel},
		// 15：500 + kira base_url → Unknown（default）。
		{"15: 500 kira base_url -> Unknown", func() *Account { return newQuotaLifecycleKiraAccount(315) }, 500, "", QuotaScopeUnknown},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			account := tc.makeAcct()
			switch tc.vnd {
			case "gt0":
				setFreshKiraVND(account, 1000.0)
			case "le0":
				setFreshKiraVND(account, 0.0)
			}
			got := ClassifyQuotaExhaustionScope(account, tc.status, quotaLifecycleBase)
			require.Equal(t, tc.want, got, "%s: 期望 %s 实得 %s", tc.name, tc.want, got)
		})
	}
}

// TestKA1FullFreePoolKira402ModelScopeNoAccountFreeze 副作用①：全 kira-* 映射 + 402 →
// model 作用域。无账号级 lifecycle 状态键/temp-unsched 写入（不再整号冻结），模型级确认
// 探针被调用。
func TestKA1FullFreePoolKira402ModelScopeNoAccountFreeze(t *testing.T) {
	account := newQuotaLifecycleKiraAccountFullFreePool(321)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeRecovered} // 探针成功 → 无模型级冻结
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	scope := ClassifyQuotaExhaustionScope(account, 402, quotaLifecycleBase)
	require.Equal(t, QuotaScopeModel, scope, "全 kira-* 映射 402 应判 model")
	signal := QuotaExhaustionSignal{Status: 402, Scope: scope, Platform: account.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), account, "402", signal))

	_, parked := repo.parkedUntil(321)
	require.False(t, parked, "全 kira-* 映射 402 不得整号冻结（无 temp_unsched 写入）")
	_, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.False(t, ok, "全 kira-* 映射 402 不得写入账号级 lifecycle 状态键")
	require.Equal(t, 1, probe.calls, "model 作用域须驱动模型级确认探针")
}

// TestKA1FullFreePoolKira502504UnknownNoFreeze 副作用②：全 kira-* 映射 + 502/504 →
// unknown 作用域。无账号级冻结写入（即便确认探针返回耗尽也不得整号转换）。
func TestKA1FullFreePoolKira502504UnknownNoFreeze(t *testing.T) {
	for _, status := range []int{502, 504} {
		account := newQuotaLifecycleKiraAccountFullFreePool(331)
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		scope := ClassifyQuotaExhaustionScope(account, status, quotaLifecycleBase)
		require.Equal(t, QuotaScopeUnknown, scope, "全 kira-* 映射 %d 应判 unknown", status)
		signal := QuotaExhaustionSignal{Status: status, Scope: scope, Platform: account.Platform, Msg: "upstream"}
		require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), account, "upstream", signal))

		_, parked := repo.parkedUntil(331)
		require.False(t, parked, "全 kira-* 映射 %d 不得整号冻结", status)
		require.Zero(t, probe.calls, "unknown 作用域 %d 不得触发确认探针", status)
	}
}

// TestKA1MixedMappingKira502504AccountFreeze 副作用③：混合映射 + 502/504 + 新鲜 VND≤0 →
// 仍产生既有账号级冻结（account 作用域，维持现状语义）。
func TestKA1MixedMappingKira502504AccountFreeze(t *testing.T) {
	for _, status := range []int{502, 504} {
		account := newQuotaLifecycleKiraAccountMixedMapping(341)
		setFreshKiraVND(account, 0.0)
		repo := newQuotaLifecycleFakeRepo(account)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeUncertain}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)

		scope := ClassifyQuotaExhaustionScope(account, status, quotaLifecycleBase)
		require.Equal(t, QuotaScopeAccount, scope, "混合映射 %d + 新鲜 VND≤0 应判 account", status)
		signal := QuotaExhaustionSignal{Status: status, Scope: scope, Platform: account.Platform, Msg: "upstream"}
		require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), account, "upstream", signal))

		until, parked := repo.parkedUntil(341)
		require.True(t, parked, "混合映射 %d + VND≤0 仍须账号级冻结", status)
		require.Contains(t, repo.parkedReason(341), cnQuotaExhaustedReason402Account,
			"冻结须标记 402-account-authoritative", status)
		require.True(t, until.After(quotaLifecycleBase), "冻结须落地停调到期", status)
	}
}

// TestKA1EmptyMappingKira402AccountFreeze 副作用④：空映射 + 402 → account 作用域。仍
// 产生既有账号级冻结（fail-safe 维持整号冻结语义）。
func TestKA1EmptyMappingKira402AccountFreeze(t *testing.T) {
	account := newQuotaLifecycleKiraAccount(351)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	scope := ClassifyQuotaExhaustionScope(account, 402, quotaLifecycleBase)
	require.Equal(t, QuotaScopeAccount, scope, "空映射 402 应维持 account")
	signal := QuotaExhaustionSignal{Status: 402, Scope: scope, Platform: account.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), account, "402", signal))

	_, parked := repo.parkedUntil(351)
	require.True(t, parked, "空映射 402 仍须账号级冻结（维持现状语义）")
	require.Contains(t, repo.parkedReason(351), cnQuotaExhaustedReason402Account)
}

func TestQuotaLifecycleKira402AuthoritativeFreeze(t *testing.T) {
	// F2：Kira 账号 402 → 账号级权威冻结（三态裁决表三行全冻结），reason 标记
	// [402-account-authoritative]，并持久化 probe_due_at（§3.3 R19-F4）。
	account := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account,
		"Insufficient VND wallet balance (0 VND remaining)"))

	until, parked := repo.parkedUntil(208)
	require.True(t, parked, "kira 402 must freeze the account")
	require.Contains(t, repo.parkedReason(208), cnQuotaExhaustedReason402Account,
		"402 authoritative freeze must be tagged")
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
	require.NotEmpty(t, st.ProbeDueAt, "402 authoritative freeze must persist probe_due_at")
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(208)), 1)
	_ = until
}

func TestQuotaLifecycleNonKira402ModelScopeNoFreezeOnUncertain(t *testing.T) {
	// F2 控制组：非 Kira 平台 402 经结构化信号判定为 model 作用域（探针确认语义），
	// 探针不确定 → 失败关闭，不整号冻结。
	account := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeUncertain, err: errors.New("transport down")}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), account,
		"Your Pass allowance for this period is used"))

	_, parked := repo.parkedUntil(207)
	require.False(t, parked, "non-Kira 402 with uncertain probe must not freeze the account")
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateUncertain, st.State)
}

func TestQuotaLifecycleUnknownScopeNoConversion(t *testing.T) {
	// F2：scope=unknown 不做整号转换（不冻结、不改账号级状态）。
	account := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(account)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	signal := QuotaExhaustionSignal{Status: 502, Scope: QuotaScopeUnknown, Platform: account.Platform, Msg: "upstream 502"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), account, "upstream 502", signal))

	_, parked := repo.parkedUntil(208)
	require.False(t, parked, "unknown scope must not cause whole-account conversion")
	require.Zero(t, probe.calls, "unknown scope must not trigger the confirmation probe")
}

func TestQuotaLifecycleSweepStillExhaustedDoesNotTouchNonLifecycleUntil(t *testing.T) {
	// F4 受控缩短：账号级 until 由他因（非 lifecycle 域）拥有时，仍耗尽分支不得
	// 改写/缩短——保持只延长不缩短安全侧，他因暂停不受 lifecycle 影响。
	account := newQuotaLifecycleKiraAccount(208)
	externalUntil := quotaLifecycleBase.Add(3 * 24 * time.Hour)
	account.TempUnschedulableUntil = &externalUntil
	account.TempUnschedulableReason = "muse:usage-window-exhausted" // 他因 reason
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     quotaLifecycleBase.Add(-time.Hour).UTC().Format(time.RFC3339),
		"recovery_source": cnQuotaRecoverySourceSnapshot,
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 208, externalUntil, "muse:usage-window-exhausted"))
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)
	svc.track(208) // 来自不确定循环跟踪

	require.NoError(t, svc.RunRecoverySweep(context.Background()))

	// lifecycle 不得触碰他因 until：仍耗尽分支跳过 re-park/缩短。
	until, ok := repo.parkedUntil(208)
	require.True(t, ok)
	require.Equal(t, externalUntil, until, "lifecycle must not touch a non-lifecycle-owned until")
}

// ---------- C1-a-r3：F4 受控缩短路径 ----------

// TestQuotaLifecycleF4ShortenEndToEnd F4 端到端（派发单 C1-a-r3 / 方案 §4 F4）：
// 存量形态 until=renews_at（旧口径，+28d，晚于官方 reset_at）+ 快照 reset_at(+6d)
// → 读侧矛盾判定 → 探针 still-exhausted → until 被缩短至 reset_at（断言落库值）。
func TestQuotaLifecycleF4ShortenEndToEnd(t *testing.T) {
	resetAt := quotaLifecycleBase.Add(6 * 24 * time.Hour)
	residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     residual.UTC().Format(time.RFC3339), // renewsAt 旧口径存量，晚于 reset_at
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       resetAt.UTC().Format(time.RFC3339), // 官方 reset_at（矛盾落点）
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, cnQuotaExhaustedReasonPrefix))
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	// 前置：读侧矛盾成立（账号级 until 晚于 reset_at），且由 lifecycle 拥有。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.False(t, st.probeDue(quotaLifecycleBase, quotaLifecycleSweepInterval))
	require.True(t, svc.sweepTHResidualRecoveryDue(account, st, quotaLifecycleBase),
		"account-level until later than reset_at must trip the contradiction gate")

	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, probe.calls, "contradiction must reach the confirmation probe")

	// F4 缩短：until 收敛到 reset_at（落库值）。
	until, ok := repo.parkedUntil(207)
	require.True(t, ok)
	require.Equal(t, resetAt, until, "F4 shorten must collapse the over-parked until to the official reset_at")
	// 约束 ④：reason 不变。
	require.Equal(t, cnQuotaExhaustedReasonPrefix, repo.parkedReason(207))
	// 缩短后矛盾消解：账号级 until 不再晚于 reset_at。
	require.False(t, svc.sweepTHResidualRecoveryDue(account, st, quotaLifecycleBase),
		"after F4 shorten the contradiction must be resolved")
	require.Len(t, alerts.firingEvents(quotaAlertDimsFor(207)), 1)
}

// TestQuotaLifecycleF4ShortenNegativeNonOwned F4 负例（派发单 C1-a-r3）：同样矛盾
// （账号级 until 晚于 reset_at）但 reason 非 lifecycle 拥有 → until 不变。
func TestQuotaLifecycleF4ShortenNegativeNonOwned(t *testing.T) {
	resetAt := quotaLifecycleBase.Add(6 * 24 * time.Hour)
	residual := quotaLifecycleBase.Add(28 * 24 * time.Hour)
	account := newQuotaLifecycleTHAccount(207)
	externalReason := "muse:usage-window-exhausted" // 他因 reason
	account.TempUnschedulableUntil = &residual
	account.TempUnschedulableReason = externalReason
	account.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
		"state":           cnQuotaLifecycleStateExhausted,
		"recovery_at":     residual.UTC().Format(time.RFC3339),
		"recovery_source": cnQuotaRecoverySourceSnapshot,
		"last_probe_at":   quotaLifecycleBase.Add(-time.Minute).UTC().Format(time.RFC3339),
	}
	account.Extra[TokenHarborPassSnapshotExtraKey] = map[string]any{
		"has_pass":       true,
		"renews_at":      quotaLifecycleBase.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339),
		"reset_at":       resetAt.UTC().Format(time.RFC3339),
		"plan_exhausted": true,
		"fetched_at":     quotaLifecycleBase.Format(time.RFC3339),
	}
	repo := newQuotaLifecycleFakeRepo(account)
	require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, residual, externalReason))
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	// 读侧矛盾门（sweepTHResidualRecoveryDue）因 reason 非 lifecycle 拥有而关闭：
	// lifecycle 不接管他因暂停。
	st, ok := cnQuotaLifecycleStateFromExtra(account.Extra)
	require.True(t, ok)
	require.False(t, svc.sweepTHResidualRecoveryDue(account, st, quotaLifecycleBase),
		"non-lifecycle-owned contradiction must not trip the lifecycle contradiction gate")

	// 即便经其它候选路径进入 sweep（此处借 probeDue：recovery_at 已过期），仍耗尽分支
	// 也不得改写/缩短他因 until。
	account.TempUnschedulableReason = externalReason
	svc.track(207)
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	until, ok := repo.parkedUntil(207)
	require.True(t, ok)
	require.Equal(t, residual, until, "F4 negative: non-lifecycle-owned until must stay unchanged")
	require.Equal(t, externalReason, repo.parkedReason(207), "F4 negative: reason must stay unchanged")
}

// TestQuotaLifecycleShortenTempUnschedulableIfOwnedContract 原语四条硬约束（派发单
// C1-a-r3）：缩短生效 / 非拥有不动 / newUntil>=现状 no-op / reason 与其他字段不变。
// 经 fake 接口替身真实执行（生产 SQL 等价约束见 repo 层 SQL 形态测试）。
func TestQuotaLifecycleShortenTempUnschedulableIfOwnedContract(t *testing.T) {
	t.Run("shorten applies when owned and until>newUntil", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(account)
		old := quotaLifecycleBase.Add(28 * 24 * time.Hour)
		newU := quotaLifecycleBase.Add(6 * 24 * time.Hour)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, old, cnQuotaExhaustedReasonPrefix))

		applied, err := repo.ShortenTempUnschedulableIfOwned(context.Background(), 207, newU, cnQuotaExhaustedReasonPrefix)
		require.NoError(t, err)
		require.True(t, applied, "owned over-parked until must be shortened")
		until, ok := repo.parkedUntil(207)
		require.True(t, ok)
		require.Equal(t, newU, until)
	})

	t.Run("non-owned reason is untouched", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(account)
		old := quotaLifecycleBase.Add(28 * 24 * time.Hour)
		newU := quotaLifecycleBase.Add(6 * 24 * time.Hour)
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, old, "muse:usage-window-exhausted"))

		applied, err := repo.ShortenTempUnschedulableIfOwned(context.Background(), 207, newU, cnQuotaExhaustedReasonPrefix)
		require.NoError(t, err)
		require.False(t, applied, "non-owned reason must not be shortened")
		until, ok := repo.parkedUntil(207)
		require.True(t, ok)
		require.Equal(t, old, until)
	})

	t.Run("newUntil>=current is a no-op and never extends", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(account)
		old := quotaLifecycleBase.Add(6 * 24 * time.Hour)
		// newUntil 等于现状：no-op（不得延长）；newUntil 晚于现状同样 no-op。
		for _, newU := range []time.Time{old, old.Add(24 * time.Hour)} {
			require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, old, cnQuotaExhaustedReasonPrefix))
			applied, err := repo.ShortenTempUnschedulableIfOwned(context.Background(), 207, newU, cnQuotaExhaustedReasonPrefix)
			require.NoError(t, err)
			require.False(t, applied, "newUntil>=current must be a no-op (never extend)")
			until, ok := repo.parkedUntil(207)
			require.True(t, ok)
			require.Equal(t, old, until, "no-op must leave the until unchanged")
		}
	})

	t.Run("reason and other fields are preserved", func(t *testing.T) {
		account := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(account)
		old := quotaLifecycleBase.Add(28 * 24 * time.Hour)
		newU := quotaLifecycleBase.Add(6 * 24 * time.Hour)
		reason := cnQuotaExhaustedReasonPrefix + "：停调至官方恢复时间 2099-01-01T00:00:00Z（来源 snapshot）"
		require.NoError(t, repo.SetTempUnschedulable(context.Background(), 207, old, reason))

		applied, err := repo.ShortenTempUnschedulableIfOwned(context.Background(), 207, newU, cnQuotaExhaustedReasonPrefix)
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, reason, repo.parkedReason(207), "shorten must not alter the reason")
	})
}

// ---------- C1-a-r2 整改：补齐三组缺口测试（测试-only，仅新增函数） ----------

// 组 1：probe_due_at 迁移表四态（方案 §3.3 R19-F4）。
// 覆盖 resolveProbeDueAt + probeDue 的语义边界：
//   - 余额 fresh>0 → 立即 due（now）；
//   - 余额 unknown / fresh≤0（Kira）→ kiraNextDailyReset（每日重置兜底）；
//   - TH 账号冻结且有未来 reset_at → 返回该 reset_at；
//   - probeDue：probe_due_at 在未来→false、已过→true；为空回退 RecoveryAt（回归保护）。
func TestProbeDueMigrationTableFourStates(t *testing.T) {
	now := quotaLifecycleBase
	svc := newQuotaLifecycleTestService(newQuotaLifecycleFakeRepo(), &fakeQuotaAlertStore{}, &quotaProbeController{})
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: PlatformOther}

	// 态 A：冻结时余额 fresh>0 → 立即 due（返回 now）。
	t.Run("fresh_positive_returns_now", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		recent := now.Add(-30 * time.Second) // 基点前 1 分钟内，新鲜
		kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
		kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = recent.UTC().Format(time.RFC3339)
		got := svc.resolveProbeDueAt(kira, signal, now)
		require.Equal(t, now, got, "fresh VND>0 must return now (immediate due)")
	})

	// 态 B：冻结时余额 unknown（缺键）→ Kira 每日重置兜底。
	t.Run("unknown_balance_returns_kira_daily_reset", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		got := svc.resolveProbeDueAt(kira, signal, now)
		require.Equal(t, kiraNextDailyReset(now), got, "unknown Kira balance must fall back to daily reset")
	})

	// 态 C：冻结时余额 fresh≤0（Kira）→ Kira 每日重置兜底。
	t.Run("fresh_zero_returns_kira_daily_reset", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		recent := now.Add(-30 * time.Second)
		kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 0.0
		kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = recent.UTC().Format(time.RFC3339)
		got := svc.resolveProbeDueAt(kira, signal, now)
		require.Equal(t, kiraNextDailyReset(now), got, "fresh VND=0 must fall back to daily reset")
	})

	// 态 D：TH 账号冻结 → 有未来 reset_at 时返回该 reset_at。
	t.Run("th_future_reset_at_returns_reset_at", func(t *testing.T) {
		th := newQuotaLifecycleTHAccount(207) // 快照 reset_at = 基点后 7 天（未来）
		got := svc.resolveProbeDueAt(th, signal, now)
		want, _ := time.Parse(time.RFC3339, now.Add(7*24*time.Hour).UTC().Format(time.RFC3339))
		require.Equal(t, want, got, "TH future reset_at must be returned as probe_due_at")
	})

	// probeDue 行为：优先 probe_due_at 资格字段；空则回退 RecoveryAt（回归保护）。
	t.Run("probe_due_at_future_is_not_due", func(t *testing.T) {
		st := &cnQuotaLifecycleState{ProbeDueAt: now.Add(time.Hour).UTC().Format(time.RFC3339)}
		require.False(t, st.probeDue(now, quotaLifecycleSweepInterval), "future probe_due_at must not be due")
	})
	t.Run("probe_due_at_past_is_due", func(t *testing.T) {
		st := &cnQuotaLifecycleState{ProbeDueAt: now.Add(-time.Hour).UTC().Format(time.RFC3339)}
		require.True(t, st.probeDue(now, quotaLifecycleSweepInterval), "past probe_due_at must be due")
	})
	t.Run("empty_probe_due_at_falls_back_to_recovery_at_future", func(t *testing.T) {
		st := &cnQuotaLifecycleState{RecoveryAt: now.Add(time.Hour).UTC().Format(time.RFC3339)}
		require.False(t, st.probeDue(now, quotaLifecycleSweepInterval), "empty probe_due_at must fall back to recovery_at")
	})
	t.Run("empty_probe_due_at_falls_back_to_recovery_at_past", func(t *testing.T) {
		st := &cnQuotaLifecycleState{RecoveryAt: now.Add(-time.Hour).UTC().Format(time.RFC3339)}
		require.True(t, st.probeDue(now, quotaLifecycleSweepInterval), "empty probe_due_at must fall back to recovery_at")
	})
}

// 组 2：重启不丢（持久化往返）。402 权威冻结落库后，经
// cnQuotaLifecycleStateFromExtra 读回，断言 state=exhausted + probe_due_at 非空且可解析
// + last_probe_outcome 保留（模拟进程重启后从 extra 重建状态）。
func TestAuthoritativeFreezePersistRoundTrip(t *testing.T) {
	th := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(th)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: th.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), th, "Pass allowance used", signal))

	// 落库断言。
	_, parked := repo.parkedUntil(207)
	require.True(t, parked, "402 authoritative freeze must park")
	require.Contains(t, repo.parkedReason(207), cnQuotaExhaustedReason402Account, "must be tagged [402-account-authoritative]")

	// 模拟进程重启：从 extra 重新解析状态。
	st, ok := cnQuotaLifecycleStateFromExtra(th.Extra)
	require.True(t, ok, "state must be persisted in extra")
	require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
	require.NotEmpty(t, st.ProbeDueAt, "probe_due_at must survive restart")
	parsed, err := time.Parse(time.RFC3339, st.ProbeDueAt)
	require.NoError(t, err, "probe_due_at must be RFC3339 parseable")
	require.False(t, parsed.IsZero())
	require.Equal(t, cnQuotaLifecycleProbeExhausted, st.LastProbeOutcome, "last_probe_outcome must survive restart")
}

// 组 3：Kira 402×三态裁决表三行（方案 §3.2）。三行都冻结并带
// [402-account-authoritative] 标记，余额三态只影响 probe_due 时机。
func TestKira402ThreeStateRuling(t *testing.T) {
	balanceKey := func(a *Account) string { return cnExtraKey(a.Platform, cnBalanceExtraSuffixBalance) }
	updatedKey := func(a *Account) string { return cnExtraKey(a.Platform, cnBalanceExtraSuffixUpdated) }
	recent := func() time.Time { return quotaLifecycleBase.Add(-30 * time.Second) } // 基点前 1 分钟内，新鲜

	// 行 1：Kira 402 + fresh VND≤0 → park + 标记。
	t.Run("fresh_vnd_le_zero_parked_and_tagged", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		kira.Extra[balanceKey(kira)] = 0.0
		kira.Extra[updatedKey(kira)] = recent().UTC().Format(time.RFC3339)
		repo := newQuotaLifecycleFakeRepo(kira)
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})
		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), kira, "Insufficient VND (0 remaining)"))
		_, parked := repo.parkedUntil(208)
		require.True(t, parked)
		require.Contains(t, repo.parkedReason(208), cnQuotaExhaustedReason402Account)
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
	})

	// 行 2：Kira 402 + fresh VND>0 → 仍 park + 标记（上游即时权威，余额展示可能滞后）。
	t.Run("fresh_vnd_positive_still_parked_and_tagged", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		kira.Extra[balanceKey(kira)] = 1000.0
		kira.Extra[updatedKey(kira)] = recent().UTC().Format(time.RFC3339)
		repo := newQuotaLifecycleFakeRepo(kira)
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})
		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), kira, "Insufficient VND (account-level 402)"))
		_, parked := repo.parkedUntil(208)
		require.True(t, parked, "fresh VND>0 must still freeze on 402 authoritative")
		require.Contains(t, repo.parkedReason(208), cnQuotaExhaustedReason402Account)
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
		require.Equal(t, quotaLifecycleBase.UTC().Format(time.RFC3339), st.ProbeDueAt, "fresh VND>0 → immediate due (now)")
	})

	// 行 3：Kira 402 + unknown → 仍 park + 标记（402 单独即账号级到达证据）。
	t.Run("unknown_balance_still_parked_and_tagged", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		// 不设置任何 VND 余额键 → unknown。
		repo := newQuotaLifecycleFakeRepo(kira)
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})
		require.NoError(t, svc.OnUpstreamQuotaExhausted(context.Background(), kira, "402 account-level"))
		_, parked := repo.parkedUntil(208)
		require.True(t, parked, "unknown balance must still freeze on 402 authoritative")
		require.Contains(t, repo.parkedReason(208), cnQuotaExhaustedReason402Account)
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
		require.Equal(t, kiraNextDailyReset(quotaLifecycleBase).UTC().Format(time.RFC3339), st.ProbeDueAt, "unknown → daily reset due")
	})
}

// ---------- G1：Kira 确认探针 9 格判定表 + 402 来源交叉 + 边沿触发 ----------
//
// 覆盖用户 2026-10-10 §0.2(1) 再裁定：
//   - §3.2 Kira 确认探针 9 格判定表（free 三态 × VND 三态 → 逐格唯一）；
//   - 402 冻结单一状态迁移表（来源交叉：402 来源冻结不得由事实层 Recovered 解冻）；
//   - due 迁移边沿触发（fresh>0 → immediate 至多一次/冻结代际）。

// forceLifecycleProbeDue 把账号 extra 里的 probe_due_at 改写为「已到期」（过去时刻），
// 使下一轮 sweep 必定把该账号纳入探测候选（测试夹具，非生产路径）。
func forceLifecycleProbeDue(account *Account, now time.Time) {
	raw, ok := account.Extra[cnQuotaLifecycleExtraKey]
	if !ok {
		return
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return
	}
	m["probe_due_at"] = now.Add(-time.Minute).UTC().Format(time.RFC3339)
}

// TestKiraConfirmationGridNineCells 逐格锁定 9 格判定表（free 三态 × VND 三态）。
func TestKiraConfirmationGridNineCells(t *testing.T) {
	cases := []struct {
		name string
		free kiraFreePoolState
		vnd  kiraVNDGridState
		want quotaProbeOutcome
	}{
		{"remaining x fresh>0", kiraFreePoolRemaining, kiraVNDGridPositive, quotaProbeRecovered},
		{"remaining x fresh<=0", kiraFreePoolRemaining, kiraVNDGridNonPositive, quotaProbeUncertain},
		{"remaining x unknown", kiraFreePoolRemaining, kiraVNDGridUnknown, quotaProbeUncertain},
		{"exhausted x fresh>0", kiraFreePoolExhausted, kiraVNDGridPositive, quotaProbeRecovered},
		{"exhausted x fresh<=0", kiraFreePoolExhausted, kiraVNDGridNonPositive, quotaProbeExhausted},
		{"exhausted x unknown", kiraFreePoolExhausted, kiraVNDGridUnknown, quotaProbeUncertain},
		{"unknown x fresh>0", kiraFreePoolUnknown, kiraVNDGridPositive, quotaProbeRecovered},
		{"unknown x fresh<=0", kiraFreePoolUnknown, kiraVNDGridNonPositive, quotaProbeExhausted},
		{"unknown x unknown", kiraFreePoolUnknown, kiraVNDGridUnknown, quotaProbeUncertain},
	}
	seen := map[string]quotaProbeOutcome{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateKiraConfirmGrid(tc.free, tc.vnd)
			require.Equal(t, tc.want, got, "格 [%s] 结论不符判定表", tc.name)
			seen[tc.name] = got
		})
	}
	require.Len(t, seen, 9, "判定表必须逐格齐全（3x3）")
	// 不变式：VND fresh>0 是唯一 Recovered 依据；VND unknown 永不 Exhausted。
	for _, tc := range cases {
		if tc.vnd == kiraVNDGridPositive {
			require.Equal(t, quotaProbeRecovered, evaluateKiraConfirmGrid(tc.free, tc.vnd))
		}
		if tc.vnd == kiraVNDGridUnknown {
			require.NotEqual(t, quotaProbeExhausted, evaluateKiraConfirmGrid(tc.free, tc.vnd),
				"VND unknown 不得产生 Exhausted（R5-F1）")
		}
	}
}

// TestKiraVNDGridStateFromBalanceState 锁定 VND 三态由余额三态契约派生（不重解释键）。
func TestKiraVNDGridStateFromBalanceState(t *testing.T) {
	now := quotaLifecycleBase
	recent := now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	stale := now.Add(-30 * time.Minute).UTC().Format(time.RFC3339)

	t.Run("fresh positive -> positive", func(t *testing.T) {
		require.Equal(t, kiraVNDGridPositive, kiraVNDGridStateFrom(
			ResolveKiraVNDBalanceState(kiraAccountWithVND(208, 1000.0, recent), now)))
	})
	t.Run("fresh zero -> non-positive", func(t *testing.T) {
		require.Equal(t, kiraVNDGridNonPositive, kiraVNDGridStateFrom(
			ResolveKiraVNDBalanceState(kiraAccountWithVND(208, 0.0, recent), now)))
	})
	t.Run("stale -> unknown", func(t *testing.T) {
		require.Equal(t, kiraVNDGridUnknown, kiraVNDGridStateFrom(
			ResolveKiraVNDBalanceState(kiraAccountWithVND(208, 1000.0, stale), now)))
	})
	t.Run("missing keys -> unknown", func(t *testing.T) {
		require.Equal(t, kiraVNDGridUnknown, kiraVNDGridStateFrom(
			ResolveKiraVNDBalanceState(newQuotaLifecycleKiraAccount(208), now)))
	})
	t.Run("error -> unknown", func(t *testing.T) {
		require.Equal(t, kiraVNDGridUnknown, kiraVNDGridStateFrom(
			BalanceStateError(errors.New("query failed"))))
	})
}

// kiraAccountWithVND 构造带 VND 余额键族的 Kira 账号夹具。
func kiraAccountWithVND(id int64, balance float64, updatedAt string) *Account {
	account := newQuotaLifecycleKiraAccount(id)
	account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixBalance)] = balance
	account.Extra[cnExtraKey(account.Platform, cnBalanceExtraSuffixUpdated)] = updatedAt
	return account
}

// TestKira402FreezeNeverUnfrozenByGridRecovered 来源交叉硬约束（§0.2(1) d）：
// 402 权威冻结账号在三种余额态下，确认探针的事实层 Recovered 都不得解冻。
func TestKira402FreezeNeverUnfrozenByGridRecovered(t *testing.T) {
	now := quotaLifecycleBase
	states := []struct {
		name  string
		apply func(account *Account)
	}{
		{"fresh>0", func(a *Account) {
			a.Extra[cnExtraKey(a.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
			a.Extra[cnExtraKey(a.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
		}},
		{"fresh<=0", func(a *Account) {
			a.Extra[cnExtraKey(a.Platform, cnBalanceExtraSuffixBalance)] = 0.0
			a.Extra[cnExtraKey(a.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
		}},
		{"unknown", func(a *Account) {
			delete(a.Extra, cnExtraKey(a.Platform, cnBalanceExtraSuffixBalance))
			delete(a.Extra, cnExtraKey(a.Platform, cnBalanceExtraSuffixUpdated))
		}},
	}

	for _, tc := range states {
		t.Run(tc.name, func(t *testing.T) {
			kira := newQuotaLifecycleKiraAccount(208)
			repo := newQuotaLifecycleFakeRepo(kira)
			alerts := &fakeQuotaAlertStore{}
			probe := &quotaProbeController{outcome: quotaProbeExhausted}
			svc := newQuotaLifecycleTestService(repo, alerts, probe)

			// 1) 402 权威冻结（账号级到达证据）。
			signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402 account-level"}
			require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402 account-level", signal))
			_, parked := repo.parkedUntil(208)
			require.True(t, parked, "402 权威冻结必须停调")
			require.Contains(t, repo.parkedReason(208), cnQuotaExhaustedReason402Account)

			// 2) 冻结后采集到该余额态，并让恢复探针到期。
			tc.apply(kira)
			forceLifecycleProbeDue(kira, now)

			// 3) 探针给出事实层 Recovered（9 格 Recovered 格）。
			probe.setOutcome(quotaProbeRecovered)
			require.NoError(t, svc.RunRecoverySweep(context.Background()))

			// 4) 来源交叉：402 来源冻结不得解冻，只推进 probe_due。
			_, stillParked := repo.parkedUntil(208)
			require.True(t, stillParked, "402 来源冻结不得由 Recovered 解冻（防振荡）")
			require.Equal(t, 0, repo.clearCalls, "不得发生任何清停调调用")
			st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
			require.True(t, ok)
			require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
			require.Equal(t, cnQuotaFreezeSource402Account, st.FreezeSource)
			require.NotEmpty(t, st.ProbeDueAt, "必须仍按迁移表推进 probe_due")
		})
	}

	// 存量回退口径：lifecycle 状态记录无 freeze_source 字段时，按账号级
	// temp_unschedulable_reason 的 [402-account-authoritative] 标记判定来源。
	t.Run("legacy state without freeze_source falls back to account reason", func(t *testing.T) {
		ctx := context.Background()
		kira := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(kira)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		until := now.Add(24 * time.Hour)
		reason := cnQuotaExhaustedReasonPrefix + " [" + cnQuotaExhaustedReason402Account + "]"
		require.NoError(t, repo.SetTempUnschedulable(ctx, 208, until, reason))
		kira.Extra[cnQuotaLifecycleExtraKey] = map[string]any{
			"state":        cnQuotaLifecycleStateExhausted,
			"probe_due_at": now.Add(-time.Minute).UTC().Format(time.RFC3339),
		}

		require.NoError(t, svc.RunRecoverySweep(ctx))
		_, stillParked := repo.parkedUntil(208)
		require.True(t, stillParked, "存量回退口径必须识别 402 来源并拒绝解冻")
		require.Equal(t, 0, repo.clearCalls)
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaFreezeSource402Account, st.FreezeSource, "推进时补齐持久化来源标记")
		require.NotEmpty(t, st.ProbeDueAt)
	})
}

// TestKira402ImmediateDueOnlyOncePerFreezeGeneration 边沿触发（检查单 #1）：
// fresh>0 → immediate due 至多一次/冻结代际；同值重观察、仅时间戳更新、进程重启
// 均不得再次提前，且全程保持冻结。
func TestKira402ImmediateDueOnlyOncePerFreezeGeneration(t *testing.T) {
	now := quotaLifecycleBase
	immediate := now.UTC().Format(time.RFC3339)
	daily := kiraNextDailyReset(now).UTC().Format(time.RFC3339)

	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	alerts := &fakeQuotaAlertStore{}
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, alerts, probe)

	// 1) 冻结时 VND unknown → due = 账号每日 reset_at（迁移表第二行）。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402", signal))
	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, daily, st.ProbeDueAt, "冻结时 fresh<=0/unknown → due = 每日 reset_at")
	require.False(t, st.ImmediateDueConsumed)

	// 2) 采集到 fresh>0 → 本代际首次边沿：due = immediate，且登记已消费。
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	forceLifecycleProbeDue(kira, now)
	probe.setOutcome(quotaProbeRecovered)
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	st, ok = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, immediate, st.ProbeDueAt, "本代际首次 fresh>0 → immediate due")
	require.True(t, st.ImmediateDueConsumed, "必须持久化登记已消费证据")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "fresh>0 后仍必须保持冻结")
	require.Equal(t, 0, repo.clearCalls)
	require.Equal(t, 1, repo.probeDueWriteCount(immediate), "immediate due 恰一次")

	// 3) 同值重观察（余额值不变、仅重新探测）→ 不得再次提前。
	forceLifecycleProbeDue(kira, now)
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	st, _ = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.Equal(t, daily, st.ProbeDueAt, "同值重观察不得再次提前（回落到每日 reset_at）")
	require.Equal(t, 1, repo.probeDueWriteCount(immediate), "immediate due 仍恰一次")

	// 4) 仅余额时间戳更新（值不变、重新采集）→ 不得再次提前。
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-10 * time.Second).UTC().Format(time.RFC3339)
	forceLifecycleProbeDue(kira, now)
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	st, _ = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.Equal(t, daily, st.ProbeDueAt, "仅时间戳更新不得再次提前")
	require.Equal(t, 1, repo.probeDueWriteCount(immediate))

	// 5) 进程重启（新 service 实例从 extra 重建状态）→ 不得重复 immediate。
	restarted := newQuotaLifecycleTestService(repo, alerts, &quotaProbeController{outcome: quotaProbeRecovered})
	forceLifecycleProbeDue(kira, now)
	require.NoError(t, restarted.RunRecoverySweep(context.Background()))
	st, _ = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.Equal(t, daily, st.ProbeDueAt, "重启后不得重复 immediate due（消费证据已持久化）")
	require.Equal(t, 1, repo.probeDueWriteCount(immediate))

	// 6) 新冻结代际（再次 402 权威冻结）方可再提前一次。
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402 again", signal))
	st, _ = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, st.ImmediateDueConsumed, "再次冻结时 fresh>0 当场消费本代际的 immediate")
	require.Equal(t, immediate, st.ProbeDueAt)
	require.Equal(t, 2, repo.probeDueWriteCount(immediate), "新代际可再提前一次（累计两次）")
}

// TestKira402DailyDueMigrationOnFirstAndSecondFreeze 首次/再次 402（fresh≤0）的
// 每日 due 迁移：两代际都落到账号每日 reset_at，不因再次 402 而提前。
func TestKira402DailyDueMigrationOnFirstAndSecondFreeze(t *testing.T) {
	now := quotaLifecycleBase
	daily := kiraNextDailyReset(now).UTC().Format(time.RFC3339)

	kira := kiraAccountWithVND(208, 0.0, now.Add(-30*time.Second).UTC().Format(time.RFC3339))
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}

	// 首次 402（fresh≤0）。
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402 first", signal))
	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, daily, st.ProbeDueAt, "首次冻结 fresh<=0 → 每日 reset_at")
	require.False(t, st.ImmediateDueConsumed)
	firstGen := st.FreezeGeneration
	require.NotEmpty(t, firstGen)

	// 再次 402（fresh≤0）：新代际，due 仍为每日 reset_at。
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402 second", signal))
	st, ok = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, daily, st.ProbeDueAt, "再次冻结 fresh<=0 → 仍每日 reset_at（不提前）")
	require.NotEqual(t, firstGen, st.FreezeGeneration, "再次 402 开启新冻结代际")
	require.False(t, st.ImmediateDueConsumed, "新代际消费标记重置")
	require.Equal(t, 0, repo.probeDueWriteCount(now.UTC().Format(time.RFC3339)), "fresh<=0 不得写入 immediate due")
}

// TestKira402ImmediateDueConcurrentCollectionSingleAdvance 并发采集（多 goroutine 同轮
// 观察 fresh>0）不得产生第二次 immediate 提前。
func TestKira402ImmediateDueConcurrentCollectionSingleAdvance(t *testing.T) {
	now := quotaLifecycleBase
	immediate := now.UTC().Format(time.RFC3339)

	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeRecovered})

	// 402 权威冻结（冻结时 VND unknown → 每日 due，未消费 immediate）。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402", signal))

	// 冻结后并发采集到 fresh>0 并并发推进。
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	forceLifecycleProbeDue(kira, now)

	const concurrency = 8
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = svc.RunRecoverySweep(context.Background())
		}()
	}
	wg.Wait()

	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.True(t, st.ImmediateDueConsumed)
	require.Equal(t, 1, repo.probeDueWriteCount(immediate),
		"并发采集不得产生第二次 immediate 提前（至多一次/冻结代际）")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "并发推进期间保持冻结")
	require.Equal(t, 0, repo.clearCalls)
}

// TestQuotaLifecycleDimensionFreezeClearedByRecovered 控制组：维度来源冻结可由 Recovered 清除
// （§0.2(1)：仅 402 来源冻结受不得解冻约束）。
func TestQuotaLifecycleDimensionFreezeClearedByRecovered(t *testing.T) {
	now := quotaLifecycleBase
	th := newQuotaLifecycleTHAccount(207)
	repo := newQuotaLifecycleFakeRepo(th)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

	// 维度来源冻结：非账号级作用域 + 探针确认耗尽 → confirmExhausted（无 402 标记）。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeModel, Platform: th.Platform, Msg: "model quota"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), th, "model quota", signal))
	_, parked := repo.parkedUntil(207)
	require.True(t, parked)
	require.NotContains(t, repo.parkedReason(207), cnQuotaExhaustedReason402Account, "维度冻结不得带 402 标记")
	st, ok := cnQuotaLifecycleStateFromExtra(th.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaFreezeSourceDimension, st.FreezeSource)

	// 探针 Recovered → 维度冻结被清除。
	forceLifecycleProbeDue(th, now)
	probe.setOutcome(quotaProbeRecovered)
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	_, stillParked := repo.parkedUntil(207)
	require.False(t, stillParked, "维度来源冻结必须可由 Recovered 清除")
	require.Equal(t, 1, repo.clearCalls)
	st, ok = cnQuotaLifecycleStateFromExtra(th.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaLifecycleStateRecovered, st.State)
}

// TestKira402FreezeOnlyClearedByCompleted2xx 完成级 2xx 是 402 来源冻结的唯一解冻事件
// （§0.2(1) e）。Kira 的 usage GET 是只读用量查询（非完成级请求），其 Recovered 不
// 解冻；TH 确认探针的 chat/completions 2xx 属完成级，可解冻。
func TestKira402FreezeOnlyClearedByCompleted2xx(t *testing.T) {
	now := quotaLifecycleBase
	cfg := &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{AllowInsecureHTTP: true}}}

	t.Run("TH: completed 2xx clears the 402 freeze", func(t *testing.T) {
		th := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(th)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: "{}"}
		svc := NewCNQuotaLifecycleService(repo, upstream, cfg, &fakeQuotaAlertStore{})
		svc.SetQuotaLifecycleClock(quotaLifecycleClock())

		signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: th.Platform, Msg: "402"}
		require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), th, "402", signal))
		_, parked := repo.parkedUntil(207)
		require.True(t, parked, "402 权威冻结必须停调")
		forceLifecycleProbeDue(th, now)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		_, stillParked := repo.parkedUntil(207)
		require.False(t, stillParked, "完成级 2xx 必须解冻 402 来源冻结")
		require.Equal(t, 1, repo.clearCalls)
		st, ok := cnQuotaLifecycleStateFromExtra(th.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateRecovered, st.State)
	})

	t.Run("TH: probe override Recovered (no completion evidence) keeps the 402 freeze", func(t *testing.T) {
		th := newQuotaLifecycleTHAccount(207)
		repo := newQuotaLifecycleFakeRepo(th)
		probe := &quotaProbeController{outcome: quotaProbeRecovered}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

		signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: th.Platform, Msg: "402"}
		require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), th, "402", signal))
		forceLifecycleProbeDue(th, now)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		_, stillParked := repo.parkedUntil(207)
		require.True(t, stillParked, "无完成级证据的 Recovered 不得解冻 402 来源冻结")
		require.Equal(t, 0, repo.clearCalls)
	})
}

// ---------- G1-R2：Kira 402 冻结的完成级到期探针 ----------
//
// 背景（重道整改卡）：Kira 确认探针是 usage GET（只读用量查询），VND=0 时也能成功，
// 永不产生完成级 2xx；而 402 冻结的唯一解冻事件 = 完成级轻请求 2xx。故 402 来源冻结
// 的 probe_due 到期探针必须是完成级 ping（TH 链 probeTokenHarborExhaustion 既有形状），
// 否则该账号级暂停无自动恢复路径（违反锁定项 5）。维度来源冻结不受影响，仍走 usage GET
// 9 格判定表。

// kiraAccountWithProbeModel 构造带探针模型的 Kira 账号（cnQuotaLifecycleProbeModel
// 同口径：model_mapping 反解）。
func kiraAccountWithProbeModel(id int64) *Account {
	account := newQuotaLifecycleKiraAccount(id)
	account.Credentials["model_mapping"] = map[string]any{"kira-served-model": "raw-kira-model"}
	return account
}

// freezeKira402 夹具：对 Kira 账号施加 402 权威冻结并把 probe_due 置为已到期。
func freezeKira402(t *testing.T, svc *CNQuotaLifecycleService, kira *Account, now time.Time) {
	t.Helper()
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402 account-level"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "402 account-level", signal))
	forceLifecycleProbeDue(kira, now)
}

// TestKira402DueProbeIsCompletionPing 402 冻结到期的探针必须是完成级请求：账号 openai
// 协议路径 + chat/completions + max_tokens=1 ping，而不是 usage GET（真实 HTTP 形状断言）。
func TestKira402DueProbeIsCompletionPing(t *testing.T) {
	now := quotaLifecycleBase
	kira := kiraAccountWithProbeModel(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: "{}"}
	svc := NewCNQuotaLifecycleService(repo, upstream, &config.Config{}, &fakeQuotaAlertStore{})
	svc.SetQuotaLifecycleClock(quotaLifecycleClock())

	freezeKira402(t, svc, kira, now)
	before := upstream.tlsCalls // 冻结时的 usage GET 探测不计入本断言

	require.NoError(t, svc.RunRecoverySweep(context.Background()))

	require.Equal(t, before+1, upstream.tlsCalls, "到期必须恰好发出一次探测请求")
	require.True(t, strings.HasSuffix(upstream.lastPath, "/chat/completions"),
		"402 冻结到期探针必须是完成级 chat/completions 请求，不得是 usage GET（got %s）", upstream.lastPath)
	require.NotContains(t, upstream.lastPath, "/api/user/usage", "usage GET 不是完成级请求")
	require.Equal(t, "Bearer kira-test", upstream.lastAuth)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(upstream.lastBody), &body))
	require.Equal(t, float64(1), body["max_tokens"], "完成级探针必须是 max_tokens=1 ping")
	require.Equal(t, "raw-kira-model", body["model"], "模型取 cnQuotaLifecycleProbeModel 同口径")
}

// TestKira402DueProbeDispatch 402 冻结到期探针的响应分派（派发单 1b）：
// 2xx → 解冻；仍 402 → 保持冻结 + due 重排每日 reset_at；401 → 转交认证失败链（不留在
// 恢复循环）；5xx/传输失败 → 失败关闭保持冻结（快速重探达上限后重排每日）。
func TestKira402DueProbeDispatch(t *testing.T) {
	now := quotaLifecycleBase
	daily := kiraNextDailyReset(now).UTC().Format(time.RFC3339)

	// 2xx → 解冻（唯一解冻事件）：清除冻结 + 恢复 schedulable + 告警 resolve。
	t.Run("completion 2xx unfreezes", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(kira)
		alerts := &fakeQuotaAlertStore{}
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, alerts, probe)
		freezeKira402(t, svc, kira, now)
		probe.setCompletionClass(f3ProbeRecovered2xx)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))

		_, parked := repo.parkedUntil(208)
		require.False(t, parked, "完成级 2xx 必须解冻 402 冻结")
		require.Equal(t, 1, repo.clearCalls, "必须走既有清停调路径")
		require.Equal(t, 1, probe.completionCalls, "到期探针必须是完成级 ping")
		require.Len(t, alerts.resolvedEvents(quotaAlertDimsFor(208)), 1, "解冻必须 resolve 告警")
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateRecovered, st.State)
		require.Equal(t, cnQuotaLifecycleProbeRecovered, st.LastProbeOutcome)
	})

	// 仍 402 → 保持冻结 + probe_due 按迁移表重排每日 reset_at。
	t.Run("still 402 keeps frozen and re-schedules daily", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(kira)
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)
		freezeKira402(t, svc, kira, now)
		probe.setCompletionClass(f3ProbeQuota402)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))

		_, parked := repo.parkedUntil(208)
		require.True(t, parked, "仍 402 必须保持冻结")
		require.Equal(t, 0, repo.clearCalls, "仍 402 不得解冻")
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
		require.Equal(t, cnQuotaFreezeSource402Account, st.FreezeSource)
		require.Equal(t, daily, st.ProbeDueAt, "仍 402 → probe_due 重排至账号每日 reset_at")
	})

	// 401 → 转交既有认证失败链（SetError），且不留在恢复循环。
	t.Run("401 hands off to auth-failure chain", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(kira)
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)
		freezeKira402(t, svc, kira, now)
		probe.setCompletionClass(f3ProbeAuth401)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))

		require.Equal(t, 1, repo.setErrorCalls, "401 必须转交认证失败链（SetError 既有原语）")
		require.Equal(t, StatusError, repo.accounts[208].Status)
		require.False(t, repo.accounts[208].Schedulable)
		require.Contains(t, repo.lastError, "401")
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.NotEqual(t, cnQuotaLifecycleStateExhausted, st.State, "转交后不得留在 402 恢复循环")

		// 下一轮 sweep 不再探测本账号（已退出恢复循环）。
		callsBefore := probe.completionCalls
		require.NoError(t, svc.RunRecoverySweep(context.Background()))
		require.Equal(t, callsBefore, probe.completionCalls, "401 转交后不得继续被 402 恢复循环探测")
	})

	// 5xx/传输失败 → 失败关闭保持冻结（快速重探既有上限后重排每日）。
	t.Run("transient failure fails closed and keeps frozen", func(t *testing.T) {
		kira := newQuotaLifecycleKiraAccount(208)
		repo := newQuotaLifecycleFakeRepo(kira)
		probe := &quotaProbeController{outcome: quotaProbeExhausted}
		svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)
		freezeKira402(t, svc, kira, now)
		probe.setCompletionClass(f3ProbeTransient)

		require.NoError(t, svc.RunRecoverySweep(context.Background()))

		require.Equal(t, 1+f3FastRetryMax, probe.completionCalls, "瞬时失败按既有快速重探上限重试")
		_, parked := repo.parkedUntil(208)
		require.True(t, parked, "探测失败必须失败关闭保持冻结（绝不误恢复）")
		require.Equal(t, 0, repo.clearCalls)
		st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
		require.True(t, ok)
		require.Equal(t, cnQuotaLifecycleStateExhausted, st.State)
		require.Equal(t, cnQuotaLifecycleProbeUncertain, st.LastProbeOutcome)
		require.Equal(t, daily, st.ProbeDueAt, "达快速重探上限后重排每日 due")
	})
}

// TestKiraDimensionFreezeDueProbeStillUsesGrid 分流负例：维度来源冻结（Kira）的到期
// 探针仍走确认探针（usage GET 9 格判定表），不得被完成级 ping 顶替；其 Recovered 仍
// 能清除维度冻结（G1 既有语义不变）。
func TestKiraDimensionFreezeDueProbeStillUsesGrid(t *testing.T) {
	now := quotaLifecycleBase
	kira := kiraAccountWithProbeModel(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

	// 维度来源冻结：非账号级作用域 + 确认探针 Exhausted → confirmExhausted（无 402 标记）。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeModel, Platform: kira.Platform, Msg: "model quota"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(context.Background(), kira, "model quota", signal))
	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, cnQuotaFreezeSourceDimension, st.FreezeSource, "本例必须是维度来源冻结")
	// 完成级 ping 若被误用会返回 2xx（解冻），用于证明分流未走该路径。
	probe.setCompletionClass(f3ProbeRecovered2xx)

	// 第一轮：确认探针 Exhausted → 保持冻结，且不得使用完成级探针。
	forceLifecycleProbeDue(kira, now)
	probeBefore := probe.calls
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	require.Greater(t, probe.calls, probeBefore, "维度冻结必须走确认探针（usage GET 9 格表）")
	require.Equal(t, 0, probe.completionCalls, "维度冻结不得走完成级 ping")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked)

	// 第二轮：9 格表 Recovered → 维度冻结被清除（G1 既有语义）。
	forceLifecycleProbeDue(kira, now)
	probe.setOutcome(quotaProbeRecovered)
	require.NoError(t, svc.RunRecoverySweep(context.Background()))
	_, parked = repo.parkedUntil(208)
	require.False(t, parked, "维度来源冻结必须仍可由 9 格表 Recovered 清除")
	require.Equal(t, 1, repo.clearCalls)
	require.Equal(t, 0, probe.completionCalls)
}

// TestKira402FreezeSurvivesRestartAndIsSwept 持久化资格：402 冻结写入只落在 extra，
// 进程重启（全新 service 实例、无进程内跟踪）后该账号仍被 sweep 探测到并可由完成级
// 2xx 解冻。
func TestKira402FreezeSurvivesRestartAndIsSwept(t *testing.T) {
	now := quotaLifecycleBase
	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	alerts := &fakeQuotaAlertStore{}
	svc := newQuotaLifecycleTestService(repo, alerts, &quotaProbeController{outcome: quotaProbeExhausted})
	freezeKira402(t, svc, kira, now)
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "402 权威冻结必须停调")

	// 模拟重启：全新实例，资格完全来自 extra 持久化的 freeze_source/probe_due_at。
	restartedProbe := &quotaProbeController{}
	restarted := newQuotaLifecycleTestService(repo, alerts, restartedProbe)
	restartedProbe.setCompletionClass(f3ProbeRecovered2xx)
	forceLifecycleProbeDue(kira, now)

	require.NoError(t, restarted.RunRecoverySweep(context.Background()))
	require.Equal(t, 1, restartedProbe.completionCalls, "重启后 402 冻结账号必须仍被 sweep 探测")
	_, parked = repo.parkedUntil(208)
	require.False(t, parked, "重启后完成级 2xx 仍能解冻（持久化资格不丢）")
	require.Equal(t, 1, repo.clearCalls)
}

// ---------- 检查单 #1：fresh>0 边沿经真实余额写入入口推进 probe_due ----------
//
// 背景（终审 #1）：advance402ProbeDue 过去只在到期探针完成后被调用，充值（VND 由
// 0/unknown 变 fresh>0）后的 402 冻结账号仍要等到每日 due 才被探测。本组测试从
// **真实余额写入入口**（CNProviderBalanceCheckService.refreshKiraAccount →
// CNProviderBalanceService 真实 HTTP 形状 + 真实 extra 写入）驱动验证：
// 采集到 fresh>0 落库后，probe_due 被推进为 immediate 且消费标记落库，下一次 sweep
// 即可探（无需等每日 due）；同一冻结代际内第二次采集不再推进；非 402 冻结账号零写入。

// newFreshBalanceCollectionFixture 构造「周期余额链 → lifecycle」同实例接线夹具
// （lifecycle 用真实时钟：余额写入的时间戳由生产代码取 time.Now，冻结 base 时钟会让
// 新鲜度判定误判 future ⇒ stale）。kira2 为未冻结的对照组账号。
func newFreshBalanceCollectionFixture(t *testing.T, kira, kira2 *Account) (*quotaLifecycleFakeRepo, *CNQuotaLifecycleService, *quotaProbeController, *CNProviderBalanceCheckService) {
	t.Helper()
	repo := newQuotaLifecycleFakeRepo(kira, kira2)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := NewCNProviderBalanceService(repo, nil, &kiraRecordingUpstream{handler: func(r *http.Request, _ string) (int, string) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/user/usage" {
			// 充值后形态：付费 VND > 0（同一响应顺带回免费池用量快照）。
			return http.StatusOK, `{"summary":{"tokensUsedToday":1,"baseFreeLimit":100,"freeDailyLimit":200,"checkinBonus":0,"vndBalance":58000}}`
		}
		return http.StatusNotFound, `{}`
	}}, nil)
	lifecycle := NewCNQuotaLifecycleService(repo, &recordingHTTPUpstream{}, &config.Config{}, &fakeQuotaAlertStore{})
	lifecycle.SetQuotaProbeOverride(probe.probe)
	lifecycle.SetQuotaCompletionProbeOverride(probe.completionProbe)
	check := &CNProviderBalanceCheckService{
		accountRepo:    repo,
		balanceService: svc,
		cfg:            &config.Config{},
	}
	check.SetQuotaLifecycleHandover(lifecycle)
	return repo, lifecycle, probe, check
}

func TestKiraFreshBalanceCollectionAdvances402ProbeDue(t *testing.T) {
	ctx := context.Background()
	// 平台取国产枚举（生产 Kira 账号形态）：Kira 上游本身由 base_url 识别，
	// 而真实余额写入入口 CNProviderBalanceService 按 platform 判定 CN 供应商。
	kira := newQuotaLifecycleKiraAccount(208)
	kira.Platform = PlatformKimi
	healthy := newQuotaLifecycleKiraAccount(209)
	healthy.Platform = PlatformKimi
	repo, lifecycle, probe, check := newFreshBalanceCollectionFixture(t, kira, healthy)

	// 1) 402 权威冻结：冻结时 VND unknown ⇒ probe_due = 账号每日 reset_at（每天才探一次）。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402 account-level"}
	require.NoError(t, lifecycle.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402 account-level", signal))
	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.False(t, st.ImmediateDueConsumed, "冻结时 VND unknown ⇒ 不得登记已消费")
	require.Equal(t, kiraNextDailyReset(time.Now()).UTC().Format(time.RFC3339), st.ProbeDueAt,
		"冻结时 fresh<=0/unknown ⇒ due = 每日 reset_at（本用例的『以前要等到每天』基线）")

	// 2) 真实余额写入入口：周期链采集到 fresh VND 并落库（不走 forceLifecycleProbeDue）。
	before := time.Now().UTC().Add(-time.Second)
	check.refreshKiraAccount(ctx, kira)
	after := time.Now().UTC().Add(time.Second)

	st, ok = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.True(t, st.ImmediateDueConsumed, "fresh>0 边沿必须持久化登记已消费证据")
	require.True(t, kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] != nil,
		"VND 余额必须已由真实余额写入入口落库")
	advancedDue, err := time.Parse(time.RFC3339, st.ProbeDueAt)
	require.NoError(t, err)
	require.False(t, advancedDue.Before(before) || advancedDue.After(after),
		"fresh>0 ⇒ probe_due 必须被推进为 immediate（got %s，期望落在 [%s,%s]）", st.ProbeDueAt, before, after)
	require.Equal(t, 1, repo.probeDueWriteCount(st.ProbeDueAt), "immediate due 恰写入一次")
	dueFirstEdge := st.ProbeDueAt
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "边沿推进只动 probe_due，绝不解冻")
	require.Equal(t, 0, repo.clearCalls)

	// 3) 推进发生在完成级探针之前的意义 = 下一次 sweep 即可探（无需等到每日 due）。
	require.NoError(t, lifecycle.RunRecoverySweep(ctx))
	require.GreaterOrEqual(t, probe.completionCalls, 1,
		"fresh>0 推进入库后，下一次 sweep 必须立即探该 402 冻结账号（不依赖测试夹具改 due）")
	_, parked = repo.parkedUntil(208)
	require.True(t, parked, "完成级探针仍 402（默认替身）⇒ 保持冻结")
	st, ok = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, kiraNextDailyReset(time.Now()).UTC().Format(time.RFC3339), st.ProbeDueAt,
		"本代际 immediate 已消费 ⇒ 同代际内回落到每日 reset_at")

	// 4) 代际内第二次余额采集到 fresh>0：不再推进（状态毫不动）。
	writesAfterSweep := st.ProbeDueAt
	check.refreshKiraAccount(ctx, kira)
	st, ok = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, writesAfterSweep, st.ProbeDueAt, "同代际第二次 fresh>0 不得再次推进")
	require.True(t, st.ImmediateDueConsumed)
	require.Equal(t, 1, repo.probeDueWriteCount(dueFirstEdge), "immediate due 仍恰一次（第二次零推进）")
}

// TestKiraFreshBalanceCollectionLeavesNonFrozenAccountUntouched 控制组：非 402 冻结的
// Kira 账号经同一余额写入入口刷新，不得被写入任何 lifecycle 状态（零副作用）。
func TestKiraFreshBalanceCollectionLeavesNonFrozenAccountUntouched(t *testing.T) {
	ctx := context.Background()
	kira := newQuotaLifecycleKiraAccount(208)
	kira.Platform = PlatformKimi
	healthy := newQuotaLifecycleKiraAccount(209)
	healthy.Platform = PlatformKimi
	repo, lifecycle, _, check := newFreshBalanceCollectionFixture(t, kira, healthy)

	// 冻结 208，209 保持健康（无停调、无 lifecycle 状态）。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}
	require.NoError(t, lifecycle.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402", signal))
	before := repo.probeDueWriteTotal()

	check.refreshKiraAccount(ctx, healthy)

	_, ok := cnQuotaLifecycleStateFromExtra(healthy.Extra)
	require.False(t, ok, "非 402 冻结账号不得被写入 cn_quota_lifecycle 状态")
	require.Nil(t, healthy.Extra[cnQuotaLifecycleExtraKey])
	require.Equal(t, before, repo.probeDueWriteTotal(), "非 402 冻结账号零 probe_due 写入")
	_, parked := repo.parkedUntil(209)
	require.False(t, parked, "余额刷新不得冻结健康账号")
}

// ---------- 检查单 #3：消费标记持久化失败显式化（单实例收敛） ----------

// TestKira402ProbeDuePersistFailureRollsBackConsumed 落库失败 ⇒ 本次推进不成立：
// 不置 consumed（内存标记回滚）、返回错误；故障恢复后同一次 edge 可重试推进成功。
func TestKira402ProbeDuePersistFailureRollsBackConsumed(t *testing.T) {
	now := quotaLifecycleBase
	immediate := now.UTC().Format(time.RFC3339)
	daily := kiraNextDailyReset(now).UTC().Format(time.RFC3339)
	ctx := context.Background()

	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	// 1) 402 权威冻结（VND unknown ⇒ 每日 due），随后采集到 fresh>0。
	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402", signal))
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)

	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, daily, st.ProbeDueAt)
	dueBefore := st.ProbeDueAt
	writesBefore := repo.probeDueWriteTotal()

	// 2) UpdateExtra 失败注入 ⇒ 推进必须显式失败，且不得留下 consumed=true 的假成功。
	repo.setUpdateExtraErr(errors.New("persist boom"))
	due, err := svc.advance402ProbeDue(ctx, kira, st, quotaProbeUncertain, now)
	require.Error(t, err, "持久化失败必须显式上抛（不得被吞掉）")
	require.True(t, due.IsZero(), "失败时不得返回已推进的 due")
	require.False(t, st.ImmediateDueConsumed, "落库失败必须回滚内存消费标记（下次仍可重试）")
	persisted, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.False(t, persisted.ImmediateDueConsumed, "落库失败时 consumed 不得落库")
	require.Equal(t, dueBefore, persisted.ProbeDueAt, "落库失败时 probe_due 不得改变")
	require.Equal(t, writesBefore, repo.probeDueWriteTotal())

	// 3) 故障恢复后重试同一边沿 ⇒ 可正常推进一次（immediate + consumed 落库）。
	repo.setUpdateExtraErr(nil)
	due, err = svc.advance402ProbeDue(ctx, kira, st, quotaProbeUncertain, now)
	require.NoError(t, err)
	require.Equal(t, immediate, due.UTC().Format(time.RFC3339), "重试后本代际 immediate due 生效")
	persisted, ok = cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.True(t, persisted.ImmediateDueConsumed)
	require.Equal(t, immediate, persisted.ProbeDueAt)
	require.Equal(t, 1, repo.probeDueWriteCount(immediate))
}

// TestKira402ProbeDuePersistFailureFailsClosedInSweep sweep 路径同一收敛：推进落库失败
// 时 sweep 上抛错误，账号保持冻结（失败关闭），下轮重试。
func TestKira402ProbeDuePersistFailureFailsClosedInSweep(t *testing.T) {
	now := quotaLifecycleBase
	ctx := context.Background()

	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	probe := &quotaProbeController{outcome: quotaProbeExhausted}
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, probe)

	signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402", signal))
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	forceLifecycleProbeDue(kira, now)

	repo.setUpdateExtraErr(errors.New("persist boom"))
	require.Error(t, svc.RunRecoverySweep(ctx), "sweep 必须把推进落库失败上抛给调用方（失败关闭）")

	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.False(t, st.ImmediateDueConsumed, "推进失败 ⇒ 本次不视为已消费（下轮可重试）")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "推进失败不得解冻、不得改变既有停调")
	require.Equal(t, 0, repo.clearCalls)
}

// TestConcurrent402FreezeGenerationSerializesWithinInstance 检查单 #3 c：同实例内并发
// 冻结同一账号时，generation 的 +1 计算在 dueMu 互斥域内从最新持久状态取值 ⇒
// 各次冻结串行落实单调递增（不再各自从旧 generation 算出重复值）。
// 多实例 CAS（跨进程丢失更新）为 Phase 2 残余，不在本卡保证范围。
func TestConcurrent402FreezeGenerationSerializesWithinInstance(t *testing.T) {
	ctx := context.Background()
	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	const concurrency = 8
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			signal := QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: kira.Platform, Msg: "402"}
			_ = svc.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402", signal)
		}()
	}
	wg.Wait()

	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, int64(concurrency), st.FreezeGeneration,
		"同实例并发冻结必须串行落实：每次冻结开启一个新代际（generation 单调递增）")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "并发冻结期间保持停调")
	require.Equal(t, 0, repo.clearCalls)
}

// ---------- 终审 R2：冻结写入的持久化严格性 + 锁内最新余额（confirmExhaustedAuthoritative） ----------

// kiraAccountWithFreshVND 返回「repository 内已落库 fresh>0 余额」的 Kira 账号夹具
// （R2 两条用例的共同起点：冻结当刻 fresh>0 ⇒ immediate due + 当场消费登记）。
func kiraAccountWithFreshVND(id int64, now time.Time) *Account {
	a := newQuotaLifecycleKiraAccount(id)
	a.Extra[cnExtraKey(a.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
	a.Extra[cnExtraKey(a.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)
	return a
}

func kira402AccountSignal(a *Account, msg string) QuotaExhaustionSignal {
	return QuotaExhaustionSignal{Status: 402, Scope: QuotaScopeAccount, Platform: a.Platform, Msg: msg}
}

// TestKira402FreezeImmediateConsumePersistFailureFailsClosed R2-#1：冻结当刻 fresh>0
// （含 immediate 消费登记）的冻结写入走 strict 持久化——UpdateExtra 失败 ⇒ 冻结入口
// 返回错误、无假消费、落库态不含 consumed=true。
func TestKira402FreezeImmediateConsumePersistFailureFailsClosed(t *testing.T) {
	now := quotaLifecycleBase
	ctx := context.Background()

	kira := kiraAccountWithFreshVND(208, now)
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	repo.setUpdateExtraErr(errors.New("persist boom"))
	require.Error(t, svc.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402", kira402AccountSignal(kira, "402")),
		"含 immediate 消费登记的冻结落库失败必须上抛（冻结入口不得假成功）")

	// 无假消费：落库态不含 consumed=true（本次写入整体未落库）。
	persisted, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	if ok {
		require.False(t, persisted.ImmediateDueConsumed,
			"落库失败时不得留下 consumed=true 的假成功（否则重启后同一边沿重复消费）")
	}
	require.Equal(t, 0, repo.probeDueWriteTotal(), "落库失败 ⇒ 零 probe_due 写入")
	repo.setUpdateExtraErr(nil)
}

// TestKira402FreezeImmediateConsumePersistRetryConsumesOnce R2-#1 续：解除失败注入后
// 重试同一冻结（下一轮响应式 402 重入）成功，且 immediate 消费恰一次。
func TestKira402FreezeImmediateConsumePersistRetryConsumesOnce(t *testing.T) {
	now := quotaLifecycleBase
	immediate := now.UTC().Format(time.RFC3339)
	ctx := context.Background()

	kira := kiraAccountWithFreshVND(208, now)
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	// 1) 首次冻结：UpdateExtra 注入失败 ⇒ 失败关闭（零写入）。
	repo.setUpdateExtraErr(errors.New("persist boom"))
	require.Error(t, svc.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402", kira402AccountSignal(kira, "402")))
	require.Equal(t, 0, repo.probeDueWriteTotal())

	// 2) 解除注入后重试：成功冻结，immediate due + consumed 落库恰一次。
	repo.setUpdateExtraErr(nil)
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(ctx, kira, "402 again", kira402AccountSignal(kira, "402 again")))
	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, immediate, st.ProbeDueAt)
	require.True(t, st.ImmediateDueConsumed)
	require.Equal(t, 1, repo.probeDueWriteCount(immediate), "immediate 消费恰一次（失败轮次未计数）")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "重试成功轮次账号保持冻结")
	require.Equal(t, 0, repo.clearCalls)
}

// TestKira402FreezeImmediateDueUsesLatestPersistedBalance R2-#2：交错顺序下冻结必须
// 基于锁内最新持久对象计算 immediate due——余额先落库 → fresh 回调因未冻结 no-op →
// 以旧账号对象进入冻结 ⇒ 仍从 repository 最新余额得到 immediate due 且消费一次。
func TestKira402FreezeImmediateDueUsesLatestPersistedBalance(t *testing.T) {
	now := quotaLifecycleBase
	immediate := now.UTC().Format(time.RFC3339)
	daily := kiraNextDailyReset(now).UTC().Format(time.RFC3339)
	ctx := context.Background()

	kira := newQuotaLifecycleKiraAccount(208)
	repo := newQuotaLifecycleFakeRepo(kira)
	svc := newQuotaLifecycleTestService(repo, &fakeQuotaAlertStore{}, &quotaProbeController{outcome: quotaProbeExhausted})

	// 冻结入口持有的旧账号快照（余额落库前）：独立 Extra，不含 VND 余额键。
	stale := *kira
	stale.Extra = map[string]any{}

	// 1) 余额先落库（repository 最新对象 fresh>0）。
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixBalance)] = 1000.0
	kira.Extra[cnExtraKey(kira.Platform, cnBalanceExtraSuffixUpdated)] = now.Add(-30 * time.Second).UTC().Format(time.RFC3339)

	// 2) fresh 回调因未冻结 no-op（守门 1：非 402 冻结账号零写入）。
	require.NoError(t, svc.OnKiraFreshBalanceObserved(ctx, kira))
	_, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.False(t, ok, "未冻结 ⇒ fresh 回调零写入")
	require.Equal(t, 0, repo.probeDueWriteTotal())

	// 3) 以旧账号对象进入 402 权威冻结：仍须从 repository 最新余额得到 immediate due。
	require.NoError(t, svc.OnUpstreamQuotaExhaustedScoped(ctx, &stale, "402", kira402AccountSignal(&stale, "402")))
	st, ok := cnQuotaLifecycleStateFromExtra(kira.Extra)
	require.True(t, ok)
	require.Equal(t, immediate, st.ProbeDueAt,
		"旧账号快照不得把本应 immediate 的冻结写成每日 due（got daily=%s）", daily)
	require.True(t, st.ImmediateDueConsumed, "冻结当刻 fresh>0 ⇒ 当场登记已消费")
	require.Equal(t, 1, repo.probeDueWriteCount(immediate), "immediate 消费恰一次")
	_, parked := repo.parkedUntil(208)
	require.True(t, parked, "交错顺序下账号必须被冻结")
	require.Equal(t, 0, repo.clearCalls)
}

// ---------- F3 恢复探针协议分派（412 / 1006 anthropic 兼容回归） ----------

// TestF3CompletionPingProtocolDispatch 覆盖恢复探针的两条协议分支：Anthropic api_key
// 账号必须用自身 base_url / 自身 api_key、/v1/messages 路径与 anthropic 认证头；OpenAI
// 账号的既有请求形状（基址 / Bearer / chat/completions / max_tokens=1）逐字不变。
func TestF3CompletionPingProtocolDispatch(t *testing.T) {
	t.Run("anthropic api_key uses own base and key with messages endpoint", func(t *testing.T) {
		acc := &Account{
			ID: 412, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive,
			Credentials: map[string]any{
				"api_key":       "sk-anthropic-f3-test",
				"base_url":      "https://api.fullcupai.example",
				"model_mapping": map[string]any{"claude-x": "claude-upstream-x"},
			},
		}
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: `{"id":"msg_1"}`}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(acc), upstream, &config.Config{}, &fakeQuotaAlertStore{})

		res := svc.runCompletionPing(context.Background(), acc)

		require.Equal(t, f3ProbeRecovered2xx, res.Class)
		require.Equal(t, 1, upstream.tlsCalls, "anthropic 分支必须经同一 DoWithTLS 出口发出一次请求")
		require.Equal(t, "https://api.fullcupai.example/v1/messages?beta=true", upstream.lastURL,
			"必须使用账号自身 base_url 与版本感知 /v1/messages 路径")
		require.Equal(t, "sk-anthropic-f3-test", upstream.lastHeader.Get("x-api-key"),
			"必须使用账号自身 api_key 而非 OpenAI 协议 key")
		require.Equal(t, "2023-06-01", upstream.lastHeader.Get("anthropic-version"))
		require.Empty(t, upstream.lastHeader.Get("Authorization"), "anthropic 分支不应发 OpenAI Bearer 头")
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(upstream.lastBody), &body))
		require.Equal(t, "claude-upstream-x", body["model"], "model 取 cnQuotaLifecycleProbeModel 同口径")
		require.Equal(t, float64(16), body["max_tokens"])
		require.Equal(t, true, body["stream"])
	})

	t.Run("openai branch unchanged", func(t *testing.T) {
		acc := kiraAccountWithProbeModel(1006)
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: "{}"}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(acc), upstream, &config.Config{}, &fakeQuotaAlertStore{})

		res := svc.runCompletionPing(context.Background(), acc)

		require.Equal(t, f3ProbeRecovered2xx, res.Class)
		require.Equal(t, 1, upstream.tlsCalls)
		require.Equal(t, "https://kiraai.vn/api/v1/chat/completions", upstream.lastURL)
		require.Equal(t, "Bearer kira-test", upstream.lastHeader.Get("Authorization"))
		require.Empty(t, upstream.lastHeader.Get("x-api-key"))
		var body map[string]any
		require.NoError(t, json.Unmarshal([]byte(upstream.lastBody), &body))
		require.Equal(t, float64(1), body["max_tokens"])
		require.Equal(t, "raw-kira-model", body["model"])
	})

	t.Run("anthropic builder failure stays transient without request", func(t *testing.T) {
		acc := &Account{
			ID: 1006, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive,
			Credentials: map[string]any{
				"base_url":      "https://sub.sixoner.example",
				"model_mapping": map[string]any{"claude-x": "claude-upstream-x"},
			},
		}
		upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: "{}"}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(acc), upstream, &config.Config{}, &fakeQuotaAlertStore{})

		res := svc.runCompletionPing(context.Background(), acc)

		require.Equal(t, f3ProbeTransient, res.Class)
		require.Error(t, res.Err)
		require.Contains(t, res.Err.Error(), "api key")
		require.Equal(t, 0, upstream.tlsCalls, "构造失败不得发请求")
	})
}

// TestRunCompletionPingGeminiAPIKeyBuildsRequest 覆盖外审 blocker B1：Gemini apikey
// 账号必须复用 buildRecoveryProbeRequestSpec 构造并实际发出请求，不得在取
// GetOpenAIProtocolAPIKey() 时提前记 no api key 型 transient（账号永远回不来）。
func TestRunCompletionPingGeminiAPIKeyBuildsRequest(t *testing.T) {
	acc := &Account{
		ID: 1007, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: map[string]any{
			"api_key":       "gemini-f3-test-key",
			"base_url":      "https://generativelanguage.googleapis.com",
			"model_mapping": map[string]any{"gemini-served-model": "gemini-2.5-flash"},
		},
	}
	upstream := &quotaCaptureUpstream{statusCode: http.StatusOK, body: `{"candidates":[]}`}
	svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(acc), upstream, &config.Config{}, &fakeQuotaAlertStore{})

	res := svc.runCompletionPing(context.Background(), acc)

	require.NotEqual(t, f3ProbeTransient, res.Class, "不得是 no api key 型瞬时失败")
	require.Equal(t, f3ProbeRecovered2xx, res.Class)
	require.Equal(t, 1, upstream.tlsCalls, "Gemini apikey 探针必须经同一 DoWithTLS 出口实际发出一次请求")
	require.Contains(t, upstream.lastURL, "/v1beta/models/", "必须使用共享 builder 的 Gemini 版本感知路径")
	require.Contains(t, upstream.lastURL, "key=gemini-f3-test-key", "鉴权必须由 builder 写入 URL key 参数")
	require.Contains(t, upstream.lastURL, "/gemini-2.5-flash:streamGenerateContent", "模型取 cnQuotaLifecycleProbeModel 同口径并进入 URL 路径")

	spec, family, err := buildRecoveryProbeRequestSpec(acc, "gemini-2.5-flash", false)
	require.NoError(t, err)
	require.Equal(t, "gemini", family)
	require.NotNil(t, spec)
	require.NotEmpty(t, spec.url)
	require.Equal(t, spec.url, upstream.lastURL, "探针发出的 URL 必须等于共享 builder 产物")
}

// TestSweepF3RecoveryTransientReasonLogged 验证持续 transient 耗尽后新增的原因日志
// 含 reason/attempts=3/status，且既有两条耗尽事件仍各一次（只观测、零行为变更）。
func TestSweepF3RecoveryTransientReasonLogged(t *testing.T) {
	const failText = "transient upstream dial failure"
	acc := newQuotaLifecycleDeepseekAccount(778)
	repo := newQuotaLifecycleFakeRepo(acc)
	svc := NewCNQuotaLifecycleService(repo, &quotaCaptureUpstream{statusCode: http.StatusOK, body: "{}"},
		&config.Config{}, &fakeQuotaAlertStore{})
	svc.SetQuotaF3ProbeOverride(func(context.Context, *Account) (f3ProbeResponseClass, int, []byte, error) {
		return f3ProbeTransient, 0, nil, errors.New(failText)
	})
	now := quotaLifecycleBase
	require.NoError(t, repo.Mark403PausedWithRecovery(context.Background(), acc.ID, now.Add(time.Hour), 1, "f3", "403", nil))
	rec := repo.f3Records[acc.ID]

	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	require.NoError(t, svc.sweepF3RecoveryAccount(context.Background(), acc, rec, now))

	counts := map[string]int{}
	var reasonEvent map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		require.NoError(t, json.Unmarshal(line, &entry))
		msg, _ := entry["msg"].(string)
		counts[msg]++
		if msg == "cn_quota_403_recovery_probe_transient_reason" {
			reasonEvent = entry
		}
	}
	require.NotNil(t, reasonEvent, "持续 transient 必须出现原因日志")
	require.NotContains(t, reasonEvent, "reason", "原因日志不得包含可能带 API key 的传输错误原文")
	require.Equal(t, true, reasonEvent["transport_error"])
	require.Equal(t, float64(3), reasonEvent["attempts"])
	require.Equal(t, float64(0), reasonEvent["status"])
	require.Equal(t, float64(acc.ID), reasonEvent["account_id"])
	require.Equal(t, 1, counts["cn_quota_403_recovery_fast_retry_exhausted"])
	require.Equal(t, 1, counts["cn_quota_403_recovery_probe_result"])
}

// ---------- F3 逐模型探测与模型级限流（派发单 F3MULTI-A）----------

// f3MultiUpstream 按请求体里的 model 名返回预置状态码，并记录实际发出的模型名，
// 用于断言"真的一模型一请求"而非仅断言调用次数。
type f3MultiUpstream struct {
	mu           sync.Mutex
	status       map[string]int
	failText     string
	sent         []string
	contentTypes []string
}

func (u *f3MultiUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return u.serve(req)
}

func (u *f3MultiUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.serve(req)
}

func (u *f3MultiUpstream) serve(req *http.Request) (*http.Response, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var payload struct {
		Model string `json:"model"`
	}
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &payload)
	}
	u.sent = append(u.sent, payload.Model)
	u.contentTypes = append(u.contentTypes, req.Header.Get("Content-Type"))
	if u.failText != "" {
		return nil, errors.New(u.failText)
	}
	status := u.status[payload.Model]
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func (u *f3MultiUpstream) models() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.sent...)
}

func (u *f3MultiUpstream) contentTypesSnapshot() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.contentTypes...)
}

// f3MultiAlertStore 给模型告警 fire 注入错误（fake store），同时保留账号级告警行为。
type f3MultiAlertStore struct {
	*fakeQuotaAlertStore
	mu         sync.Mutex
	createErr  error
	createCall int
}

func (s *f3MultiAlertStore) CreateAlertEvent(ctx context.Context, e *OpsAlertEvent) (*OpsAlertEvent, error) {
	s.mu.Lock()
	s.createCall++
	err := s.createErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.fakeQuotaAlertStore.CreateAlertEvent(ctx, e)
}

// modelProbeModels 返回已 fire 的模型级告警里的模型名（按创建顺序）。
func (s *f3MultiAlertStore) modelProbeModels() []string {
	s.fakeQuotaAlertStore.mu.Lock()
	defer s.fakeQuotaAlertStore.mu.Unlock()
	out := make([]string, 0, len(s.fakeQuotaAlertStore.events))
	for _, ev := range s.fakeQuotaAlertStore.events {
		if ev.Dimensions[freshnessDimKind] == "model_probe_failed" {
			model, _ := ev.Dimensions["model"].(string)
			out = append(out, model)
		}
	}
	return out
}

type f3MultiRateLimitCall struct {
	accountID int64
	model     string
	resetAt   time.Time
	reason    string
}

// f3MultiRepo 包装既有 F3 fake，补上模型级限流写入记录与候选查询（镜像 SQL 的
// probe_due_at <= now 谓词；due 直接用生产 ModelProbeDue 计算）。
type f3MultiRepo struct {
	*quotaLifecycleFakeRepo
	mu        sync.Mutex
	calls     []f3MultiRateLimitCall
	setErr    error
	setErrFor string
}

func (r *f3MultiRepo) SetModelRateLimit(_ context.Context, id int64, model string, resetAt time.Time, reason ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rsn := ""
	if len(reason) > 0 {
		rsn = reason[0]
	}
	r.calls = append(r.calls, f3MultiRateLimitCall{accountID: id, model: model, resetAt: resetAt, reason: rsn})
	if r.setErr != nil && (r.setErrFor == "" || r.setErrFor == model) {
		return r.setErr
	}
	return nil
}

func (r *f3MultiRepo) rateLimitCalls() []f3MultiRateLimitCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]f3MultiRateLimitCall(nil), r.calls...)
}

func (r *f3MultiRepo) ListModelRateLimitProbeDue(_ context.Context, now time.Time, limit int) ([]ModelProbeTask, error) {
	r.mu.Lock()
	calls := append([]f3MultiRateLimitCall(nil), r.calls...)
	r.mu.Unlock()
	if limit <= 0 {
		limit = 200
	}
	out := make([]ModelProbeTask, 0, len(calls))
	for _, call := range calls {
		acc := r.accounts[call.accountID]
		owned, due := ModelProbeDue(acc, call.model, call.reason, call.resetAt, false, quotaLifecycleBase)
		if !owned || due.After(now) {
			continue
		}
		out = append(out, ModelProbeTask{
			AccountID: call.accountID,
			Scope:     call.model,
			Entry:     map[string]any{ModelRateLimitProbeDueKey: due.UTC().Format(time.RFC3339Nano)},
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

type f3MultiFixture struct {
	svc      *CNQuotaLifecycleService
	acc      *Account
	repo     *f3MultiRepo
	upstream *f3MultiUpstream
	alerts   *f3MultiAlertStore
	rec      *http403RecoveryRecord
	now      time.Time
}

func newF3MultiAccount(id int64, withModels bool) *Account {
	creds := map[string]any{
		"api_key":  "f3multi-test-key",
		"base_url": "https://api.example.test/v1",
	}
	if withModels {
		creds["model_mapping"] = map[string]any{"in-a": "model-a", "in-b": "model-b"}
	}
	return &Account{
		ID: id, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Status: StatusActive,
		Credentials: creds, Extra: map[string]any{},
	}
}

func newF3MultiFixture(t *testing.T, id int64, status map[string]int) *f3MultiFixture {
	t.Helper()
	acc := newF3MultiAccount(id, true)
	repo := &f3MultiRepo{quotaLifecycleFakeRepo: newQuotaLifecycleFakeRepo(acc)}
	upstream := &f3MultiUpstream{status: status}
	alerts := &f3MultiAlertStore{fakeQuotaAlertStore: &fakeQuotaAlertStore{}}
	svc := NewCNQuotaLifecycleService(repo, upstream, &config.Config{}, alerts)
	now := quotaLifecycleBase
	require.NoError(t, repo.Mark403PausedWithRecovery(context.Background(), acc.ID, now.Add(time.Hour), 1, "f3", "403", nil))
	rec := repo.f3Records[acc.ID]
	require.NotNil(t, rec)
	return &f3MultiFixture{svc: svc, acc: acc, repo: repo, upstream: upstream, alerts: alerts, rec: rec, now: now}
}

// f3MultiLogEntries 解析 slog JSON 日志，返回指定 msg 的条目列表。
func f3MultiLogEntries(buf *bytes.Buffer, msg string) []map[string]any {
	out := make([]map[string]any, 0)
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var entry map[string]any
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		if got, _ := entry["msg"].(string); got == msg {
			out = append(out, entry)
		}
	}
	return out
}

// TestF3MultiModelDispatch 覆盖派发单测试要求 1-8：逐模型实际发出的模型名、归类、
// 模型级限流/告警、解冻三件套的"全部成功才解冻"铁律、CAS 冲突与空候选回退。
func TestF3MultiModelDispatch(t *testing.T) {
	ctx := context.Background()

	t.Run("1_two_models_success_and_404", func(t *testing.T) {
		f := newF3MultiFixture(t, 9101, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models(), "两个候选都必须实际发出请求且顺序与 probeModelUpstreams 一致")
		require.Equal(t, []string{"application/json", "application/json"}, f.upstream.contentTypesSnapshot(), "JSON body 必须带 Content-Type，否则上游可能误判模型不可用")
		calls := f.repo.rateLimitCalls()
		require.Len(t, calls, 1)
		require.Equal(t, "model-b", calls[0].model)
		require.Equal(t, f.now.Add(modelRateLimitProbeUnavailableCadence), calls[0].resetAt)
		require.Equal(t, "f3_probe_model_unavailable:unclassified:404", calls[0].reason)
		require.Equal(t, []string{"model-b"}, f.alerts.modelProbeModels(), "成功模型不得告警")
		require.Equal(t, StatusActive, f.acc.Status)
		require.Empty(t, f.acc.ErrorMessage)
		require.Nil(t, f.repo.f3Records[f.acc.ID])
	})

	t.Run("2_all_model_level_failures", func(t *testing.T) {
		f := newF3MultiFixture(t, 9102, map[string]int{"model-a": http.StatusNotFound, "model-b": http.StatusTooManyRequests})
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
		calls := f.repo.rateLimitCalls()
		require.Len(t, calls, 2)
		require.Equal(t, "model-a", calls[0].model)
		require.Equal(t, "f3_probe_model_unavailable:unclassified:404", calls[0].reason)
		require.Equal(t, "model-b", calls[1].model)
		require.Equal(t, "f3_probe_model_unavailable:rate_429:429", calls[1].reason)
		require.Equal(t, []string{"model-a", "model-b"}, f.alerts.modelProbeModels())
		require.Equal(t, StatusActive, f.acc.Status)
		require.Empty(t, f.acc.ErrorMessage, "模型级失败不得写账号级 error")
		require.Zero(t, f.repo.setErrorCalls)
		require.Nil(t, f.repo.f3Records[f.acc.ID])
	})

	t.Run("3_all_account_level_failures_handoff", func(t *testing.T) {
		f := newF3MultiFixture(t, 9103, map[string]int{"model-a": http.StatusUnauthorized, "model-b": http.StatusForbidden})
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
		require.Empty(t, f.repo.rateLimitCalls(), "账号级失败不得写模型级限流")
		require.Empty(t, f.alerts.modelProbeModels(), "handoff 场景不得 fire 逐模型告警（会悬空）")
		require.Equal(t, StatusError, f.acc.Status, "走代表结果的 401 handoff，账号不解冻")
		require.Contains(t, f.acc.ErrorMessage, "401 authentication failed")
	})

	t.Run("4_mixed_401_and_404_is_model_scoped", func(t *testing.T) {
		f := newF3MultiFixture(t, 9104, map[string]int{"model-a": http.StatusUnauthorized, "model-b": http.StatusNotFound})
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
		calls := f.repo.rateLimitCalls()
		require.Len(t, calls, 2)
		require.Equal(t, "model-a", calls[0].model)
		require.Equal(t, "f3_probe_model_unavailable:auth_401:401", calls[0].reason)
		require.Equal(t, "model-b", calls[1].model)
		require.Equal(t, []string{"model-a", "model-b"}, f.alerts.modelProbeModels())
		require.Equal(t, StatusActive, f.acc.Status)
		require.Empty(t, f.acc.ErrorMessage)
	})

	t.Run("5_rate_limit_write_failure_keeps_frozen", func(t *testing.T) {
		f := newF3MultiFixture(t, 9105, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
		f.repo.setErr = errors.New("rate limit write failed")
		f.repo.setErrFor = "model-b"
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
		require.Len(t, f.repo.rateLimitCalls(), 1, "写失败立即短路，后续模型不再写；解冻三件套不执行")
		require.Empty(t, f.alerts.modelProbeModels(), "限流未全成功不得 fire 告警")
		require.Equal(t, StatusError, f.acc.Status, "限流写失败不得解冻")
		require.NotNil(t, f.repo.f3Records[f.acc.ID], "F3 记录必须保留待下一轮 sweep")
	})

	t.Run("6_alert_fire_error_keeps_frozen", func(t *testing.T) {
		f := newF3MultiFixture(t, 9106, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
		f.alerts.createErr = errors.New("model alert store unavailable")
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
		require.Len(t, f.repo.rateLimitCalls(), 1)
		require.Equal(t, 1, f.alerts.createCall, "告警错误必须透传而非忽略")
		require.Equal(t, StatusError, f.acc.Status, "告警失败不得解冻")
		require.NotNil(t, f.repo.f3Records[f.acc.ID])
	})

	t.Run("7_cas_conflict_discarded", func(t *testing.T) {
		f := newF3MultiFixture(t, 9107, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
		// 推进全局 revision 但不改账号快照里的 rec.StateRevision：stale 核验通过，
		// ClearHTTP403RecoveryIfOwned 的 CAS 三条件失配（模拟在途状态写入）。
		f.repo.f3GlobalRev[f.acc.ID]++
		require.NoError(t, f.svc.sweepF3RecoveryAccount(ctx, f.acc, f.rec, f.now))

		require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
		require.Len(t, f.repo.rateLimitCalls(), 1)
		require.Equal(t, []string{"model-b"}, f.alerts.modelProbeModels())
		require.Zero(t, f.repo.f3ClearCalls, "CAS 冲突不得计入清除")
		require.NotNil(t, f.repo.f3Records[f.acc.ID], "CAS 冲突按既有语义丢弃本次结果")
		require.Equal(t, StatusError, f.acc.Status)
	})

	t.Run("8_empty_candidates_legacy_path", func(t *testing.T) {
		acc := newF3MultiAccount(9108, false)
		repo := &f3MultiRepo{quotaLifecycleFakeRepo: newQuotaLifecycleFakeRepo(acc)}
		upstream := &f3MultiUpstream{status: map[string]int{}}
		alerts := &f3MultiAlertStore{fakeQuotaAlertStore: &fakeQuotaAlertStore{}}
		svc := NewCNQuotaLifecycleService(repo, upstream, &config.Config{}, alerts)
		now := quotaLifecycleBase
		require.NoError(t, repo.Mark403PausedWithRecovery(ctx, acc.ID, now.Add(time.Hour), 1, "f3", "403", nil))
		rec := repo.f3Records[acc.ID]
		legacyCalls := 0
		svc.SetQuotaF3ProbeOverride(func(context.Context, *Account) (f3ProbeResponseClass, int, []byte, error) {
			legacyCalls++
			return f3ProbeRecovered2xx, http.StatusOK, []byte("{}"), nil
		})

		require.NoError(t, svc.sweepF3RecoveryAccount(ctx, acc, rec, now))

		require.Equal(t, 1, legacyCalls, "空候选必须走既有单探针路径")
		require.Empty(t, upstream.models(), "空候选不得发逐模型请求")
		require.Empty(t, repo.rateLimitCalls())
		require.Empty(t, alerts.modelProbeModels())
		require.Equal(t, StatusActive, acc.Status, "既有 2xx 分支仍解冻")
	})
}

// TestF3MultiModelTransportErrorTransient 验证传输错误归 f3ProbeTransient/Status=0，
// 全账号级失败走原 handoff/fail-closed 语义且不泄漏 API key 原文。
func TestF3MultiModelTransportErrorTransient(t *testing.T) {
	f := newF3MultiFixture(t, 9110, nil)
	f.upstream.failText = "dial tcp: connection refused"

	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	require.NoError(t, f.svc.sweepF3RecoveryAccount(context.Background(), f.acc, f.rec, f.now))

	require.Equal(t, []string{"model-a", "model-b"}, f.upstream.models())
	require.Empty(t, f.repo.rateLimitCalls())
	require.Empty(t, f.alerts.modelProbeModels())
	require.Equal(t, StatusError, f.acc.Status)
	modelResults := f3MultiLogEntries(&buf, "cn_quota_403_recovery_probe_model_result")
	require.Len(t, modelResults, 2)
	for _, entry := range modelResults {
		require.Equal(t, string(f3ProbeTransient), entry["response_class"])
		require.Equal(t, float64(0), entry["status"])
	}
	require.NotContains(t, buf.String(), "f3multi-test-key", "日志不得泄漏 API key")
	require.NotContains(t, buf.String(), "connection refused", "日志不得记录传输错误原文")
}

// TestF3MultiModelRateLimitProbeDue 覆盖派发单测试要求 9：失败模型限流条目带有
// probe_due_at 排程，并进入 ListModelRateLimitProbeDue 候选集。
func TestF3MultiModelRateLimitProbeDue(t *testing.T) {
	f := newF3MultiFixture(t, 9111, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
	require.NoError(t, f.svc.sweepF3RecoveryAccount(context.Background(), f.acc, f.rec, f.now))

	calls := f.repo.rateLimitCalls()
	require.Len(t, calls, 1)
	owned, due := ModelProbeDue(f.acc, calls[0].model, calls[0].reason, calls[0].resetAt, false, f.now)
	require.True(t, owned)
	require.Equal(t, f.now.Add(modelRateLimitProbeUnavailableCadence), due)

	tasks, err := f.repo.ListModelRateLimitProbeDue(context.Background(), due, 10)
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, f.acc.ID, tasks[0].AccountID)
	require.Equal(t, "model-b", tasks[0].Scope)
	require.NotEmpty(t, tasks[0].Entry[ModelRateLimitProbeDueKey], "限流条目必须带 probe_due_at 才能被候选 SQL 捞到")

	tasksBefore, err := f.repo.ListModelRateLimitProbeDue(context.Background(), f.now, 10)
	require.NoError(t, err)
	require.Empty(t, tasksBefore, "due 未到不得提前进入候选")
}

// TestF3MultiModelFirstKeyConsumersUnchanged 覆盖派发单测试要求 10：首键 helper
// 的两个消费方（402 冻结到期 runCompletionProbe / TH 确认探针）仍只探首键一次。
func TestF3MultiModelFirstKeyConsumersUnchanged(t *testing.T) {
	firstKey := cnQuotaLifecycleProbeModel(newF3MultiAccount(9112, true))
	require.Equal(t, "model-a", firstKey)

	t.Run("run_completion_probe_uses_first_key", func(t *testing.T) {
		acc := newF3MultiAccount(91121, true)
		upstream := &f3MultiUpstream{status: map[string]int{"model-a": http.StatusOK}}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(acc), upstream, &config.Config{}, &fakeQuotaAlertStore{})
		res := svc.runCompletionProbe(context.Background(), acc)
		require.Equal(t, f3ProbeRecovered2xx, res.Class)
		require.Equal(t, []string{firstKey}, upstream.models(), "402 到期探针仍只探首键一次")
	})

	t.Run("th_confirmation_probe_uses_first_key", func(t *testing.T) {
		acc := newF3MultiAccount(91122, true)
		upstream := &f3MultiUpstream{status: map[string]int{"model-a": http.StatusOK}}
		svc := NewCNQuotaLifecycleService(newQuotaLifecycleFakeRepo(acc), upstream, &config.Config{}, &fakeQuotaAlertStore{})
		outcome, err := svc.probeTokenHarborExhaustion(context.Background(), acc)
		require.NoError(t, err)
		require.Equal(t, quotaProbeRecovered, outcome)
		require.Equal(t, []string{firstKey}, upstream.models(), "TH 确认探针仍只探首键一次")
	})
}

// TestF3MultiModelObservability 覆盖派发单测试要求 4：每个模型的 class/status 可见，
// 解冻与保持冻结两种结局都有 probe_result 事件，且不记响应体/API key。
func TestF3MultiModelObservability(t *testing.T) {
	capture := func(f *f3MultiFixture) *bytes.Buffer {
		buf := &bytes.Buffer{}
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })
		require.NoError(t, f.svc.sweepF3RecoveryAccount(context.Background(), f.acc, f.rec, f.now))
		return buf
	}

	t.Run("recovered", func(t *testing.T) {
		f := newF3MultiFixture(t, 9121, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
		buf := capture(f)
		entries := f3MultiLogEntries(buf, "cn_quota_403_recovery_probe_model_result")
		require.Len(t, entries, 2)
		require.Equal(t, "model-a", entries[0]["model"])
		require.Equal(t, string(f3ProbeRecovered2xx), entries[0]["response_class"])
		require.Equal(t, "model-b", entries[1]["model"])
		require.Equal(t, string(f3ProbeUnclassified), entries[1]["response_class"])
		require.Equal(t, float64(http.StatusNotFound), entries[1]["status"])
		results := f3MultiLogEntries(buf, eventCNQuota403RecoveryProbeResult)
		require.Len(t, results, 1)
		require.Equal(t, "recovered", results[0]["result"])
		require.NotContains(t, buf.String(), "f3multi-test-key")
	})

	t.Run("kept_frozen", func(t *testing.T) {
		f := newF3MultiFixture(t, 9122, map[string]int{"model-a": http.StatusOK, "model-b": http.StatusNotFound})
		f.repo.setErr = errors.New("write failed")
		f.repo.setErrFor = "model-b"
		buf := capture(f)
		require.Len(t, f3MultiLogEntries(buf, "cn_quota_403_recovery_probe_model_result"), 2)
		results := f3MultiLogEntries(buf, eventCNQuota403RecoveryProbeResult)
		require.Len(t, results, 1)
		require.Equal(t, "kept_for_sweep", results[0]["result"])
		require.NotContains(t, buf.String(), "f3multi-test-key")
	})
}
