package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/stretchr/testify/require"
)

type lockingRenewalRepo struct {
	userSubRepoNoop
	mu                 sync.Mutex
	stale              UserSubscription
	current            UserSubscription
	lockReads          int
	resetCalls         int
	resetDaily         bool
	resetWeekly        bool
	resetMonthly       bool
	resetDailyStart    time.Time
	resetPeriodicStart time.Time
}

func (r *lockingRenewalRepo) ExistsByUserIDAndGroupID(context.Context, int64, int64) (bool, error) {
	return true, nil
}

func (r *lockingRenewalRepo) GetByUserIDAndGroupID(context.Context, int64, int64) (*UserSubscription, error) {
	copy := r.stale
	return &copy, nil
}

func (r *lockingRenewalRepo) GetByID(_ context.Context, _ int64) (*UserSubscription, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	copy := r.current
	return &copy, nil
}

func (r *lockingRenewalRepo) GetByIDForUpdate(_ context.Context, _ int64) (*UserSubscription, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lockReads++
	copy := r.current
	return &copy, nil
}

func (r *lockingRenewalRepo) ExtendExpiry(_ context.Context, _ int64, expiresAt time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current.ExpiresAt = expiresAt
	return nil
}

func (r *lockingRenewalRepo) UpdateStatus(_ context.Context, _ int64, status string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current.Status = status
	return nil
}

func (r *lockingRenewalRepo) UpdateNotes(_ context.Context, _ int64, notes string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current.Notes = notes
	return nil
}

func (r *lockingRenewalRepo) Update(_ context.Context, sub *UserSubscription) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current = *sub
	return nil
}

func (r *lockingRenewalRepo) ResetUsageWindows(_ context.Context, _ int64, resetDaily, resetWeekly, resetMonthly bool, dailyStart, periodicStart time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetCalls++
	r.resetDaily = resetDaily
	r.resetWeekly = resetWeekly
	r.resetMonthly = resetMonthly
	r.resetDailyStart = dailyStart
	r.resetPeriodicStart = periodicStart
	if resetDaily {
		r.current.DailyUsageUSD = 0
		r.current.DailyWindowStart = &dailyStart
	}
	if resetWeekly {
		r.current.WeeklyUsageUSD = 0
		r.current.WeeklyWindowStart = &periodicStart
	}
	if resetMonthly {
		r.current.MonthlyUsageUSD = 0
		r.current.MonthlyWindowStart = &periodicStart
	}
	return nil
}

func TestAssignOrExtendSubscriptionUsesLockedCurrentRow(t *testing.T) {
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	lockedExpiry := now.AddDate(0, 0, 20)
	windowStart := now.Add(-24 * time.Hour)
	repo := &lockingRenewalRepo{
		stale: UserSubscription{ID: 7, UserID: 11, GroupID: 13, ExpiresAt: now.Add(-time.Hour), Status: SubscriptionStatusExpired, Notes: "stale"},
		current: UserSubscription{
			ID: 7, UserID: 11, GroupID: 13, StartsAt: now.AddDate(0, 0, -10), ExpiresAt: lockedExpiry,
			Status: SubscriptionStatusSuspended, Notes: "current", DailyWindowStart: &windowStart, DailyUsageUSD: 4,
		},
	}
	svc := NewSubscriptionService(&subscriptionGroupRepoStub{group: &Group{ID: 13, SubscriptionType: SubscriptionTypeSubscription}}, repo, nil, nil, nil)
	svc.now = func() time.Time { return now }

	sub, extended, err := svc.AssignOrExtendSubscription(context.Background(), &AssignSubscriptionInput{
		UserID: 11, GroupID: 13, ValidityDays: 5, Notes: "renewed",
	})

	require.NoError(t, err)
	require.True(t, extended)
	require.Equal(t, 1, repo.lockReads)
	require.Equal(t, lockedExpiry.AddDate(0, 0, 5), sub.ExpiresAt)
	require.Equal(t, SubscriptionStatusActive, sub.Status)
	require.Equal(t, "current\nrenewed", sub.Notes)
	require.Equal(t, timezone.StartOfDay(now), *sub.DailyWindowStart)
	require.Equal(t, float64(0), sub.DailyUsageUSD)
	require.Equal(t, 1, repo.resetCalls)
	require.True(t, repo.resetDaily)
	require.True(t, repo.resetWeekly)
	require.True(t, repo.resetMonthly)
	require.Equal(t, timezone.StartOfDay(now), repo.resetDailyStart)
	require.Equal(t, now, repo.resetPeriodicStart)
}

func TestAssignOrExtendSubscriptionRenewalResetsUsageWindows(t *testing.T) {
	now := time.Date(2026, 8, 2, 12, 30, 0, 0, time.UTC)
	startsAt := now.AddDate(0, 0, -10)
	initialExpiry := now.AddDate(0, 0, 5)
	oldDailyStart := now.Add(-48 * time.Hour)
	oldPeriodicStart := now.AddDate(0, 0, -3)
	current := UserSubscription{
		ID: 51, UserID: 61, GroupID: 71, StartsAt: startsAt, ExpiresAt: initialExpiry,
		Status: SubscriptionStatusSuspended, Notes: "base",
		DailyWindowStart: &oldDailyStart, WeeklyWindowStart: &oldPeriodicStart, MonthlyWindowStart: &oldPeriodicStart,
		DailyUsageUSD: 12.5, WeeklyUsageUSD: 80, MonthlyUsageUSD: 300,
	}
	repo := &lockingRenewalRepo{stale: current, current: current}
	svc := NewSubscriptionService(&subscriptionGroupRepoStub{group: &Group{ID: 71, SubscriptionType: SubscriptionTypeSubscription}}, repo, nil, nil, nil)
	svc.now = func() time.Time { return now }

	sub, extended, err := svc.AssignOrExtendSubscription(context.Background(), &AssignSubscriptionInput{
		UserID: 61, GroupID: 71, ValidityDays: 9, Notes: "renew-note",
	})

	require.NoError(t, err)
	require.True(t, extended)
	require.Equal(t, float64(0), sub.DailyUsageUSD)
	require.Equal(t, float64(0), sub.WeeklyUsageUSD)
	require.Equal(t, float64(0), sub.MonthlyUsageUSD)
	require.Equal(t, timezone.StartOfDay(now), *sub.DailyWindowStart)
	require.Equal(t, now, *sub.WeeklyWindowStart)
	require.Equal(t, now, *sub.MonthlyWindowStart)
	require.Equal(t, 1, repo.resetCalls)
	require.True(t, repo.resetDaily)
	require.True(t, repo.resetWeekly)
	require.True(t, repo.resetMonthly)
	require.Equal(t, timezone.StartOfDay(now), repo.resetDailyStart)
	require.Equal(t, now, repo.resetPeriodicStart)
	require.Equal(t, initialExpiry.AddDate(0, 0, 9), sub.ExpiresAt)
	require.Equal(t, startsAt, sub.StartsAt)
	require.Equal(t, SubscriptionStatusActive, sub.Status)
	require.Equal(t, "base\nrenew-note", sub.Notes)
}

func TestAssignOrExtendSubscriptionSerializedRenewalsAccumulateDays(t *testing.T) {
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	initialExpiry := now.AddDate(0, 0, 10)
	stale := UserSubscription{ID: 17, UserID: 21, GroupID: 23, StartsAt: now, ExpiresAt: initialExpiry, Status: SubscriptionStatusActive, DailyUsageUSD: 3, WeeklyUsageUSD: 7, MonthlyUsageUSD: 11}
	repo := &lockingRenewalRepo{stale: stale, current: stale}
	svc := NewSubscriptionService(&subscriptionGroupRepoStub{group: &Group{ID: 23, SubscriptionType: SubscriptionTypeSubscription}}, repo, nil, nil, nil)
	svc.now = func() time.Time { return now }
	input := &AssignSubscriptionInput{UserID: 21, GroupID: 23, ValidityDays: 7}

	_, _, err := svc.AssignOrExtendSubscription(context.Background(), input)
	require.NoError(t, err)
	second, _, err := svc.AssignOrExtendSubscription(context.Background(), input)
	require.NoError(t, err)

	require.Equal(t, 2, repo.lockReads)
	require.Equal(t, 2, repo.resetCalls)
	require.Equal(t, initialExpiry.AddDate(0, 0, 14), second.ExpiresAt)
	require.Equal(t, float64(0), second.DailyUsageUSD)
	require.Equal(t, float64(0), second.WeeklyUsageUSD)
	require.Equal(t, float64(0), second.MonthlyUsageUSD)
}

func TestExtendSubscriptionUsesLockedCurrentRow(t *testing.T) {
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	initialExpiry := now.AddDate(0, 0, 10)
	repo := &lockingRenewalRepo{current: UserSubscription{
		ID: 37, UserID: 41, GroupID: 43, ExpiresAt: initialExpiry, Status: SubscriptionStatusActive,
	}}
	svc := NewSubscriptionService(nil, repo, nil, nil, nil)
	svc.now = func() time.Time { return now }

	updated, err := svc.ExtendSubscription(context.Background(), 7, 5)

	require.NoError(t, err)
	require.Equal(t, 1, repo.lockReads)
	require.Equal(t, initialExpiry.AddDate(0, 0, 5), updated.ExpiresAt)
}

func TestAssignSubscriptionDoesNotReactivateRowSuspendedAfterStaleRead(t *testing.T) {
	now := time.Date(2026, 8, 2, 12, 0, 0, 0, time.UTC)
	windowStart := now.Add(-24 * time.Hour)
	current := UserSubscription{
		ID: 27, UserID: 31, GroupID: 33, StartsAt: now.AddDate(0, 0, -10), ExpiresAt: now.Add(-time.Hour),
		Status: SubscriptionStatusSuspended, Notes: "suspended", DailyWindowStart: &windowStart, DailyUsageUSD: 4,
	}
	repo := &lockingRenewalRepo{
		stale:   UserSubscription{ID: 27, UserID: 31, GroupID: 33, ExpiresAt: now.Add(-time.Hour), Status: SubscriptionStatusExpired},
		current: current,
	}
	svc := NewSubscriptionService(&subscriptionGroupRepoStub{group: &Group{ID: 33, SubscriptionType: SubscriptionTypeSubscription}}, repo, nil, nil, nil)
	svc.now = func() time.Time { return now }

	sub, reused, err := svc.assignSubscriptionWithReuse(context.Background(), &AssignSubscriptionInput{
		UserID: 31, GroupID: 33, ValidityDays: 5, Notes: "renewed",
	})

	require.NoError(t, err)
	require.True(t, reused)
	require.Equal(t, 1, repo.lockReads)
	require.Equal(t, current, repo.current)
	require.Equal(t, SubscriptionStatusSuspended, sub.Status)
	require.Equal(t, current.ExpiresAt, sub.ExpiresAt)
	require.Equal(t, current.Notes, sub.Notes)
}
