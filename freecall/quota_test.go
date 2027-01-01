package freecall

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/singnet/snet-daemon/v6/config"
	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/stretchr/testify/require"
)

const testLockPrefix = "/freecall/lock"

// flakyStorage fails transactions on the free call usage, but not on the locks.
type flakyStorage struct {
	*storage.MemoryStorage
	beforeWrite, afterWrite atomic.Bool
}

var errFlaky = errors.New("storage is unavailable")

func (s *flakyStorage) ExecuteTransaction(request storage.CASRequest) (bool, error) {
	return storage.ExecuteTransaction(s, request, storage.TransactionPolicy{MaxAttempts: 100, RestartTransactionOnRetry: true})
}

func (s *flakyStorage) CompleteTransaction(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
	usage := len(update) > 0 && strings.HasPrefix(update[0].Key, commonPrefix)
	if usage && s.beforeWrite.Load() {
		return false, errFlaky
	}
	ok, err := s.MemoryStorage.CompleteTransaction(transaction, update)
	if usage && s.afterWrite.Load() {
		return false, errFlaky
	}
	return ok, err
}

func quotaService(t *testing.T, store storage.AtomicStorage) (*lockingUserService, *UserKey) {
	t.Helper()
	locks := storage.NewPrefixedAtomicStorage(store, testLockPrefix)
	service := coverageService(t, store, storage.NewLocker(locks)).(*lockingUserService)
	key, err := service.UserKey(coveragePayment())
	require.NoError(t, err)
	return service, key
}

func requireUsage(t *testing.T, service *lockingUserService, key *UserKey, made, reserved int) {
	t.Helper()
	user, _, err := service.User(key)
	require.NoError(t, err)
	require.Equal(t, made, user.FreeCallsMade)
	require.Equal(t, reserved, user.reserved)
}

// The lock can be lost while a call is running, for example during a network
// outage. The running call must still occupy its place in the quota.
func TestOverlappingCallsDoNotExceedQuota(t *testing.T) {
	for _, commit := range []bool{true, false} {
		store := storage.NewMemStorage()
		service, key := quotaService(t, store)
		require.NoError(t, service.storage.Put(key, coverageUserData(defaultCoverageFails-1)))

		first, err := service.StartTransaction(coveragePayment())
		require.NoError(t, err)
		require.NoError(t, store.Delete(testLockPrefix+"/"+key.String()))
		_, err = service.StartTransaction(coveragePayment())
		require.EqualError(t, err,
			"free call limit has been exceeded, calls made = 9, calls in progress = 1, total free calls eligible = 10")

		if commit {
			require.NoError(t, first.Commit())
			requireUsage(t, service, key, 10, 0)
			_, err = service.StartTransaction(coveragePayment())
			require.ErrorIs(t, err, errQuotaExceeded)
			continue
		}
		require.NoError(t, first.Rollback())
		requireUsage(t, service, key, 9, 0)
		next, err := service.StartTransaction(coveragePayment())
		require.NoError(t, err, "a failed call must not use up the allowance")
		require.NoError(t, next.Commit())
		requireUsage(t, service, key, 10, 0)
	}
}

// lockerWithHook runs a function right before the lock is acquired.
type lockerWithHook struct {
	storage.Locker
	hook func()
}

func (l lockerWithHook) Lock(name string) (storage.Lock, bool, error) {
	l.hook()
	return l.Locker.Lock(name)
}

// Another call may finish after a request has arrived and before it gets the lock.
func TestUsageIsReadAfterLocking(t *testing.T) {
	store := storage.NewMemStorage()
	service, key := quotaService(t, store)
	require.NoError(t, service.storage.Put(key, coverageUserData(defaultCoverageFails-1)))
	delayed, _ := quotaService(t, store)
	delayed.locker = lockerWithHook{Locker: service.locker, hook: func() {
		other, err := service.StartTransaction(coveragePayment())
		require.NoError(t, err)
		require.NoError(t, other.Commit())
	}}
	_, err := delayed.StartTransaction(coveragePayment())
	require.ErrorIs(t, err, errQuotaExceeded)
	requireUsage(t, service, key, 10, 0)
}

// Two daemons serve one user. The locks don't work at all, so only the reservation
// protects the quota.
func TestConcurrentCallsAtQuotaLimit(t *testing.T) {
	for range 50 {
		store := storage.NewMemStorage()
		var services [2]*lockingUserService
		var key *UserKey
		for i := range services {
			services[i], key = quotaService(t, store)
			services[i].locker = mockLocker{lock: mockLock{}, ok: true}
		}
		require.NoError(t, services[0].storage.Put(key, coverageUserData(defaultCoverageFails-3)))

		var served atomic.Int32
		var calls sync.WaitGroup
		for i := range 32 {
			calls.Go(func() {
				transaction, err := services[i%2].StartTransaction(coveragePayment())
				if err != nil {
					return
				}
				if i%4 == 0 {
					_ = transaction.Rollback()
					return
				}
				served.Add(1)
				if err := transaction.Commit(); err != nil {
					t.Error(err)
				}
			})
		}
		calls.Wait()
		require.LessOrEqual(t, served.Load(), int32(3))
		requireUsage(t, services[0], key, 7+int(served.Load()), 0)
	}
}

func TestReservationIsSettledWhenStorageReturns(t *testing.T) {
	for _, test := range []struct {
		name   string
		start  bool // the storage already fails when the call starts
		finish func(Transaction) error
		made   int
	}{
		{"admission", true, nil, 0},
		{"rollback", false, func(transaction Transaction) error { return transaction.Rollback() }, 0},
		{"commit", false, func(transaction Transaction) error {
			if transaction.Commit() == nil {
				return errors.New("commit must report the error")
			}
			return nil
		}, 1},
	} {
		for _, applied := range []bool{false, true} {
			name := test.name + "/write is dropped"
			if applied {
				name = test.name + "/reply is lost"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					store := &flakyStorage{MemoryStorage: storage.NewMemStorage()}
					service, key := quotaService(t, store)
					failure := &store.beforeWrite
					if applied {
						failure = &store.afterWrite
					}
					failure.Store(test.start)
					transaction, err := service.StartTransaction(coveragePayment())
					if test.start {
						require.ErrorContains(t, err, errFlaky.Error())
					} else {
						require.NoError(t, err)
						failure.Store(true)
						require.NoError(t, test.finish(transaction))
					}
					time.Sleep(time.Minute)
					failure.Store(false)
					time.Sleep(time.Minute)
					synctest.Wait()
					requireUsage(t, service, key, test.made, 0)
				})
			})
		}
	}
}

// lateStorage times out on the first write to the usage and applies it later.
type lateStorage struct {
	*storage.MemoryStorage
	late func() (bool, error)
}

func (s *lateStorage) ExecuteTransaction(request storage.CASRequest) (bool, error) {
	return storage.ExecuteTransaction(s, request, storage.TransactionPolicy{MaxAttempts: 1})
}

func (s *lateStorage) CompleteTransaction(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
	if s.late == nil && strings.HasPrefix(update[0].Key, commonPrefix) {
		s.late = func() (bool, error) { return s.MemoryStorage.CompleteTransaction(transaction, update) }
		return false, errFlaky
	}
	return s.MemoryStorage.CompleteTransaction(transaction, update)
}

func TestLateReservationIsRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &lateStorage{MemoryStorage: storage.NewMemStorage()}
		service, key := quotaService(t, store)
		_, err := service.StartTransaction(coveragePayment())
		require.ErrorContains(t, err, errFlaky.Error())
		time.Sleep(time.Minute)
		synctest.Wait()
		ok, err := store.late()
		require.NoError(t, err)
		require.False(t, ok, "the reservation must not appear after it was given up")
		requireUsage(t, service, key, 0, 0)
	})
}

// Nobody can tell whether the call of a crashed daemon was processed, so the call stays
// reserved. An operator can reset the user.
func TestCallOfCrashedDaemonStaysReserved(t *testing.T) {
	store := storage.NewMemStorage()
	service, key := quotaService(t, store)
	require.NoError(t, service.storage.Put(key, coverageUserData(defaultCoverageFails-1)))
	_, err := service.StartTransaction(coveragePayment())
	require.NoError(t, err)
	require.NoError(t, store.Delete(testLockPrefix+"/"+key.String()))
	_, err = service.StartTransaction(coveragePayment())
	require.ErrorIs(t, err, errQuotaExceeded)
	requireUsage(t, service, key, 9, 1)

	available, err := (&StateService{freeCallService: service, serviceMetadata: service.serviceMetadata}).
		checkForFreeCalls(coveragePayment())
	require.NoError(t, err)
	require.Zero(t, available, "the reported allowance must match the admission")

	require.NoError(t, service.storage.Reset(key, coverageUserData(0)))
	requireUsage(t, service, key, 0, 0)
}

func TestResetKeepsCountingCallsInProgress(t *testing.T) {
	service, key := quotaService(t, storage.NewMemStorage())
	transaction, err := service.StartTransaction(coveragePayment())
	require.NoError(t, err)
	require.NoError(t, service.storage.Reset(key, coverageUserData(0)))
	require.NoError(t, transaction.Commit())
	requireUsage(t, service, key, 1, 0)
}

func TestUnlimitedCallsAreCountedWithoutReservation(t *testing.T) {
	restoreFreeCallsPerAddress(t)
	config.Vip().Set(config.FreeCallsPerAddress, map[string]any{strings.ToLower(coverageTestAddress): "unlimited"})
	service, key := quotaService(t, storage.NewMemStorage())
	transaction, err := service.StartTransaction(coveragePayment())
	require.NoError(t, err)
	requireUsage(t, service, key, 0, 0)
	require.NoError(t, transaction.Commit())
	requireUsage(t, service, key, 1, 0)
}
