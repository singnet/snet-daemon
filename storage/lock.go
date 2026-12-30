package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/singnet/snet-daemon/v6/lifecycle"
	"go.uber.org/zap"
)

// ErrLockLost means that another request has acquired the lock in the meantime.
var ErrLockLost = errors.New("lock is held by another request")

// Lock is an acquired lock.
//
// The storage frees the lock of a daemon that crashes or loses contact with the
// storage, so an owner can lose its lock while it is still working. Data that the
// lock protects must therefore be changed with ExecuteTransaction.
type Lock interface {
	// Unlock frees the lock. If the storage doesn't confirm it, Unlock returns an
	// error and the locker keeps trying to free the lock in the background.
	Unlock() (err error)
	// ExecuteTransaction executes a transaction on store, which must share its
	// underlying storage with the lock. If another request holds the lock when the
	// transaction is applied, nothing is changed and err is ErrLockLost. If the
	// lock was lost but nobody holds it, the transaction is still executed. The
	// request must check that the data hasn't changed since the owner has read it.
	ExecuteTransaction(store AtomicStorage, request CASRequest) (ok bool, err error)
}

// Locker is an interface to acquire lock
type Locker interface {
	// Lock acquires and returns lock. ok is false if lock cannot be acquired.
	Lock(name string) (lock Lock, ok bool, err error)
}

// NewLocker returns a locker backed by atomic storage.
func NewLocker(storage AtomicStorage) Locker {
	return NewLockerWithBackground(storage, nil)
}

// NewLockerWithBackground returns a locker that runs its recovery work in the
// given group, so the daemon can wait for it before it closes the storage.
func NewLockerWithBackground(storage AtomicStorage, background *lifecycle.Group) Locker {
	return &atomicLocker{
		storage:    storage,
		background: background,
	}
}

type atomicLocker struct {
	storage    AtomicStorage
	background *lifecycle.Group
}

const (
	// unlocked is the value of a released lock. An acquired lock holds
	// lockedPrefix and a token that is unique to the acquisition. Any value other
	// than unlocked means that the lock is taken. This includes the plain "locked"
	// of earlier daemon versions, which in turn can't acquire a lock with a token,
	// so different versions can share the same storage. The lock is leased: if its
	// daemon crashes, the storage removes it.
	unlocked     = "unlocked"
	lockedPrefix = "locked:"

	recoveryMinDelay = 100 * time.Millisecond
	recoveryMaxDelay = 5 * time.Second
)

func (locker *atomicLocker) Lock(name string) (Lock, bool, error) {
	lock := &lockType{
		name:   name,
		owner:  lockedPrefix + rand.Text(),
		locker: locker,
	}
	ok, err := lock.acquire()
	if err == nil {
		if !ok {
			return nil, false, nil
		}
		return lock, true, nil
	}

	// An error doesn't mean that the lock wasn't acquired: the storage may have
	// applied the write and lost the reply.
	acquired, confirmErr := lock.confirm()
	if confirmErr != nil {
		lock.retryInBackground("acquisition", lock.abandon)
		return nil, false, err
	}
	if !acquired {
		return nil, false, err
	}
	zap.L().Warn("lock is acquired, although the storage reported an error",
		zap.String("lock.name", name), zap.Error(err))
	return lock, true, nil
}

type lockType struct {
	name   string
	owner  string
	locker *atomicLocker
}

func isLocked(state KeyValueData) bool {
	return state.Present && state.Value != unlocked
}

func (lock *lockType) acquire() (ok bool, err error) {
	return lock.locker.storage.ExecuteTransaction(CASRequest{
		ConditionKeys: []string{lock.name},
		Update: func(current []KeyValueData) ([]KeyValueData, bool, error) {
			if isLocked(current[0]) {
				return nil, false, nil
			}
			return []KeyValueData{{Key: lock.name, Value: lock.owner, Present: true, Leased: true}}, true, nil
		},
	})
}

func (lock *lockType) Unlock() error {
	ok, err := lock.locker.storage.CompareAndSwap(lock.name, lock.owner, unlocked)
	if err != nil {
		lock.retryInBackground("release", lock.release)
		return fmt.Errorf("lock release is not confirmed, retrying in the background: %w", err)
	}
	if !ok {
		zap.L().Error("lock is unlocked already", zap.String("lock.name", lock.name))
	}
	return nil
}

// release frees the lock if this owner still holds it. It is safe to repeat,
// because it never changes a lock that somebody else has acquired since.
func (lock *lockType) release() error {
	_, err := lock.locker.storage.CompareAndSwap(lock.name, lock.owner, unlocked)
	return err
}

// confirm finds out whether an acquisition that ended with an error was applied.
// A write that timed out may still be on its way, so reading the lock isn't
// enough. If the lock is free, confirm also writes unlocked to it. The late write
// is conditional on the state from before this one, so the storage rejects it.
func (lock *lockType) confirm() (acquired bool, err error) {
	for {
		decided := false
		ok, err := lock.locker.storage.ExecuteTransaction(CASRequest{
			ConditionKeys: []string{lock.name},
			Update: func(current []KeyValueData) ([]KeyValueData, bool, error) {
				decided = isLocked(current[0])
				acquired = decided && current[0].Value == lock.owner
				return []KeyValueData{{Key: lock.name, Value: unlocked, Present: true}}, !decided, nil
			},
		})
		if err != nil {
			return false, err
		}
		if ok || decided {
			return acquired, nil
		}
		// The lock has changed after it was read, possibly by the late write.
	}
}

// abandon makes sure that a failed acquisition doesn't keep the lock.
func (lock *lockType) abandon() error {
	acquired, err := lock.confirm()
	if err != nil || !acquired {
		return err
	}
	return lock.release()
}

// retryInBackground repeats the action until the storage confirms it. When the
// daemon shuts down, the action gets one last attempt.
func (lock *lockType) retryInBackground(operation string, action func() error) {
	log := zap.L().With(zap.String("lock.name", lock.name), zap.String("operation", operation))
	log.Warn("lock state is unknown because of a storage error, recovering it in the background")

	work := func(ctx context.Context) {
		for delay := recoveryMinDelay; ; delay = min(2*delay, recoveryMaxDelay) {
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
			err := action()
			if err == nil {
				log.Info("lock is recovered")
				return
			}
			if ctx.Err() != nil {
				log.Error("lock is not recovered before shutdown. Please check it and unlock it manually if needed.", zap.Error(err))
				return
			}
		}
	}
	if !lock.locker.background.Go(work) {
		// The daemon is already shutting down.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		work(ctx)
	}
}

func (lock *lockType) ExecuteTransaction(store AtomicStorage, request CASRequest) (bool, error) {
	common, lockPrefix, storePrefix, ok := findCommonStorage(lock.locker.storage, store)
	if !ok {
		return false, errors.New("lock and data are not in the same storage")
	}
	lockKey := lockPrefix + lock.name
	conditionKeys := []string{lockKey}
	for _, key := range request.ConditionKeys {
		conditionKeys = append(conditionKeys, storePrefix+key)
	}

	return common.ExecuteTransaction(CASRequest{
		RetryTillSuccessOrError: request.RetryTillSuccessOrError,
		ConditionKeys:           conditionKeys,
		Update: func(current []KeyValueData) ([]KeyValueData, bool, error) {
			// The storage may return the values in a different order than the keys.
			values := make([]KeyValueData, 0, len(request.ConditionKeys))
			for _, value := range current {
				if value.Key != lockKey {
					value.Key = strings.TrimPrefix(value.Key, storePrefix)
					values = append(values, value)
				} else if isLocked(value) && value.Value != lock.owner {
					return nil, false, ErrLockLost
				}
			}
			update, ok, err := request.Update(values)
			if err != nil || !ok {
				return nil, false, err
			}
			prefixed := make([]KeyValueData, len(update))
			for i, value := range update {
				value.Key = storePrefix + value.Key
				prefixed[i] = value
			}
			return prefixed, true, nil
		},
	})
}

// findCommonStorage returns the closest storage that both arguments are stored
// in, and the prefixes that their keys have there.
func findCommonStorage(first, second AtomicStorage) (common AtomicStorage, firstPrefix, secondPrefix string, ok bool) {
	for {
		candidate, prefix := second, ""
		for {
			if sameStorage(first, candidate) {
				return first, firstPrefix, prefix, true
			}
			prefixed, isPrefixed := candidate.(*PrefixedAtomicStorage)
			if !isPrefixed {
				break
			}
			candidate, prefix = prefixed.delegate, prefixed.keyPrefix+"/"+prefix
		}
		prefixed, isPrefixed := first.(*PrefixedAtomicStorage)
		if !isPrefixed {
			return nil, "", "", false
		}
		first, firstPrefix = prefixed.delegate, prefixed.keyPrefix+"/"+firstPrefix
	}
}

func sameStorage(first, second AtomicStorage) bool {
	return reflect.TypeOf(first) == reflect.TypeOf(second) && reflect.TypeOf(first).Comparable() && first == second
}
