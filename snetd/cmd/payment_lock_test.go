package cmd

import (
	"bytes"
	"context"
	"math/big"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/singnet/snet-daemon/v6/config"
	"github.com/singnet/snet-daemon/v6/escrow"
	"github.com/singnet/snet-daemon/v6/freecall"
	"github.com/singnet/snet-daemon/v6/handler"
	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/singnet/snet-daemon/v6/utils"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/metadata"
)

const freeCallTestUser = "user@example.com"

// freeCallContext authorizes a free call. The free call signer and the user share
// the private key that shutdownPaymentContext uses.
func freeCallContext(t *testing.T, ctx context.Context, components *Components) context.Context {
	t.Helper()
	key, err := crypto.HexToECDSA(strings.Repeat("0", 63) + "1")
	require.NoError(t, err)
	address, userID := crypto.PubkeyToAddress(key.PublicKey), freeCallTestUser
	block, err := components.Blockchain().CurrentBlock()
	require.NoError(t, err)
	token, _ := freecall.NewPaymentValidator(components.Blockchain().CurrentBlock, address, key, nil).
		NewToken(address.Hex(), &userID, nil)
	message := bytes.Join([][]byte{
		[]byte(freecall.PrefixSignature), []byte(address.Hex()), []byte(userID),
		[]byte(config.GetString(config.OrganizationId)), []byte(config.GetString(config.ServiceId)),
		[]byte(components.OrganizationMetaData().GetGroupIdString()), common.BigToHash(block).Bytes(), token,
	}, nil)
	return metadata.NewOutgoingContext(ctx, metadata.Pairs(
		handler.PaymentTypeHeader, freecall.PaymentType,
		handler.FreeCallUserIdHeader, userID, handler.FreeCallUserAddressHeader, address.Hex(),
		handler.CurrentBlockNumberHeader, block.String(),
		handler.FreeCallAuthTokenHeader, string(token),
		handler.PaymentChannelSignatureHeader, string(utils.GetSignature(message, key)),
	))
}

func freeCallsMade(t *testing.T, components *Components) int {
	t.Helper()
	users, err := components.FreeCallUserService().ListUsers()
	require.NoError(t, err)
	if len(users) == 0 {
		return 0
	}
	require.Len(t, users, 1)
	return users[0].FreeCallsMade
}

func holdsPaymentLock(t *testing.T, components *Components) bool {
	t.Helper()
	values, err := components.atomicStorage.GetByKeyPrefix("")
	require.NoError(t, err)
	return slices.ContainsFunc(values, func(value string) bool { return strings.HasPrefix(value, "locked") })
}

// The service hangs, and the customer closes the client or the browser window.
// The customer must be able to call the service again. See issue #571.
func TestDisconnectedCustomerCanCallAgain(t *testing.T) {
	for _, payment := range []string{"escrow", "free call"} {
		for _, transport := range []string{"gRPC", "gRPC-Web"} {
			t.Run(payment+"/"+transport, func(t *testing.T) {
				backend, entered, unblock := shutdownBackend(t, "success")
				components := shutdownComponents(t, backend, storage.NewMemStorage())
				seedShutdownChannel(t, components)
				d, err := newDaemon(components)
				require.NoError(t, err)
				d.start()
				t.Cleanup(func() { unblock(); d.stop() })

				// call returns a function that breaks the customer's connection.
				call := func(result chan<- error) (disconnect func()) {
					ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
					t.Cleanup(cancel)
					if payment == "escrow" {
						ctx = shutdownPaymentContext(t, ctx, 1)
					} else {
						ctx = freeCallContext(t, ctx, components)
					}
					if transport == "gRPC" {
						conn := shutdownClient(t, d.lis.Addr().String())
						go func() { result <- shutdownCall(ctx, conn) }()
						return func() { _ = conn.Close() }
					}
					client := &http.Client{Transport: &http.Transport{}}
					t.Cleanup(client.CloseIdleConnections)
					go func() { result <- shutdownWebCallContext(ctx, client, "http://"+d.lis.Addr().String()) }()
					return cancel
				}

				first := make(chan error, 1)
				disconnect := call(first)
				waitShutdown(t, entered, "the hanging service")
				second := make(chan error, 1)
				call(second)
				require.Error(t, <-second, "the first call must hold the lock")
				require.True(t, holdsPaymentLock(t, components))

				disconnect()
				require.Error(t, <-first)
				require.Eventually(t, func() bool { return !holdsPaymentLock(t, components) },
					5*time.Second, 10*time.Millisecond, "the customer must not stay locked while the service hangs")

				unblock()
				again := make(chan error, 1)
				call(again)
				require.NoError(t, <-again)
				if payment == "escrow" {
					assertShutdownChannel(t, components, false, 1)
				} else {
					require.Equal(t, 1, freeCallsMade(t, components), "only the finished call must be counted")
				}
			})
		}
	}
}

// Kill the daemon in the middle of a call. It can't unlock the channel anymore,
// so etcd has to do it when the lease of the lock expires.
func TestCrashedDaemonDoesNotLockChannelForever(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("daemon subprocess coverage runs on Linux CI")
	}
	endpoint := shutdownEtcd(t)
	backend, entered, unblock := shutdownBackend(t, "success")
	components := shutdownEtcdComponents(t, backend, endpoint, t.Name())
	seedShutdownChannel(t, components)
	child, address := startShutdownChild(t, backend, endpoint, t.Name(), false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	callDone := make(chan error, 1)
	client, paymentCtx := shutdownClient(t, address), shutdownPaymentContext(t, ctx, 1)
	go func() { callDone <- shutdownCall(paymentCtx, client) }()
	waitShutdown(t, entered, "the child's paid backend call")

	require.NoError(t, child.command.Process.Kill())
	waitShutdown(t, child.done, "the daemon to die")
	require.Error(t, <-callDone)
	assertShutdownChannel(t, components, true, 0)

	etcd, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = etcd.Close() })
	stored, err := etcd.Get(ctx, t.Name(), clientv3.WithPrefix())
	require.NoError(t, err)
	var lease clientv3.LeaseID
	for _, value := range stored.Kvs {
		if strings.HasPrefix(string(value.Value), "locked:") {
			require.Zero(t, lease, "only one channel must be locked")
			lease = clientv3.LeaseID(value.Lease)
		}
	}
	require.NotZero(t, lease, "the lock must have a lease")
	before, err := etcd.TimeToLive(ctx, lease)
	require.NoError(t, err)
	require.LessOrEqual(t, before.TTL, int64(60))
	time.Sleep(2 * time.Second)
	after, err := etcd.TimeToLive(ctx, lease)
	require.NoError(t, err)
	require.Less(t, after.TTL, before.TTL, "nobody must renew the lease of a dead daemon")

	// Don't wait for a minute. Revoking the lease has the same effect.
	_, err = etcd.Revoke(ctx, lease)
	require.NoError(t, err)
	unblock()
	assertShutdownChannel(t, components, false, 0)
	restarted, address := startShutdownChild(t, backend, endpoint, t.Name(), false)
	require.NoError(t, shutdownCall(shutdownPaymentContext(t, ctx, 1), shutdownClient(t, address)))
	require.NoError(t, restarted.command.Process.Signal(syscall.SIGTERM))
	restarted.wait(t)
	assertShutdownChannel(t, components, false, 1)
}

// The daemon loses its lock while it is working, for example because it was
// suspended, and another daemon takes a payment from the same channel.
func TestDaemonDoesNotOverwriteNewerPayment(t *testing.T) {
	endpoint := shutdownEtcd(t)
	backend, entered, unblock := shutdownBackend(t, "success")
	components := shutdownEtcdComponents(t, backend, endpoint, t.Name())
	seedShutdownChannel(t, components)
	d, err := newDaemon(components)
	require.NoError(t, err)
	d.start()
	t.Cleanup(func() { unblock(); d.stop() })
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	callDone := make(chan error, 1)
	client, paymentCtx := shutdownClient(t, d.lis.Addr().String()), shutdownPaymentContext(t, ctx, 1)
	go func() { callDone <- shutdownCall(paymentCtx, client) }()
	waitShutdown(t, entered, "the first paid call")

	key := &escrow.PaymentChannelKey{ID: big.NewInt(42)}
	require.NoError(t, components.LockerStorage().Delete(key.String()))
	channels := escrow.NewPaymentChannelStorage(components.MPESpecificStorage())
	newer, ok, err := channels.Get(key)
	require.NoError(t, err)
	require.True(t, ok)
	newer.AuthorizedAmount, newer.Signature = big.NewInt(7), []byte("newer payment")
	require.NoError(t, channels.Put(key, newer))

	unblock()
	require.ErrorContains(t, <-callDone, "unable to store new payment channel state")
	assertShutdownChannel(t, components, false, 7)
}

// The lock expires during a long network outage, but nobody else uses the
// channel. The provider must still get the payment for the finished call.
func TestDaemonStoresPaymentAfterLockHasExpired(t *testing.T) {
	endpoint := shutdownEtcd(t)
	backend, entered, unblock := shutdownBackend(t, "success")
	components := shutdownEtcdComponents(t, backend, endpoint, t.Name())
	seedShutdownChannel(t, components)
	d, err := newDaemon(components)
	require.NoError(t, err)
	d.start()
	t.Cleanup(func() { unblock(); d.stop() })
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	callDone := make(chan error, 1)
	client, paymentCtx := shutdownClient(t, d.lis.Addr().String()), shutdownPaymentContext(t, ctx, 1)
	go func() { callDone <- shutdownCall(paymentCtx, client) }()
	waitShutdown(t, entered, "the paid call")
	require.NoError(t, components.LockerStorage().Delete((&escrow.PaymentChannelKey{ID: big.NewInt(42)}).String()))

	unblock()
	require.NoError(t, <-callDone)
	assertShutdownChannel(t, components, false, 1)
}
