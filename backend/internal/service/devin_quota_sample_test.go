package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// devinQuotaSampleRepoStub 同时扮演 AccountRepository（嵌入 stub）与
// devinQuotaSampleWriter（实现 InsertDevinQuotaSample）。
type devinQuotaSampleRepoStub struct {
	stubOpenAIAccountRepo
	got    *DevinQuotaSampleRecord
	err    error
	calls  int
}

func (r *devinQuotaSampleRepoStub) InsertDevinQuotaSample(_ context.Context, rec *DevinQuotaSampleRecord) error {
	r.calls++
	if r.err != nil {
		return r.err
	}
	copied := *rec
	r.got = &copied
	return nil
}

func (r *devinQuotaSampleRepoStub) ListDevinQuotaSamples(_ context.Context, _ int64, _ int) ([]DevinQuotaSample, error) {
	return nil, nil
}

func devinTestStatus() *DevinAccountStatus {
	daily := 42
	weekly := 73
	balance := 12.5
	dReset := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	wReset := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fetched := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	return &DevinAccountStatus{
		Plan:                   "pro",
		BalanceUSD:             &balance,
		DailyRemainingPercent:  &daily,
		WeeklyRemainingPercent: &weekly,
		DailyResetAt:           &dReset,
		WeeklyResetAt:          &wReset,
		FetchedAt:              fetched,
	}
}

func TestGetDevinQuotaHistory_NoReaderReturnsEmpty(t *testing.T) {
	t.Parallel()

	// 桩只嵌入 AccountRepository、不实现 reader 时，读取返回空而非报错。
	svc := &AccountUsageService{accountRepo: &stubOpenAIAccountRepo{}}
	got, err := svc.GetDevinQuotaHistory(context.Background(), 992, 0)
	require.NoError(t, err)
	require.Empty(t, got)

	var nilSvc *AccountUsageService
	got, err = nilSvc.GetDevinQuotaHistory(context.Background(), 992, 0)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestRecordDevinQuotaSample_WritesAllFields(t *testing.T) {
	t.Parallel()

	repo := &devinQuotaSampleRepoStub{}
	svc := &AccountUsageService{accountRepo: repo}
	st := devinTestStatus()

	svc.recordDevinQuotaSample(context.Background(), 992, st)

	require.Equal(t, 1, repo.calls)
	require.NotNil(t, repo.got)
	require.Equal(t, int64(992), repo.got.AccountID)
	require.Equal(t, st.FetchedAt, repo.got.SampledAt)
	require.Equal(t, "pro", repo.got.Plan)
	require.NotNil(t, repo.got.BalanceUSD)
	require.InDelta(t, 12.5, *repo.got.BalanceUSD, 1e-9)
	require.NotNil(t, repo.got.DailyRemainingPercent)
	require.Equal(t, 42, *repo.got.DailyRemainingPercent)
	require.NotNil(t, repo.got.WeeklyRemainingPercent)
	require.Equal(t, 73, *repo.got.WeeklyRemainingPercent)
	require.NotNil(t, repo.got.DailyResetAt)
	require.Equal(t, st.DailyResetAt, repo.got.DailyResetAt)
	require.NotNil(t, repo.got.WeeklyResetAt)
	require.Equal(t, st.WeeklyResetAt, repo.got.WeeklyResetAt)
}

func TestRecordDevinQuotaSample_FailedInsertIsNonFatal(t *testing.T) {
	t.Parallel()

	repo := &devinQuotaSampleRepoStub{err: errors.New("db down")}
	svc := &AccountUsageService{accountRepo: repo}

	// 不 panic、不返回错误即通过：记账失败不得影响额度展示。
	require.NotPanics(t, func() {
		svc.recordDevinQuotaSample(context.Background(), 992, devinTestStatus())
	})
	require.Equal(t, 1, repo.calls)
}

func TestRecordDevinQuotaSample_NilInputsSafe(t *testing.T) {
	t.Parallel()

	repo := &devinQuotaSampleRepoStub{}
	svc := &AccountUsageService{accountRepo: repo}

	require.NotPanics(t, func() {
		svc.recordDevinQuotaSample(context.Background(), 992, nil)
	})
	require.Equal(t, 0, repo.calls)

	var nilSvc *AccountUsageService
	require.NotPanics(t, func() {
		nilSvc.recordDevinQuotaSample(context.Background(), 992, devinTestStatus())
	})
}

func TestRecordDevinQuotaSample_ZeroFetchedAtFallsBackToNow(t *testing.T) {
	t.Parallel()

	repo := &devinQuotaSampleRepoStub{}
	svc := &AccountUsageService{accountRepo: repo}
	st := devinTestStatus()
	st.FetchedAt = time.Time{}

	before := time.Now().UTC()
	svc.recordDevinQuotaSample(context.Background(), 992, st)
	after := time.Now().UTC()

	require.NotNil(t, repo.got)
	require.False(t, repo.got.SampledAt.Before(before))
	require.False(t, repo.got.SampledAt.After(after))
}

func TestRecordDevinQuotaSample_MissingFieldsStayNil(t *testing.T) {
	t.Parallel()

	repo := &devinQuotaSampleRepoStub{}
	svc := &AccountUsageService{accountRepo: repo}

	svc.recordDevinQuotaSample(context.Background(), 992, &DevinAccountStatus{
		FetchedAt: devinTestStatus().FetchedAt,
	})

	require.NotNil(t, repo.got)
	require.Nil(t, repo.got.BalanceUSD)
	require.Nil(t, repo.got.DailyRemainingPercent)
	require.Nil(t, repo.got.WeeklyRemainingPercent)
	require.Nil(t, repo.got.DailyResetAt)
	require.Nil(t, repo.got.WeeklyResetAt)
}
