package etcddb

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/singnet/snet-daemon/v6/blockchain"
	"github.com/singnet/snet-daemon/v6/config"
	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/singnet/snet-daemon/v6/utils"
	"github.com/spf13/viper"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/concurrency"
	"go.uber.org/zap"
)

const (
	etcdTTL = 10
	// leasedValueTTL is how long, in seconds, etcd keeps leased values, such as
	// payment channel locks, after it has lost contact with the daemon. It is long
	// enough for etcd to elect a new leader or for a short network outage.
	leasedValueTTL          = 60
	etcdLeaseCleanupTimeout = time.Second
)

// EtcdClientMutex mutex struct for etcd client
type EtcdClientMutex struct {
	mutex *concurrency.Mutex
}

// Lock etcd key
func (mutex *EtcdClientMutex) Lock(ctx context.Context) (err error) {
	return mutex.mutex.Lock(ctx)
}

// Unlock unlock etcd key
func (mutex *EtcdClientMutex) Unlock(ctx context.Context) (err error) {
	return mutex.mutex.Unlock(ctx)
}

// EtcdClient struct has some useful methods to work with an etcd client
type EtcdClient struct {
	hotReload          bool
	timeout            time.Duration
	session            *etcdClientSession
	valueSession       *etcdClientSession
	etcd               *clientv3.Client
	certificateMonitor *certificateExpiryMonitor
}

// etcdClientSession synchronizes lazy session creation and shutdown.
// Copied clients share the same session and lifecycle through this pointer.
type etcdClientSession struct {
	ttl       int
	mu        sync.Mutex
	value     *concurrency.Session
	pending   *etcdSessionAttempt
	ctx       context.Context
	cancel    context.CancelFunc
	closed    bool
	closeDone chan struct{}
}

// An attempt publishes its immutable result before closing done. Failed attempts
// are removed from the shared state so later calls can retry initialization.
type etcdSessionAttempt struct {
	done  chan struct{}
	value *concurrency.Session
	err   error
}

var _ storage.AtomicStorage = (*EtcdClient)(nil)

// NewEtcdClient create new etcd storage client.
func NewEtcdClient(metaData *blockchain.OrganizationMetaData) (client *EtcdClient, err error) {
	return NewEtcdClientFromVip(config.Vip(), metaData)
}

// NewEtcdClientFromVip creates a new EtcdClient using settings from the given Viper instance.
// Connections are established asynchronously by the etcd transport, so an unavailable
// cluster does not block daemon startup. Storage requests wait for connectivity up to
// RequestTimeout. Configuration and TLS errors are still returned immediately.
// A lease-backed concurrency session is created only when NewMutex is called.
func NewEtcdClientFromVip(vip *viper.Viper, metaData *blockchain.OrganizationMetaData) (client *EtcdClient, err error) {

	conf, err := GetEtcdClientConf(vip, metaData)

	if err != nil {
		return nil, err
	}
	if conf.RequestTimeout <= 0 {
		return nil, fmt.Errorf("request_timeout must be positive: %s", conf.RequestTimeout)
	}

	zap.L().Info("Creating new payment storage client (etcd)",
		zap.String("ConnectionTimeout", conf.ConnectionTimeout.String()),
		zap.String("RequestTimeout", conf.RequestTimeout.String()),
		zap.Strings("Endpoints", conf.Endpoints))

	var etcdv3 *clientv3.Client

	cfg := clientv3.Config{
		Endpoints:            conf.Endpoints,
		DialTimeout:          conf.ConnectionTimeout,
		DialKeepAliveTime:    10 * time.Second,
		DialKeepAliveTimeout: 3 * time.Second,
	}

	var certificateMonitor *certificateExpiryMonitor
	if utils.CheckIfHttps(conf.Endpoints) {
		var certificates []monitoredCertificate
		cfg.TLS, certificates, err = getTLSConfig()
		if err != nil {
			return nil, err
		}
		certificateMonitor = newCertificateExpiryMonitor(certificates, zap.L())
		// Report expired certificates even if the following TLS handshake fails.
		certificateMonitor.check(time.Now())
	}

	etcdv3, err = clientv3.New(cfg)
	if err != nil {
		return nil, err
	}

	client = &EtcdClient{
		hotReload:          conf.HotReload,
		timeout:            conf.RequestTimeout,
		session:            newEtcdClientSession(etcdv3.Ctx(), etcdTTL),
		valueSession:       newEtcdClientSession(etcdv3.Ctx(), leasedValueTTL),
		etcd:               etcdv3,
		certificateMonitor: certificateMonitor,
	}
	if certificateMonitor != nil {
		certificateMonitor.start()
	}
	return
}

func newEtcdClientSession(parent context.Context, ttl int) *etcdClientSession {
	ctx, cancel := context.WithCancel(parent)
	return &etcdClientSession{ttl: ttl, ctx: ctx, cancel: cancel, closeDone: make(chan struct{})}
}

func Reconnect(metadata *blockchain.OrganizationMetaData) (*EtcdClient, error) {
	etcdClient, err := NewEtcdClientFromVip(config.Vip(), metadata)
	if err != nil {
		return nil, err
	}
	zap.L().Info("[etcd] Created client for new etcd endpoints", zap.Strings("New endpoints", metadata.GetPaymentStorageEndPoints()))
	return etcdClient, nil
}

func getTLSConfig() (*tls.Config, []monitoredCertificate, error) {

	certPath := config.GetString(config.PaymentChannelCertPath)
	keyPath := config.GetString(config.PaymentChannelKeyPath)
	caPath := config.GetString(config.PaymentChannelCaPath)

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		zap.L().Error("[etcd] unable to load SSL X509 keypair",
			zap.String("certPath", certPath),
			zap.String("keyPath", keyPath),
			zap.Error(err),
		)
		return nil, nil, fmt.Errorf("load x509 keypair: %w", err)
	}

	certificates := make([]monitoredCertificate, 0, len(cert.Certificate))
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, nil, fmt.Errorf("parse etcd client certificate: %w", err)
		}
		role := "client chain"
		if i == 0 {
			role = "client"
			zap.L().Debug("[etcd] client cert EKU", zap.Any("eku", parsed.ExtKeyUsage), zap.String("subject", parsed.Subject.String()))
		}
		certificates = append(certificates, monitoredCertificate{certificate: parsed, path: certPath, role: role})
	}

	caCert, err := os.ReadFile(caPath)
	if err != nil {
		return nil, nil, err
	}
	zap.L().Debug("[etcd] enabling SSL support via X509 keypair")
	caCertPool := x509.NewCertPool()
	caCertPool.AppendCertsFromPEM(caCert)
	// Match CertPool.AppendCertsFromPEM: monitor every successfully parsed
	// certificate in the bundle, skipping non-certificate or malformed blocks.
	for len(caCert) > 0 {
		block, rest := pem.Decode(caCert)
		if block == nil {
			break
		}
		caCert = rest
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err == nil {
			certificates = append(certificates, monitoredCertificate{certificate: parsed, path: caPath, role: "CA"})
		}
	}
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      caCertPool,
	}
	return tlsConfig, certificates, nil
}

// Get - get value from etcd by key
func (client *EtcdClient) Get(key string) (value string, ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()

	response, err := client.etcd.Get(ctx, key)

	if err != nil {
		zap.L().Error("Unable to get value by key",
			zap.Error(err),
			zap.String("func", "Get"),
			zap.String("key", key),
			zap.Any("client", client))
		return
	}

	for _, kv := range response.Kvs {
		ok = true
		value = string(kv.Value)
		return
	}

	return
}

// GetByKeyPrefix gets all values that have the same key prefix
func (client *EtcdClient) GetByKeyPrefix(key string) (values []string, err error) {

	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()

	keyEnd := clientv3.GetPrefixRangeEnd(key)
	response, err := client.etcd.Get(ctx, key, clientv3.WithRange(keyEnd))

	if err != nil {
		zap.L().Error("Unable to get value by key prefix",
			zap.Error(err),
			zap.String("func", "GetByKeyPrefix"),
			zap.String("key", key),
			zap.Any("client", client))
		return
	}

	for _, kv := range response.Kvs {
		value := string(kv.Value)
		values = append(values, value)
	}

	return
}

// Put puts key and value to etcd
func (client *EtcdClient) Put(key string, value string) (err error) {

	etcdv3 := client.etcd
	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()

	_, err = etcdv3.Put(ctx, key, value)
	if err != nil {
		zap.L().Error("Unable to put value by key",
			zap.Error(err),
			zap.String("func", "Put"),
			zap.String("key", key),
			zap.Any("client", client))
	}

	return err
}

// Delete deletes the existing key and value from etcd
func (client *EtcdClient) Delete(key string) error {

	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()

	_, err := client.etcd.Delete(ctx, key)
	if err != nil {
		zap.L().Error("Unable to delete value by key",
			zap.Error(err),
			zap.String("func", "Delete"),
			zap.String("key", key),
			zap.Any("client", client))
	}

	return err
}

// EtcdKeyValue contains key and value
type EtcdKeyValue struct {
	key   string
	value string
}

func NewEtcdKeyValue(key string, value string) EtcdKeyValue {
	return EtcdKeyValue{key: key, value: value}
}

// CompareAndSwap uses CAS operation to set a value
func (client *EtcdClient) CompareAndSwap(key string, prevValue string, newValue string) (ok bool, err error) {
	return client.ExecuteTransaction(storage.CASRequest{
		RetryTillSuccessOrError: false,
		ConditionKeys:           []string{key},
		Update: func(oldValues []storage.KeyValueData) (update []storage.KeyValueData, ok bool, err error) {
			if oldValues[0].Present && oldValues[0].Value == prevValue {
				return []storage.KeyValueData{{
					Key:   key,
					Value: newValue,
				}}, true, nil
			} else {
				return nil, false, nil
			}
		},
	})
}

// Transaction uses CAS operation to compare and set multiple key values
func (client *EtcdClient) Transaction(compare []EtcdKeyValue, swap []EtcdKeyValue) (ok bool, err error) {

	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()

	cmps := make([]clientv3.Cmp, len(compare))

	for index, cmp := range compare {
		cmps[index] = clientv3.Compare(clientv3.Value(cmp.key), "=", cmp.value)
	}

	ops := make([]clientv3.Op, len(swap))
	for index, op := range swap {
		ops[index] = clientv3.OpPut(op.key, op.value)
	}

	response, err := client.etcd.KV.Txn(ctx).If(cmps...).Then(ops...).Commit()

	if err != nil {
		keys := make([]string, 0, len(compare))
		for _, keyValue := range compare {
			keys = append(keys, keyValue.key)
		}
		zap.L().Error("Unable to execute transaction",
			zap.Error(err),
			zap.String("keys", strings.Join(keys, ", ")),
			zap.String("func", "Transaction"),
			zap.Any("client", client))
		return false, err
	}

	return response.Succeeded, nil
}

// PutIfAbsent puts value if absent
func (client *EtcdClient) PutIfAbsent(key string, value string) (ok bool, err error) {
	return client.ExecuteTransaction(storage.CASRequest{
		RetryTillSuccessOrError: false,
		ConditionKeys:           []string{key},
		Update: func(oldValues []storage.KeyValueData) (update []storage.KeyValueData, ok bool, err error) {
			if oldValues[0].Present {
				return nil, false, nil
			}
			return []storage.KeyValueData{{
				Key:   key,
				Value: value,
			}}, true, nil
		},
	})
}

// NewMutex creates a mutex for the given key.
func (client *EtcdClient) NewMutex(key string) (mutex *EtcdClientMutex, err error) {
	session, err := client.getSession(client.session)
	if err != nil {
		return nil, err
	}
	return &EtcdClientMutex{mutex: concurrency.NewMutex(session, key)}, nil
}

// getSession returns the session with a live lease. It creates one if there is
// none yet or if the lease has expired. Concurrent callers share session
// initialization, but each caller's wait is bounded by its own request timeout.
func (client *EtcdClient) getSession(state *etcdClientSession) (*concurrency.Session, error) {
	if state == nil {
		return nil, errors.New("etcd client is not initialized")
	}
	ctx, cancel := context.WithTimeout(state.ctx, client.timeout)
	defer cancel()

	state.mu.Lock()
	if err := ctx.Err(); err != nil {
		state.mu.Unlock()
		return nil, err
	}
	if state.value != nil {
		select {
		case <-state.value.Done():
			state.value = nil
		default:
			session := state.value
			state.mu.Unlock()
			return session, nil
		}
	}
	attempt := state.pending
	if attempt == nil {
		attempt = &etcdSessionAttempt{done: make(chan struct{})}
		state.pending = attempt
		go client.initializeSession(state, attempt)
	}
	state.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-attempt.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt.err != nil {
			return nil, attempt.err
		}
		return attempt.value, nil
	}
}

// dropSession makes the next getSession call create a new session, because etcd
// has reported that the lease of this one doesn't exist anymore.
func (client *EtcdClient) dropSession(state *etcdClientSession, session *concurrency.Session) {
	state.mu.Lock()
	if state.value == session {
		state.value = nil
	}
	state.mu.Unlock()
	session.Orphan()
}

func (client *EtcdClient) initializeSession(state *etcdClientSession, attempt *etcdSessionAttempt) {
	session, err := client.newSession(state)
	state.mu.Lock()
	if err == nil {
		err = state.ctx.Err()
		if err == nil {
			state.value = session
		}
	}
	if err != nil && session != nil {
		// Close may have started after the lease was granted. Stop keepalive and
		// revoke the unpublished session while the transport is still open.
		state.mu.Unlock()
		session.Orphan()
		client.revokeSessionLease(session.Lease())
		session = nil
		state.mu.Lock()
	}
	attempt.value, attempt.err = session, err
	state.pending = nil
	close(attempt.done)
	state.mu.Unlock()
}

func (client *EtcdClient) newSession(state *etcdClientSession) (*concurrency.Session, error) {
	// Bound the initial lease grant, but keep keepalive attached to the client
	// lifetime rather than an individual caller's request deadline.
	ctx, cancel := context.WithTimeout(state.ctx, client.timeout)
	lease, err := client.etcd.Grant(ctx, int64(state.ttl))
	cancel()
	if err != nil {
		return nil, fmt.Errorf("can't create etcd session: %w", err)
	}
	session, err := concurrency.NewSession(client.etcd,
		concurrency.WithLease(lease.ID), concurrency.WithTTL(state.ttl))
	if err != nil {
		client.revokeSessionLease(lease.ID)
		return nil, fmt.Errorf("can't create etcd session: %w", err)
	}
	return session, nil
}

func (client *EtcdClient) revokeSessionLease(id clientv3.LeaseID) {
	// Neither the grant's expired deadline nor shutdown cancellation should
	// prevent best-effort cleanup. Bound this independent request separately.
	ctx, cancel := context.WithTimeout(context.Background(), etcdLeaseCleanupTimeout)
	defer cancel()
	if _, err := client.etcd.Revoke(ctx, id); err != nil {
		zap.L().Warn("revoke unused etcd session lease failed", zap.Int64("leaseID", int64(id)), zap.Error(err))
	}
}

func (client *EtcdClient) ExecuteTransaction(request storage.CASRequest) (ok bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()
	// CompleteTransaction refreshes the snapshot on conflict; callback rejection stops retries.
	return storage.ExecuteTransaction(client, request, storage.TransactionPolicy{Context: ctx})
}

// CompleteTransaction atomically applies updates if the etcd state still matches
// the snapshot captured by StartTransaction. The _transaction must be an
// *etcdTransaction; otherwise an error is returned.
//
// Compare rules per condition key:
//   - Present == true  → ModRevision(key) == Version
//   - Present == false → CreateRevision(key) == 0 (key must not exist)
//
// On success, applies updates with OpPut(key, value) in a single txn. Leased
// values are attached to a lease that this client keeps alive until it is closed.
// Note: delete on update is not supported yet; `Present` only affects the compare stage.
//
// On compare failure, returns ok == false and refreshes ConditionValues for retry.
// Returns ok == true on success; err != nil on client/commit errors. Respects the request timeout
// and logs txn latency at DEBUG level.
func (client *EtcdClient) CompleteTransaction(_transaction storage.Transaction, update []storage.KeyValueData) (
	ok bool, err error) {

	transaction, okType := _transaction.(*etcdTransaction)
	if !okType {
		return false, fmt.Errorf("unexpected transaction type: %T", _transaction)
	}

	txnResp, err := client.commit(transaction, update)
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		// The lease expired before this client noticed it. etcd has rejected the
		// whole transaction, so it can be repeated with a new lease.
		txnResp, err = client.commit(transaction, update)
	}
	if err != nil {
		return false, err
	}

	if txnResp == nil {
		return false, fmt.Errorf("transaction response is nil")
	}
	if txnResp.Succeeded {
		return true, nil
	}

	var latestValues []keyValueVersion
	if latestValues, err = client.checkTxnResponse(transaction.ConditionKeys, txnResp); err != nil {
		return false, err
	}

	transaction.ConditionValues = latestValues
	//succeeded is set to true if the compare evaluated to true or false otherwise.
	return txnResp.Succeeded, nil
}

func (client *EtcdClient) commit(transaction *etcdTransaction, update []storage.KeyValueData) (*clientv3.TxnResponse, error) {
	var leaseOwner *concurrency.Session
	thenOps := make([]clientv3.Op, len(update))
	for i, op := range update {
		// NOTE: `Present` is only used for compare stage; updates always PUT for now.
		// TODO: delete operation is not supported yet.
		//if !op.Present {
		//	thenOps = append(thenOps, clientv3.OpDelete(op.Key))
		//	continue
		//}
		var options []clientv3.OpOption
		if op.Leased {
			if leaseOwner == nil {
				var err error
				if leaseOwner, err = client.getSession(client.valueSession); err != nil {
					return nil, err
				}
			}
			options = append(options, clientv3.WithLease(leaseOwner.Lease()))
		}
		thenOps[i] = clientv3.OpPut(op.Key, op.Value, options...)
	}

	ifCompares := make([]clientv3.Cmp, len(transaction.ConditionValues))
	for i, cmp := range transaction.ConditionValues {
		if cmp.Present {
			ifCompares[i] = clientv3.Compare(clientv3.ModRevision(cmp.Key), "=", cmp.Version)
		} else {
			ifCompares[i] = clientv3.Compare(clientv3.CreateRevision(cmp.Key), "=", 0)
		}
	}

	elseOps := make([]clientv3.Op, len(transaction.ConditionKeys))
	for index, key := range transaction.ConditionKeys {
		elseOps[index] = clientv3.OpGet(key)
	}

	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()
	startTime := time.Now()
	txnResp, err := client.etcd.KV.Txn(ctx).If(ifCompares...).Then(thenOps...).Else(elseOps...).Commit()

	zap.L().Debug("etcd transaction time", zap.Duration("latency", time.Since(startTime)))

	if leaseOwner != nil && errors.Is(err, rpctypes.ErrLeaseNotFound) {
		client.dropSession(client.valueSession, leaseOwner)
	}
	return txnResp, err
}

func (client *EtcdClient) checkTxnResponse(keys []string, txnResp *clientv3.TxnResponse) ([]keyValueVersion, error) {
	keySet := make(map[string]struct{})
	for _, key := range keys {
		keySet[key] = struct{}{}
	}

	latestStateArray := make([]keyValueVersion, 0, len(keys))

	for _, response := range txnResp.Responses {
		txnGetValue := (*clientv3.GetResponse)(response.GetResponseRange())
		latestValues, err := client.getState(keySet, txnGetValue)
		if err != nil {
			return nil, err
		}
		latestStateArray = append(latestStateArray, latestValues...)
	}

	for key := range keySet {
		latestStateArray = append(latestStateArray, keyValueVersion{
			Key:     key,
			Present: false,
		})
	}

	return latestStateArray, nil
}

func (client *EtcdClient) getState(keySet map[string]struct{}, getResp *clientv3.GetResponse) ([]keyValueVersion, error) {
	latestStateArray := make([]keyValueVersion, len(getResp.Kvs))
	for i, eachResponse := range getResp.Kvs {
		key := string(eachResponse.Key)
		state := keyValueVersion{
			Present: true,
			Version: eachResponse.ModRevision,
			Value:   string(eachResponse.Value),
			Key:     key,
		}
		delete(keySet, key)
		latestStateArray[i] = state
	}
	return latestStateArray, nil
}

func (client *EtcdClient) Close() {
	if client.certificateMonitor != nil {
		client.certificateMonitor.close()
	}
	if client.session != nil {
		state := client.session
		state.mu.Lock()
		if state.closed {
			done := state.closeDone
			state.mu.Unlock()
			<-done
			return
		}
		// Serialize shutdown with session publication, then cancel initialization
		// before waiting for its cleanup outside the lock.
		state.closed = true
		state.cancel()
		pending, session := state.pending, state.value
		state.mu.Unlock()
		defer close(state.closeDone)
		if pending != nil {
			<-pending.done
		}
		if session != nil {
			if err := session.Close(); err != nil {
				zap.L().Error("close session failed", zap.Error(err))
			}
		}
	}
	client.closeValueSession()
	if client.etcd != nil {
		if err := client.etcd.Close(); err != nil {
			zap.L().Error("close etcd client failed", zap.Error(err))
		}
	}
}

// closeValueSession removes the leased values that this client has left in etcd.
// If etcd can't be reached now, it removes them when the lease expires.
func (client *EtcdClient) closeValueSession() {
	state := client.valueSession
	if state == nil {
		return
	}
	state.mu.Lock()
	state.closed = true
	state.cancel()
	pending, session := state.pending, state.value
	state.value = nil
	state.mu.Unlock()
	if pending != nil {
		<-pending.done
	}
	if session != nil {
		session.Orphan()
		client.revokeSessionLease(session.Lease())
	}
}

func (client *EtcdClient) StartTransaction(keys []string) (_transaction storage.Transaction, err error) {
	transaction := &etcdTransaction{
		ConditionKeys: keys,
	}
	ctx, cancel := context.WithTimeout(context.Background(), client.timeout)
	defer cancel()

	ops := make([]clientv3.Op, len(keys))
	for i, key := range keys {
		ops[i] = clientv3.OpGet(key)
	}

	txn := client.etcd.KV.Txn(ctx)
	txn.Then(ops...)
	txnResp, err := txn.Commit()

	if err != nil {
		zap.L().Error("error in getting values", zap.Error(err))
		return nil, err
	}
	if txnResp != nil {
		if latestValues, err := client.checkTxnResponse(keys, txnResp); err != nil {
			return nil, err
		} else {
			transaction.ConditionValues = latestValues
		}
	}

	return transaction, nil
}

func (client *EtcdClient) IsHotReloadEnabled() bool {
	return client.hotReload
}

type keyValueVersion struct {
	Key     string
	Value   string
	Present bool
	Version int64
}

type etcdTransaction struct {
	ConditionValues []keyValueVersion
	ConditionKeys   []string
}

var _ storage.Transaction = (*etcdTransaction)(nil)

func (transaction *etcdTransaction) GetConditionValues() ([]storage.KeyValueData, error) {
	values := make([]storage.KeyValueData, len(transaction.ConditionValues))
	for i, value := range transaction.ConditionValues {
		values[i] = storage.KeyValueData{
			Key:     value.Key,
			Value:   value.Value,
			Present: value.Present,
		}
	}
	return values, nil
}
