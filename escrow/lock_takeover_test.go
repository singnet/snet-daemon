package escrow

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/singnet/snet-daemon/v6/blockchain"
	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/stretchr/testify/require"
)

func newTakeoverFixture(t *testing.T) (f *transactionFixture, key *PaymentChannelKey, locks storage.AtomicStorage) {
	t.Helper()
	f = newTransactionFixture(t)
	locks = storage.NewPrefixedAtomicStorage(f.channels, "/payment-channel/lock")
	f.service.locker = storage.NewLocker(locks)
	return f, &PaymentChannelKey{ID: f.channel.ChannelID}, locks
}

func requireAuthorized(t *testing.T, f *transactionFixture, key *PaymentChannelKey, want *big.Int) {
	t.Helper()
	stored, ok, err := f.service.storage.Get(key)
	require.NoError(t, err)
	require.True(t, ok)
	require.Zero(t, stored.AuthorizedAmount.Cmp(want), "authorized amount: %v", stored.AuthorizedAmount)
}

func TestPaymentAfterLockIsLost(t *testing.T) {
	for _, stored := range []bool{true, false} {
		f, key, locks := newTakeoverFixture(t)
		if !stored {
			f.service.blockchainReader = &BlockchainChannelReader{
				readChannelFromBlockchain: func(*big.Int) (*blockchain.MultiPartyEscrowChannel, bool, error) {
					return &blockchain.MultiPartyEscrowChannel{
						Sender: f.channel.Sender, Recipient: f.channel.Recipient, Signer: f.channel.Signer,
						GroupId: f.channel.GroupID, Value: f.channel.FullAmount, Nonce: f.channel.Nonce,
						Expiration: f.channel.Expiration,
					}, true, nil
				},
				recipientPaymentAddress: func() common.Address { return f.channel.Recipient },
			}
			require.NoError(t, f.channels.Clear())
		}
		first, err := f.service.StartPaymentTransaction(f.payment)
		require.NoError(t, err)

		t.Log("the lock expires, but nobody else uses the channel")
		require.NoError(t, locks.Delete(key.String()))
		require.NoError(t, first.Commit())
		requireAuthorized(t, f, key, f.payment.Amount)
	}
}

func TestPaymentAfterLockIsTakenOver(t *testing.T) {
	for _, finished := range []bool{false, true} {
		f, key, locks := newTakeoverFixture(t)
		first, err := f.service.StartPaymentTransaction(f.payment)
		require.NoError(t, err)

		require.NoError(t, locks.Delete(key.String()))
		second, err := f.service.StartPaymentTransaction(f.payment)
		require.NoError(t, err)
		if finished {
			require.NoError(t, second.Commit())
			require.ErrorContains(t, first.Commit(), "unable to store")
		} else {
			require.ErrorContains(t, first.Commit(), "unable to store")
			requireAuthorized(t, f, key, f.channel.AuthorizedAmount)
			_, err = f.service.StartPaymentTransaction(f.payment)
			require.ErrorContains(t, err, "in progress", "the first request must not release the lock of the second")
			require.NoError(t, second.Commit())
		}
		requireAuthorized(t, f, key, f.payment.Amount)
	}
}

func TestPaymentAfterClaim(t *testing.T) {
	f, key, locks := newTakeoverFixture(t)
	payment, err := f.service.StartPaymentTransaction(f.payment)
	require.NoError(t, err)
	require.NoError(t, locks.Delete(key.String()))
	_, err = f.service.StartClaim(key, IncrementChannelNonce)
	require.NoError(t, err)

	require.ErrorContains(t, payment.Commit(), "unable to store")
	stored, _, err := f.service.storage.Get(key)
	require.NoError(t, err)
	require.Zero(t, stored.Nonce.Cmp(big.NewInt(1)), "the payment must not undo the claim")
}
