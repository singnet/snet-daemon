package freecall

import (
	"errors"
	"reflect"

	"github.com/singnet/snet-daemon/v6/storage"
)

// UserStorage persists free-call usage independently of MPE channels. Its legacy
// key format and gob field names are preserved for existing daemon instances.
type UserStorage struct {
	delegate storage.TypedAtomicStorage
}

// NewUserStorage adds the /free-call-user/storage prefix to the supplied backend.
// Daemon components supply organization/group/network-scoped atomic storage,
// without the MPE-address prefix used for payment-channel storage.
func NewUserStorage(atomicStorage storage.AtomicStorage) *UserStorage {
	prefixedStorage := storage.NewPrefixedAtomicStorage(atomicStorage, "/free-call-user/storage")
	storage := storage.NewTypedAtomicStorageImpl(
		prefixedStorage, serializeFreeCallKey, reflect.TypeFor[UserKey](), storage.EncodeGob, storage.DecodeGob,
		reflect.TypeFor[UserData](),
	)
	return &UserStorage{delegate: storage}
}

func serializeFreeCallKey(key any) (serialized string, err error) {
	myKey := key.(*UserKey)
	return myKey.String(), nil
}

func (storage *UserStorage) Get(key *UserKey) (state *UserData, ok bool, err error) {
	value, ok, err := storage.delegate.Get(key)
	if err != nil || !ok {
		return nil, ok, err
	}
	return value.(*UserData), ok, err
}

func (storage *UserStorage) GetAll() (states []*UserData, err error) {
	values, err := storage.delegate.GetAll()
	if err != nil {
		return
	}

	return values.([]*UserData), nil
}

func (storage *UserStorage) Put(key *UserKey, state *UserData) (err error) {
	return storage.delegate.Put(key, state)
}

// AddCall adds one call to the stored usage and returns the result. It keeps calls
// that other requests have added since user was read. user is stored if there is no
// usage yet.
func (storage *UserStorage) AddCall(key *UserKey, user *UserData) (updated *UserData, err error) {
	ok, err := storage.delegate.ExecuteTransaction(addCallRequest(key, user, &updated))
	if err == nil && !ok {
		err = errors.New("free call usage is being changed by other requests")
	}
	return updated, err
}

func addCallRequest(key *UserKey, user *UserData, updated **UserData) storage.TypedCASRequest {
	return storage.TypedCASRequest{
		RetryTillSuccessOrError: true,
		ConditionKeys:           []any{key},
		Update: func(current []storage.TypedKeyValueData) ([]storage.TypedKeyValueData, bool, error) {
			next := *user
			if current[0].Present {
				next.FreeCallsMade = current[0].Value.(*UserData).FreeCallsMade
			}
			IncrementCallCount(&next)
			*updated = &next
			return []storage.TypedKeyValueData{{Key: key, Value: &next, Present: true}}, true, nil
		},
	}
}

func (storage *UserStorage) PutIfAbsent(key *UserKey, state *UserData) (ok bool, err error) {
	return storage.delegate.PutIfAbsent(key, state)
}

func (storage *UserStorage) CompareAndSwap(key *UserKey, prevState *UserData, newState *UserData) (ok bool, err error) {
	return storage.delegate.CompareAndSwap(key, prevState, newState)
}
