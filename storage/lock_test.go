package storage

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLockerLifecycleAndIndependentNames(t *testing.T) {
	store := NewMemStorage()
	locker := NewLocker(store)
	first, ok, err := locker.Lock("first")
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, first)
	busy, ok, err := NewLocker(store).Lock("first")
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, busy)
	second, ok, err := locker.Lock("second")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, second.Unlock())
	require.NoError(t, first.Unlock())
	// An immediate repeated unlock leaves the key available for the next acquisition.
	require.NoError(t, first.Unlock())
	again, ok, err := NewLocker(store).Lock("first")
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, again.Unlock())
}

func TestLockerConcurrentAcquisitionHasOneWinner(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new key"
		if existing {
			name = "released key"
		}
		t.Run(name, func(t *testing.T) {
			store := NewMemStorage()
			if existing {
				require.NoError(t, store.Put("shared", unlocked))
			}
			type result struct {
				lock Lock
				ok   bool
				err  error
			}
			const contenders = 32
			start := make(chan struct{})
			results := make(chan result, contenders)
			for range contenders {
				go func() {
					<-start
					lock, ok, err := NewLocker(store).Lock("shared")
					results <- result{lock, ok, err}
				}()
			}
			close(start)
			var winner Lock
			wins := 0
			for range contenders {
				got := <-results
				require.NoError(t, got.err)
				if got.ok {
					require.NotNil(t, got.lock)
					wins++
					winner = got.lock
				} else {
					require.Nil(t, got.lock)
				}
			}
			require.Equal(t, 1, wins)
			require.NoError(t, winner.Unlock())
			next, ok, err := NewLocker(store).Lock("shared")
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, next.Unlock())
		})
	}
}

type lockerStorageHooks struct {
	AtomicStorage
	executeTransaction func(CASRequest) (bool, error)
	compareAndSwap     func(string, string, string) (bool, error)
}

func (s *lockerStorageHooks) ExecuteTransaction(request CASRequest) (bool, error) {
	if s.executeTransaction != nil {
		return s.executeTransaction(request)
	}
	return s.AtomicStorage.ExecuteTransaction(request)
}
func (s *lockerStorageHooks) CompareAndSwap(key, previous, next string) (bool, error) {
	if s.compareAndSwap != nil {
		return s.compareAndSwap(key, previous, next)
	}
	return s.AtomicStorage.CompareAndSwap(key, previous, next)
}

func TestLockerStorageErrorsAndLostRaces(t *testing.T) {
	failure := errors.New("lock storage unavailable")
	for _, present := range []bool{false, true} {
		for _, wantErr := range []error{nil, failure} {
			t.Run(fmt.Sprintf("present=%t/err=%v", present, wantErr), func(t *testing.T) {
				store := &lockerStorageHooks{AtomicStorage: NewMemStorage()}
				if present {
					require.NoError(t, store.Put("shared", unlocked))
				}
				store.executeTransaction = func(request CASRequest) (bool, error) {
					store.executeTransaction = nil
					require.Equal(t, []string{"shared"}, request.ConditionKeys)
					update, ok, err := request.Update([]KeyValueData{{Key: "shared", Value: unlocked, Present: present}})
					require.NoError(t, err)
					require.True(t, ok)
					require.Len(t, update, 1)
					require.Equal(t, "shared", update[0].Key)
					require.True(t, strings.HasPrefix(update[0].Value, lockedPrefix))
					require.True(t, update[0].Leased, "the lock of a crashed daemon must not last")
					return false, wantErr
				}
				lock, ok, err := NewLocker(store).Lock("shared")
				require.ErrorIs(t, err, wantErr)
				require.False(t, ok)
				require.Nil(t, lock)
			})
		}
	}
}

func TestUnlockStorageFailureCanBeRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &lockerStorageHooks{AtomicStorage: NewMemStorage()}
		locker := NewLocker(store)
		lock, ok, err := locker.Lock("shared")
		require.NoError(t, err)
		require.True(t, ok)
		failure := errors.New("unlock storage unavailable")
		var available atomic.Bool
		store.compareAndSwap = func(key, previous, next string) (bool, error) {
			if available.Load() {
				return store.AtomicStorage.CompareAndSwap(key, previous, next)
			}
			require.Equal(t, "shared", key)
			require.True(t, strings.HasPrefix(previous, lockedPrefix))
			require.Equal(t, unlocked, next)
			return false, failure
		}
		require.ErrorIs(t, lock.Unlock(), failure)
		_, ok, err = locker.Lock("shared")
		require.NoError(t, err)
		require.False(t, ok)
		available.Store(true)
		require.NoError(t, lock.Unlock())
		value, present, err := store.Get("shared")
		require.NoError(t, err)
		require.True(t, present)
		require.Equal(t, unlocked, value)
		time.Sleep(recoveryMaxDelay) // Let the background retry finish.
	})
}
