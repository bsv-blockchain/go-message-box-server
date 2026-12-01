// Package main runs the MessageBox server: it loads the configuration, opens the
// storage backend and wallet, and serves the BRC-31 authenticated HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/defs"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/services"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/storage"
	toolboxwallet "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	httpSwagger "github.com/swaggo/http-swagger/v2"

	_ "github.com/bsv-blockchain/go-message-box-server/docs"
	"github.com/bsv-blockchain/go-message-box-server/internal/firebase"
	"github.com/bsv-blockchain/go-message-box-server/internal/logger"
	"github.com/bsv-blockchain/go-message-box-server/pkg/config"
	"github.com/bsv-blockchain/go-message-box-server/pkg/handlers"
	"github.com/bsv-blockchain/go-message-box-server/pkg/livesocket"
	mbstorage "github.com/bsv-blockchain/go-message-box-server/pkg/storage"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/mongostore"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage/sqlstore"
)

// @title           MessageBox Server API
// @version         1.0.0
// @description     API for message delivery, retrieval, acknowledgement and permissions. Uses BRC-31/BRC-104 mutual authentication.
// @host      localhost:8080
// @BasePath  /

// @securityDefinitions.apikey  BSVAuth
// @in header
// @name x-bsv-auth-identity-key
// @description BRC-31/BRC-104 mutual authentication. Requires multiple x-bsv-auth-* headers (identity-key, nonce, signature, etc.)

// storeSetupTimeout bounds opening the backend and preparing its schema, so a
// host that accepts connections without answering fails with a message instead
// of hanging before ListenAndServe.
const storeSetupTimeout = 15 * time.Second

// isLocalHost reports whether host names the loopback interface, where http is
// the normal choice and no warning is due.
func isLocalHost(host string) bool {
	return strings.Contains(host, "localhost") || strings.Contains(host, "127.0.0.1") || strings.Contains(host, "[::1]")
}

// openStore builds the storage backend selected by STORAGE_BACKEND.
func openStore(ctx context.Context, cfg *config.Config) (mbstorage.Store, error) {
	switch cfg.StorageBackend {
	case "sql", "":
		return sqlstore.NewContext(ctx, cfg.DBDriver, cfg.DBSource)
	case "mongo":
		return mongostore.New(ctx, cfg.MongoURI, cfg.MongoDatabase)
	default:
		return nil, fmt.Errorf("unknown STORAGE_BACKEND %q (want \"sql\" or \"mongo\")", cfg.StorageBackend)
	}
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	if cfg.NodeEnv == "development" {
		logger.Enable()
	}

	// The handle registry exists only on the Mongo backend. This is knowable
	// from the config alone, so refuse before anything is opened: a
	// misconfigured process in a crash loop should leave no database file, no
	// wallet storage and no goroutine behind.
	if err = checkLookupBackend(cfg); err != nil {
		slog.Error("cannot serve the paymail profile lookup", "error", err)
		os.Exit(1)
	}

	// Open the storage backend and bring its schema up to date
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), storeSetupTimeout)
	defer cancelSetup()

	store, err := openStore(setupCtx, cfg)
	if err != nil {
		slog.Error("failed to open storage backend", "backend", cfg.StorageBackend, "error", err)
		os.Exit(1)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			slog.Warn("failed to close storage backend", "error", closeErr)
		}
	}()

	if err = store.EnsureSchema(setupCtx); err != nil {
		slog.Error("failed to prepare storage schema", "error", err)
		os.Exit(1)
	}

	// Take the registry out of the opened store, still before the wallet is
	// created so nothing is written or started if the backend turns out not to
	// carry one. As with the fatal paths above, os.Exit skips the deferred
	// Close: the process is dying before it ever listened.
	registry, err := lookupRegistry(cfg, store)
	if err != nil {
		slog.Error("cannot serve the paymail profile lookup", "error", err)
		os.Exit(1)
	}

	// initialize firebase
	if err = firebase.Initialize(firebase.Config{
		ProjectID:          cfg.FirebaseProjectID,
		ServiceAccountJSON: cfg.FirebaseServiceAccountJSON,
		ServiceAccountPath: cfg.FirebaseServiceAccountPath,
	}); err != nil {
		slog.Warn("Firebase initialization failed, FCM disabled", "error", err)
	} else if firebase.IsEnabled() {
		logger.Log("Firebase initialized successfully")
	}

	// Create production wallet using go-wallet-toolbox
	w, walletCleanup, err := createWallet(cfg)
	if err != nil {
		slog.Error("failed to create wallet", "error", err)
		os.Exit(1)
	}
	defer walletCleanup()

	srv := handlers.NewServer(store, w)
	srv.SetMaxMessageBodyBytes(cfg.MaxMessageBodyBytes)
	srv.SetListMessagesConfig(handlers.ListMessagesConfig{
		DefaultLimit:     cfg.ListDefaultLimit,
		MaxLimit:         cfg.ListMaxLimit,
		MaxOffset:        cfg.ListMaxOffset,
		MaxResponseBytes: cfg.ListMaxResponseBytes,
	})

	// Build router
	mux := http.NewServeMux()

	prefix := cfg.RoutingPrefix

	// All routes require auth (postAuth in the original)
	mux.HandleFunc("POST "+prefix+"/sendMessage", srv.SendMessage)
	mux.HandleFunc("POST "+prefix+"/listMessages", srv.ListMessages)
	mux.HandleFunc("POST "+prefix+"/acknowledgeMessage", srv.AcknowledgeMessage)
	mux.HandleFunc("POST "+prefix+"/registerDevice", srv.RegisterDevice)
	mux.HandleFunc("POST "+prefix+"/unregisterDevice", srv.UnregisterDevice)
	mux.HandleFunc("GET "+prefix+"/devices", srv.ListDevices)
	mux.HandleFunc("POST "+prefix+"/permissions/set", srv.SetPermission)
	mux.HandleFunc("GET "+prefix+"/permissions/get", srv.GetPermission)
	mux.HandleFunc("GET "+prefix+"/permissions/list", srv.ListPermissions)
	mux.HandleFunc("GET "+prefix+"/permissions/quote", srv.GetQuote)

	public := mountLookup(cfg, srv, registry)
	p2pWire, err := newP2PWiring(cfg, store)
	if err != nil {
		slog.Error("cannot enable paymail p2p receive", "error", err)
		os.Exit(1)
	}
	p2pHandler := mountP2P(cfg, srv, p2pWire)
	if public != nil {
		mux.HandleFunc("POST "+prefix+"/admin/handle/release", srv.AdminReleaseHandle)
	}

	// Paid handles: the store notification routes, and the sweep that releases
	// handles whose subscriptions lapsed. Both stop with the process.
	sweepCtx, stopSweep := context.WithCancel(context.Background())
	defer stopSweep()
	// Not setupCtx: the Play client keeps this context for its token refreshes,
	// so it must outlive the setup deadline.
	storeRoutes, err := enablePurchases(context.Background(), cfg, srv, store)
	if err != nil {
		slog.Error("cannot enable paid handles", "error", err)
		os.Exit(1)
	}
	if storeRoutes != nil {
		go srv.RunSubscriptionSweeper(sweepCtx, time.Hour)
		slog.Info("paid handles enabled", "appStore", cfg.Apple.Configured(), "googlePlay", cfg.Google.Configured(), "grace", cfg.HandleGrace)
	}

	// Auth middleware
	authMiddleware := middleware.NewAuth(w)

	// Payment middleware (returns 0 for now, matching the original). The socket
	// sendMessage event bypasses this middleware: before pricing anything here,
	// refuse that event as the TS server does (ERR_PAYMENT_REQUIRES_AUTHFETCH).
	paymentMiddleware := middleware.NewPayment(w, middleware.WithRequestPriceCalculator(func(_ *http.Request) (int, error) {
		return 0, nil
	}))

	// create root mux for swagger to avoid auth
	rootMux := http.NewServeMux()
	// Outside auth, for probes and orchestrators.
	rootMux.Handle("GET /ready", readyHandler(store))
	rootMux.Handle("GET /swagger/", httpSwagger.Handler(
		httpSwagger.URL("/swagger/doc.json"),
	))

	// Paymail profile lookup: public by design, so outside auth and payment.
	// ServeMux picks the most specific pattern regardless of registration
	// order, so these win over the catch-all below.
	mountPublicRoutes(rootMux, public, p2pHandler, storeRoutes)
	if p2pHandler != nil {
		slog.Info("paymail p2p receive enabled", "broadcaster", cfg.BroadcasterURL)
	}
	if public != nil {
		slog.Info("paymail profile lookup enabled", "domain", cfg.PaymailDomain)
		// The capability document hands PAYMAIL_HOST to clients as the base of
		// every lookup URL. A client that resolved this server through a
		// DNSSEC-signed SRV record did so to reach an authenticated origin, so
		// a plain-http host is a deployment typo everywhere but local dev.
		if !strings.HasPrefix(cfg.PaymailHost, "https://") && !isLocalHost(cfg.PaymailHost) {
			slog.Warn("PAYMAIL_HOST is not an https origin; paymail clients may refuse the capability document", "host", cfg.PaymailHost)
		}
	}

	rootMux.Handle("/", authMiddleware.HTTPHandler(
		paymentMiddleware.HTTPHandler(mux),
	))

	// Stack: CORS -> rootMux -> (public lookup | Auth -> Payment -> Routes)
	var handler http.Handler = &corsHandler{
		next: rootMux,
	}

	// Live delivery. Socket.IO authenticates each connection itself with
	// BRC-103 over the socket and answers CORS itself, so it is mounted ahead
	// of both the HTTP auth middleware and corsHandler, whose wildcard headers
	// would otherwise be sent twice.
	closeLive := func() {}
	if cfg.EnableWebsockets {
		io := livesocket.NewServer(livesocket.Options{})
		// Closed before server.Shutdown, which does not track upgraded
		// connections and would otherwise wait out open long-polls.
		busCtx, stopBus := context.WithCancel(context.Background())
		busDone := make(chan struct{})
		// Waits for the bus to stop before anything after it closes the store.
		closeLive = func() { stopBus(); <-busDone; io.Close(nil) }
		srv.AttachWebSockets(io, livesocket.NewRegistry(livesocket.Limits{
			MaxConnections:            cfg.WebSocketMaxConnections,
			MaxConnectionsPerIdentity: cfg.WebSocketMaxConnectionsPerIdentity,
			MaxRoomsPerConnection:     cfg.WebSocketMaxRoomsPerConnection,
			ControlRatePerMinute:      cfg.WebSocketControlRateLimit,
			SendRatePerMinute:         cfg.WebSocketSendRateLimit,
			MaxRecipientConnections:   cfg.WebSocketMaxRecipientConnections,
			AuthTimeout:               livesocket.DefaultAuthTimeout,
		}))
		// Pushes from other instances sharing the store; a no-op on a store
		// without a live bus. It logs which of the two it is.
		go func() { srv.RunLiveBus(busCtx); close(busDone) }()
		top := http.NewServeMux()
		top.Handle(livesocket.Path, io.ServeHandler(nil))
		top.Handle("/", handler)
		handler = top
		logger.Log("live delivery enabled", "path", livesocket.Path)
	}

	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Log("MessageBox listening", "port", cfg.Port)
		if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	// Graceful shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Log("shutting down...")
	stopSweep()
	closeLive()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		slog.Error("shutdown error", "error", err)
	}
}

// parseNetwork maps BSV_NETWORK to the wallet's network. mainnet and testnet are
// kept as aliases of the toolbox's main and test; ttn and tstn pass through. An
// unknown value is an error rather than a silent mainnet: nothing downstream
// checks that the wallet's network matches its storage server's.
func parseNetwork(s string) (defs.BSVNetwork, error) {
	switch strings.ToLower(s) {
	case "mainnet":
		return defs.NetworkMainnet, nil
	case "testnet":
		return defs.NetworkTestnet, nil
	}
	network, err := defs.ParseBSVNetworkStr(s)
	if err != nil {
		return "", fmt.Errorf("invalid BSV_NETWORK %q: want mainnet, testnet, ttn or tstn", s)
	}
	return network, nil
}

func createWallet(cfg *config.Config) (sdk.Interface, func(), error) {
	network, err := parseNetwork(cfg.BSVNetwork)
	if err != nil {
		return nil, nil, err
	}

	if cfg.WalletStorageURL != "" {
		return createWalletWithRemoteStorage(cfg, network)
	}

	return createWalletWithLocalStorage(cfg, network)
}

func createWalletWithRemoteStorage(cfg *config.Config, network defs.BSVNetwork) (sdk.Interface, func(), error) {
	logger.Log("Initializing wallet with remote storage", "url", cfg.WalletStorageURL)

	key, err := ec.PrivateKeyFromHex(cfg.ServerPrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse server private key: %w", err)
	}

	protoWallet, err := sdk.NewCompletedProtoWallet(key)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create proto wallet: %w", err)
	}

	storageClient, storageCleanup, err := storage.NewClient(cfg.WalletStorageURL, protoWallet)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create remote storage client: %w", err)
	}

	w, err := toolboxwallet.New(network, key, storageClient)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create wallet with remote storage: %w", err)
	}

	// check if storage is up and running before continuing
	if _, err := storageClient.MakeAvailable(context.Background()); err != nil {
		storageCleanup()
		return nil, nil, fmt.Errorf("failed to connect to remote storage: %w", err)
	}

	logger.Log("Wallet initialized successfully with remote storage")

	return w, storageCleanup, nil
}

func createWalletWithLocalStorage(cfg *config.Config, network defs.BSVNetwork) (sdk.Interface, func(), error) {
	logger.Log("Initializing wallet with local SQLite storage")

	svcConfig := defs.DefaultServicesConfig(network)
	walletServices := services.New(slog.Default(), svcConfig)

	// Use local SQLite storage
	dbConfig := defs.DefaultDBConfig()
	dbConfig.SQLite.ConnectionString = "wallet-storage.sqlite"

	activeStorage, err := storage.NewGORMProvider(network, walletServices,
		storage.WithDBConfig(dbConfig),
		storage.WithLogger(slog.Default()),
		storage.WithBackgroundBroadcasterContext(context.Background()),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create local storage: %w", err)
	}

	storageIdentityKey, err := wdk.IdentityKey(cfg.ServerPrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to derive storage identity key: %w", err)
	}

	_, err = activeStorage.Migrate(context.Background(), "messagebox-storage", storageIdentityKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to migrate storage: %w", err)
	}

	w, err := toolboxwallet.New(network, cfg.ServerPrivateKey, activeStorage)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create wallet: %w", err)
	}

	logger.Log("Wallet initialized successfully with local storage")

	return w, func() {
		activeStorage.Stop(context.Background())
	}, nil
}

type corsHandler struct {
	next http.Handler
}

func (h *corsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Allow-Methods", "*")
	w.Header().Set("Access-Control-Expose-Headers", "*")
	w.Header().Set("Access-Control-Allow-Private-Network", "true")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}
	h.next.ServeHTTP(w, r)
}
