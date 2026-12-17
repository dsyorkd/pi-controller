package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/handlers"
	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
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
	monitor         *services.ClusterMonitor
	kubeFactory     services.KubeInspectorFactory
	explorerFactory services.KubeExplorerFactory
	explorer        *services.ClusterExplorer
	validator       *middleware.Validator
	rateLimiter     *middleware.RateLimiter
	hub             *websocket.Hub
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

// New creates a new API server instance
func New(cfg *config.APIConfig, log logger.Interface, db *storage.Database, opts ...Option) *Server {
	// Set Gin mode based on environment
	gin.SetMode(gin.ReleaseMode) // Default to release mode for structured logging

	router := gin.New()
	router.HandleMethodNotAllowed = true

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
	if s.k3sAgent != nil {
		s.k3sService = services.NewK3sService(db, log, s.k3sAgent)
		s.k3sService.SetPublisher(hub)
		s.nodeService.SetK3s(s.k3sService)
		s.k3sService.Resume()

		s.monitor = services.NewClusterMonitor(db, log, s.kubeFactory)
		s.monitor.SetPublisher(hub)
		s.monitor.Start()

		s.explorer = services.NewClusterExplorer(db, log, s.explorerFactory)
	}

	s.setupRoutes()
	return s
}

// setupRoutes configures all API routes and middleware
func (s *Server) setupRoutes() {
	// Global middleware
	s.router.Use(middleware.Logger(s.logger))
	s.router.Use(middleware.Recovery(s.logger))
	s.router.Use(middleware.RequestID())
	s.router.Use(s.validator.ValidateRequest())        // Add input validation
	s.router.Use(skipForUI(s.rateLimiter.RateLimit())) // Add rate limiting (not to UI files)

	if s.config.CORSEnabled {
		s.router.Use(middleware.CORS())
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
	if s.authManager != nil {
		authHandler := handlers.NewAuthHandler(services.NewAuthService(s.database, s.authManager, s.logger), s.logger)
		authGroup := v1.Group("/auth")
		authGroup.POST("/login", authHandler.Login)
		authGroup.POST("/refresh", authHandler.Refresh)
	}

	// Joining is public: the single-use join token is the credential
	joinService := services.NewJoinService(s.database, s.logger)
	joinService.SetPublisher(s.hub)
	installOpts := handlers.InstallOptions{PublicURL: s.config.PublicURL}
	if s.config.IsTLSEnabled() {
		installOpts.TLSCertFile = s.config.TLSCertFile
	}
	joinHandler := handlers.NewJoinHandler(joinService, installOpts, s.logger)
	v1.POST("/join", joinHandler.Join)
	// Approve-in-UI enrollment: a node asks, an admin approves, the node polls for its token.
	v1.POST("/join-requests", joinHandler.CreateRequest)
	v1.POST("/join-requests/poll", joinHandler.PollRequest)

	{
		// Authentication middleware for protected routes
		if s.config.AuthEnabled && s.authManager != nil {
			v1.Use(s.authManager.Auth())
		}

		// Live updates: authenticated WebSocket on the API port
		v1.GET("/ws", s.requireRole("viewer"), s.hub.Handler())

		// Cluster management
		clusterHandler := handlers.NewClusterHandler(s.clusterService, s.logger)
		clusterHandler.SetK3s(s.k3sService)
		clusterHandler.SetMonitor(s.monitor)
		explorerHandler := handlers.NewClusterExplorerHandler(s.explorer, s.logger)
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
		nodes := v1.Group("/nodes")
		{
			// Read operations - require viewer role
			nodes.GET("", s.requireRole("viewer"), nodeHandler.List)
			nodes.GET("/:id", s.requireRole("viewer"), nodeHandler.Get)
			nodes.GET("/:id/gpio", s.requireRole("viewer"), nodeHandler.ListGPIO)
			nodes.GET("/:id/apps/:app", s.requireRole("viewer"), appHandler.Status)

			// Write operations - require operator role
			nodes.POST("", s.requireRole("operator"), nodeHandler.Create)
			nodes.PUT("/:id", s.requireRole("operator"), nodeHandler.Update)
			nodes.POST("/:id/provision", s.requireRole("operator"), nodeHandler.Provision)
			nodes.POST("/:id/deprovision", s.requireRole("operator"), nodeHandler.Deprovision)
			nodes.POST("/:id/apps/:app", s.requireRole("operator"), appHandler.Deploy)
			nodes.DELETE("/:id/apps/:app", s.requireRole("operator"), appHandler.Remove)

			// Delete operations - require admin role
			nodes.DELETE("/:id", s.requireRole("admin"), nodeHandler.Delete)
		}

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

// Start starts the HTTP server
func (s *Server) Start() error {
	readTimeout, err := time.ParseDuration(s.config.ReadTimeout)
	if err != nil {
		readTimeout = 30 * time.Second
	}

	writeTimeout, err := time.ParseDuration(s.config.WriteTimeout)
	if err != nil {
		writeTimeout = 30 * time.Second
	}

	s.server = &http.Server{
		Addr:         s.config.GetAddress(),
		Handler:      s.router,
		ReadTimeout:  readTimeout,
		WriteTimeout: writeTimeout,
		IdleTimeout:  60 * time.Second,
	}

	s.logger.WithField("address", s.config.GetAddress()).Info("Starting API server")

	if s.config.IsTLSEnabled() {
		return s.server.ListenAndServeTLS(s.config.TLSCertFile, s.config.TLSKeyFile)
	}

	return s.server.ListenAndServe()
}

// Stop gracefully stops the HTTP server
func (s *Server) Stop(ctx context.Context) error {
	s.logger.Info("Shutting down API server")
	s.hub.Close()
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
