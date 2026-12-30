package api

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/handlers"
	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/metricshistory"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/internal/websocket"
	"github.com/dsyorkd/pi-controller/internal/webui"
	"github.com/sirupsen/logrus"
)

// Server represents the REST API server
type Server struct {
	config          *config.APIConfig
	logger          logger.Interface
	database        *storage.Database
	clusterService  *services.ClusterService
	nodeService     *services.NodeService
	gpioService     *services.GPIOService
	authManager     *middleware.AuthManager
	agentGPIO       services.AgentGPIO
	k3sAgent        services.K3sAgent
	k3sService      *services.K3sService
	appAgent        services.AppAgent
	appService      *services.AppService
	networkAgent    services.NetworkAgent
	networkService  *services.NetworkService
	systemAgent     services.SystemAgent
	rolloutStates   services.RolloutStates
	nodeSystem      *services.NodeSystemService
	updateAgent     services.UpdateAgent
	kubeState       services.KubeStateFactory
	updatePlanner   *services.UpdatePlanner
	rolloutAgent    services.RolloutAgent
	rolloutKube     services.KubeOpsFactory
	updates         *services.UpdateService
	stopUpdates     context.CancelFunc
	unifiService    *services.UnifiService
	proxmoxService  *services.ProxmoxService
	dnssdService    *services.DNSSDService
	caService       *services.CAService
	secretRot       handlers.SecretRotator
	keyChange       handlers.KeyChanger
	storedKeyChange handlers.KeyChanger
	nodePins        handlers.NodePins
	compromised     handlers.CompromisedMarker
	uiCert          *services.UICertService
	enrol           *services.FleetEnrolService
	certStatus      *services.CertStatus
	netObjService   *services.NetworkObjectService
	monitor         *services.ClusterMonitor
	kubeNodeFactory services.KubeNodeFactory
	agentGrace      time.Duration
	agentLifecycle  *services.AgentLifecycle
	agentWatcher    *services.AgentWatcher
	metricsHistory  *metricshistory.Store        // a day of node metrics kept in memory; nil when no agent client is set
	agentClocks     func(*services.AgentWatcher) // set only by WithAgentClocksForTests
	stopAudit       context.CancelFunc
	kubeFactory     services.KubeInspectorFactory
	explorerFactory services.KubeExplorerFactory
	explorer        *services.ClusterExplorer
	validator       *middleware.Validator
	rateLimiter     *middleware.RateLimiter
	hub             *websocket.Hub
	networkWatcher  *services.NetworkWatcher
	fleetMembers    handlers.FleetMembers
	replicator      services.Replicator
	raftNode        handlers.VoterAdmitter
	router          *gin.Engine
	server          *http.Server
}

// Option customizes a Server.
type Option func(*Server)

// WithAuthManager makes the server use a shared authentication manager (so the
// REST and gRPC servers sign and verify tokens with the same key) instead of
// creating its own.
func WithAuthManager(am *middleware.AuthManager) Option {
	return func(s *Server) { s.authManager = am }
}

// WithAgentGPIO makes GPIO reads and writes act on the node's agent instead of
// only updating the database.
func WithAgentGPIO(agent services.AgentGPIO) Option {
	return func(s *Server) { s.agentGPIO = agent }
}

// WithAppAgent lets the controller deploy apps such as Pi-hole onto nodes by
// asking their agents. Without it the app endpoints answer 501.
func WithAppAgent(agent services.AppAgent) Option {
	return func(s *Server) { s.appAgent = agent }
}

// WithRolloutStates tells the node page how to ask whether a rollout that holds a restore point is still active.
func WithRolloutStates(r services.RolloutStates) Option {
	return func(s *Server) { s.rolloutStates = r }
}

// WithUpdateAgent lets the controller build cluster update plans from what the nodes'
// agents report. Without it the plan endpoint answers 501. kube reads the nodes from
// the cluster's Kubernetes API; nil uses the real one.
func WithUpdateAgent(agent services.UpdateAgent, kube services.KubeStateFactory) Option {
	return func(s *Server) { s.updateAgent, s.kubeState = agent, kube }
}

// WithSystemAgent lets the controller read each node's disks, services,
// updates and settings from its agent. Without it the node system endpoint
// answers 501.
func WithSystemAgent(agent services.SystemAgent) Option {
	return func(s *Server) { s.systemAgent = agent }
}

// networkWatchInterval is how often the live network watcher looks, while at
// least one client is subscribed to the network topic.
const networkWatchInterval = 20 * time.Second

// WithNetworkAgent lets the controller read each node's network layout from its
// agent for the network map. Without it the map endpoint answers 501.
func WithNetworkAgent(agent services.NetworkAgent) Option {
	return func(s *Server) { s.networkAgent = agent }
}

// WithK3sAgent lets the controller bootstrap clusters and provision workers by
// running K3s through the nodes' agents. Without it, cluster and node
// provisioning only change the database.
func WithK3sAgent(agent services.K3sAgent) Option {
	return func(s *Server) { s.k3sAgent = agent }
}

// WithKubeInspector overrides how the controller connects to cluster
// Kubernetes APIs (tests use a fake).
func WithKubeInspector(f services.KubeInspectorFactory) Option {
	return func(s *Server) { s.kubeFactory = f }
}

// WithKubeExplorer overrides how the controller works inside clusters: browse,
// apply manifests and install charts (tests use a fake).
func WithKubeExplorer(f services.KubeExplorerFactory) Option {
	return func(s *Server) { s.explorerFactory = f }
}

// WithKubeNodes overrides how the controller removes nodes from Kubernetes and
// keeps their PiNode resources (tests use a fake).
func WithKubeNodes(f services.KubeNodeFactory) Option {
	return func(s *Server) { s.kubeNodeFactory = f }
}

// CheckAgents probes every node's agent now and acts on the result, as the
// background watcher does every 30 seconds (tests call it to avoid waiting).
func (s *Server) CheckAgents(ctx context.Context) {
	if s.agentWatcher != nil {
		s.agentWatcher.CheckAll(ctx)
	}
}

// WithFleet makes the fleet's gossip membership available at /fleet/members.
func WithFleet(m handlers.FleetMembers) Option {
	return func(s *Server) { s.fleetMembers = m }
}

// WithCA makes the fleet certificate authority available.
func WithCA(c *services.CAService) Option {
	return func(s *Server) { s.caService = c }
}

// WithSecretRotation makes changing the fleet secret on a running fleet available to admins.
func WithSecretRotation(r handlers.SecretRotator) Option {
	return func(s *Server) { s.secretRot = r }
}

// WithKeyChange makes changing the sign-in signing key on a running fleet available to admins.
func WithKeyChange(k handlers.KeyChanger) Option {
	return func(s *Server) { s.keyChange = k }
}

// WithStoredKeyChange makes changing the key that seals stored secrets available to admins.
func WithStoredKeyChange(k handlers.KeyChanger) Option {
	return func(s *Server) { s.storedKeyChange = k }
}

// WithNodePins makes showing and requiring the pinned keys of fleet members available to admins.
func WithNodePins(p handlers.NodePins) Option {
	return func(s *Server) { s.nodePins = p }
}

// WithCompromisedMarker records, when a node is removed as compromised, which fleet secret generation was current.
func WithCompromisedMarker(m handlers.CompromisedMarker) Option {
	return func(s *Server) { s.compromised = m }
}

// WithUICert lets this node's UI serve a certificate from the fleet CA once one is approved.
func WithUICert(u *services.UICertService) Option {
	return func(s *Server) { s.uiCert = u }
}

// WithFleetIdentity shows this node's fleet certificate status.
func WithFleetIdentity(c *services.CertStatus) Option {
	return func(s *Server) { s.certStatus = c }
}

// WithFleetEnrol lets nodes enrol with a single-use token.
func WithFleetEnrol(e *services.FleetEnrolService) Option {
	return func(s *Server) { s.enrol = e }
}

// WithReplication makes the server write shared records through the fleet's
// Raft group, and lets admins admit new voters on the leader.
func WithReplication(r services.Replicator, voters handlers.VoterAdmitter) Option {
	return func(s *Server) { s.replicator, s.raftNode = r, voters }
}

// leaderGate lets work that must happen on one node of the fleet run only on
// the Raft leader once it has applied the log it inherited. Without replication
// there is one node and it is open. With replication, if the node cannot say
// whether it leads, the gate stays closed: running everywhere is the failure
// this gate exists to prevent.
func (s *Server) leaderGate() services.LeaderGate {
	if s.replicator == nil {
		return nil
	}
	if l, ok := s.raftNode.(interface {
		IsLeader() bool
		CaughtUp() bool
	}); ok {
		return func() bool { return l.IsLeader() && l.CaughtUp() }
	}
	s.logger.Error("Replication is on, but this node cannot say whether it leads; install resume, node removal and cluster polling are off here")
	return func() bool { return false }
}

// shared points a service at the fleet's replicator, when there is one.
func (s *Server) shared(svc interface{ SetReplicator(services.Replicator) }) {
	if s.replicator != nil {
		svc.SetReplicator(s.replicator)
	}
}

// WithDNSSD makes the fleet-domain DNS-SD settings and router setup available
// at /discovery/dns-sd. The controller shares the service so it can report what
// this node is serving.
func WithDNSSD(d *services.DNSSDService) Option {
	return func(s *Server) { s.dnssdService = d }
}

// WithAgentClocksForTests replaces the clocks and the interval of the agent watcher so a test can move time. It is an
// option of the Go API only: no configuration reaches it.
func WithAgentClocksForTests(wall func() time.Time, mono func() time.Duration, interval time.Duration) Option {
	return func(s *Server) {
		s.agentClocks = func(w *services.AgentWatcher) { w.SetClocksForTests(wall, mono, interval) }
	}
}

// WithAgentGrace sets how long a node's agent may stay silent before the node
// is taken out of its cluster (default 10 minutes).
func WithAgentGrace(d time.Duration) Option {
	return func(s *Server) { s.agentGrace = d }
}

// New creates a new API server instance
func New(cfg *config.APIConfig, log logger.Interface, db *storage.Database, opts ...Option) *Server {
	// Set Gin mode based on environment
	gin.SetMode(gin.ReleaseMode) // Default to release mode for structured logging

	router := gin.New()
	router.HandleMethodNotAllowed = true
	// Forwarding headers are believed only from configured proxies; by default
	// the client address is the connection's own address, so a client cannot
	// pick the address that rate limits and logs see.
	trusted := cfg.TrustedProxies
	if trusted == nil {
		trusted = []string{}
	}
	if err := router.SetTrustedProxies(trusted); err != nil {
		log.WithError(err).Warn("Ignoring invalid api.trusted_proxies; trusting no proxy")
		_ = router.SetTrustedProxies([]string{})
	}

	// Initialize services
	clusterService := services.NewClusterService(db, log)
	nodeService := services.NewNodeService(db, log)
	gpioService := services.NewGPIOService(db, log)

	// Initialize validator for input validation
	validator := middleware.NewValidator(middleware.DefaultValidationConfig(), log)

	// Initialize rate limiter with default secure configuration
	logrusLogger := logrus.New()
	rateLimiter := middleware.NewRateLimiter(middleware.DefaultRateLimitConfig(), logrusLogger)

	hub := websocket.NewHub(log)
	clusterService.SetPublisher(hub)
	nodeService.SetPublisher(hub)
	gpioService.SetPublisher(hub)

	s := &Server{
		hub:            hub,
		config:         cfg,
		logger:         log,
		database:       db,
		clusterService: clusterService,
		nodeService:    nodeService,
		gpioService:    gpioService,
		validator:      validator,
		rateLimiter:    rateLimiter,
		router:         router,
	}

	for _, opt := range opts {
		opt(s)
	}
	s.shared(clusterService)
	s.shared(nodeService)

	if s.agentGPIO != nil {
		s.gpioService.SetAgent(s.agentGPIO)
	}

	// Initialize authentication manager if auth is enabled and none was provided
	if cfg.AuthEnabled && s.authManager == nil {
		am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
		if err != nil {
			log.WithError(err).Fatalf("Failed to initialize authentication manager")
		}
		s.authManager = am
	}

	if s.appAgent != nil {
		s.appService = services.NewAppService(db, s.appAgent)
	}
	if s.systemAgent != nil {
		s.nodeSystem = services.NewNodeSystemService(db, s.systemAgent)
		s.shared(s.nodeSystem)
		var auditCtx context.Context
		auditCtx, s.stopAudit = context.WithCancel(context.Background())
		s.nodeSystem.SetGate(s.leaderGate())
		s.nodeSystem.SetRolloutStates(s.rolloutStates)
		s.nodeSystem.ShareActions(auditCtx)
	}
	if s.updateAgent != nil {
		if s.kubeState == nil {
			s.kubeState = services.DefaultKubeStateFactory
		}
		s.updatePlanner = services.NewUpdatePlanner(db, s.updateAgent, s.kubeState)
	}
	if s.networkAgent != nil {
		s.networkService = services.NewNetworkService(db, s.networkAgent)
	}
	if u, err := services.NewUnifiService(db); err != nil {
		log.WithError(err).Error("UniFi integration unavailable")
	} else {
		s.unifiService = u
		s.shared(u)
		if s.networkService != nil {
			s.networkService.SetUnifi(u)
		}
	}
	if p, err := services.NewProxmoxService(db); err != nil {
		log.WithError(err).Error("Proxmox integration unavailable")
	} else {
		s.proxmoxService = p
		s.shared(p)
		if s.networkService != nil {
			s.networkService.SetProxmox(p)
		}
	}
	s.netObjService = services.NewNetworkObjectService(db, s.networkService)
	if s.networkService != nil {
		s.networkWatcher = services.NewNetworkWatcher(s.networkService, hub, networkWatchInterval)
		s.networkWatcher.Start()
	}
	s.shared(s.netObjService)
	if s.k3sAgent != nil {
		s.k3sService = services.NewK3sService(db, log, s.k3sAgent)
		s.shared(s.k3sService)
		s.k3sService.SetPublisher(hub)
		s.nodeService.SetK3s(s.k3sService)
		gate := s.leaderGate()
		s.k3sService.SetGate(gate)
		s.k3sService.ResumeWhenLeader()

		s.monitor = services.NewClusterMonitor(db, log, s.kubeFactory)
		s.monitor.SetGate(gate)
		s.monitor.SetPublisher(hub)
		s.monitor.Start()

		s.explorer = services.NewClusterExplorer(db, log, s.explorerFactory)
		if s.networkService != nil {
			s.networkService.SetClusters(s.explorer)
		}

		if s.kubeNodeFactory == nil {
			s.kubeNodeFactory = services.DefaultKubeNodeFactory
		}
		s.k3sService.SetKube(s.kubeNodeFactory)
		s.clusterService.SetTeardown(s.k3sService)

		s.agentLifecycle = services.NewAgentLifecycle(db, s.k3sService)
		s.shared(s.agentLifecycle)
		s.agentLifecycle.SetPublisher(hub)
		s.agentWatcher = services.NewAgentWatcher(db, log, s.k3sAgent, s.k3sService, s.kubeNodeFactory, s.agentGrace)
		s.shared(s.agentWatcher)
		s.agentWatcher.SetPublisher(hub)
		s.agentWatcher.SetGate(gate)
		if reader, ok := s.k3sAgent.(services.MetricsReader); ok {
			s.metricsHistory = metricshistory.New(time.Now())
			s.agentWatcher.SetMetricsHistory(reader, s.metricsHistory)
		}
		if s.agentClocks != nil {
			s.agentClocks(s.agentWatcher)
		}
		s.agentWatcher.Start()
	}

	s.setupUpdates()
	s.setupRoutes()
	return s
}

// publicFleetRoutes is the one fleet route that needs no login.
func (s *Server) publicFleetRoutes(v1 *gin.RouterGroup) {
	if s.enrol == nil {
		return
	}
	// The MAC over the node's CSR, made with a single-use token, is the
	// credential. The global rate limiter applies (only loopback is exempt).
	v1.POST("/fleet/enrol", handlers.NewEnrolHandler(s.enrol, s.logger).Enrol)
}

// certRevoker is what removing a node uses to revoke its certificates, or nil
// when this node has no enrolment service.
func (s *Server) certRevoker() handlers.CertRevoker {
	if s.enrol == nil {
		return nil
	}
	return s.enrol
}

// adminFleetRoutes registers the routes for a fleet that shares its state.
func (s *Server) adminFleetRoutes(v1 *gin.RouterGroup) {
	if s.raftNode == nil {
		return
	}
	voters := handlers.NewVoterHandler(s.raftNode, s.certRevoker(), s.logger)
	voters.SetCompromisedMarker(s.compromised)
	v1.POST("/fleet/voters", s.requireRole("admin"), voters.Admit)
	v1.DELETE("/fleet/voters/:id", s.requireRole("admin"), voters.Remove)
	if s.certStatus != nil {
		v1.GET("/fleet/identity", s.requireRole("viewer"), func(c *gin.Context) { c.JSON(http.StatusOK, s.certStatus.View()) })
	}
	if s.caService != nil {
		holders := handlers.NewCAHolderHandler(s.caService, s.logger)
		v1.GET("/fleet/ca/holders", s.requireRole("admin"), holders.List)
		v1.POST("/fleet/ca/holders", s.requireRole("admin"), holders.Add)
		v1.DELETE("/fleet/ca/holders/:id", s.requireRole("admin"), holders.Remove)
	}
	if s.secretRot != nil {
		rot := handlers.NewSecretRotationHandler(s.secretRot, s.logger)
		v1.GET("/fleet/secret/rotation", s.requireRole("admin"), rot.Status)
		v1.POST("/fleet/secret/rotation", s.requireRole("admin"), rot.Start)
		v1.DELETE("/fleet/secret/rotation", s.requireRole("admin"), rot.Abort)
		v1.POST("/fleet/secret/rotation/without", s.requireRole("admin"), rot.Without)
		v1.POST("/fleet/secret/export", s.requireRole("admin"), rot.Export)
	}
	if s.keyChange != nil {
		keys := handlers.NewKeyChangeHandler(s.keyChange, s.logger)
		v1.GET("/fleet/keys/signing", s.requireRole("admin"), keys.Status)
		v1.POST("/fleet/keys/signing", s.requireRole("admin"), keys.Start)
		v1.DELETE("/fleet/keys/signing", s.requireRole("admin"), keys.Abort)
		v1.POST("/fleet/keys/signing/without", s.requireRole("admin"), keys.Without)
	}
	if s.storedKeyChange != nil {
		keys := handlers.NewStoredKeyChangeHandler(s.storedKeyChange, s.logger)
		v1.GET("/fleet/keys/stored", s.requireRole("admin"), keys.Status)
		v1.POST("/fleet/keys/stored", s.requireRole("admin"), keys.Start)
		v1.DELETE("/fleet/keys/stored", s.requireRole("admin"), keys.Abort)
		v1.POST("/fleet/keys/stored/without", s.requireRole("admin"), keys.Without)
	}
	if s.nodePins != nil {
		pins := handlers.NewNodePinHandler(s.nodePins, s.logger)
		v1.GET("/fleet/pins", s.requireRole("admin"), pins.Status)
		v1.POST("/fleet/pins/require", s.requireRole("admin"), pins.Require)
	}
	if s.enrol != nil {
		v1.POST("/fleet/enrol-tokens", s.requireRole("admin"), handlers.NewEnrolHandler(s.enrol, s.logger).CreateToken)
	}
}

// setupRoutes configures all API routes and middleware
func (s *Server) setupRoutes() {
	// Global middleware
	s.router.Use(middleware.BodyLimit(middleware.MaxRequestBodyBytes))
	s.router.Use(middleware.SecureHeaders())
	s.router.Use(middleware.Logger(s.logger))
	s.router.Use(middleware.Recovery(s.logger))
	s.router.Use(middleware.RequestID())
	s.router.Use(s.validator.ValidateRequest())        // Add input validation
	s.router.Use(skipForUI(s.rateLimiter.RateLimit())) // Add rate limiting (not to UI files)

	if s.config.CORSEnabled {
		s.router.Use(middleware.CORS(s.config.CORSAllowedOrigins))
	}

	// Health check endpoints (no auth required)
	s.router.GET("/health", handlers.NewHealthHandler(s.database).Health)
	s.router.GET("/ready", handlers.NewHealthHandler(s.database).Ready)

	// The installer and node binaries are public and hold no secrets
	installHandler := handlers.NewInstallHandler(s.config.BinaryDir, s.logger)
	s.router.GET("/install.sh", installHandler.Script)
	s.router.GET("/download/:name", installHandler.Binary)

	// The bundled web UI answers everything the API does not
	s.router.NoRoute(webui.Handler(webui.Assets()))

	// API v1 routes
	v1 := s.router.Group("/api/v1")

	// Login and refresh are public; they issue the tokens everything else needs
	var authHandler *handlers.AuthHandler
	if s.authManager != nil {
		authService := services.NewAuthService(s.database, s.authManager, s.logger)
		s.shared(authService)
		authService.OnRevoked = func(username string) { s.hub.CloseUser(username) }
		authHandler = handlers.NewAuthHandler(authService, s.logger)
		authHandler.SetHTTPSCheck(s.authManager.ViaHTTPS)
		authGroup := v1.Group("/auth")
		// Passwords and refresh tokens never travel over plain HTTP when HTTPS is required
		authGroup.POST("/login", s.authManager.RequireSecureTransport(), s.authManager.RequireReady(), authHandler.Login)
		authGroup.POST("/refresh", s.authManager.RequireSecureTransport(), s.authManager.RequireReady(), authHandler.Refresh)
		authGroup.POST("/signout", authHandler.Signout)
	}

	// The CA certificate is public so a person can check its fingerprint and trust it
	caHandler := handlers.NewCAHandler(s.caService, s.uiCert, s.logger)
	v1.GET("/ca", caHandler.Info)
	v1.GET("/ca/certificate", caHandler.Certificate)
	// A page a phone or laptop opens to trust the CA. It needs no login: the device has no account yet.
	trustHandler := handlers.NewTrustHandler(s.caService, s.config.PublicURL, s.logger)
	s.router.GET("/trust", trustHandler.Page)
	s.router.GET("/trust/qr.png", trustHandler.QR)

	// Joining is public: the single-use join token is the credential
	joinService := services.NewJoinService(s.database, s.logger)
	joinService.SetPublisher(s.hub)
	s.shared(joinService)
	if s.caService != nil {
		// A stolen-key replacement of the CA root invalidates the join tokens nobody has used.
		s.caService.SetOnStolenStart(joinService.InvalidateUnusedTokens)
	}
	agentPins := services.NewAgentPins(s.database)
	s.shared(agentPins)
	joinService.SetAgentPins(agentPins)
	installOpts := handlers.InstallOptions{PublicURL: s.config.PublicURL}
	if s.config.IsTLSEnabled() {
		installOpts.TLSCertFile = s.config.TLSCertFile
		if s.uiCert != nil {
			installOpts.ServedPin = s.uiCert.ServedPin
		}
	}
	joinHandler := handlers.NewJoinHandler(joinService, installOpts, s.logger)
	v1.POST("/join", joinHandler.Join)
	// Approve-in-UI enrollment: a node asks, an admin approves, the node polls for its token.
	v1.POST("/join-requests", joinHandler.CreateRequest)
	v1.POST("/join-requests/poll", joinHandler.PollRequest)
	s.publicFleetRoutes(v1)

	// A node's agent speaks for itself with its agent token: upgrade mode, and
	// uninstalling. The agent may be about to disappear, so there is no login.
	if s.agentLifecycle != nil {
		lifecycleHandler := handlers.NewAgentLifecycleHandler(s.agentLifecycle, s.logger)
		agentAPI := v1.Group("/agent")
		agentAPI.POST("/maintenance", lifecycleHandler.AgentStartMaintenance)
		agentAPI.DELETE("/maintenance", lifecycleHandler.AgentEndMaintenance)
		agentAPI.POST("/uninstall", lifecycleHandler.AgentUninstall)
	}

	{
		// Authentication middleware for protected routes
		if s.config.AuthEnabled && s.authManager != nil {
			v1.Use(s.authManager.Auth())
		}

		// Sessions and accounts
		if authHandler != nil && s.config.AuthEnabled {
			v1.POST("/auth/logout", authHandler.Logout)
			v1.POST("/auth/logout-all", authHandler.LogoutAll)
			v1.POST("/auth/password", authHandler.ChangePassword)
			v1.GET("/users", s.requireRole("admin"), authHandler.ListUsers)
			v1.POST("/users", s.requireRole("admin"), authHandler.CreateUser)
			v1.PUT("/users/:id", s.requireRole("admin"), authHandler.UpdateUser)
			v1.DELETE("/users/:id", s.requireRole("admin"), authHandler.DeleteUser)
		}

		// Live updates: authenticated WebSocket on the API port
		v1.GET("/ws", s.requireRole("viewer"), s.hub.Handler())

		// Cluster management
		clusterHandler := handlers.NewClusterHandler(s.clusterService, s.logger)
		clusterHandler.SetK3s(s.k3sService)
		clusterHandler.SetMonitor(s.monitor)
		explorerHandler := handlers.NewClusterExplorerHandler(s.explorer, s.logger)
		var clusterCA *services.ClusterCAService
		if s.caService != nil && s.explorer != nil {
			clusterCA = services.NewClusterCAService(s.caService, s.explorer)
			if s.dnssdService != nil {
				clusterCA.FleetDomain = func() string {
					d, err := s.dnssdService.Get()
					if err != nil {
						return ""
					}
					return d.Domain
				}
				clusterCA.NodeNames = func() []string {
					nodes, _, err := s.nodeService.List(services.NodeListOptions{})
					if err != nil {
						return nil
					}
					names := make([]string, 0, len(nodes))
					for _, n := range nodes {
						names = append(names, n.Name)
					}
					return names
				}
			}
		}
		if s.caService != nil {
			s.caService.SetRetireCheck(s.clustersOnTheOldRoot(clusterCA))
		}
		clusterCAHandler := handlers.NewClusterCAHandler(clusterCA, s.clusterService, s.logger)
		clusters := v1.Group("/clusters")
		{
			// Read operations - require viewer role
			clusters.GET("", s.requireRole("viewer"), clusterHandler.List)
			clusters.GET("/:id", s.requireRole("viewer"), clusterHandler.Get)
			clusters.GET("/:id/nodes", s.requireRole("viewer"), clusterHandler.ListNodes)
			clusters.GET("/:id/status", s.requireRole("viewer"), clusterHandler.Status)
			clusters.GET("/:id/kubernetes", s.requireRole("viewer"), clusterHandler.Kubernetes)

			// Inside the cluster: browse, logs, apply, Helm
			explorerHandler.Routes(clusters, s.requireRole)
			clusters.GET("/:id/ca", s.requireRole("admin"), clusterCAHandler.Status)
			clusters.POST("/:id/ca", s.requireRole("admin"), clusterCAHandler.Enable)

			// Write operations - require operator role
			clusters.POST("", s.requireRole("operator"), clusterHandler.Create)
			clusters.PUT("/:id", s.requireRole("operator"), clusterHandler.Update)
			clusters.POST("/:id/bootstrap", s.requireRole("operator"), clusterHandler.Bootstrap)

			// Delete operations - require admin role
			clusters.DELETE("/:id", s.requireRole("admin"), clusterHandler.Delete)
		}

		// Node management
		nodeHandler := handlers.NewNodeHandler(s.nodeService, s.logger)
		appHandler := handlers.NewAppHandler(s.appService, s.logger)
		v1.GET("/network/map", s.requireRole("viewer"), handlers.NewNetworkHandler(s.networkService, s.logger).Map)
		netObjs := handlers.NewNetworkObjectHandler(s.netObjService, s.logger)
		v1.GET("/network/objects", s.requireRole("viewer"), netObjs.List)
		v1.POST("/network/objects", s.requireRole("operator"), netObjs.Create)
		v1.PUT("/network/objects/:id", s.requireRole("operator"), netObjs.Update)
		v1.DELETE("/network/objects/:id", s.requireRole("operator"), netObjs.Delete)
		v1.POST("/network/plan/commit", s.requireRole("operator"), netObjs.Commit)
		v1.POST("/network/plan/discard", s.requireRole("operator"), netObjs.Discard)
		v1.POST("/network/suggest", s.requireRole("viewer"), netObjs.Suggest)
		unifi := handlers.NewUnifiHandler(s.unifiService, s.logger)
		v1.GET("/network/integrations/unifi", s.requireRole("admin"), unifi.Status)
		v1.PUT("/network/integrations/unifi", s.requireRole("admin"), unifi.Save)
		v1.DELETE("/network/integrations/unifi", s.requireRole("admin"), unifi.Forget)
		v1.POST("/network/integrations/unifi/test", s.requireRole("admin"), unifi.Test)
		// Proxmox is read-only: it lists hosts, guests and bridges and changes nothing.
		pve := handlers.NewProxmoxHandler(s.proxmoxService, s.logger)
		v1.GET("/network/integrations/proxmox", s.requireRole("admin"), pve.Status)
		v1.PUT("/network/integrations/proxmox", s.requireRole("admin"), pve.Save)
		v1.DELETE("/network/integrations/proxmox", s.requireRole("admin"), pve.Forget)
		v1.POST("/network/integrations/proxmox/test", s.requireRole("admin"), pve.Test)
		v1.POST("/network/integrations/proxmox/certificate", s.requireRole("admin"), pve.Certificate)
		// The update plan: read-only, built by the server from what the agents and
		// Kubernetes report. It lists packages and versions, like the node system view.
		v1.POST("/updates/plan", s.requireRole("operator"), handlers.NewUpdatePlanHandler(s.updatePlanner, s.logger).Plan)
		// Rollouts change nodes: starting and steering them is for admins; reading them is for operators.
		ur := handlers.NewUpdateRolloutHandler(s.updates, s.logger)
		v1.GET("/updates/rollouts", s.requireRole("operator"), ur.List)
		v1.GET("/updates/rollouts/:id", s.requireRole("operator"), ur.Get)
		v1.POST("/updates/rollouts", s.requireRole("admin"), ur.Start)
		v1.POST("/updates/rollouts/:id/resume", s.requireRole("admin"), ur.Resume)
		v1.POST("/updates/rollouts/:id/skip", s.requireRole("admin"), ur.Skip)
		v1.POST("/updates/rollouts/:id/pause", s.requireRole("admin"), ur.Pause)
		v1.POST("/updates/rollouts/:id/abort", s.requireRole("admin"), ur.Abort)
		v1.POST("/updates/rollouts/:id/rollback", s.requireRole("admin"), ur.Rollback)
		v1.POST("/updates/rollouts/:id/release", s.requireRole("admin"), ur.Release)
		v1.GET("/updates/rollouts/:id/cluster-rollback", s.requireRole("admin"), ur.ClusterRollbackPlan)
		v1.POST("/updates/rollouts/:id/cluster-rollback", s.requireRole("admin"), ur.ClusterRollback)
		v1.POST("/updates/rollouts/:id/cluster-rollback/cancel", s.requireRole("admin"), ur.ClusterRollbackCancel)

		nodes := v1.Group("/nodes")
		// Whatever a request changes on a node, the next read of its inventory must ask the node again.
		nodes.Use(s.forgetInventoryAfterChange())
		{
			// Read operations - require viewer role
			nodes.GET("", s.requireRole("viewer"), nodeHandler.List)
			nodes.GET("/:id", s.requireRole("viewer"), nodeHandler.Get)
			nodes.GET("/:id/gpio", s.requireRole("viewer"), nodeHandler.ListGPIO)
			// What is installed and running on a node. Operators only: it lists
			// services, disks and mounts, which a read-only viewer does not need.
			sysHandler := handlers.NewNodeSystemHandler(s.nodeSystem, s.logger)
			nodes.GET("/:id/system", s.requireRole("operator"), sysHandler.Get)
			// Service logs often hold tokens and passwords: admins only.
			nodes.GET("/:id/system/services/:unit/logs", s.requireRole("admin"), sysHandler.ServiceLogs)
			nodes.GET("/:id/system/disks/health", s.requireRole("operator"), sysHandler.DiskHealth)
			nodes.GET("/:id/system/firewall", s.requireRole("admin"), sysHandler.Firewall)
			nodes.GET("/:id/system/ssh", s.requireRole("admin"), sysHandler.SSH)
			nodes.GET("/:id/system/security", s.requireRole("admin"), sysHandler.Security)
			nodes.GET("/:id/system/sensors", s.requireRole("operator"), sysHandler.Sensors)
			nodes.GET("/:id/system/sysctl", s.requireRole("admin"), sysHandler.Sysctl)
			nodes.GET("/:id/system/jobs", s.requireRole("admin"), sysHandler.Jobs)
			nodes.GET("/:id/system/logs", s.requireRole("admin"), sysHandler.Logs)
			nodes.GET("/:id/system/accounts", s.requireRole("admin"), sysHandler.Accounts)
			nodes.GET("/:id/system/hosts", s.requireRole("admin"), sysHandler.Hosts)
			nodes.GET("/:id/system/swap", s.requireRole("admin"), sysHandler.Swap)
			nodes.GET("/:id/system/network", s.requireRole("admin"), sysHandler.Network)
			nodes.GET("/:id/system/files", s.requireRole("admin"), sysHandler.Files)
			nodes.GET("/:id/system/files/content", s.requireRole("admin"), sysHandler.FileContent)
			nodes.GET("/:id/system/locale", s.requireRole("admin"), sysHandler.Locale)
			nodes.GET("/:id/system/modules", s.requireRole("admin"), sysHandler.Modules)
			nodes.GET("/:id/system/processes", s.requireRole("admin"), sysHandler.Processes)
			nodes.GET("/:id/system/certificates", s.requireRole("admin"), sysHandler.Certificates)
			nodes.GET("/:id/system/devices", s.requireRole("admin"), sysHandler.Devices)
			nodes.GET("/:id/system/access-control", s.requireRole("admin"), sysHandler.AccessControl)
			nodes.GET("/:id/system/firmware", s.requireRole("admin"), sysHandler.Firmware)
			nodes.GET("/:id/system/storage-layout", s.requireRole("admin"), sysHandler.StorageLayout)
			// Changes to a node's system run as root on it: admins only, and audited.
			nodes.GET("/:id/system/actions", s.requireRole("admin"), sysHandler.Actions)
			nodes.POST("/:id/system/services/:unit/:action", s.requireRole("admin"), sysHandler.ServiceAction)
			nodes.POST("/:id/system/packages/jobs", s.requireRole("admin"), sysHandler.StartPackageJob)
			nodes.POST("/:id/system/packages/preview", s.requireRole("admin"), sysHandler.PreviewPackageJob)
			nodes.GET("/:id/system/packages/versions", s.requireRole("admin"), sysHandler.PackageVersions)
			nodes.GET("/:id/system/packages/restore-points", s.requireRole("admin"), sysHandler.RestorePoints)
			nodes.POST("/:id/system/packages/restore-points", s.requireRole("admin"), sysHandler.SaveRestorePoint)
			nodes.POST("/:id/system/packages/restore-points/:ref/unpin", s.requireRole("admin"), sysHandler.UnpinRestorePoint)
			nodes.DELETE("/:id/system/packages/restore-points/:ref", s.requireRole("admin"), sysHandler.DeleteRestorePoint)
			nodes.POST("/:id/system/packages/restore/preview", s.requireRole("admin"), sysHandler.PreviewRestore)
			nodes.POST("/:id/system/packages/restore", s.requireRole("admin"), sysHandler.StartRestore)
			nodes.GET("/:id/system/wifi", s.requireRole("admin"), sysHandler.Wifi)
			nodes.GET("/:id/system/bootline", s.requireRole("admin"), sysHandler.BootLine)
			nodes.POST("/:id/system/bootline", s.requireRole("admin"), sysHandler.BootLineAction)
			// Build jobs: off until an admin turns them on.
			nodes.GET("/:id/ci-runner", s.requireRole("admin"), sysHandler.CIRunner)
			nodes.POST("/:id/ci-runner", s.requireRole("admin"), sysHandler.EnableCIRunner)
			nodes.DELETE("/:id/ci-runner", s.requireRole("admin"), sysHandler.DisableCIRunner)
			nodes.GET("/:id/system/piconfig", s.requireRole("admin"), sysHandler.PiConfig)
			nodes.POST("/:id/system/piconfig", s.requireRole("admin"), sysHandler.PiConfigAction)
			nodes.POST("/:id/system/power/plan", s.requireRole("admin"), sysHandler.PlanPower)
			nodes.POST("/:id/system/power", s.requireRole("admin"), sysHandler.ApplyPower)
			nodes.GET("/:id/system/power", s.requireRole("admin"), sysHandler.PowerState)
			nodes.POST("/:id/system/changes/plan", s.requireRole("admin"), sysHandler.PlanSystemChange)
			nodes.POST("/:id/system/changes", s.requireRole("admin"), sysHandler.ApplySystemChange)
			nodes.POST("/:id/system/disks/format/plan", s.requireRole("admin"), sysHandler.PlanFormat)
			nodes.POST("/:id/system/disks/format", s.requireRole("admin"), sysHandler.ApplyFormat)
			nodes.POST("/:id/system/disks/partition/plan", s.requireRole("admin"), sysHandler.PlanPartition)
			nodes.POST("/:id/system/disks/partition", s.requireRole("admin"), sysHandler.ApplyPartition)
			nodes.POST("/:id/system/disks/lvm/plan", s.requireRole("admin"), sysHandler.PlanLvm)
			nodes.POST("/:id/system/disks/lvm", s.requireRole("admin"), sysHandler.ApplyLvm)
			nodes.POST("/:id/system/disks/raid/plan", s.requireRole("admin"), sysHandler.PlanRaid)
			nodes.POST("/:id/system/disks/raid", s.requireRole("admin"), sysHandler.ApplyRaid)
			nodes.GET("/:id/system/changes/latest", s.requireRole("admin"), sysHandler.LatestSystemChange)
			nodes.POST("/:id/system/changes/:change_id/retry-rollback", s.requireRole("admin"), sysHandler.RetryRollback)
			nodes.GET("/:id/system/packages/jobs/:job", s.requireRole("admin"), sysHandler.PackageJob)
			nodes.GET("/:id/apps/:app", s.requireRole("viewer"), appHandler.Status)

			// Write operations - require operator role
			// Registering a node by hand names the address the controller will send
			// that node's credentials to, so it is an admin action.
			nodes.POST("", s.requireRole("admin"), nodeHandler.Create)
			nodes.PUT("/:id", s.requireRole("operator"), nodeHandler.Update)
			nodes.POST("/:id/provision", s.requireRole("operator"), nodeHandler.Provision)
			nodes.POST("/:id/deprovision", s.requireRole("operator"), s.requireRoleWhen(removesServer, "admin"), nodeHandler.Deprovision)
			if s.agentLifecycle != nil {
				lifecycle := handlers.NewAgentLifecycleHandler(s.agentLifecycle, s.logger)
				nodes.POST("/:id/maintenance", s.requireRole("operator"), lifecycle.StartMaintenance)
				nodes.DELETE("/:id/maintenance", s.requireRole("operator"), lifecycle.EndMaintenance)
			}
			nodes.POST("/:id/apps/:app", s.requireRole("operator"), appHandler.Deploy)
			nodes.DELETE("/:id/apps/:app", s.requireRole("operator"), appHandler.Remove)

			// Delete operations - require admin role
			nodes.DELETE("/:id", s.requireRole("admin"), nodeHandler.Delete)
		}

		// Live fleet metrics for Observe, read from the configured Netdata server
		metricsService := services.NewMetricsService(s.database)
		s.shared(metricsService)
		metricsHandler := handlers.NewMetricsHandler(metricsService, s.logger)
		v1.GET("/observe/sources", s.requireRole("viewer"), metricsHandler.Sources)
		v1.PUT("/observe/sources", s.requireRole("admin"), metricsHandler.SetSources)
		v1.GET("/observe/metrics", s.requireRole("viewer"), metricsHandler.Fleet)
		if s.metricsHistory != nil {
			mh := handlers.NewMetricsHistoryHandler(s.metricsHistory)
			v1.GET("/nodes/:id/metrics/history", s.requireRole("viewer"), mh.Node)
			v1.GET("/metrics/history", s.requireRole("viewer"), mh.Fleet)
		}

		// Certificate authority: creating it and deciding requests is admin only
		v1.POST("/ca", s.requireRole("admin"), caHandler.Init)
		v1.GET("/ca/replacement", s.requireRole("admin"), caHandler.ReplaceStatus)
		v1.POST("/ca/replacement", s.requireRole("admin"), caHandler.ReplaceStart)
		v1.DELETE("/ca/replacement", s.requireRole("admin"), caHandler.ReplaceAbort)
		v1.POST("/ca/replacement/switch", s.requireRole("admin"), caHandler.ReplaceSwitch)
		v1.POST("/ca/replacement/retire", s.requireRole("admin"), caHandler.ReplaceRetire)
		v1.POST("/ca/replacement/switch-back", s.requireRole("admin"), caHandler.ReplaceSwitchBack)
		v1.GET("/ca/ui-cert", s.requireRole("admin"), caHandler.UICertStatus)
		v1.POST("/ca/ui-cert", s.requireRole("admin"), caHandler.UICertRequest)
		v1.GET("/ca/requests", s.requireRole("admin"), caHandler.List)
		v1.POST("/ca/requests", s.requireRole("admin"), caHandler.Submit)
		v1.POST("/ca/issue", s.requireRole("admin"), caHandler.Issue)
		v1.GET("/ca/issued", s.requireRole("admin"), caHandler.Issued)
		v1.GET("/ca/requests/:id", s.requireRole("admin"), caHandler.Get)
		v1.POST("/ca/requests/:id/approve", s.requireRole("admin"), caHandler.Approve)
		v1.POST("/ca/requests/:id/deny", s.requireRole("admin"), caHandler.Deny)

		// Join tokens - admin only
		v1.POST("/join-tokens", s.requireRole("admin"), joinHandler.CreateToken)
		v1.GET("/join-requests", s.requireRole("admin"), joinHandler.ListRequests)
		v1.POST("/join-requests/:id/approve", s.requireRole("admin"), joinHandler.ApproveRequest)
		v1.POST("/join-requests/:id/deny", s.requireRole("admin"), joinHandler.DenyRequest)

		// GPIO management
		gpioHandler := handlers.NewGPIOHandler(s.gpioService, s.logger)
		gpio := v1.Group("/gpio")
		{
			// Read operations - require viewer role
			gpio.GET("", s.requireRole("viewer"), gpioHandler.List)
			gpio.GET("/:id", s.requireRole("viewer"), gpioHandler.Get)
			gpio.GET("/:id/readings", s.requireRole("viewer"), gpioHandler.GetReadings)
			gpio.POST("/:id/read", s.requireRole("viewer"), gpioHandler.Read)

			// Write operations - require operator role (GPIO control is sensitive)
			gpio.POST("", s.requireRole("operator"), gpioHandler.Create)
			gpio.PUT("/:id", s.requireRole("operator"), gpioHandler.Update)
			gpio.POST("/:id/write", s.requireRole("operator"), gpioHandler.Write)

			// Delete operations - require admin role
			gpio.DELETE("/:id", s.requireRole("admin"), gpioHandler.Delete)
		}

		// Fleet membership (gossip) - require viewer role
		dnssd := handlers.NewDNSSDHandler(s.dnssdService, s.unifiService, s.fleetMembers, s.logger)
		v1.GET("/discovery/dns-sd", s.requireRole("viewer"), dnssd.Status)
		v1.PUT("/discovery/dns-sd", s.requireRole("admin"), dnssd.Save)
		v1.POST("/discovery/dns-sd/router/unifi", s.requireRole("admin"), dnssd.ApplyUnifi)
		v1.DELETE("/discovery/dns-sd/router/unifi", s.requireRole("admin"), dnssd.RemoveUnifi)
		fleetHandler := handlers.NewFleetHandler(s.fleetMembers)
		v1.GET("/fleet/members", s.requireRole("viewer"), fleetHandler.Members)
		s.adminFleetRoutes(v1)

		// System information - require viewer role
		system := v1.Group("/system")
		{
			system.GET("/info", s.requireRole("viewer"), handlers.SystemInfo)
			system.GET("/metrics", s.requireRole("viewer"), handlers.SystemMetrics)
		}
	}
}

// skipForUI runs mw only for control plane endpoints. A page load fetches
// several static files at once, which the per-client rate limit is not meant
// for; the UI's own API calls still pass through it.
func skipForUI(mw gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if webui.IsAPIPath(c.Request.URL.Path) {
			mw(c)
			return
		}
		c.Next()
	}
}

// readHeaderTimeout is how long a client has to send its request headers. The
// read timeout covers the whole request and is 60 s so that a join that waits for
// a slow disk is not cut off; headers need nowhere near that, and without this a
// slow client could hold a connection that long before sending a single header.
const readHeaderTimeout = 15 * time.Second

// newHTTPServer builds the API's HTTP server with its timeouts.
func newHTTPServer(addr string, h http.Handler, read, write, header time.Duration) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadTimeout:       read,
		ReadHeaderTimeout: header,
		WriteTimeout:      write,
		IdleTimeout:       60 * time.Second,
	}
}

// Start starts the HTTP server
func (s *Server) Start() error {
	readTimeout, err := time.ParseDuration(s.config.ReadTimeout)
	if err != nil {
		readTimeout = 60 * time.Second
	}

	writeTimeout, err := time.ParseDuration(s.config.WriteTimeout)
	if err != nil {
		writeTimeout = 60 * time.Second
	}

	s.server = newHTTPServer(s.config.GetAddress(), s.router, readTimeout, writeTimeout, readHeaderTimeout)

	s.logger.WithField("address", s.config.GetAddress()).Info("Starting API server")

	if s.config.IsTLSEnabled() {
		return s.serveTLS()
	}

	return s.server.ListenAndServe()
}

// serveTLS serves over TLS. A browser that types http:// on the same port is
// redirected to https (see plainhttp.go); nothing else is served in plain text.
func (s *Server) serveTLS() error {
	certFile, keyFile := s.config.TLSCertFile, s.config.TLSKeyFile
	if s.uiCert != nil {
		fallback, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return err
		}
		s.server.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: s.uiCert.GetCertificate(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return &fallback, nil
			}),
		}
		certFile, keyFile = "", ""
	}
	ln, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return err
	}
	return s.server.ServeTLS(newPlainHTTPListener(ln, s.publicHostNames), certFile, keyFile)
}

// publicHostNames is the host name in api.public_url, if one is set.
func (s *Server) publicHostNames() []string {
	u, err := url.Parse(s.config.PublicURL)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	return []string{u.Hostname()}
}

// Stop gracefully stops the HTTP server
func (s *Server) Stop(ctx context.Context) error {
	s.logger.Info("Shutting down API server")
	if s.stopAudit != nil {
		s.stopAudit()
	}
	if s.stopUpdates != nil {
		s.stopUpdates()
	}
	if s.updates != nil {
		s.updates.Close()
	}
	s.rateLimiter.Stop()
	if s.networkWatcher != nil {
		s.networkWatcher.Close()
	}
	s.hub.Close()
	if s.agentWatcher != nil {
		s.agentWatcher.Close()
	}
	if s.monitor != nil {
		s.monitor.Close()
	}
	if s.k3sService != nil {
		s.k3sService.Close()
	}
	return s.server.Shutdown(ctx)
}

// Router returns the underlying Gin router for testing
func (s *Server) Router() *gin.Engine {
	return s.router
}

// removesServer says the request takes a control plane server out of its
// cluster, which is an admin action (the ordinary deprovision stays an operator's).
func removesServer(c *gin.Context) bool { return c.Query("server") == "remove" }

// requireRoleWhen requires role only for requests where cond holds.
func (s *Server) requireRoleWhen(cond func(*gin.Context) bool, role string) gin.HandlerFunc {
	mw := s.requireRole(role)
	return func(c *gin.Context) {
		if cond(c) {
			mw(c)
			return
		}
		c.Next()
	}
}

// requireRole creates a middleware that requires a specific role, only if auth is enabled
func (s *Server) requireRole(role string) gin.HandlerFunc {
	// Return a no-op middleware if auth is disabled or authManager is nil
	if !s.config.AuthEnabled || s.authManager == nil {
		return func(c *gin.Context) {
			c.Next()
		}
	}

	return s.authManager.RequireRole(role)
}

// clustersOnTheOldRoot answers what still depends on the CA root being retired: a cluster with cert-manager set up
// through this controller holds an intermediate signed by it, and moving those is not built yet. A cluster that cannot be
// reached counts too, because it cannot be shown to be free of it.
func (s *Server) clustersOnTheOldRoot(clusterCA *services.ClusterCAService) func() ([]string, error) {
	return func() ([]string, error) {
		clusters, _, err := s.clusterService.List(services.ClusterListOptions{})
		if err != nil {
			return nil, err
		}
		var using []string
		for _, cl := range clusters {
			if clusterCA == nil { // clusters exist but cannot be looked at: they cannot be shown to be free of the old root
				using = append(using, fmt.Sprintf("cluster %s (cannot be checked here)", cl.Name))
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			uses, err := clusterCA.UsesCertManager(ctx, cl.ID)
			cancel()
			switch {
			case err != nil:
				using = append(using, fmt.Sprintf("cluster %s (could not be reached: %v)", cl.Name, err))
			case uses:
				using = append(using, fmt.Sprintf("cluster %s (its certificate issuer holds an intermediate from the old root)", cl.Name))
			}
		}
		return using, nil
	}
}

// forgetInventoryAfterChange drops a node's stored system inventory after any
// request other than a read that names the node, however that request ended: a
// change that failed halfway may still have changed something.
func (s *Server) forgetInventoryAfterChange() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead || s.nodeSystem == nil {
			return
		}
		if id, err := strconv.ParseUint(c.Param("id"), 10, 32); err == nil {
			s.nodeSystem.ForgetInventory(uint(id))
		}
	}
}
