package etcddb

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const lockTestKey = "channel-lock"

// replyGate is a TCP proxy in front of etcd. While it is closed, requests still
// reach etcd, but the replies are held back, so the client times out on an
// operation that etcd has applied.
type replyGate struct {
	mu     sync.Mutex
	opened *sync.Cond
	closed bool
}

func newReplyGate(t *testing.T, endpoint string) (gate *replyGate, proxyEndpoint string) {
	t.Helper()
	gate = &replyGate{}
	gate.opened = sync.NewCond(&gate.mu)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = listener.Close()
		gate.open()
	})
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", strings.TrimPrefix(endpoint, "http://"))
			if err != nil {
				_ = client.Close()
				continue
			}
			go func() {
				_, _ = io.Copy(server, client)
				_ = server.Close()
			}()
			go func() {
				defer client.Close()
				buffer := make([]byte, 32*1024)
				for {
					n, err := server.Read(buffer)
					gate.wait()
					if n > 0 {
						if _, err := client.Write(buffer[:n]); err != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return gate, "http://" + listener.Addr().String()
}

func (gate *replyGate) wait() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	for gate.closed {
		gate.opened.Wait()
	}
}

func (gate *replyGate) close() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.closed = true
}

func (gate *replyGate) open() {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.closed = false
	gate.opened.Broadcast()
}

// commitHook runs the real etcd transactions and lets a test replace the commit.
type commitHook struct {
	*EtcdClient
	commit func(storage.Transaction, []storage.KeyValueData) (bool, error)
}

func (hook *commitHook) CompleteTransaction(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
	if hook.commit != nil {
		return hook.commit(transaction, update)
	}
	return hook.EtcdClient.CompleteTransaction(transaction, update)
}

func (hook *commitHook) ExecuteTransaction(request storage.CASRequest) (bool, error) {
	return storage.ExecuteTransaction(hook, request, storage.TransactionPolicy{Context: context.Background()})
}

func startLockTestEtcd(t *testing.T) (endpoint string) {
	t.Helper()
	servers, endpoints := newEtcdTestCluster(t, 1)
	require.NoError(t, servers[0].Start())
	return endpoints[0]
}

func newLockTestClient(t *testing.T, endpoint string) *EtcdClient {
	t.Helper()
	client, err := NewEtcdClientFromVip(nil, newEtcdTestMetadata(t, []string{endpoint}, 500*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	require.Eventually(t, func() bool {
		_, _, err := client.Get("ready")
		return err == nil
	}, 10*time.Second, 50*time.Millisecond, "etcd must be ready")
	return client
}

// newLeasedLockTestClient returns a client that has already used a lock, so the
// next lock doesn't have to request a lease first.
func newLeasedLockTestClient(t *testing.T, endpoint string) *EtcdClient {
	t.Helper()
	client := newLockTestClient(t, endpoint)
	lock, acquired, err := storage.NewLocker(client).Lock("another-" + lockTestKey)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, lock.Unlock())
	return client
}

// useLock acquires and releases the lock once, so that its key exists.
func useLock(t *testing.T, store storage.AtomicStorage) {
	t.Helper()
	lock, acquired, err := storage.NewLocker(store).Lock(lockTestKey)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, lock.Unlock())
}

func requireLockAvailable(t *testing.T, store storage.AtomicStorage) {
	t.Helper()
	require.Eventually(t, func() bool {
		lock, acquired, err := storage.NewLocker(store).Lock(lockTestKey)
		if err != nil || !acquired {
			return false
		}
		return lock.Unlock() == nil
	}, 10*time.Second, 50*time.Millisecond, "the lock must become available without a manual unlock")
}

func forNewAndReleasedLocks(t *testing.T, test func(t *testing.T, endpoint string)) {
	for _, released := range []bool{false, true} {
		name := "new lock"
		if released {
			name = "released lock"
		}
		t.Run(name, func(t *testing.T) {
			endpoint := startLockTestEtcd(t)
			if released {
				useLock(t, newLockTestClient(t, endpoint))
			}
			test(t, endpoint)
		})
	}
}

// etcd commits the lock, its reply is lost, and etcd answers again right away.
func TestLockSurvivesLostReply(t *testing.T) {
	forNewAndReleasedLocks(t, func(t *testing.T, endpoint string) {
		gate, proxied := newReplyGate(t, endpoint)
		client := newLeasedLockTestClient(t, proxied)
		observer := newLockTestClient(t, endpoint)
		hook := &commitHook{EtcdClient: client}
		hook.commit = func(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
			hook.commit = nil
			gate.close()
			defer gate.open()
			ok, err := client.CompleteTransaction(transaction, update)
			require.ErrorIs(t, err, context.DeadlineExceeded, "the reply must be lost")
			return ok, err
		}

		lock, acquired, err := storage.NewLocker(hook).Lock(lockTestKey)
		require.NoError(t, err)
		require.True(t, acquired, "etcd has applied the lock, so the request owns it")
		_, busy, err := storage.NewLocker(observer).Lock(lockTestKey)
		require.NoError(t, err)
		require.False(t, busy, "another daemon must not get the same lock")
		require.NoError(t, lock.Unlock())
		requireLockAvailable(t, observer)
	})
}

// etcd commits the lock, and the client can't reach etcd for a while afterward.
func TestLockIsReleasedAfterOutage(t *testing.T) {
	forNewAndReleasedLocks(t, func(t *testing.T, endpoint string) {
		gate, proxied := newReplyGate(t, endpoint)
		client := newLeasedLockTestClient(t, proxied)
		observer := newLockTestClient(t, endpoint)
		hook := &commitHook{EtcdClient: client}
		hook.commit = func(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
			gate.close()
			return client.CompleteTransaction(transaction, update)
		}

		_, acquired, err := storage.NewLocker(hook).Lock(lockTestKey)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, acquired)
		_, acquired, err = storage.NewLocker(observer).Lock(lockTestKey)
		require.NoError(t, err)
		require.False(t, acquired, "the lost reply must leave the lock behind in this test")

		gate.open()
		requireLockAvailable(t, observer)
	})
}

// The unlock can't reach etcd, or its reply is lost.
func TestUnlockIsRetriedAfterOutage(t *testing.T) {
	endpoint := startLockTestEtcd(t)
	gate, proxied := newReplyGate(t, endpoint)
	client := newLockTestClient(t, proxied)
	observer := newLockTestClient(t, endpoint)
	lock, acquired, err := storage.NewLocker(client).Lock(lockTestKey)
	require.NoError(t, err)
	require.True(t, acquired)

	gate.close()
	require.ErrorIs(t, lock.Unlock(), context.DeadlineExceeded)
	gate.open()
	requireLockAvailable(t, observer)
}

// A write that timed out can still be on its way. It must not lock the channel
// after the failed request has checked that it doesn't hold the lock.
func TestLateLockWriteIsRejected(t *testing.T) {
	forNewAndReleasedLocks(t, func(t *testing.T, endpoint string) {
		client := newLockTestClient(t, endpoint)
		hook := &commitHook{EtcdClient: client}
		var late func() (bool, error)
		hook.commit = func(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
			hook.commit = nil
			late = func() (bool, error) { return client.CompleteTransaction(transaction, update) }
			return false, context.DeadlineExceeded
		}

		_, acquired, err := storage.NewLocker(hook).Lock(lockTestKey)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.False(t, acquired)

		applied, err := late()
		require.NoError(t, err)
		require.False(t, applied, "etcd must reject the late write")
		requireLockAvailable(t, client)
	})
}

func getLockTestValue(t *testing.T, client *EtcdClient) *mvccpb.KeyValue {
	t.Helper()
	response, err := client.etcd.Get(t.Context(), lockTestKey)
	require.NoError(t, err)
	if len(response.Kvs) == 0 {
		return nil
	}
	return response.Kvs[0]
}

func requireLock(t *testing.T, store storage.AtomicStorage, want bool) storage.Lock {
	t.Helper()
	lock, acquired, err := storage.NewLocker(store).Lock(lockTestKey)
	require.NoError(t, err)
	require.Equal(t, want, acquired)
	return lock
}

func TestLockOfCrashedDaemonExpires(t *testing.T) {
	forNewAndReleasedLocks(t, func(t *testing.T, endpoint string) {
		observer := newLockTestClient(t, endpoint)
		client := newLockTestClient(t, endpoint)
		client.valueSession.ttl = 2
		requireLock(t, client, true)

		t.Log("the lock must outlive its TTL while the daemon is alive")
		time.Sleep(5 * time.Second)
		requireLock(t, observer, false)

		t.Log("a crashed daemon stops renewing the lock and doesn't release it")
		require.NoError(t, client.etcd.Close())
		requireLock(t, observer, false)
		requireLockAvailable(t, observer)
	})
}

func TestLockIsLeasedForOneMinute(t *testing.T) {
	client := newLockTestClient(t, startLockTestEtcd(t))
	lock := requireLock(t, client, true)
	lease, err := client.etcd.TimeToLive(t.Context(), clientv3.LeaseID(getLockTestValue(t, client).Lease))
	require.NoError(t, err)
	require.Equal(t, int64(60), lease.GrantedTTL)

	require.NoError(t, lock.Unlock())
	released := getLockTestValue(t, client)
	require.Equal(t, "unlocked", string(released.Value))
	require.Zero(t, released.Lease, "a released lock must not depend on the daemon")
}

func TestCloseReleasesLocks(t *testing.T) {
	endpoint := startLockTestEtcd(t)
	observer := newLockTestClient(t, endpoint)
	client := newLockTestClient(t, endpoint)
	requireLock(t, client, true)
	requireLock(t, observer, false)
	client.Close()
	require.NoError(t, requireLock(t, observer, true).Unlock())
}

// The lease can expire during a network outage, although the daemon is alive.
func TestLockAfterLeaseHasExpired(t *testing.T) {
	client := newLockTestClient(t, startLockTestEtcd(t))
	first := requireLock(t, client, true)
	leaseID := clientv3.LeaseID(getLockTestValue(t, client).Lease)
	_, err := client.etcd.Revoke(t.Context(), leaseID)
	require.NoError(t, err)
	require.Nil(t, getLockTestValue(t, client))

	second := requireLock(t, client, true)
	require.NotEqual(t, int64(leaseID), getLockTestValue(t, client).Lease)
	require.NoError(t, first.Unlock())
	requireLock(t, client, false)

	replace := func(lock storage.Lock, value string) error {
		_, err := lock.ExecuteTransaction(client, storage.CASRequest{
			ConditionKeys: []string{"value"},
			Update: func([]storage.KeyValueData) ([]storage.KeyValueData, bool, error) {
				return []storage.KeyValueData{{Key: "value", Value: value, Present: true}}, true, nil
			},
		})
		return err
	}
	require.ErrorIs(t, replace(first, "first"), storage.ErrLockLost)
	require.NoError(t, replace(second, "second"))
	require.NoError(t, second.Unlock())
	value, _, err := client.Get("value")
	require.NoError(t, err)
	require.Equal(t, "second", value)
}

// A payment that timed out can still be on its way when the channel is unlocked.
// It must not overwrite the payment of the next request.
func TestLateGuardedWriteIsRejected(t *testing.T) {
	client := newLockTestClient(t, startLockTestEtcd(t))
	hook := &commitHook{EtcdClient: client}
	lock := requireLock(t, hook, true)
	var late func() (bool, error)
	hook.commit = func(transaction storage.Transaction, update []storage.KeyValueData) (bool, error) {
		hook.commit = nil
		late = func() (bool, error) { return client.CompleteTransaction(transaction, update) }
		return false, context.DeadlineExceeded
	}
	_, err := lock.ExecuteTransaction(hook, storage.CASRequest{
		ConditionKeys: []string{"value"},
		Update: func([]storage.KeyValueData) ([]storage.KeyValueData, bool, error) {
			return []storage.KeyValueData{{Key: "value", Value: "late", Present: true}}, true, nil
		},
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, lock.Unlock())

	applied, err := late()
	require.NoError(t, err)
	require.False(t, applied)
}

func TestExpiredSessionIsReplaced(t *testing.T) {
	client := newLockTestClient(t, startLockTestEtcd(t))
	for _, state := range []*etcdClientSession{client.session, client.valueSession} {
		expired, err := client.getSession(state)
		require.NoError(t, err)
		same, err := client.getSession(state)
		require.NoError(t, err)
		require.Same(t, expired, same)

		_, err = client.etcd.Revoke(t.Context(), expired.Lease())
		require.NoError(t, err)
		// Stop the keepalive now instead of waiting until it notices.
		expired.Orphan()
		replaced, err := client.getSession(state)
		require.NoError(t, err)
		require.NotEqual(t, expired.Lease(), replaced.Lease())
	}
}
