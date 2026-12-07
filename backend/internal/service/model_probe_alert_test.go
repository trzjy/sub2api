//go:build unit

package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// modelProbeAlertFakeStore 是本卡专用的 QuotaAlertStore 包内 fake，不与既有
// fakeQuotaAlertStore 等同名测试桩冲突。
type modelProbeAlertFakeStore struct {
	events     []*OpsAlertEvent
	createCall int
	getCall    int
	getErr     error
	createErr  error
}

func (f *modelProbeAlertFakeStore) CreateAlertEvent(_ context.Context, e *OpsAlertEvent) (*OpsAlertEvent, error) {
	f.createCall++
	if f.createErr != nil {
		return nil, f.createErr
	}
	cp := *e
	f.events = append(f.events, &cp)
	return &cp, nil
}

func (f *modelProbeAlertFakeStore) GetActiveQuotaAlert(_ context.Context, dims map[string]any) (*OpsAlertEvent, error) {
	f.getCall++
	if f.getErr != nil {
		return nil, f.getErr
	}
	for _, ev := range f.events {
		if ev.Status == OpsAlertStatusFiring && dimensionsMatch(ev.Dimensions, dims) {
			return ev, nil
		}
	}
	return nil, nil
}

func (f *modelProbeAlertFakeStore) ResolveQuotaAlertOnRecovery(_ context.Context, dims map[string]any) error {
	for _, ev := range f.events {
		if ev.Status == OpsAlertStatusFiring && dimensionsMatch(ev.Dimensions, dims) {
			now := time.Now()
			ev.Status = OpsAlertStatusResolved
			ev.ResolvedAt = &now
		}
	}
	return nil
}

func newModelProbeAlertTestService(store QuotaAlertStore, now time.Time) *CNQuotaLifecycleService {
	return &CNQuotaLifecycleService{alerts: store, nowFunc: func() time.Time { return now }}
}

func TestEnsureModelProbeAlertFiresOnFirstCall(t *testing.T) {
	store := &modelProbeAlertFakeStore{}
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	s := newModelProbeAlertTestService(store, now)
	account := &Account{ID: 207}

	err := s.ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "http_403", 403)
	require.NoError(t, err)
	require.Equal(t, 1, store.createCall)
	require.Len(t, store.events, 1)

	ev := store.events[0]
	require.Equal(t, OpsAlertStatusFiring, ev.Status)
	require.Equal(t, quotaAlertSeverity, ev.Severity)
	require.Equal(t, "model_probe_failed", ev.Dimensions[freshnessDimKind])
	require.Equal(t, int64(207), ev.Dimensions[freshnessDimAccountID])
	require.Equal(t, "gpt-4", ev.Dimensions["model"])
	require.Len(t, ev.Dimensions, 3)
	for _, want := range []string{"207", "gpt-4", "http_403", "403"} {
		require.True(t, strings.Contains(ev.Title, want), "title %q must contain %q", ev.Title, want)
		require.True(t, strings.Contains(ev.Description, want), "description %q must contain %q", ev.Description, want)
	}
	require.Equal(t, now, ev.FiredAt)
	require.False(t, ev.EmailSent, "本轮不声称邮件送达")
}

func TestEnsureModelProbeAlertIdempotent(t *testing.T) {
	store := &modelProbeAlertFakeStore{}
	s := newModelProbeAlertTestService(store, time.Now())
	account := &Account{ID: 207}

	require.NoError(t, s.ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "http_403", 403))
	require.NoError(t, s.ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "rate_limit", 429))
	require.Equal(t, 1, store.createCall, "同账号同模型重复调用不重复创建")
	require.Len(t, store.events, 1)
}

func TestEnsureModelProbeAlertPerModel(t *testing.T) {
	store := &modelProbeAlertFakeStore{}
	s := newModelProbeAlertTestService(store, time.Now())
	account := &Account{ID: 207}

	require.NoError(t, s.ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "http_403", 403))
	require.NoError(t, s.ensureModelProbeAlertFiring(context.Background(), account, "gpt-3", "http_403", 403))
	require.Equal(t, 2, store.createCall)
	require.Len(t, store.events, 2)
	require.Equal(t, "gpt-4", store.events[0].Dimensions["model"])
	require.Equal(t, "gpt-3", store.events[1].Dimensions["model"])
	for _, ev := range store.events {
		require.Equal(t, int64(207), ev.Dimensions[freshnessDimAccountID])
	}
}

func TestEnsureModelProbeAlertGetActiveError(t *testing.T) {
	wantErr := errors.New("lookup failed")
	store := &modelProbeAlertFakeStore{getErr: wantErr}
	s := newModelProbeAlertTestService(store, time.Now())

	got := s.ensureModelProbeAlertFiring(context.Background(), &Account{ID: 207}, "gpt-4", "http_403", 403)
	require.Equal(t, wantErr, got, "GetActiveQuotaAlert 错误必须原样返回，不得静默 nil")
	require.Equal(t, 0, store.createCall)
}

func TestEnsureModelProbeAlertCreateError(t *testing.T) {
	wantErr := errors.New("create failed")
	store := &modelProbeAlertFakeStore{createErr: wantErr}
	s := newModelProbeAlertTestService(store, time.Now())

	got := s.ensureModelProbeAlertFiring(context.Background(), &Account{ID: 207}, "gpt-4", "http_403", 403)
	require.Equal(t, wantErr, got, "CreateAlertEvent 错误必须原样返回")
	require.Equal(t, 1, store.createCall)
	require.Empty(t, store.events)
}

func TestEnsureModelProbeAlertDimsIsolatedFromAccountAlert(t *testing.T) {
	store := &modelProbeAlertFakeStore{}
	s := newModelProbeAlertTestService(store, time.Now())
	account := &Account{ID: 207}

	require.NoError(t, s.ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "http_403", 403))
	require.Len(t, store.events, 1)

	modelDims := store.events[0].Dimensions
	accountDims := quotaAlertDims(account.ID)
	require.NotEqual(t, accountDims, modelDims, "模型告警 dims 不得等于账号级额度告警 dims")
	require.Equal(t, quotaExhaustedAlertKind, accountDims[freshnessDimKind])
	require.NotEqual(t, quotaExhaustedAlertKind, modelDims[freshnessDimKind])
	active, err := store.GetActiveQuotaAlert(context.Background(), accountDims)
	require.NoError(t, err)
	require.Nil(t, active, "账号级告警链未被模型告警污染")
}

func TestEnsureModelProbeAlertNilDependencies(t *testing.T) {
	account := &Account{ID: 207}
	var nilSvc *CNQuotaLifecycleService

	require.Error(t, nilSvc.ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "http_403", 403))
	require.Error(t, (&CNQuotaLifecycleService{}).ensureModelProbeAlertFiring(context.Background(), account, "gpt-4", "http_403", 403))
	require.Error(t, newModelProbeAlertTestService(&modelProbeAlertFakeStore{}, time.Now()).ensureModelProbeAlertFiring(context.Background(), nil, "gpt-4", "http_403", 403))
}
