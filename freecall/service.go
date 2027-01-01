package freecall

import (
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/singnet/snet-daemon/v6/blockchain"
	"github.com/singnet/snet-daemon/v6/config"
	"github.com/singnet/snet-daemon/v6/errs"
	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/singnet/snet-daemon/v6/utils"
	"go.uber.org/zap"
)

type lockingUserService struct {
	storage         *UserStorage
	locker          storage.Locker
	recovery        *storage.Recovery
	replicaGroupID  func() ([32]byte, error)
	serviceMetadata *blockchain.ServiceMetadata
}

// NewUserService manages usage and locks in the supplied storage backend. Quotas
// come from daemon configuration or service metadata, not an MPE/Registry rule.
func NewUserService(userStorage *UserStorage, locker storage.Locker,
	groupIDReader func() ([32]byte, error), metadata *blockchain.ServiceMetadata) UserService {
	return NewUserServiceWithRecovery(userStorage, locker, storage.NewRecovery(nil), groupIDReader, metadata)
}

// NewUserServiceWithRecovery returns a user service that uses the given recovery
// for usage whose state is unknown after a storage error.
func NewUserServiceWithRecovery(userStorage *UserStorage, locker storage.Locker, recovery *storage.Recovery,
	groupIDReader func() ([32]byte, error), metadata *blockchain.ServiceMetadata) UserService {
	return &lockingUserService{
		storage:         userStorage,
		locker:          locker,
		recovery:        recovery,
		replicaGroupID:  groupIDReader,
		serviceMetadata: metadata,
	}
}

func (h *lockingUserService) User(key *UserKey) (freeCallUser *UserData, ok bool, err error) {
	// Read the reservations first: a call that finishes in between is then counted
	// twice rather than missed.
	reserved, err := h.storage.Reserved(key)
	if err != nil {
		return nil, false, err
	}
	freeCallUser, ok, err = h.storage.Get(key)
	if err != nil {
		return
	}
	if !ok {
		freeCallUser = newUserData(key)
	}
	freeCallUser.reserved = reserved
	return freeCallUser, true, nil
}

func (h *lockingUserService) ListUsers() (users []*UserData, err error) {
	return h.storage.GetAll()
}

type userTransaction struct {
	payment         Payment
	freeCallUser    *UserData
	freeCallUserKey *UserKey
	service         *lockingUserService
	lock            storage.Lock
	// reservation is the token of the reserved call. It is empty if the user has
	// no limit.
	reservation string
}

// usageSubject identifies the usage of a user in the recovery.
type usageSubject struct {
	storage *UserStorage
	key     string
}

func (subject usageSubject) String() string { return "free call usage " + subject.key }

func (h *lockingUserService) usageSubject(key *UserKey) usageSubject {
	return usageSubject{storage: h.storage, key: key.String()}
}

// releaseInBackground removes the reservation as soon as the storage is available.
func (h *lockingUserService) releaseInBackground(key *UserKey, token string) {
	h.recovery.Retry(h.usageSubject(key), func() error { return h.storage.Release(key, token) })
}

func (transaction *userTransaction) GetSender() common.Address {
	return common.HexToAddress(transaction.payment.Address)
}

func (transaction *userTransaction) String() string {
	return fmt.Sprintf("{Payment: %v, User: %v}", transaction.payment.String(), transaction.freeCallUser.String())
}

func (transaction *userTransaction) User() *UserData {
	return transaction.freeCallUser
}

func (h *lockingUserService) UserKey(payment *Payment) (userKey *UserKey, err error) {
	groupId, err := h.replicaGroupID()
	return &UserKey{UserId: payment.UserID, Address: payment.Address, OrganizationId: payment.OrganizationId,
		ServiceId: payment.ServiceId, GroupID: utils.BytesToBase64(groupId[:])}, err
}

// StartTransaction acquires the user's storage-key lock and reserves one call of
// the allowance for that identity. A per-address override takes precedence over the
// service-group metadata quota; a resolved -1 skips the limit check. The reservation
// enforces the quota even if the lock is lost while an earlier call is running.
// Signatures and token eligibility must already have been validated by the payment
// handler. The returned transaction must be finalized with Commit or Rollback.
func (h *lockingUserService) StartTransaction(payment *Payment) (transaction Transaction, err error) {

	userKey, err := h.UserKey(payment)
	if err != nil {
		return nil, errs.NewPaymentError(errs.Internal, "payment freeCallUserKey error: %s", err.Error())
	}

	lock, ok, err := h.locker.Lock(userKey.String())
	if err != nil {
		return nil, errs.NewPaymentError(errs.Internal, "cannot get mutex for user: %v", userKey)
	}
	if !ok {
		return nil, errs.NewPaymentError(errs.FailedPrecondition, "another transaction on this user: %v is in progress", userKey)
	}
	defer func(lock storage.Lock) {
		if err != nil {
			e := lock.Unlock()
			if e != nil {
				// TODO: Notify the operator when a user lock cannot be released.
				zap.L().Error("Transaction is cancelled because of err, but the user cannot be unlocked. All other transactions of this user will be blocked until unlock. Please unlock the user manually.",
					zap.Any("userKey", userKey),
					zap.Error(err))
			}
		}
	}(lock)

	// A zero override selects the service group's JSON metadata value.
	// Registry stores its metadata URI; it does not validate this quota.
	allowed := config.GetFreeCallsAllowed(userKey.Address)
	if allowed == 0 {
		allowed = h.serviceMetadata.GetFreeCallsAllowed()
	}

	freeCallUserData, reservation, err := h.admit(userKey, allowed)
	if err != nil {
		if errors.Is(err, errQuotaExceeded) {
			return nil, err
		}
		return nil, errs.NewPaymentError(errs.Internal, "payment freeCallUserData error: %s", err.Error())
	}

	freeCallUserData.ServiceId = userKey.ServiceId
	freeCallUserData.OrganizationId = userKey.OrganizationId
	freeCallUserData.GroupID = userKey.GroupID
	freeCallUserData.Address = userKey.Address

	return &userTransaction{
		payment:         *payment,
		freeCallUserKey: userKey,
		freeCallUser:    freeCallUserData,
		lock:            lock,
		service:         h,
		reservation:     reservation,
	}, nil
}

// admit returns the usage of a user who may make another call, and the token of the
// reservation for it.
func (h *lockingUserService) admit(key *UserKey, allowed int) (user *UserData, reservation string, err error) {
	if allowed == -1 {
		user, _, err = h.User(key)
		return user, "", err
	}
	done, err := h.recovery.Begin(h.usageSubject(key))
	if err != nil {
		return nil, "", err
	}
	defer done()
	reservation = rand.Text()
	user, sent, err := h.storage.Reserve(key, reservation, allowed)
	if err != nil {
		if sent {
			h.releaseInBackground(key, reservation)
		}
		return nil, "", err
	}
	if user == nil {
		user = newUserData(key)
	}
	return user, reservation, nil
}

func newUserData(key *UserKey) *UserData {
	return &UserData{FreeCallsMade: 0, UserID: key.UserId, Address: key.Address, GroupID: key.GroupID, ServiceId: key.ServiceId, OrganizationId: key.OrganizationId}
}

func (transaction *userTransaction) Commit() error {
	defer func(payment *userTransaction) {
		err := payment.lock.Unlock()
		if err != nil {
			// TODO: Notify the operator when a user lock cannot be released.
			zap.L().Error("free call user cannot be unlocked because of error."+
				" All other transactions on this channel will be blocked until unlock."+
				" Please unlock user for free calls manually.", zap.Any("transaction", payment), zap.Error(err))
		} else {
			zap.L().Debug("free call user unlocked")
		}
	}(transaction)

	users, key, token := transaction.service.storage, transaction.freeCallUserKey, transaction.reservation
	snapshot := *transaction.User()
	user, err := users.CompleteCall(key, token, &snapshot, false)
	if err != nil {
		zap.L().Error("Unable to store new transaction free call user state", zap.Error(err))
		if token != "" {
			// The service has processed the call, so it must still be counted.
			transaction.service.recovery.Retry(transaction.service.usageSubject(key), func() error {
				_, err := users.CompleteCall(key, token, &snapshot, true)
				return err
			})
		}
		return errs.NewPaymentError(errs.Internal, "unable to store new transaction free call user state")
	}

	transaction.freeCallUser = user

	zap.L().Debug("Free Call Payment completed")
	return nil
}

func (transaction *userTransaction) Rollback() error {
	defer func(payment *userTransaction) {
		err := payment.lock.Unlock()
		if err != nil {
			zap.L().Error("free call user cannot be unlocked because of error. All other transactions on this channel will be blocked until unlock. Please unlock channel manually.",
				zap.Error(err), zap.Any("payment", payment))
		} else {
			zap.L().Debug("Free call Payment rolled back, free call user unlocked")
		}
	}(transaction)

	if transaction.reservation != "" {
		if err := transaction.service.storage.Release(transaction.freeCallUserKey, transaction.reservation); err != nil {
			zap.L().Warn("unable to return a reserved free call, retrying in the background", zap.Error(err))
			transaction.service.releaseInBackground(transaction.freeCallUserKey, transaction.reservation)
		}
	}
	return nil
}
