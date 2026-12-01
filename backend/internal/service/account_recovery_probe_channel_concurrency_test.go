//go:build unit

package service

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// channelLockFake 让 leader 锁立即成功，但每个账号级锁阻塞到测试放行；
// 这样"进入 probeRecoveryAccount 的 goroutine 数"就等于名额实际发放数。
type channelLockFake struct {
	entered chan int64
	release chan struct{}
}

func (l *channelLockFake) TryAcquireLeaderLock(_ context.Context, key, _ string, _ time.Duration) (bool, error) {
	if key == accountRecoveryLeaderLockKey {
		return true, nil
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(key, "recovery:probe:"), 10, 64)
	if err != nil {
		return false, err
	}
	select {
	case l.entered <- id:
	default:
	}
	<-l.release
	return true, nil
}

func (l *channelLockFake) ReleaseLeaderLock(context.Context, string, string) error { return nil }

// channelRepo 只实现 RunRecoveryChannel 触达的窄面方法。
type channelRepo struct {
	AccountRepository
	candidates []*Account
}

func (r *channelRepo) ListProbeDueAccounts(context.Context, time.Time, int) ([]*Account, error) {
	return r.candidates, nil
}
func (r *channelRepo) ClearRecoveryProbeComponent(context.Context, int64, string, int64) (bool, error) {
	return false, nil
}
func (r *channelRepo) RescheduleRecoveryProbeComponent(context.Context, int64, string, int64, time.Time) (bool, error) {
	return false, nil
}

func channelAccount(id int64, platform string) *Account {
	due := time.Now().Add(-time.Second).Format(time.RFC3339Nano)
	return &Account{
		ID:       id,
		Platform: platform,
		Extra: recoveryProbeTestExtra(map[string]any{
			"transport": map[string]any{"gen": id, "due": due, "mode": "transient"},
		}),
	}
}

func collectEntered(ch <-chan int64, expected int, timeout time.Duration) []int64 {
	got := make([]int64, 0, expected)
	deadline := time.After(timeout)
	for len(got) < expected {
		select {
		case id := <-ch:
			got = append(got, id)
		case <-deadline:
			return got
		}
	}
	return got
}

// TestRecoveryChannelCursorConcurrencyCappedAtFour 反证 limit=4 必须真限制同时探测数。
func TestRecoveryChannelCursorConcurrencyCappedAtFour(t *testing.T) {
	repo := &channelRepo{}
	for i := int64(1); i <= 8; i++ {
		repo.candidates = append(repo.candidates, channelAccount(i, PlatformCursor))
	}
	lock := &channelLockFake{entered: make(chan int64, 32), release: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(lock.release) }) }
	defer unblock()
	p := &AccountHealthRecoveryProbeService{accountRepo: repo, recoveryLock: lock}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { p.RunRecoveryChannel(ctx); close(done) }()

	require.Len(t, collectEntered(lock.entered, 4, 2*time.Second), 4,
		"cursor 同时探测必须封顶 4 个")
	select {
	case extra := <-lock.entered:
		t.Fatalf("第 5 个 cursor 探测被放行: %d", extra)
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunRecoveryChannel 未收敛")
	}
}

// TestRecoveryChannelNonCursorNotBlockedByCursorCap 实证 cursor 探满时别的号仍被派发。
func TestRecoveryChannelNonCursorNotBlockedByCursorCap(t *testing.T) {
	repo := &channelRepo{}
	// 候选总数 7 <= 总量上限 8：隔离 cursor 专属名额，避免总量名额先被 cursor 占满。
	for i := int64(1); i <= 6; i++ {
		repo.candidates = append(repo.candidates, channelAccount(i, PlatformCursor))
	}
	repo.candidates = append(repo.candidates, channelAccount(101, PlatformOpenAI))
	lock := &channelLockFake{entered: make(chan int64, 32), release: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(lock.release) }) }
	defer unblock()
	p := &AccountHealthRecoveryProbeService{accountRepo: repo, recoveryLock: lock}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { p.RunRecoveryChannel(ctx); close(done) }()

	got := collectEntered(lock.entered, 5, 2*time.Second)
	require.Len(t, got, 5, "4 个 cursor 在跑时非 cursor 候选仍须被派发")
	require.Contains(t, got, int64(101), "非 cursor 账号不得被 cursorSem 挡住")
	unblock()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunRecoveryChannel 未收敛")
	}
}

// TestRecoveryChannelTotalConcurrencyCappedAtEight 锁定总量上限 8。
func TestRecoveryChannelTotalConcurrencyCappedAtEight(t *testing.T) {
	repo := &channelRepo{}
	for i := int64(1); i <= 12; i++ {
		repo.candidates = append(repo.candidates, channelAccount(i, PlatformOpenAI))
	}
	lock := &channelLockFake{entered: make(chan int64, 32), release: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(lock.release) }) }
	defer unblock()
	p := &AccountHealthRecoveryProbeService{accountRepo: repo, recoveryLock: lock}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { p.RunRecoveryChannel(ctx); close(done) }()

	require.Len(t, collectEntered(lock.entered, 8, 2*time.Second), 8, "总数同时探测必须封顶 8 个")
	select {
	case extra := <-lock.entered:
		t.Fatalf("第 9 个探测被放行: %d", extra)
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunRecoveryChannel 未收敛")
	}
}
