// Package controller is the control-plane command: REST (with WebSocket live updates) and gRPC
// servers plus database migrations.
package controller

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/credentials"

	"github.com/dsyorkd/pi-controller/internal/agentauth"
	"github.com/dsyorkd/pi-controller/internal/agentclient"
	"github.com/dsyorkd/pi-controller/internal/api"
	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/errors"
	"github.com/dsyorkd/pi-controller/internal/fleet"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	grpcserver "github.com/dsyorkd/pi-controller/internal/grpc/server"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/migrations"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/discovery"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

// SetBuildInfo records the version details shown in logs and `version`.
func SetBuildInfo(v, c, d string) { version, commit, date = v, c, d }

// Command returns the standalone pi-controller command.
func Command() *cobra.Command { return rootCmd }

// Options are the settings shared with the combined `pi` binary.
type Options struct {
	ConfigFile string
	LogLevel   string
	LogFormat  string
}

// SetOptions sets the config and logging options used by subcommands such as
// migrate, which read them without going through Run.
func SetOptions(o Options) { configFile, logLevel, logFormat = o.ConfigFile, o.LogLevel, o.LogFormat }

// Run starts the control plane with the given options and blocks until it is
// stopped.
func Run(o Options, cmd *cobra.Command, args []string) error {
	SetOptions(o)
	return runServer(cmd, args)
}

var rootCmd = &cobra.Command{
	Use:   "pi-controller",
	Short: "Pi Controller - Raspberry Pi Kubernetes cluster management tool",
	Long: `Pi Controller is a comprehensive tool for managing Raspberry Pi Kubernetes clusters
with GPIO-as-a-Service capabilities. It provides REST API and gRPC interfaces, plus live updates over WebSocket on the API port
for cluster management, node provisioning, and real-time GPIO control.`,
	RunE: runServer,
}

var (
	configFile string
	logLevel   string
	logFormat  string
)

func init() {
	rootCmd.PersistentFlags().StringVarP(&configFile, "config", "c", "", "config file path")
	rootCmd.PersistentFlags().StringVar(&logLevel, "log-level", "info", "log level (debug, info, warn, error)")
	rootCmd.PersistentFlags().StringVar(&logFormat, "log-format", "json", "log format (json, text)")

	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(NewMigrateCommand())
}

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version information",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Printf("Pi Controller %s\n", version)
		fmt.Printf("Commit: %s\n", commit)
		fmt.Printf("Built: %s\n", date)
	},
}

// NewMigrateCommand builds the `migrate` command tree.
func NewMigrateCommand() *cobra.Command {
	migrateCmd := &cobra.Command{
		Use:   "migrate",
		Short: "Database migration commands",
		Long:  `Database migration commands for managing database schema changes`,
	}
	migrateResetCmd := &cobra.Command{
		Use:   "reset",
		Short: "Reset database (DANGEROUS)",
		Long:  `Drop all tables and reapply all migrations. WARNING: This destroys all data!`,
		RunE:  runMigrateReset,
	}
	migrateResetCmd.Flags().Bool("confirm", false, "Confirm destructive reset operation")
	migrateCmd.AddCommand(
		&cobra.Command{Use: "up", Short: "Run pending migrations", Long: `Apply all pending database migrations`, RunE: runMigrateUp},
		&cobra.Command{Use: "down", Short: "Rollback the last migration", Long: `Rollback the most recently applied migration`, RunE: runMigrateDown},
		&cobra.Command{Use: "status", Short: "Show migration status", Long: `Display the status of all migrations`, RunE: runMigrateStatus},
		migrateResetCmd,
	)
	return migrateCmd
}

func runServer(cmd *cobra.Command, args []string) error {
	// Setup logger
	log, err := setupLogger()
	if err != nil {
		return errors.Wrapf(err, "failed to setup logger")
	}

	log.WithFields(map[string]interface{}{
		"version": version,
		"commit":  commit,
		"date":    date,
	}).Info("Starting Pi Controller")

	// Load configuration
	cfg, err := config.Load(configFile)
	if err != nil {
		return errors.Wrapf(err, "failed to load config")
	}

	log.WithField("config", cfg.App.DataDir).Info("Configuration loaded")

	if err := ensureServingCert(cfg, log); err != nil {
		return errors.Wrapf(err, "failed to set up TLS")
	}

	// Initialize database
	db, err := storage.New(&cfg.Database, log)
	if err != nil {
		return errors.Wrapf(err, "failed to initialize database")
	}
	defer db.Close()

	log.Info("Database initialized successfully")

	// Agent tokens, K3s tokens and kubeconfigs are kept sealed in the database. This refuses to start when sealed
	// values exist but their key is missing, rather than make a new key.
	if err := startSealing(cfg, db, log, time.Now()); err != nil {
		return errors.Wrapf(err, "failed to set up sealed secrets")
	}
	expiryCtx, stopExpiry := context.WithCancel(context.Background())
	defer stopExpiry()
	go runCopyExpiry(expiryCtx, cfg.App.DataDir, log)

	// Old GPIO readings are deleted on a schedule (gpio.retention_period).
	retention, err := cfg.GPIO.Retention()
	if err != nil {
		return err
	}
	retentionCtx, stopRetention := context.WithCancel(context.Background())
	defer stopRetention()
	services.NewGPIOService(db, log).RunRetention(retentionCtx, retention)

	// Shared fleet state, when it is on: records then go through the Raft group.
	raftNode, err := startReplication(cfg, db, log)
	if err != nil {
		log.WithError(err).Error("Fleet replication could not start, so this node is stopping rather than run with records that could drift from the fleet. Fix the problem below, or turn fleet.replication.enabled off.")
		return errors.Wrapf(err, "failed to start fleet replication")
	}
	var repl services.Replicator
	if raftNode != nil {
		defer func() { _ = raftNode.Close() }()
		repl = services.RaftReplicator{Node: raftNode}
	}

	// Authentication: one signing key shared by the REST and gRPC servers,
	// persisted so tokens survive restarts.
	var authManager *middleware.AuthManager
	if cfg.API.AuthEnabled {
		authManager, err = setupAuth(cfg, db, log, repl)
		if err != nil {
			return errors.Wrapf(err, "failed to set up authentication")
		}
	}

	if authManager != nil && raftNode != nil {
		// A node that is behind the fleet must not accept sessions that were ended elsewhere.
		authManager.SetReady(raftNode.CaughtUp)
	}

	var secretSync *sharedSecrets
	if repl != nil {
		syncCtx, stopSync := context.WithCancel(context.Background())
		defer stopSync()
		var serr error
		if secretSync, serr = startSecretSync(syncCtx, cfg, db, repl, raftNode, authManager, log); serr != nil {
			return errors.Wrapf(serr, "failed to share secrets with the fleet")
		}
	}

	// Setup graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Start servers
	var wg sync.WaitGroup
	serverErrors := make(chan error, 2)

	// Start REST API server
	var apiOpts []api.Option
	var grpcOpts []grpcserver.Option
	if authManager != nil {
		apiOpts = append(apiOpts, api.WithAuthManager(authManager))
		grpcOpts = append(grpcOpts, grpcserver.WithAuthManager(authManager))
	}

	if cfg.AgentClient.Enabled {
		timeout, perr := time.ParseDuration(cfg.AgentClient.Timeout)
		if perr != nil {
			timeout = 5 * time.Second
		}
		token, terr := agentauth.LoadToken(cfg.AgentClient.TokenFile)
		if terr != nil {
			return terr
		}
		if token == "" {
			log.Warn("No agent token configured: agents will reject GPIO calls")
		}
		pins := services.NewAgentPins(db)
		if merr := pins.MigrateKeys(); merr != nil {
			return errors.Wrap(merr, "re-key agent pins by MAC address")
		}
		if repl != nil {
			pins.SetReplicator(repl)
		}
		pins.SetNotify(logNotify(log))
		defer pins.Close()
		if merr := pins.MarkLegacyCutoff(); merr != nil {
			return errors.Wrap(merr, "record which nodes predate agent TLS")
		}
		agentOpts := []agentclient.Option{
			agentclient.WithToken(token),
			agentclient.WithPins(pins),
			agentclient.WithLegacy(pins.IsLegacy),
			agentclient.WithSharedToken(pins.UsesSharedToken),
			agentclient.WithWarn(func(format string, args ...interface{}) { log.Warn(fmt.Sprintf(format, args...)) }),
		}
		if cfg.AgentClient.CAFile != "" {
			creds, cerr := credentials.NewClientTLSFromFile(cfg.AgentClient.CAFile, "")
			if cerr != nil {
				return errors.Wrap(cerr, "load agent CA file")
			}
			agentOpts = append(agentOpts, agentclient.WithTLS(creds))
		}
		agents := agentclient.New(cfg.AgentClient.Port, timeout, agentOpts...)
		defer agents.Close()
		apiOpts = append(apiOpts, api.WithAgentGPIO(agents), api.WithK3sAgent(agents), api.WithAppAgent(agents), api.WithNetworkAgent(agents), api.WithSystemAgent(agents), api.WithUpdateAgent(agents, nil), api.WithRolloutAgent(agents, nil))
	}

	if repl != nil {
		apiOpts = append(apiOpts, api.WithReplication(repl, raftNode))
	}

	if cfg.LocalNodeEnabled() {
		stop := startLocalNodeWhenReady(context.Background(), cfg, db, log, repl)
		defer stop()
	}

	dnssdSvc := services.NewDNSSDService(db)
	caSvc := services.NewCAService(db, cfg.App.DataDir)
	var enrolRevoker func(id string) (int, error)
	caSvc.SetRootConstraints(func() (ca.Constraints, error) {
		domain := ""
		if d, derr := dnssdSvc.Get(); derr == nil {
			domain = d.Domain
		}
		return rootLimits(cfg, domain)
	})
	caSvc.SetWarn(func(msg string, err error) { log.WithError(err).Warn(msg) })
	caSvc.SetNotify(logNotify(log))
	defer caSvc.Close()
	if repl != nil {
		if err := shareCAWhenLeaderKnown(cfg, caSvc, repl, shareCAWait); err != nil {
			return errors.Wrapf(err, "failed to share the fleet CA")
		}
		raftNode.SetSigner(caSvc.SignRenewal)
		raftNode.SetForwardGuard(replicated.GuardMemberRecords(caSvc.GuardWrite))
		enrolSvc, eerr := services.NewFleetEnrolService(db, caSvc)
		if eerr != nil {
			return errors.Wrapf(eerr, "failed to set up node enrolment")
		}
		enrolSvc.SetReplicator(repl)
		enrolRevoker = enrolSvc.RevokeNode
		raftNode.SetOpHandler(enrolSvc.Handle)
		caSvc.SetRemote(raftNode.CallNode)
		apiOpts = append(apiOpts, api.WithFleetEnrol(enrolSvc))
		renewCtx, stopRenew := context.WithCancel(context.Background())
		defer stopRenew()
		certStatus := &services.CertStatus{}
		apiOpts = append(apiOpts, api.WithFleetIdentity(certStatus))
		startCertRenewal(renewCtx, cfg, raftNode, caSvc.Holders, certStatus, func(pem []byte) error { return services.PinOwnKey(db.DB(), repl, pem) }, log)
	}
	apiOpts = append(apiOpts, api.WithDNSSD(dnssdSvc), api.WithCA(caSvc), api.WithUICert(newUICert(caSvc, dnssdSvc, cfg)))
	fl, ferr := startFleet(cfg, db, log)
	if ferr != nil {
		log.WithError(ferr).Warn("Could not start fleet gossip")
		fl = nil
	} else if fl != nil {
		defer func() { _ = fl.Leave() }()
		apiOpts = append(apiOpts, api.WithFleet(fl))
	}
	if secretSync != nil && enrolRevoker != nil {
		eng := secretSync.attachRotation(rotationParts{revoke: enrolRevoker, ca: caSvc, gossip: fl})
		signing, stored := secretSync.attachKeychange(fl)
		apiOpts = append(apiOpts, api.WithSecretRotation(secretRotator{eng: eng, secretFile: cfg.Fleet.SecretFile, dataDir: cfg.App.DataDir,
			keysRunning: secretSync.anyKeychangeRunning}),
			api.WithKeyChange(keyChanger{eng: signing}), api.WithStoredKeyChange(keyChanger{eng: stored}),
			api.WithNodePins(nodePins{db: db, repl: repl, node: raftNode}),
			api.WithCompromisedMarker(compromisedMarker{s: secretSync, secretFile: cfg.Fleet.SecretFile}))
	}
	if raftNode != nil {
		caSvc.SetHolderHealth(holderHealth(raftNode, fl))
		raftNode.SetVersionSource(memberVersions(fl))
	}

	apiServer := api.New(&cfg.API, log, db, apiOpts...)
	wg.Add(1)
	go func() {
		defer wg.Done()
		log.Info("Starting REST API server")
		if err := apiServer.Start(); err != nil {
			serverErrors <- errors.Wrapf(err, "API server error")
		}
	}()

	// Start gRPC server
	grpcServer, err := grpcserver.New(&cfg.GRPC, log, db, grpcOpts...)
	if err != nil {
		return errors.Wrapf(err, "failed to create gRPC server")
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		log.Info("Starting gRPC server")
		if err := grpcServer.Start(); err != nil {
			serverErrors <- errors.Wrapf(err, "gRPC server error")
		}
	}()

	log.Info("All servers started successfully")

	// Announce on the local network so nodes can find this control plane with `pi discover`.
	if cfg.Discovery.Enabled && cfg.Discovery.Method == "mdns" {
		scheme := "http"
		if cfg.API.IsTLSEnabled() {
			scheme = "https"
		}
		instance := cfg.Discovery.ServiceName
		if instance == "" {
			instance = "pi-controller"
		}
		if adv, err := discovery.Advertise(instance, cfg.API.Port, scheme, version); err != nil {
			// Not fatal: containers and some networks have no multicast.
			log.WithError(err).Warn("Could not announce this control plane on the local network (mDNS); nodes must be given its address")
		} else {
			defer adv.Close()
			log.WithField("service", discovery.ServiceType).Info("Announcing this control plane on the local network")
		}
	}

	// Unicast DNS-SD: nodes findable through ordinary DNS (no mDNS reflector).
	if stopDNS, derr := startDNSSD(cfg, fl, dnssdSvc, version, log); derr != nil {
		log.WithError(derr).Warn("Could not start DNS-SD; nodes are still discoverable through mDNS")
	} else {
		defer stopDNS()
	}

	if raftNode != nil {
		go func() {
			<-raftNode.Halted()
			select {
			case serverErrors <- raftNode.HaltReason():
			default:
			}
		}()
	}

	// Wait for shutdown signal or server error
	var serverFailure error
	select {
	case sig := <-sigChan:
		log.WithField("signal", sig.String()).Info("Received shutdown signal")
	case err := <-serverErrors:
		log.WithError(err).Error("Server error occurred")
		serverFailure = err // reported by the exit status, so scripts and systemctl see the failure
	}

	// Graceful shutdown
	log.Info("Initiating graceful shutdown...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	// Stop servers
	go func() {
		if err := apiServer.Stop(shutdownCtx); err != nil {
			log.WithError(err).Error("Error stopping API server")
		}
	}()

	go func() {
		grpcServer.Stop()
	}()

	// Wait for all servers to stop or timeout
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		log.Info("All servers stopped gracefully")
	case <-shutdownCtx.Done():
		log.Warn("Shutdown timeout exceeded")
	}

	log.Info("Pi Controller shutdown complete")
	return serverFailure
}

func setupLogger() (*logger.Logger, error) {
	cfg := logger.Config{
		Level:  logLevel,
		Format: logFormat,
		Output: "stdout",
	}

	log, err := logger.New(cfg)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to create logger")
	}

	// Set as default logger
	logger.SetDefault(log)

	return log, nil
}

// Migration command handlers

func runMigrateUp(cmd *cobra.Command, args []string) error {
	log, db, err := setupMigrationEnvironment()
	if err != nil {
		return err
	}
	defer db.Close()

	migrator := migrations.NewMigrator(db.DB(), log)

	log.Info("Running database migrations...")
	if err := migrator.Up(); err != nil {
		return errors.Wrapf(err, "failed to run migrations")
	}

	log.Info("Migrations completed successfully")
	return nil
}

func runMigrateDown(cmd *cobra.Command, args []string) error {
	log, db, err := setupMigrationEnvironment()
	if err != nil {
		return err
	}
	defer db.Close()

	migrator := migrations.NewMigrator(db.DB(), log)

	log.Info("Rolling back last migration...")
	if err := migrator.Down(); err != nil {
		return errors.Wrapf(err, "failed to rollback migration")
	}

	log.Info("Migration rollback completed successfully")
	return nil
}

func runMigrateStatus(cmd *cobra.Command, args []string) error {
	log, db, err := setupMigrationEnvironment()
	if err != nil {
		return err
	}
	defer db.Close()

	migrator := migrations.NewMigrator(db.DB(), log)

	statuses, err := migrator.Status()
	if err != nil {
		return errors.Wrapf(err, "failed to get migration status")
	}

	if len(statuses) == 0 {
		fmt.Println("No migrations found")
		return nil
	}

	fmt.Println("Migration Status:")
	fmt.Println("=================")
	for _, status := range statuses {
		statusStr := "PENDING"
		appliedAt := ""
		if status.Applied {
			statusStr = "APPLIED"
			if status.AppliedAt != nil {
				appliedAt = fmt.Sprintf(" (applied at %s)", status.AppliedAt.Format("2006-01-02 15:04:05"))
			}
		}
		fmt.Printf("%-15s %s - %s%s\n", status.ID, statusStr, status.Description, appliedAt)
	}

	return nil
}

func runMigrateReset(cmd *cobra.Command, args []string) error {
	confirm, _ := cmd.Flags().GetBool("confirm")
	if !confirm {
		return fmt.Errorf("reset operation requires --confirm flag due to destructive nature")
	}

	log, db, err := setupMigrationEnvironment()
	if err != nil {
		return err
	}
	defer db.Close()

	migrator := migrations.NewMigrator(db.DB(), log)

	log.Warn("DANGER: Resetting database - all data will be lost!")
	if err := migrator.Reset(); err != nil {
		return errors.Wrapf(err, "failed to reset database")
	}

	log.Info("Database reset completed successfully")
	return nil
}

func setupMigrationEnvironment() (*logger.Logger, *storage.Database, error) {
	// Setup logger
	log, err := setupLogger()
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to setup logger")
	}

	// Load configuration
	cfg, err := config.Load(configFile)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to load config")
	}

	// Initialize database without auto-migration
	// We'll handle migrations explicitly through the migrator
	db, err := setupDatabaseForMigration(&cfg.Database, log)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "failed to initialize database")
	}

	return log, db, nil
}

func setupDatabaseForMigration(config *storage.Config, logger *logger.Logger) (*storage.Database, error) {
	// This is a modified version of storage.New that doesn't run auto-migrations
	if config == nil {
		config = storage.DefaultConfig()
	}

	// Initialize database without running migrations
	db, err := storage.NewWithoutMigration(config, logger)
	if err != nil {
		return nil, err
	}

	return db, nil
}

// setupAuth creates the shared auth manager with a persisted JWT secret and
// makes sure an initial admin account exists.
func setupAuth(cfg *config.Config, db *storage.Database, log *logger.Logger, repl services.Replicator) (*middleware.AuthManager, error) {
	authCfg := middleware.DefaultAuthConfig()
	authCfg.TrustedProxies = cfg.API.TrustedProxies
	if secret := os.Getenv("PI_CONTROLLER_JWT_SECRET"); secret != "" {
		authCfg.JWTSecret = []byte(secret)
	} else {
		secretPath := filepath.Join(cfg.App.DataDir, "jwt.secret")
		if err := middleware.EnsureSecretFile(secretPath); err != nil {
			return nil, err
		}
		authCfg.JWTSecretFromFile = secretPath
	}

	am, err := middleware.NewAuthManager(authCfg, log)
	if err != nil {
		return nil, err
	}

	authSvc := services.NewAuthService(db, am, log)
	if repl != nil && !cfg.Fleet.Replication.Bootstrap {
		// A joining node receives the fleet's accounts; it makes none of its own.
		return am, nil
	}
	if repl != nil {
		authSvc.SetReplicator(repl)
	}
	generated, err := authSvc.EnsureAdmin(os.Getenv("PI_CONTROLLER_ADMIN_PASSWORD"))
	if err != nil {
		return nil, err
	}
	if generated != "" {
		// Written to a 0600 file rather than the log, which may be shipped elsewhere.
		pwPath := filepath.Join(cfg.App.DataDir, "initial-admin-password")
		if err := os.WriteFile(pwPath, []byte(generated+"\n"), 0o600); err != nil {
			return nil, errors.Wrapf(err, "failed to write initial admin password")
		}
		log.WithField("path", pwPath).Warn("Created admin account; initial password written to file. Change it and delete the file.")
	}

	return am, nil
}

// newUICert builds the UI certificate service. It reuses the key of the
// configured certificate, so the key that nodes pin does not change when the
// CA certificate takes over.
// logNotify sends what a background retry reports to the log.
func logNotify(log logger.Interface) services.Notify {
	return func(level, msg string) {
		switch level {
		case "error":
			log.Error(msg)
		case "warn":
			log.Warn(msg)
		default:
			log.Info(msg)
		}
	}
}

func newUICert(caSvc *services.CAService, dns *services.DNSSDService, cfg *config.Config) *services.UICertService {
	u := services.NewUICertService(caSvc, dns, cfg.App.DataDir)
	u.SetServingKey(cfg.API.TLSKeyFile)
	return u
}

// holderHealth tells the CA whether a holder is in the Raft group and, when
// gossip is running, whether it has been heard from lately.
func holderHealth(node *replicated.Node, fl *fleet.Fleet) func(string) services.HolderHealth {
	return func(id string) services.HolderHealth {
		h := services.HolderHealth{Member: node.IsMember(id)}
		if fl != nil {
			h.SeenKnown = true
			for _, m := range fl.Members() {
				if m.Name == id && m.Online {
					h.Seen = true
				}
			}
		}
		return h
	}
}

// memberVersions tells the Raft node which replicated-log command format each
// member reported through gossip. A member that is offline, or has not reported
// one, is unknown, which holds the fleet's format back instead of stopping it.
func memberVersions(fl *fleet.Fleet) replicated.VersionSource {
	return func(id string) (int, bool) {
		if fl == nil {
			return 0, false
		}
		for _, m := range fl.Members() {
			if m.Name == id && m.Online && m.CmdVersion > 0 {
				return m.CmdVersion, true
			}
		}
		return 0, false
	}
}
