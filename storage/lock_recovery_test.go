package storage

import (
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/singnet/snet-daemon/v6/lifecycle"
	"github.com/stretchr/testify/require"
)

var errLostReply = errors.New("reply is lost")

// unreliableStorage can lose the reply to a write that it has applied, drop a
// write, or be completely unavailable.
type unreliableStorage struct {
	AtomicStorage
	loseReply func() bool
	dropWrite func() bool
	offline   atomic.Bool
}

func (s *unreliableStorage) write(apply func() (bool, error)) (bool, error) {
	if s.offline.Load() || s.dropWrite != nil && s.dropWrite() {
		return false, errLostReply
	}
	ok, err := apply()
	if s.loseReply != nil && s.loseReply() {
		return false, errLostReply
	}
	return ok, err
}

func (s *unreliableStorage) ExecuteTransaction(request CASRequest) (bool, error) {
	return s.write(func() (bool, error) { return s.AtomicStorage.ExecuteTransaction(request) })
}

func (s *unreliableStorage) CompareAndSwap(key, previous, next string) (bool, error) {
	return s.write(func() (bool, error) { return s.AtomicStorage.CompareAndSwap(key, previous, next) })
}

func once() func() bool {
	var done atomic.Bool
	return func() bool { return done.CompareAndSwap(false, true) }
}

func requireLock(t *testing.T, store AtomicStorage, want bool) Lock {
	t.Helper()
	lock, ok, err := NewLocker(store).Lock("shared")
	require.NoError(t, err)
	require.Equal(t, want, ok)
	return lock
}

func forNewAndReleasedLock(t *testing.T, test func(t *testing.T, store *MemoryStorage)) {
	for name, released := range map[string]bool{"new lock": false, "released lock": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := NewMemStorage()
				if released {
					require.NoError(t, store.Put("shared", unlocked))
				}
				test(t, store)
			})
		})
	}
}

func TestLockIsHeldWhenOnlyTheReplyIsLost(t *testing.T) {
	forNewAndReleasedLock(t, func(t *testing.T, store *MemoryStorage) {
		lock := requireLock(t, &unreliableStorage{AtomicStorage: store, loseReply: once()}, true)
		requireLock(t, store, false)
		require.NoError(t, lock.Unlock())
		require.NoError(t, requireLock(t, store, true).Unlock())
	})
}

func TestLockIsFreeWhenTheWriteIsDropped(t *testing.T) {
	forNewAndReleasedLock(t, func(t *testing.T, store *MemoryStorage) {
		_, ok, err := NewLocker(&unreliableStorage{AtomicStorage: store, dropWrite: once()}).Lock("shared")
		require.ErrorIs(t, err, errLostReply)
		require.False(t, ok)
		require.NoError(t, requireLock(t, store, true).Unlock())
	})
}

func TestAbandonedLockIsReleasedWhenStorageReturns(t *testing.T) {
	forNewAndReleasedLock(t, func(t *testing.T, store *MemoryStorage) {
		unreliable := &unreliableStorage{AtomicStorage: store}
		unreliable.loseReply = func() bool { return unreliable.offline.CompareAndSwap(false, true) }
		_, ok, err := NewLocker(unreliable).Lock("shared")
		require.ErrorIs(t, err, errLostReply)
		require.False(t, ok)

		time.Sleep(10 * time.Minute)
		requireLock(t, store, false)

		unreliable.loseReply = nil
		unreliable.offline.Store(false)
		time.Sleep(recoveryMaxDelay)
		synctest.Wait()
		require.NoError(t, requireLock(t, store, true).Unlock())
	})
}

func TestFailedUnlockDoesNotReleaseTheNextOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := NewMemStorage()
		unreliable := &unreliableStorage{AtomicStorage: store}
		first := requireLock(t, unreliable, true)
		unreliable.offline.Store(true)
		require.ErrorIs(t, first.Unlock(), errLostReply)

		// An operator unlocks the channel manually, and another request locks it.
		require.NoError(t, store.Delete("shared"))
		second := requireLock(t, store, true)

		unreliable.offline.Store(false)
		time.Sleep(recoveryMaxDelay)
		synctest.Wait()
		requireLock(t, store, false)
		require.NoError(t, first.Unlock())
		requireLock(t, store, false)
		require.NoError(t, second.Unlock())
		require.NoError(t, requireLock(t, store, true).Unlock())
	})
}

func TestShutdownMakesLastRecoveryAttempt(t *testing.T) {
	for _, failsDuringShutdown := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			store := NewMemStorage()
			unreliable := &unreliableStorage{AtomicStorage: store}
			background := lifecycle.New()
			lock, ok, err := NewLockerWithRecovery(unreliable, NewRecovery(background)).Lock("shared")
			require.NoError(t, err)
			require.True(t, ok)

			if failsDuringShutdown {
				background.Cancel()
				unreliable.loseReply = once()
				require.ErrorIs(t, lock.Unlock(), errLostReply)
			} else {
				unreliable.offline.Store(true)
				require.ErrorIs(t, lock.Unlock(), errLostReply)
				time.Sleep(time.Minute)
				synctest.Wait()
				unreliable.offline.Store(false)
				background.Cancel()
			}
			background.Wait()
			require.NoError(t, requireLock(t, store, true).Unlock())
		})
	}
}

// legacyLock is the acquisition of daemon versions without owner tokens.
func legacyLock(store AtomicStorage, name string) (bool, error) {
	value, ok, err := store.Get(name)
	if err != nil {
		return false, err
	}
	if !ok {
		return store.PutIfAbsent(name, "locked")
	}
	if value == "locked" {
		return false, nil
	}
	return store.CompareAndSwap(name, "unlocked", "locked")
}

func TestLockIsSharedWithEarlierVersions(t *testing.T) {
	forNewAndReleasedLock(t, func(t *testing.T, store *MemoryStorage) {
		lock := requireLock(t, store, true)
		ok, err := legacyLock(store, "shared")
		require.NoError(t, err)
		require.False(t, ok, "an earlier version must respect the new lock")
		require.NoError(t, lock.Unlock())

		ok, err = legacyLock(store, "shared")
		require.NoError(t, err)
		require.True(t, ok, "an earlier version must be able to use a released lock")
		requireLock(t, store, false)
		ok, err = store.CompareAndSwap("shared", "locked", "unlocked")
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, requireLock(t, store, true).Unlock())
	})
}

func TestConcurrentLocksWithLostReplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := NewMemStorage()
		unreliable := &unreliableStorage{
			AtomicStorage: store,
			loseReply:     func() bool { return rand.IntN(4) == 0 },
			dropWrite:     func() bool { return rand.IntN(4) == 0 },
		}
		var holders atomic.Int32
		var requests sync.WaitGroup
		for range 32 {
			requests.Go(func() {
				for acquired := 0; acquired < 5; {
					lock, ok, err := NewLocker(unreliable).Lock("shared")
					if err == nil && ok {
						acquired++
						if holders.Add(1) != 1 {
							t.Error("two requests hold the lock")
						}
						time.Sleep(time.Millisecond)
						holders.Add(-1)
						_ = lock.Unlock()
					}
					time.Sleep(time.Duration(rand.IntN(200)) * time.Millisecond)
				}
			})
		}
		requests.Wait()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.NoError(t, requireLock(t, store, true).Unlock())
	})
}

// guardedStores returns stores for locks and values that share their underlying
// storage, the way payment channels and their locks do.
func guardedStores(base AtomicStorage) (locks, values AtomicStorage) {
	common := NewPrefixedAtomicStorage(NewPrefixedAtomicStorage(base, "network/org"), "contract")
	return NewPrefixedAtomicStorage(common, "/lock"), NewPrefixedAtomicStorage(common, "/value")
}

func replaceValue(previous, next string) CASRequest {
	return CASRequest{
		ConditionKeys: []string{"shared"},
		Update: func(current []KeyValueData) ([]KeyValueData, bool, error) {
			if len(current) != 1 || current[0].Key != "shared" {
				return nil, false, errors.New("the lock must not be visible to the request")
			}
			return []KeyValueData{{Key: "shared", Value: next, Present: true}}, current[0].Value == previous, nil
		},
	}
}

func TestLockGuardsTransactions(t *testing.T) {
	for _, test := range []struct {
		name string
		// change is what happens after the owner has acquired the lock.
		change  func(t *testing.T, locks, values AtomicStorage)
		want    string
		wantErr error
	}{
		{"lock is held", func(*testing.T, AtomicStorage, AtomicStorage) {}, "mine", nil},
		{"lock expired", func(t *testing.T, locks, _ AtomicStorage) {
			require.NoError(t, locks.Delete("shared"))
		}, "mine", nil},
		{"lock is held by another request", func(t *testing.T, locks, _ AtomicStorage) {
			require.NoError(t, locks.Delete("shared"))
			requireLock(t, locks, true)
		}, "initial", ErrLockLost},
		{"lock is held by an earlier version", func(t *testing.T, locks, _ AtomicStorage) {
			require.NoError(t, locks.Delete("shared"))
			ok, err := legacyLock(locks, "shared")
			require.NoError(t, err)
			require.True(t, ok)
		}, "initial", ErrLockLost},
		{"another request has finished", func(t *testing.T, locks, values AtomicStorage) {
			require.NoError(t, locks.Delete("shared"))
			other := requireLock(t, locks, true)
			ok, err := other.ExecuteTransaction(values, replaceValue("initial", "other"))
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, other.Unlock())
		}, "other", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := NewMemStorage()
			locks, values := guardedStores(base)
			require.NoError(t, values.Put("shared", "initial"))
			lock := requireLock(t, locks, true)
			test.change(t, locks, values)

			ok, err := lock.ExecuteTransaction(values, replaceValue("initial", "mine"))
			require.ErrorIs(t, err, test.wantErr)
			require.Equal(t, test.want == "mine", ok)
			value, _, err := values.Get("shared")
			require.NoError(t, err)
			require.Equal(t, test.want, value)
		})
	}
}

func TestLockRejectsDataInAnotherStorage(t *testing.T) {
	lock := requireLock(t, NewMemStorage(), true)
	ok, err := lock.ExecuteTransaction(NewMemStorage(), replaceValue("", "mine"))
	require.ErrorContains(t, err, "not in the same storage")
	require.False(t, ok)
}
