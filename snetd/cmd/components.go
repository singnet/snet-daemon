package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	grpcMiddleware "github.com/grpc-ecosystem/go-grpc-middleware"
	"github.com/singnet/snet-daemon/v6/blockchain"
	"github.com/singnet/snet-daemon/v6/config"
	"github.com/singnet/snet-daemon/v6/configuration_service"
	"github.com/singnet/snet-daemon/v6/errs"
	"github.com/singnet/snet-daemon/v6/escrow"
	"github.com/singnet/snet-daemon/v6/etcddb"
	"github.com/singnet/snet-daemon/v6/freecall"
	"github.com/singnet/snet-daemon/v6/handler"
	"github.com/singnet/snet-daemon/v6/lifecycle"
	"github.com/singnet/snet-daemon/v6/metrics"
	"github.com/singnet/snet-daemon/v6/pricing"
	"github.com/singnet/snet-daemon/v6/storage"
	"github.com/singnet/snet-daemon/v6/token"
	"github.com/singnet/snet-daemon/v6/training"
	"github.com/singnet/snet-daemon/v6/utils"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// Components lazily constructs and caches daemon services and their shared dependencies.
type Components struct {
	callsOnce                  sync.Once
	backgroundOnce             sync.Once
	calls                      *lifecycle.Group
	background                 *lifecycle.Group
	recoveryOnce               sync.Once
	recovery                   *storage.Recovery
	allowedUserPaymentHandler  handler.StreamPaymentHandler
	serviceMetadata            *blockchain.ServiceMetadata
	blockchain                 blockchain.Processor
	etcdClient                 *etcddb.EtcdClient
	etcdServer                 *etcddb.EtcdServer
	atomicStorage              storage.AtomicStorage
	paymentChannelService      escrow.PaymentChannelService
	escrowPaymentHandler       handler.StreamPaymentHandler
	grpcStreamInterceptor      grpc.StreamServerInterceptor
	grpcUnaryInterceptor       grpc.UnaryServerInterceptor
	paymentChannelStateService *escrow.PaymentChannelStateService
	etcdLockerStorage          *storage.PrefixedAtomicStorage
	mpeSpecificStorage         *storage.PrefixedAtomicStorage
	providerControlService     *escrow.ProviderControlService
	freeCallStateService       *freecall.StateService
	daemonHeartbeat            *metrics.DaemonHeartbeat
	paymentStorage             *escrow.PaymentStorage
	priceStrategy              *pricing.PricingStrategy
	configurationService       *configuration_service.ConfigurationService
	configurationBroadcaster   *configuration_service.MessageBroadcaster
	organizationMetaData       *blockchain.OrganizationMetaData
	prepaidPaymentHandler      handler.StreamPaymentHandler
	prepaidUserStorage         storage.TypedAtomicStorage
	prepaidUserService         escrow.PrePaidService
	freeCallPaymentHandler     handler.StreamPaymentHandler
	trainUnaryPaymentHandler   handler.UnaryPaymentHandler
	trainStreamPaymentHandler  handler.StreamPaymentHandler
	freeCallUserService        freecall.UserService
	freeCallUserStorage        *freecall.UserStorage
	freeCallLockerStorage      *storage.PrefixedAtomicStorage
	tokenManager               token.Manager
	tokenService               *escrow.TokenService
	trainingService            training.DaemonServer
	modelUserStorage           *training.ModelUserStorage
	modelStorage               *training.ModelStorage
	pendingModelStorage        *training.PendingModelStorage
	publicModelStorage         *training.PublicModelStorage
}

// InitComponents loads command-line configuration without eagerly opening RPC or storage clients.
func InitComponents(cmd *cobra.Command) (components *Components) {
	components = &Components{}
	defer func() {
		err := recover()
		if err != nil {
			components.Close()
			components = nil
			panic("re-panic after components cleanup")
		}
	}()

	configFile, loaded, err := loadConfigFileFromCommandLine(cmd.Flags().Lookup("config"))
	if err != nil {
		panic(fmt.Sprintf("[CONFIG] Error reading configuration file: %v%s", err, errs.ErrDescURL(errs.InvalidConfig)))
	}
	if loaded {
		fmt.Printf("[CONFIG] Using custom configuration file: %s\n", configFile)
	} else {
		fmt.Println("[CONFIG] Configuration file is not set, using default configuration")
	}
	// Populate configuration-derived state, including the selected network.
	// This initialization path discards the validation report.
	_ = config.ValidateConfiguration()
	return
}

func loadConfigFileFromCommandLine(configFlag *pflag.Flag) (configFile string, loaded bool, err error) {
	if configFlag == nil {
		return "", false, errors.New("config flag is not available")
	}
	configFile = configFlag.Value.String()

	// An unchanged flag contains the default filename; load it only if it exists.
	if configFlag.Changed || isFileExist(configFile) {
		if err := config.LoadConfig(configFile); err != nil {
			return configFile, false, err
		}
		return configFile, true, nil
	}
	return "defaults", false, nil
}

func isFileExist(fileName string) bool {
	_, err := os.Stat(fileName)
	return !os.IsNotExist(err)
}

// Close releases instantiated etcd clients, the embedded server, and blockchain clients.
func (components *Components) Close() {
	components.Calls().Cancel()
	components.Background().Cancel()
	components.Background().Wait()
	if components.configurationBroadcaster != nil {
		components.configurationBroadcaster.Close()
	}
	if components.etcdClient != nil {
		components.etcdClient.Close()
	}
	if components.etcdServer != nil {
		components.etcdServer.Close()
	}
	if components.blockchain != nil {
		components.blockchain.Close()
	}
}

func (components *Components) Calls() *lifecycle.Group {
	components.callsOnce.Do(func() { components.calls = lifecycle.New() })
	return components.calls
}

func (components *Components) Background() *lifecycle.Group {
	components.backgroundOnce.Do(func() { components.background = lifecycle.New() })
	return components.background
}

// StorageRecovery is shared, so its limits apply to the whole daemon.
func (components *Components) StorageRecovery() *storage.Recovery {
	components.recoveryOnce.Do(func() { components.recovery = storage.NewRecovery(components.Background()) })
	return components.recovery
}

func (components *Components) Blockchain() blockchain.Processor {
	if components.blockchain != nil {
		return components.blockchain
	}

	processor, err := blockchain.NewProcessorContext(components.Calls().Context(), components.ServiceMetaData())
	if err != nil {
		zap.L().Panic("unable to initialize blockchain processor", zap.Error(err))
	}

	components.blockchain = processor
	return components.blockchain
}

func (components *Components) ServiceMetaData() *blockchain.ServiceMetadata {
	if components.serviceMetadata != nil {
		return components.serviceMetadata
	}
	components.serviceMetadata = blockchain.ServiceMetaData()
	return components.serviceMetadata
}

func (components *Components) OrganizationMetaData() *blockchain.OrganizationMetaData {
	if components.organizationMetaData != nil {
		return components.organizationMetaData
	}
	components.organizationMetaData = blockchain.GetOrganizationMetaData()
	return components.organizationMetaData
}

func (components *Components) EtcdServer() *etcddb.EtcdServer {
	if components.etcdServer != nil {
		return components.etcdServer
	}

	enabled, err := etcddb.IsEtcdServerEnabled()
	if err != nil {
		zap.L().Panic("error during etcd config parsing", zap.Error(err))
	}
	if !enabled {
		return nil
	}

	server, err := etcddb.GetEtcdServer()
	if err != nil {
		zap.L().Panic("error during etcd config parsing", zap.Error(err))
	}

	err = server.Start()
	if err != nil {
		zap.L().Panic("error during etcd server starting", zap.Error(err))
	}

	components.etcdServer = server
	return server
}

func (components *Components) EtcdClient() *etcddb.EtcdClient {
	if components.etcdClient != nil {
		return components.etcdClient
	}

	client, err := etcddb.NewEtcdClient(components.OrganizationMetaData())
	if err != nil {
		zap.L().Panic("unable to create etcd client", zap.Error(err))
	}

	components.etcdClient = client
	return components.etcdClient
}

// FreeCallLockerStorage scopes usage locks to the shared network/organization/group store,
// independently of the MPE contract address.
func (components *Components) FreeCallLockerStorage() *storage.PrefixedAtomicStorage {
	if components.freeCallLockerStorage != nil {
		return components.freeCallLockerStorage
	}
	components.freeCallLockerStorage = storage.NewPrefixedAtomicStorage(components.AtomicStorage(), "/freecall/lock")
	return components.freeCallLockerStorage
}

func (components *Components) LockerStorage() *storage.PrefixedAtomicStorage {
	if components.etcdLockerStorage != nil {
		return components.etcdLockerStorage
	}
	components.etcdLockerStorage = storage.NewPrefixedAtomicStorage(components.MPESpecificStorage(), "/payment-channel/lock")
	return components.etcdLockerStorage
}

// AtomicStorage selects etcd or an in-memory backend and prefixes keys with
// <network_name>/<organization_id>/<metadata_group_id>. Services in the same
// organization group share this base namespace; individual stores add their own keys.
func (components *Components) AtomicStorage() storage.AtomicStorage {
	var store storage.AtomicStorage
	if components.atomicStorage != nil {
		return components.atomicStorage
	}

	if config.GetString(config.PaymentChannelStorageTypeKey) == "etcd" {
		store = components.EtcdClient()
	} else {
		store = storage.NewMemStorage()
	}
	// Use the configured network name and the original group ID string from metadata.
	components.atomicStorage = storage.NewPrefixedAtomicStorage(store, config.GetString(config.BlockChainNetworkSelected)+"/"+config.GetString(config.OrganizationId)+"/"+components.OrganizationMetaData().GetGroupIdString())

	return components.atomicStorage
}

// MPESpecificStorage adds the service metadata's MPE address to AtomicStorage's
// network/organization/group namespace. Channel state, pending payments, and
// channel locks use this store; free-call, prepaid, and training stores do not.
func (components *Components) MPESpecificStorage() *storage.PrefixedAtomicStorage {
	if components.mpeSpecificStorage != nil {
		return components.mpeSpecificStorage
	}
	components.mpeSpecificStorage = storage.NewPrefixedAtomicStorage(components.AtomicStorage(), components.ServiceMetaData().MpeAddress)
	return components.mpeSpecificStorage
}

func (components *Components) PaymentStorage() *escrow.PaymentStorage {
	if components.paymentStorage != nil {
		return components.paymentStorage
	}

	components.paymentStorage = escrow.NewPaymentStorage(components.MPESpecificStorage())

	return components.paymentStorage
}

func (components *Components) FreeCallUserStorage() *freecall.UserStorage {
	if components.freeCallUserStorage != nil {
		return components.freeCallUserStorage
	}

	components.freeCallUserStorage = freecall.NewUserStorage(components.AtomicStorage())

	return components.freeCallUserStorage
}

func (components *Components) PrepaidUserStorage() storage.TypedAtomicStorage {
	if components.prepaidUserStorage != nil {
		return components.prepaidUserStorage
	}

	components.prepaidUserStorage = escrow.NewPrepaidStorage(components.AtomicStorage())

	return components.prepaidUserStorage
}

func (components *Components) PaymentChannelService() escrow.PaymentChannelService {
	if components.paymentChannelService != nil {
		return components.paymentChannelService
	}

	components.paymentChannelService = escrow.NewPaymentChannelService(
		escrow.NewPaymentChannelStorage(components.MPESpecificStorage()),
		components.PaymentStorage(),
		escrow.NewBlockchainChannelReader(components.Blockchain(), config.Vip(), components.OrganizationMetaData()),
		storage.NewLockerWithRecovery(components.LockerStorage(), components.StorageRecovery()),
		escrow.NewChannelPaymentValidator(components.Blockchain(), components.OrganizationMetaData()), func() [32]byte {
			return components.OrganizationMetaData().GetGroupId()
		},
	)

	return components.paymentChannelService
}

func (components *Components) FreeCallUserService() freecall.UserService {
	if components.freeCallUserService != nil {
		return components.freeCallUserService
	}

	components.freeCallUserService = freecall.NewUserServiceWithRecovery(
		components.FreeCallUserStorage(),
		storage.NewLockerWithRecovery(components.FreeCallLockerStorage(), components.StorageRecovery()),
		components.StorageRecovery(),
		func() ([32]byte, error) {
			s := components.OrganizationMetaData().GetGroupId()
			return s, nil
		}, components.ServiceMetaData())

	return components.freeCallUserService
}

func (components *Components) EscrowPaymentHandler() handler.StreamPaymentHandler {
	if components.escrowPaymentHandler != nil {
		return components.escrowPaymentHandler
	}

	components.escrowPaymentHandler = escrow.NewPaymentHandler(
		components.PaymentChannelService(),
		components.Blockchain(),
		escrow.NewIncomeStreamValidator(components.PricingStrategy(), components.ModelStorage()),
		components.Background(),
	)

	return components.escrowPaymentHandler
}

func (components *Components) TrainUnaryPaymentHandler() handler.UnaryPaymentHandler {
	if components.trainUnaryPaymentHandler != nil {
		return components.trainUnaryPaymentHandler
	}

	components.trainUnaryPaymentHandler = escrow.NewTrainUnaryPaymentHandler(
		components.PaymentChannelService(),
		components.Blockchain(),
		escrow.NewTrainValidator(components.ModelStorage()),
		components.Background(),
	)

	return components.trainUnaryPaymentHandler
}

func (components *Components) TrainStreamPaymentHandler() handler.StreamPaymentHandler {
	if components.trainStreamPaymentHandler != nil {
		return components.trainStreamPaymentHandler
	}

	components.trainStreamPaymentHandler = escrow.NewTrainStreamPaymentHandler(
		components.PaymentChannelService(),
		components.Blockchain(),
		escrow.NewIncomeStreamValidator(components.PricingStrategy(), components.ModelStorage()),
		components.Background(),
	)

	return components.trainStreamPaymentHandler
}

func (components *Components) FreeCallPaymentHandler() handler.StreamPaymentHandler {
	if components.freeCallPaymentHandler != nil {
		return components.freeCallPaymentHandler
	}

	components.freeCallPaymentHandler = freecall.NewPaymentHandler(components.FreeCallUserService(),
		components.Blockchain(), components.OrganizationMetaData(), components.ServiceMetaData())

	return components.freeCallPaymentHandler
}

// AllowedUserPaymentHandler supplies the blockchain-disabled testing/curation policy:
// verify an MPE-format signature and the optional allowlist without reading channel state.
func (components *Components) AllowedUserPaymentHandler() handler.StreamPaymentHandler {
	if components.allowedUserPaymentHandler != nil {
		return components.allowedUserPaymentHandler
	}

	components.allowedUserPaymentHandler = escrow.AllowedUserPaymentHandler()

	return components.allowedUserPaymentHandler
}

func (components *Components) PrePaidPaymentHandler() handler.StreamPaymentHandler {
	if components.prepaidPaymentHandler != nil {
		return components.prepaidPaymentHandler
	}

	components.prepaidPaymentHandler = escrow.
		NewPrePaidPaymentHandler(components.PrePaidService(), components.OrganizationMetaData(), components.ServiceMetaData(),
			components.PricingStrategy(), components.TokenManager())

	return components.prepaidPaymentHandler
}

func (components *Components) PrePaidService() escrow.PrePaidService {
	if components.prepaidUserService != nil {
		return components.prepaidUserService
	}
	components.prepaidUserService = escrow.NewPrePaidService(components.PrepaidUserStorage(),
		escrow.NewPrePaidPaymentValidator(components.PricingStrategy(), components.TokenManager()), func() ([32]byte, error) {
			s := components.OrganizationMetaData().GetGroupId()
			return s, nil
		})
	return components.prepaidUserService
}

// GrpcStreamInterceptor chains rate limiting and payment validation. When both
// blockchain access and metering are enabled, it first verifies metering credentials
// and wraps the chain with request/response statistics collection.
func (components *Components) GrpcStreamInterceptor() grpc.StreamServerInterceptor {
	if components.grpcStreamInterceptor != nil {
		return components.grpcStreamInterceptor
	}
	metrics.SetDaemonGrpId(components.OrganizationMetaData().GetGroupIdString())
	if components.Blockchain().Enabled() && config.GetBool(config.MeteringEnabled) {

		meteringUrl := config.GetString(config.MeteringEndpoint) + "/metering/verify"
		if ok, err := components.verifyAuthenticationSetUpForFreeCall(meteringUrl,
			components.OrganizationMetaData().GetGroupIdString()); !ok {
			zap.L().Panic("Metering authentication failed.Please verify the configuration"+
				" as part of service publication process", zap.Error(err))
		}

		components.grpcStreamInterceptor = grpcMiddleware.ChainStreamServer(
			handler.GrpcMeteringInterceptor(components.Blockchain().CurrentBlock, components.Background()), handler.GrpcRateLimitInterceptor(components.ChannelBroadcast()),
			components.GrpcStreamPaymentValidationInterceptor())
	} else {
		components.grpcStreamInterceptor = grpcMiddleware.ChainStreamServer(handler.GrpcRateLimitInterceptor(components.ChannelBroadcast()),
			components.GrpcStreamPaymentValidationInterceptor())
	}
	return components.grpcStreamInterceptor
}

// GrpcUnaryInterceptor installs training payment validation only when blockchain
// access is enabled. Other unary RPCs rely on their service-level authorization.
func (components *Components) GrpcUnaryInterceptor() grpc.UnaryServerInterceptor {
	if components.grpcUnaryInterceptor != nil {
		return components.grpcUnaryInterceptor
	}
	if components.Blockchain().Enabled() {
		components.grpcUnaryInterceptor = components.GrpcUnaryPaymentValidationInterceptor()
	}
	return components.grpcUnaryInterceptor
}

// verifyAuthenticationSetUpForFreeCall verifies metering credentials, despite its
// legacy name. Startup calls it only when blockchain access and metering are enabled;
// it uses pvt_key_for_metering, not the free-call token signing key.
func (components *Components) verifyAuthenticationSetUpForFreeCall(serviceURL string, groupId string) (ok bool, err error) {

	if _, err = utils.ParsePrivateKeyWithError(config.GetString(config.PvtKeyForMetering)); err != nil {
		return false, errors.New("you need a specify a valid private key 'pvt_key_for_metering' as part of service publication process." + err.Error())
	}

	req, err := http.NewRequest("GET", serviceURL, nil)
	if err != nil {
		zap.L().Warn("Unable to create service request to publish stats", zap.Any("serviceURL", serviceURL))
		return false, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-authtype", "verification")
	req.Header.Set("Access-Control-Allow-Origin", "*")
	block, err := components.Blockchain().CurrentBlock()
	if err != nil {
		return false, err
	}
	metrics.SignMessageForMetering(req,
		&metrics.CommonStats{OrganizationID: config.GetString(config.OrganizationId), ServiceID: config.GetString(config.ServiceId),
			GroupID: groupId, UserName: metrics.GetDaemonID()}, block)

	client := &http.Client{}

	response, err := client.Do(req)
	if err != nil {
		zap.L().Error(err.Error())
		return false, err
	}
	return checkResponse(response)
}

// checkResponse requires HTTP 200 and a JSON response whose data field is "success".
func checkResponse(response *http.Response) (allowed bool, err error) {
	if response == nil {
		zap.L().Error("Empty response received.")
		return false, fmt.Errorf("Empty response received.")
	}
	if response.StatusCode != http.StatusOK {
		zap.L().Error("Service call failed", zap.Int("StatusCode", response.StatusCode))
		return false, fmt.Errorf("Service call failed with status code : %d ", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		zap.L().Info("Unable to retrieve calls allowed from Body", zap.Error(err))
		return false, err
	}
	var responseBody VerifyMeteringResponse
	if err = json.Unmarshal(body, &responseBody); err != nil {
		return false, err
	}
	//close the body
	defer response.Body.Close()

	if strings.Compare(responseBody.Data, "success") != 0 {
		return false, fmt.Errorf("error returned by by Metering Service %s Verification,"+
			" pls check the pvt_key_for_metering set up. The public key in metering does not correspond "+
			"to the private key in Daemon config", config.GetString(config.MeteringEndpoint)+"/verify")
	}

	return true, nil
}

type VerifyMeteringResponse struct {
	Data string `json:"data"`
}

// GrpcStreamPaymentValidationInterceptor registers escrow (the default), free-call,
// prepaid, and training policies. With blockchain disabled, it selects either the
// signature-only testing policy or a no-op, depending on the allowlist flag.
func (components *Components) GrpcStreamPaymentValidationInterceptor() grpc.StreamServerInterceptor {
	if !components.Blockchain().Enabled() {
		if config.GetBool(config.AllowedUserFlag) {
			zap.L().Info("Blockchain is disabled And AllowedUserFlag is enabled")
			return handler.GrpcPaymentValidationInterceptor(components.ServiceMetaData(), components.AllowedUserPaymentHandler())
		}
		zap.L().Info("Blockchain is disabled: no payment validation")
		return handler.NoOpInterceptor
	} else {
		zap.L().Info("Blockchain is enabled: instantiate payment validation interceptor")
		return handler.GrpcPaymentValidationInterceptor(components.ServiceMetaData(), components.EscrowPaymentHandler(),
			components.FreeCallPaymentHandler(), components.PrePaidPaymentHandler(), components.TrainStreamPaymentHandler())
	}
}

func (components *Components) GrpcUnaryPaymentValidationInterceptor() grpc.UnaryServerInterceptor {
	if components.Blockchain().Enabled() {
		zap.L().Info("Blockchain is enabled: instantiate payment validation interceptor")
		return handler.GrpcPaymentValidationUnaryInterceptor(components.ServiceMetaData(), components.TrainUnaryPaymentHandler())
	}
	zap.L().Info("Blockchain is disabled: no payment validation")
	return handler.NoOpUnaryInterceptor
}

func (components *Components) PaymentChannelStateService() (service escrow.PaymentChannelStateServiceServer) {
	if !config.GetBool(config.BlockchainEnabledKey) {
		return &escrow.BlockChainDisabledStateService{}
	}

	if components.paymentChannelStateService != nil {
		return components.paymentChannelStateService
	}

	components.paymentChannelStateService = escrow.NewPaymentChannelStateService(
		components.PaymentChannelService(),
		components.PaymentStorage(),
		components.Blockchain())

	return components.paymentChannelStateService
}

func (components *Components) ProviderControlService() (service escrow.ProviderControlServiceServer) {

	if !config.GetBool(config.BlockchainEnabledKey) {
		return &escrow.BlockChainDisabledProviderControlService{}
	}
	if components.providerControlService != nil {
		return components.providerControlService
	}

	components.providerControlService = escrow.NewProviderControlService(components.Blockchain(), components.PaymentChannelService(),
		components.ServiceMetaData(), components.OrganizationMetaData())
	return components.providerControlService
}

// FreeCallStateService enables token issuance only with blockchain access and a
// private key matching the free-call signer in service metadata. Balance eligibility
// uses the configured FetchToken contract, not the MPE channel's internal balance.
func (components *Components) FreeCallStateService() (service freecall.FreeCallStateServiceServer) {

	if !config.GetBool(config.BlockchainEnabledKey) {
		return &freecall.DisabledStateService{}
	}
	if components.freeCallStateService != nil {
		return components.freeCallStateService
	}

	tokenInstance, err := blockchain.NewFetchToken(common.HexToAddress(config.GetTokenAddress()), components.Blockchain().GetEthHttpClient())
	if err != nil {
		return &freecall.DisabledStateService{}
	}

	if config.GetString(config.PvtKeyForFreeCalls) == "" {
		zap.L().Warn(fmt.Sprintf("Free calls disabled: no %s in the config", config.PvtKeyForFreeCalls))
		return &freecall.DisabledStateService{}
	}

	privateKey := utils.ParsePrivateKey(config.GetString(config.PvtKeyForFreeCalls))
	addrFromPrvKey := utils.GetAddressFromPrivateKeyECDSA(privateKey)
	freeCallSignerAddr := components.ServiceMetaData().FreeCallSignerAddress()
	if addrFromPrvKey != freeCallSignerAddr {
		zap.L().Error(fmt.Sprintf("Free calls disabled: %s does not match expected free_call_signer_address from srvMetadata", config.PvtKeyForFreeCalls),
			zap.String("expected signer", freeCallSignerAddr.Hex()), zap.String("parsed addr from conf", addrFromPrvKey.Hex()))
		return &freecall.DisabledStateService{}
	}

	zap.L().Info("Free calls enabled")

	if len(config.GetTrustedFreeCallSignersAddresses()) > 0 {
		zap.L().Info("Free calls for Marketplace enabled")
	} else {
		zap.L().Warn("Free calls for Marketplace disabled: no trusted signer addresses configured")
	}

	components.freeCallStateService = freecall.NewStateService(
		components.OrganizationMetaData(),
		components.ServiceMetaData(),
		components.FreeCallUserService(),
		freecall.NewPaymentValidator(
			components.Blockchain().CurrentBlock,
			components.ServiceMetaData().FreeCallSignerAddress(),
			privateKey,
			config.GetTrustedFreeCallSignersAddresses()),
		tokenInstance,
		config.GetBigInt(config.MinBalanceForFreeCall))
	return components.freeCallStateService
}

func (components *Components) DaemonHeartBeat() (service *metrics.DaemonHeartbeat) {
	if components.daemonHeartbeat != nil {
		return components.daemonHeartbeat
	}

	metrics.SetDaemonGrpId(components.OrganizationMetaData().GetGroupIdString())

	components.daemonHeartbeat = &metrics.DaemonHeartbeat{
		Background: components.Background(),
		TrainingMetadata: func() (*training.TrainingMetadata, error) {
			return components.TrainingService().GetTrainingMetadata(components.Calls().Context(), nil)
		},
		DynamicPricing: components.ServiceMetaData().DynamicPriceMethodMapping,
		DaemonID:       metrics.GetDaemonID(),
		DaemonVersion:  config.GetVersionTag(),
		CurrentBlock:   components.Blockchain().CurrentBlock,
	}

	return components.daemonHeartbeat
}

func (components *Components) PricingStrategy() *pricing.PricingStrategy {
	if components.priceStrategy != nil {
		return components.priceStrategy
	}

	components.priceStrategy, _ = pricing.InitPricingStrategy(components.ServiceMetaData())

	return components.priceStrategy
}

func (components *Components) ChannelBroadcast() *configuration_service.MessageBroadcaster {
	if components.configurationBroadcaster != nil {
		return components.configurationBroadcaster
	}

	components.configurationBroadcaster = configuration_service.NewChannelBroadcaster()

	return components.configurationBroadcaster
}

func (components *Components) ConfigurationService() *configuration_service.ConfigurationService {
	if components.configurationService != nil {
		return components.configurationService
	}

	components.configurationService = configuration_service.NewConfigurationService(components.ChannelBroadcast(), components.Blockchain())

	return components.configurationService
}

func (components *Components) ModelStorage() *training.ModelStorage {
	if components.modelStorage != nil {
		return components.modelStorage
	}

	components.modelStorage = training.NewModelStorage(components.AtomicStorage(), components.OrganizationMetaData())

	return components.modelStorage
}

func (components *Components) ModelUserStorage() *training.ModelUserStorage {
	if components.modelUserStorage != nil {
		return components.modelUserStorage
	}

	components.modelUserStorage = training.NewUserModelStorage(components.AtomicStorage(), components.organizationMetaData)

	return components.modelUserStorage
}

func (components *Components) PendingModelStorage() *training.PendingModelStorage {
	if components.pendingModelStorage != nil {
		return components.pendingModelStorage
	}

	components.pendingModelStorage = training.NewPendingModelStorage(components.AtomicStorage(), components.OrganizationMetaData())

	return components.pendingModelStorage
}

func (components *Components) PublicModelStorage() *training.PublicModelStorage {
	if components.publicModelStorage != nil {
		return components.publicModelStorage
	}

	components.publicModelStorage = training.NewPublicModelStorage(components.AtomicStorage(), components.OrganizationMetaData())

	return components.publicModelStorage
}

func (components *Components) TrainingService() training.DaemonServer {
	if components.trainingService != nil {
		return components.trainingService
	}
	if !config.GetBool(config.BlockchainEnabledKey) {
		return &training.NoTrainingDaemonServer{}
	}
	components.trainingService = training.NewTrainingService(components.Blockchain(), components.ServiceMetaData(),
		components.OrganizationMetaData(), components.ModelStorage(), components.ModelUserStorage(), components.PendingModelStorage(), components.PublicModelStorage(), training.DefaultAllowBlockDifference, components.Background())
	return components.trainingService
}

// TokenManager supplies HMAC JWTs for prepaid calls, separate from ECDSA free-call tokens.
func (components *Components) TokenManager() token.Manager {
	if components.tokenManager != nil {
		return components.tokenManager
	}

	components.tokenManager = token.NewJWTTokenService(*components.OrganizationMetaData())

	return components.tokenManager
}

func (components *Components) TokenService() escrow.TokenServiceServer {
	if components.tokenService != nil {
		return components.tokenService
	}
	if !config.GetBool(config.BlockchainEnabledKey) {
		return &escrow.BlockChainDisabledTokenService{}
	}

	components.tokenService = escrow.NewTokenService(components.PaymentChannelService(),
		components.PrePaidService(), components.TokenManager(),
		escrow.NewChannelPaymentValidator(components.Blockchain(), components.OrganizationMetaData()),
		blockchain.NewEthereumBlockValidator(components.Blockchain().CurrentBlock),
		components.ServiceMetaData())

	return components.tokenService
}
