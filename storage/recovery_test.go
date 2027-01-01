package storage

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/singnet/snet-daemon/v6/lifecycle"
	"github.com/stretchr/testify/require"
)

type testSubject string

func (s testSubject) String() string { return string(s) }

func (r *Recovery) waiting() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// slowOutage makes every recovery attempt take a second and fail while it is down.
type slowOutage struct {
	down                    atomic.Bool
	active, parallel, calls atomic.Int32
}

func (o *slowOutage) attempt() error {
	o.calls.Add(1)
	if active := o.active.Add(1); active > o.parallel.Load() {
		o.parallel.Store(active)
	}
	defer o.active.Add(-1)
	if o.down.Load() {
		time.Sleep(time.Second)
		return errLostReply
	}
	time.Sleep(time.Millisecond)
	return nil
}

func TestRecoveryExecutesOneActionAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recovery, outage := NewRecovery(nil), &slowOutage{}
		outage.down.Store(true)
		for i := range 500 {
			recovery.Retry(testSubject(fmt.Sprint(i)), outage.attempt)
		}
		time.Sleep(time.Hour)
		require.EqualValues(t, 1, outage.parallel.Load())
		require.LessOrEqual(t, outage.calls.Load(), int32(time.Hour/recoveryMaxDelay)+10,
			"the number of attempts must not depend on the number of waiting actions")
		require.Equal(t, 500, recovery.waiting())

		outage.down.Store(false)
		time.Sleep(recoveryMaxDelay + 2*time.Second)
		synctest.Wait()
		require.Zero(t, recovery.waiting())
		require.EqualValues(t, 1, outage.parallel.Load())

		// The recovery must also work again after it was idle.
		recovery.Retry(testSubject("later"), outage.attempt)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Zero(t, recovery.waiting())
	})
}

func TestFailingActionDoesNotBlockOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recovery := NewRecovery(nil)
		var fixed atomic.Bool
		for range 3 {
			recovery.Retry(testSubject("broken"), func() error {
				if fixed.Load() {
					return nil
				}
				return errors.New("broken")
			})
		}
		recovery.Retry(testSubject("fine"), func() error { return nil })
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, 3, recovery.waiting())
		fixed.Store(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Zero(t, recovery.waiting())
	})
}

// While etcd accepts reads but not writes, the outcome of every acquisition is
// unknown. This is how the recovery work could grow without limit.
func TestLongOutageDoesNotAccumulateRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &failingWrites{MemoryStorage: NewMemStorage()}
		store.failing.Store(true)
		recovery := NewRecovery(nil)
		locker := NewLockerWithRecovery(store, recovery)
		for range 200 {
			_, ok, err := locker.Lock("shared")
			require.ErrorIs(t, err, errLostReply)
			require.False(t, ok)
		}
		require.Equal(t, 1, recovery.waiting(), "requests for one lock must share the recovery")

		for i := range 2 * recoveryLimit {
			_, _, err := locker.Lock(fmt.Sprint(i))
			require.Error(t, err)
		}
		require.Equal(t, recoveryLimit, recovery.waiting())
		_, _, err := locker.Lock("another")
		require.ErrorIs(t, err, ErrRecoveryFull)

		store.failing.Store(false)
		lock, ok, err := locker.Lock("shared")
		require.NoError(t, err, "a request must not wait for the background recovery when the storage is back")
		require.True(t, ok)
		require.NoError(t, lock.Unlock())
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Zero(t, recovery.waiting())
		_, ok, err = locker.Lock("another")
		require.NoError(t, err)
		require.True(t, ok)
	})
}

// failingWrites is a storage that can be read while writes fail.
type failingWrites struct {
	*MemoryStorage
	failing atomic.Bool
	delay   time.Duration
}

func (s *failingWrites) ExecuteTransaction(request CASRequest) (bool, error) {
	return ExecuteTransaction(s, request, TransactionPolicy{MaxAttempts: 1})
}

func (s *failingWrites) CompleteTransaction(transaction Transaction, update []KeyValueData) (bool, error) {
	time.Sleep(s.delay)
	if s.failing.Load() {
		return false, errLostReply
	}
	return s.MemoryStorage.CompleteTransaction(transaction, update)
}

// The limits must also hold for requests that arrive at the same time.
func TestBurstDuringOutageIsLimited(t *testing.T) {
	for _, test := range []struct {
		name    string
		lock    func(i int) string
		waiting int
	}{
		{"one lock", func(int) string { return "shared" }, 1},
		{"many locks", func(i int) string { return fmt.Sprint(i) }, recoveryLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &failingWrites{MemoryStorage: NewMemStorage(), delay: time.Second}
				store.failing.Store(true)
				recovery := NewRecovery(nil)
				locker := NewLockerWithRecovery(store, recovery)
				var requests sync.WaitGroup
				for i := range 5000 {
					requests.Go(func() {
						if _, ok, _ := locker.Lock(test.lock(i)); ok {
							t.Error("the lock can't be acquired")
						}
					})
				}
				requests.Wait()
				require.Equal(t, test.waiting, recovery.waiting())
				store.failing.Store(false)
				time.Sleep(time.Hour) // every write takes a second
				synctest.Wait()
				require.Zero(t, recovery.waiting())
				lock, ok, err := locker.Lock("shared")
				require.NoError(t, err)
				require.True(t, ok)
				require.NoError(t, lock.Unlock())
			})
		})
	}
}

// Requests must not start more attempts than the background recovery does.
func TestRequestsDoNotRecoverInParallel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recovery, outage := NewRecovery(nil), &slowOutage{}
		outage.down.Store(true)
		for i := range 10 {
			recovery.Retry(testSubject(fmt.Sprint(i)), outage.attempt)
		}
		var requests sync.WaitGroup
		for i := range 1000 {
			requests.Go(func() {
				if _, err := recovery.Begin(testSubject(fmt.Sprint(i % 10))); err == nil {
					t.Error("the subject isn't recovered")
				}
			})
		}
		requests.Wait()
		require.EqualValues(t, 1, outage.parallel.Load())

		outage.down.Store(false)
		time.Sleep(2 * time.Second) // let the last failing attempt end
		done, err := recovery.Begin(testSubject("3"))
		require.NoError(t, err)
		_, err = recovery.Begin(testSubject("3"))
		require.ErrorIs(t, err, ErrRecoveryBusy)
		done()
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Zero(t, recovery.waiting(), "a successful request must wake the background recovery")
	})
}

// When the storage is back, requests must not wait until all locks are recovered.
func TestRequestsAreServedDuringRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &failingWrites{MemoryStorage: NewMemStorage(), delay: 5 * time.Millisecond}
		store.failing.Store(true)
		recovery := NewRecovery(nil)
		locker := NewLockerWithRecovery(store, recovery)
		for i := range 1000 {
			_, _, err := locker.Lock(fmt.Sprint(i))
			require.Error(t, err)
		}
		store.failing.Store(false)
		for i := 999; i > 500; i -= 5 {
			_, ok, err := locker.Lock(fmt.Sprint(i))
			require.NoError(t, err)
			require.True(t, ok, "lock %d", i)
		}
		require.NotZero(t, recovery.waiting(), "the recovery must still be running in this test")
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Zero(t, recovery.waiting())
	})
}

// A running call must be able to release its lock, even if the limit is reached.
func TestRunningCallsCanExceedTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &failingWrites{MemoryStorage: NewMemStorage()}
		unreliable := &unreliableStorage{AtomicStorage: store}
		recovery := NewRecovery(nil)
		locker := NewLockerWithRecovery(unreliable, recovery)
		held, ok, err := locker.Lock("held")
		require.NoError(t, err)
		require.True(t, ok)
		store.failing.Store(true)
		for i := range recoveryLimit {
			_, _, err = locker.Lock(fmt.Sprint(i))
			require.Error(t, err)
		}
		unreliable.offline.Store(true)
		require.ErrorIs(t, held.Unlock(), errLostReply)
		require.Equal(t, recoveryLimit+1, recovery.waiting())

		unreliable.offline.Store(false)
		store.failing.Store(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Zero(t, recovery.waiting())
		requireLock(t, store, true)
		_, ok, err = locker.Lock("held")
		require.NoError(t, err)
		require.True(t, ok)
	})
}

func TestUnreadableStorageNeedsNoRecovery(t *testing.T) {
	recovery := NewRecovery(nil)
	unreliable := &unreliableStorage{AtomicStorage: NewMemStorage()}
	unreliable.offline.Store(true)
	_, ok, err := NewLockerWithRecovery(unreliable, recovery).Lock("shared")
	require.ErrorIs(t, err, errLostReply)
	require.False(t, ok)
	require.Zero(t, recovery.waiting(), "nothing was written")
}

func TestRecoveryDoesNotDelayShutdown(t *testing.T) {
	for _, test := range []struct {
		name          string
		action        func(release <-chan struct{}) error
		afterShutdown bool
	}{
		{"storage hangs", func(release <-chan struct{}) error { <-release; return errLostReply }, false},
		{"storage hangs after shutdown began", func(release <-chan struct{}) error { <-release; return errLostReply }, true},
		{"storage fails slowly", func(<-chan struct{}) error { time.Sleep(time.Second); return errLostReply }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				background := lifecycle.New()
				recovery := NewRecovery(background)
				var started time.Time
				if test.afterShutdown {
					background.Cancel()
					started = time.Now()
					var requests sync.WaitGroup
					for i := range 100 {
						requests.Go(func() {
							recovery.Retry(testSubject(fmt.Sprint(i)), func() error { return test.action(release) })
						})
					}
					requests.Wait()
				} else {
					for i := range 100 {
						recovery.Retry(testSubject(fmt.Sprint(i)), func() error { return test.action(release) })
					}
					time.Sleep(time.Minute)
					started = time.Now()
					background.Cancel()
				}
				background.Wait()
				require.LessOrEqual(t, time.Since(started), recoveryShutdownTimeout)
				close(release)
				time.Sleep(2 * time.Second) // let the abandoned attempt end
			})
		})
	}
}

// Requests that end one after another during a shutdown share the time limit.
func TestLateRecoverySharesShutdownTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		background := lifecycle.New()
		background.Cancel()
		recovery, attempts := NewRecovery(background), 0
		started := time.Now()
		for range 10 {
			recovery.Retry(testSubject("call"), func() error { attempts++; return nil })
		}
		require.Equal(t, 10, attempts)
		for range 10 {
			recovery.Retry(testSubject("call"), func() error { time.Sleep(time.Second); return errLostReply })
		}
		require.LessOrEqual(t, time.Since(started), recoveryShutdownTimeout)
		time.Sleep(2 * time.Second) // let the abandoned attempt end
	})
}

// Requests that end at overlapping times share the time limit, too. The time that
// they wait together is only counted once.
func TestOverlappingLateRecovery(t *testing.T) {
	late := func(t *testing.T, recovery *Recovery, count int, interval time.Duration, action func() error) {
		var requests sync.WaitGroup
		for i := range count {
			requests.Go(func() {
				time.Sleep(time.Duration(i) * interval)
				recovery.Retry(testSubject(fmt.Sprint(i)), action)
			})
		}
		requests.Wait()
	}
	t.Run("storage hangs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			background, release := lifecycle.New(), make(chan struct{})
			background.Cancel()
			started := time.Now()
			late(t, NewRecovery(background), 50, 90*time.Millisecond, func() error { <-release; return errLostReply })
			require.LessOrEqual(t, time.Since(started), recoveryShutdownTimeout)
			close(release)
		})
	})
	t.Run("storage is slow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			background := lifecycle.New()
			background.Cancel()
			recovery := NewRecovery(background)
			for range 2 {
				late(t, recovery, 20, 0, func() error { time.Sleep(100 * time.Millisecond); return nil })
				require.Zero(t, recovery.waiting())
			}
		})
	})
}

func TestShutdownGivesEveryActionALastAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		background := lifecycle.New()
		recovery := NewRecovery(background)
		attempts := make([]atomic.Int32, 50)
		var shutdown atomic.Bool
		for i := range attempts {
			recovery.Retry(testSubject(fmt.Sprint(i)), func() error {
				if !shutdown.Load() {
					return errLostReply
				}
				attempts[i].Add(1)
				if i%2 == 0 {
					return errLostReply
				}
				return nil
			})
		}
		time.Sleep(time.Minute)
		shutdown.Store(true)
		background.Cancel()
		background.Wait()
		for i := range attempts {
			require.EqualValues(t, 1, attempts[i].Load(), "action %d", i)
		}
		require.Equal(t, len(attempts)/2, recovery.waiting())
	})
}
