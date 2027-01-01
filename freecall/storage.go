package freecall

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/singnet/snet-daemon/v6/storage"
)

// UserStorage persists free-call usage independently of MPE channels. Its legacy
// key format and gob field names are preserved for existing daemon instances.
//
// Calls that are in progress are stored next to the usage as reservations. They
// aren't part of UserData, because earlier daemons would remove them from there.
type UserStorage struct {
	delegate storage.TypedAtomicStorage
	// common holds both the usage and the reservations, so that one transaction can
	// change them together.
	common storage.AtomicStorage
}

const (
	commonPrefix      = "/free-call-user"
	usagePrefix       = "storage"
	reservationPrefix = "reservations"
)

var (
	errQuotaExceeded = errors.New("free call limit has been exceeded")
	// errUnchanged stops a transaction that has nothing to store.
	errUnchanged = errors.New("free call usage is unchanged")
)

// NewUserStorage adds the /free-call-user/storage prefix to the supplied backend.
// Daemon components supply organization/group/network-scoped atomic storage,
// without the MPE-address prefix used for payment-channel storage.
func NewUserStorage(atomicStorage storage.AtomicStorage) *UserStorage {
	prefixedStorage := storage.NewPrefixedAtomicStorage(atomicStorage, commonPrefix+"/"+usagePrefix)
	delegate := storage.NewTypedAtomicStorageImpl(
		prefixedStorage, serializeFreeCallKey, reflect.TypeFor[UserKey](), storage.EncodeGob, storage.DecodeGob,
		reflect.TypeFor[UserData](),
	)
	return &UserStorage{
		delegate: delegate,
		common:   storage.NewPrefixedAtomicStorage(atomicStorage, commonPrefix),
	}
}

func serializeFreeCallKey(key any) (serialized string, err error) {
	myKey := key.(*UserKey)
	return myKey.String(), nil
}

func (users *UserStorage) Get(key *UserKey) (state *UserData, ok bool, err error) {
	value, ok, err := users.delegate.Get(key)
	if err != nil || !ok {
		return nil, ok, err
	}
	return value.(*UserData), ok, err
}

func (users *UserStorage) GetAll() (states []*UserData, err error) {
	values, err := users.delegate.GetAll()
	if err != nil {
		return
	}

	return values.([]*UserData), nil
}

func (users *UserStorage) Put(key *UserKey, state *UserData) (err error) {
	return users.delegate.Put(key, state)
}

// usage is the state that decides whether a user can make another free call.
type usage struct {
	user *UserData // nil if the user has no record yet
	// reservations has a token for every admitted call whose result isn't stored.
	reservations []string
	// fence makes the transaction write the reservations even if they are unchanged.
	// Writes that were sent before it and arrive later are then rejected.
	fence bool
}

// Reserve admits a call: it adds a reservation if the finished calls and the
// reserved ones are below allowed. The check and the reservation are one
// transaction, so no other request or daemon can use the same call. If sent is
// true, the reservation may be stored even if err isn't nil.
func (users *UserStorage) Reserve(key *UserKey, token string, allowed int) (user *UserData, sent bool, err error) {
	err = users.updateUsage(key, func(current *usage) (bool, error) {
		made := 0
		if user = current.user; user != nil {
			made = user.FreeCallsMade
		}
		if made+len(current.reservations) >= allowed {
			sent = false
			return false, quotaError(made, len(current.reservations), allowed)
		}
		sent = true
		current.reservations = append(current.reservations, token)
		return true, nil
	})
	return user, sent, err
}

func quotaError(made, reserved, allowed int) error {
	if reserved == 0 {
		return fmt.Errorf("%w, calls made = %d, total free calls eligible = %d", errQuotaExceeded, made, allowed)
	}
	return fmt.Errorf("%w, calls made = %d, calls in progress = %d, total free calls eligible = %d",
		errQuotaExceeded, made, reserved, allowed)
}

// CompleteCall replaces the reservation with a finished call and returns the new
// usage. It keeps calls that other requests have added since user was read. A call
// without a reservation is counted too, unless this is a repeated attempt: then the
// earlier attempt has already counted the call.
func (users *UserStorage) CompleteCall(key *UserKey, token string, user *UserData, repeated bool) (updated *UserData, err error) {
	err = users.updateUsage(key, func(current *usage) (bool, error) {
		if !current.release(token) && repeated {
			updated = current.user
			return false, nil
		}
		next := *user
		if current.user != nil {
			next.FreeCallsMade = current.user.FreeCallsMade
		}
		IncrementCallCount(&next)
		updated, current.user = &next, &next
		return true, nil
	})
	return updated, err
}

// Release removes the reservation of a call that must not be counted. It is safe
// to repeat, and to use after a Reserve that timed out: if the reservation is still
// on its way to the storage, it is rejected there.
func (users *UserStorage) Release(key *UserKey, token string) error {
	return users.updateUsage(key, func(current *usage) (bool, error) {
		current.release(token)
		current.fence = true
		return true, nil
	})
}

// Reset stores the given usage and removes all reservations. This includes those
// of crashed daemons. Calls in progress are counted when they finish.
func (users *UserStorage) Reset(key *UserKey, user *UserData) error {
	return users.updateUsage(key, func(current *usage) (bool, error) {
		current.user, current.reservations = user, nil
		return true, nil
	})
}

// Reserved returns how many calls have a reservation.
func (users *UserStorage) Reserved(key *UserKey) (int, error) {
	value, _, err := users.common.Get(reservationPrefix + "/" + key.String())
	return len(strings.Fields(value)), err
}

func (current *usage) release(token string) (ok bool) {
	i := slices.Index(current.reservations, token)
	if i < 0 {
		return false
	}
	current.reservations = slices.Delete(current.reservations, i, i+1)
	return true
}

// updateUsage changes the usage and the reservations of a user in one transaction.
// Nothing is stored if change returns false or an error.
func (users *UserStorage) updateUsage(key *UserKey, change func(current *usage) (changed bool, err error)) error {
	usageKey, reservationKey := usagePrefix+"/"+key.String(), reservationPrefix+"/"+key.String()
	ok, err := users.common.ExecuteTransaction(storage.CASRequest{
		RetryTillSuccessOrError: true,
		ConditionKeys:           []string{usageKey, reservationKey},
		Update: func(values []storage.KeyValueData) (update []storage.KeyValueData, ok bool, err error) {
			current := &usage{}
			for _, value := range values {
				switch {
				case value.Key == reservationKey:
					current.reservations = strings.Fields(value.Value)
				case value.Present:
					current.user = &UserData{}
					if err = storage.DecodeGob(value.Value, current.user); err != nil {
						return nil, false, err
					}
				}
			}
			stored := *current
			stored.reservations = slices.Clone(current.reservations)
			changed, err := change(current)
			if err != nil {
				return nil, false, err
			}
			if !changed {
				return nil, false, errUnchanged
			}
			if current.user != stored.user {
				encoded, err := storage.EncodeGob(current.user)
				if err != nil {
					return nil, false, err
				}
				update = append(update, storage.KeyValueData{Key: usageKey, Value: encoded, Present: true})
			}
			if current.fence || !slices.Equal(current.reservations, stored.reservations) {
				update = append(update, storage.KeyValueData{
					Key: reservationKey, Value: strings.Join(current.reservations, " "), Present: true,
				})
			}
			return update, true, nil
		},
	})
	if errors.Is(err, errUnchanged) {
		return nil
	}
	if err == nil && !ok {
		return errors.New("free call usage is being changed by other requests")
	}
	return err
}

func (users *UserStorage) PutIfAbsent(key *UserKey, state *UserData) (ok bool, err error) {
	return users.delegate.PutIfAbsent(key, state)
}

func (users *UserStorage) CompareAndSwap(key *UserKey, prevState *UserData, newState *UserData) (ok bool, err error) {
	return users.delegate.CompareAndSwap(key, prevState, newState)
}
