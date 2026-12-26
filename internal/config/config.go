package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"

	"github.com/dsyorkd/pi-controller/internal/storage"
)

// Config holds the entire application configuration
type Config struct {
	// Serve says whether this node serves the API and UI (true) or only runs
	// the node agent (false). It is unset unless the config file says, and
	// there is no default, so a machine never serves by accident.
	Serve *bool `yaml:"serve"`

	// Role is the older way to say the same thing: "control-plane" means
	// serve, "client" means do not. It still works and is read only when
	// Serve is not set.
	Role string `yaml:"role"`

	// Application settings
	App AppConfig `yaml:"app"`

	// Database configuration
	Database storage.Config `yaml:"database"`

	// API server configuration
	API APIConfig `yaml:"api"`

	// gRPC server configuration
	GRPC GRPCConfig `yaml:"grpc"`

	// Logging configuration
	Log LogConfig `yaml:"log"`

	// Kubernetes configuration
	Kubernetes KubernetesConfig `yaml:"kubernetes"`

	// GPIO configuration
	GPIO GPIOConfig `yaml:"gpio"`

	// Discovery configuration
	Discovery DiscoveryConfig `yaml:"discovery"`

	// gRPC client configuration (for Pi Agent)
	GRPCClient GRPCClientConfig `yaml:"grpc_client"`

	// Pi Agent gRPC server configuration
	AgentServer AgentServerConfig `yaml:"agent_server"`
	AgentClient AgentClientConfig `yaml:"agent_client"`

	// Fleet configures gossip membership between nodes.
	Fleet FleetConfig `yaml:"fleet"`

	// LocalNode makes the machine serving the API a node too: it registers
	// itself and runs the agent in-process. Nil means on for Linux (where a
	// node is a real machine) and off elsewhere (a laptop running the UI).
	LocalNode *bool `yaml:"local_node"`
}

// LocalNodeEnabled reports whether this machine should register and run as a
// node alongside serving the API.
func (c *Config) LocalNodeEnabled() bool {
	if c.LocalNode != nil {
		return *c.LocalNode
	}
	return runtime.GOOS == "linux"
}

// AppConfig contains general application settings
type AppConfig struct {
	Name        string `yaml:"name"`
	Version     string `yaml:"version"`
	Environment string `yaml:"environment"`
	DataDir     string `yaml:"data_dir"`
	Debug       bool   `yaml:"debug"`
}

// The certificate paths a production config has when nobody set any. Nothing
// installs files there, so a node that still has these paths and no files makes
// its own certificate (see the controller's serving certificate step); a node whose
// files are there (a playbook put them) keeps using them.
const (
	DefaultTLSCertFile = "/etc/pi-controller/tls/server.crt"
	DefaultTLSKeyFile  = "/etc/pi-controller/tls/server.key"
)

// UsesDefaultTLS reports whether the API's certificate paths are the defaults.
func (c *APIConfig) UsesDefaultTLS() bool {
	return c.TLSCertFile == DefaultTLSCertFile && c.TLSKeyFile == DefaultTLSKeyFile
}

// UsesDefaultTLS reports whether the gRPC server's certificate paths are the defaults.
func (c *GRPCConfig) UsesDefaultTLS() bool {
	return c.TLSCertFile == DefaultTLSCertFile && c.TLSKeyFile == DefaultTLSKeyFile
}

// APIConfig contains REST API server settings
type APIConfig struct {
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	ReadTimeout  string `yaml:"read_timeout"`
	WriteTimeout string `yaml:"write_timeout"`
	TLSCertFile  string `yaml:"tls_cert_file"`
	TLSKeyFile   string `yaml:"tls_key_file"`
	CORSEnabled  bool   `yaml:"cors_enabled"`
	AuthEnabled  bool   `yaml:"auth_enabled"`
	// CORSAllowedOrigins lists the web origins (such as https://ui.lan:5173)
	// that may call the API from a browser. The UI served by the controller
	// itself is same-origin and needs no entry. Empty means no other origin.
	CORSAllowedOrigins []string `yaml:"cors_allowed_origins"`
	// TrustedProxies lists the addresses or networks of reverse proxies in
	// front of the API. Only requests from these may set X-Forwarded-For and
	// similar headers. Empty (the default) trusts no proxy.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// PublicURL is the address nodes reach this control plane at, such as
	// https://pi-controller.lan:8080. It goes into the install command; when
	// empty, the address the admin's request used is taken.
	PublicURL string `yaml:"public_url"`
	// BinaryDir holds the pi-linux-<arch> binaries new nodes download. It
	// defaults to "binaries" under the data directory.
	BinaryDir string `yaml:"binary_dir"`
}

// GRPCConfig contains gRPC server settings
type GRPCConfig struct {
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	TLSCertFile string `yaml:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file"`
}

// LogConfig contains logging configuration
type LogConfig struct {
	Level      string `yaml:"level"`
	Format     string `yaml:"format"`
	Output     string `yaml:"output"`
	File       string `yaml:"file"`
	MaxSize    int    `yaml:"max_size"`
	MaxBackups int    `yaml:"max_backups"`
	MaxAge     int    `yaml:"max_age"`
	Compress   bool   `yaml:"compress"`
}

// KubernetesConfig contains Kubernetes client settings
type KubernetesConfig struct {
	ConfigPath     string `yaml:"config_path"`
	InCluster      bool   `yaml:"in_cluster"`
	Namespace      string `yaml:"namespace"`
	ResyncInterval string `yaml:"resync_interval"`
}

// GPIOConfig contains GPIO service settings
type GPIOConfig struct {
	Enabled          bool   `yaml:"enabled"`
	MockMode         bool   `yaml:"mock_mode"`
	SampleInterval   string `yaml:"sample_interval"`
	RetentionPeriod  string `yaml:"retention_period"`
	AllowedPins      []int  `yaml:"allowed_pins"`
	RestrictedPins   []int  `yaml:"restricted_pins"`
	DefaultDirection string `yaml:"default_direction"`
	DefaultPullMode  string `yaml:"default_pull_mode"`
}

// Retention is how long GPIO readings are kept. "0" keeps them forever.
func (g GPIOConfig) Retention() (time.Duration, error) {
	if g.RetentionPeriod == "" {
		return 24 * time.Hour, nil
	}
	if g.RetentionPeriod == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(g.RetentionPeriod)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("gpio.retention_period: %q is not a duration such as 24h or 168h (or 0 to keep readings)", g.RetentionPeriod)
	}
	return d, nil
}

// FleetConfig controls how nodes find each other with gossip.
type FleetConfig struct {
	// Enabled turns gossip membership on. Off by default until nodes can be
	// given the shared key automatically.
	Enabled bool `yaml:"enabled"`
	// Port is the gossip port (TCP and UDP).
	Port int `yaml:"port"`
	// Seeds are nodes to contact at start ("host" or "host:port").
	Seeds []string `yaml:"seeds"`
	// AdvertiseAddr is the address other nodes should use to reach this one.
	AdvertiseAddr string `yaml:"advertise_addr"`
	// SecretFile holds the shared gossip key (any text; the 32-byte key is
	// derived from it). Without it gossip is unauthenticated.
	SecretFile string `yaml:"secret_file"`
	// Replication shares settings, nodes, clusters, logins and join tokens
	// between the fleet's serving nodes through a Raft group.
	Replication ReplicationConfig `yaml:"replication"`
	// CAExtraDomains and CAExtraRanges widen what a NEW fleet root may sign, beyond
	// private addresses and local-only domains (for example "home.example.com" or
	// "203.0.113.0/24"). They are read once, when the root is made, and written into
	// it; changing them later needs a new root. The fleet's DNS domain is added
	// automatically when one is set.
	CAExtraDomains []string `yaml:"ca_extra_domains"`
	CAExtraRanges  []string `yaml:"ca_extra_ranges"`
}

// ReplicationConfig controls the shared state of the fleet. It is off by
// default; a single node runs exactly as before.
type ReplicationConfig struct {
	Enabled bool `yaml:"enabled"`
	// Port is where this node listens for Raft traffic (default 7947).
	Port int `yaml:"port"`
	// Bootstrap makes this node the first of a new fleet. Every other node
	// leaves it false and is added by the leader.
	Bootstrap bool `yaml:"bootstrap"`
	// DiscardLocal lets a node that already holds nodes, clusters or users join
	// a fleet anyway. Its database is backed up first, and the fleet's records
	// replace its own. Without it such a node refuses to join, so one fleet's
	// data is never replaced by another's by accident.
	DiscardLocal bool `yaml:"discard_local"`
	// DataDir holds the Raft log (default <data_dir>/raft).
	DataDir string `yaml:"data_dir"`
	// NodeID names this node in the group (default: the hostname).
	NodeID string `yaml:"node_id"`
	// TLSDir holds this node's fleet identity: ca.pem, node.pem and node.key
	// (default <data_dir>/raft-tls). The first node makes them; others are
	// given them by an admin (POST /api/v1/fleet/invite).
	TLSDir string `yaml:"tls_dir"`
	// JoinVia is the id of the node that will admit this one (a node that is not
	// the first). Until it has been admitted, only that node may talk to it.
	JoinVia string `yaml:"join_via"`
	// CAHolderKeys seals the fleet's root key to each holder's own key instead of
	// the fleet secret, so only chosen nodes can sign (see docs/fleet.md). Off by
	// default; every node of a fleet must set it the same way.
	CAHolderKeys bool `yaml:"ca_holder_keys"`
	// CAHolder asks to hold the root key. A holder already in the fleet then
	// grants it with `pi fleet ca holder add`. The first node always holds it.
	CAHolder bool `yaml:"ca_holder"`
}

// DiscoveryConfig contains node discovery settings
type DiscoveryConfig struct {
	Enabled     bool     `yaml:"enabled"`
	Method      string   `yaml:"method"` // mdns, scan, static
	Interface   string   `yaml:"interface"`
	Port        int      `yaml:"port"`
	Interval    string   `yaml:"interval"`
	Timeout     string   `yaml:"timeout"`
	StaticNodes []string `yaml:"static_nodes"`
	ServiceName string   `yaml:"service_name"`
	ServiceType string   `yaml:"service_type"`

	// DNSSD makes nodes discoverable through ordinary DNS (RFC 6763), so they
	// can be found across routed networks without an mDNS reflector.
	DNSSD DNSSDConfig `yaml:"dns_sd"`
}

// DNSSDConfig controls unicast DNS-SD. Two ways to use it, alone or together:
// Serve makes this node answer DNS for Domain from fleet state (point the
// router's conditional forwarding for Domain at it); Publish writes this node's
// records into a DNS server you already run, with RFC 2136 dynamic updates.
type DNSSDConfig struct {
	Domain   string `yaml:"domain"`   // e.g. "pi.lab"; nodes browse this domain
	Instance string `yaml:"instance"` // instance name, default: host name
	TTL      int    `yaml:"ttl"`      // seconds, default 300

	Serve   DNSSDServeConfig   `yaml:"serve"`
	Publish DNSSDPublishConfig `yaml:"publish"`
}

// DNSSDServeConfig runs a small authoritative DNS server for the domain.
type DNSSDServeConfig struct {
	Enabled bool   `yaml:"enabled"`
	Listen  string `yaml:"listen"` // default ":53" (needs root or CAP_NET_BIND_SERVICE)
}

// DNSSDPublishConfig sends dynamic updates to an existing DNS server.
type DNSSDPublishConfig struct {
	Server         string `yaml:"server"` // host:port, port defaults to 53
	TSIGKey        string `yaml:"tsig_key"`
	TSIGSecretFile string `yaml:"tsig_secret_file"` // file holding the base64 secret
	TSIGAlgorithm  string `yaml:"tsig_algorithm"`   // default hmac-sha256
	Interval       string `yaml:"interval"`         // refresh period, default 5m
}

// GRPCClientConfig contains gRPC client settings for Pi Agent
type GRPCClientConfig struct {
	// Server connection
	ServerAddress string `yaml:"server_address"`
	ServerPort    int    `yaml:"server_port"`

	// Connection settings
	ConnectionTimeout string `yaml:"connection_timeout"`
	RequestTimeout    string `yaml:"request_timeout"`
	MaxMessageSize    int    `yaml:"max_message_size"`

	// Retry configuration
	MaxRetries        int     `yaml:"max_retries"`
	InitialRetryDelay string  `yaml:"initial_retry_delay"`
	MaxRetryDelay     string  `yaml:"max_retry_delay"`
	RetryMultiplier   float64 `yaml:"retry_multiplier"`

	// Heartbeat settings
	HeartbeatInterval string `yaml:"heartbeat_interval"`
	HeartbeatTimeout  string `yaml:"heartbeat_timeout"`

	// Keep-alive settings
	KeepAliveTime    string `yaml:"keepalive_time"`
	KeepAliveTimeout string `yaml:"keepalive_timeout"`

	// Security
	Insecure bool   `yaml:"insecure"`
	TLSCert  string `yaml:"tls_cert"`
	TLSKey   string `yaml:"tls_key"`

	// Node information
	NodeID   string `yaml:"node_id"`
	NodeName string `yaml:"node_name"`
}

// AgentClientConfig controls how the control plane reaches node agents for
// hardware operations such as GPIO reads and writes.
type AgentClientConfig struct {
	// Enabled makes GPIO read/write go to the node's agent. When false they
	// only update the database (useful for development without hardware).
	Enabled bool `yaml:"enabled"`
	// Port is the port node agents listen on.
	Port int `yaml:"port"`
	// Timeout bounds each agent call (Go duration, e.g. "5s").
	Timeout string `yaml:"timeout"`
	// TokenFile holds the shared agent token (PI_AGENT_TOKEN overrides it).
	TokenFile string `yaml:"token_file"`
	// CAFile is a PEM CA bundle used to verify agents' TLS certificates.
	// When empty, agents are dialed without TLS.
	CAFile string `yaml:"ca_file"`
}

// AgentServerConfig contains Pi Agent gRPC server settings
type AgentServerConfig struct {
	// Server settings
	Address string `yaml:"address"`
	Port    int    `yaml:"port"`

	// Service settings
	EnableGPIO bool `yaml:"enable_gpio"`

	// Security
	TLSCertFile string `yaml:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file"`
	// AuthTokenFile holds the shared token callers must present
	// (PI_AGENT_TOKEN overrides it). Required.
	AuthTokenFile string `yaml:"auth_token_file"`
}

// Load loads configuration from YAML file with defaults
func Load(configPath string) (*Config, error) {
	// Start with defaults
	config := getDefaults()

	// Load config file if provided or found
	var configFile string
	if configPath != "" {
		configFile = configPath
	} else {
		// Search for config file in standard locations
		searchPaths := []string{
			"./pi-controller.yaml",
			"./config/pi-controller.yaml",
			"/etc/pi-controller/pi-controller.yaml",
			filepath.Join(os.Getenv("HOME"), ".pi-controller", "pi-controller.yaml"),
		}

		for _, path := range searchPaths {
			if _, err := os.Stat(path); err == nil {
				configFile = path
				break
			}
		}
	}

	// Read and parse config file if found
	if configFile != "" {
		data, err := os.ReadFile(configFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read config file %s: %w", configFile, err)
		}

		if err := yaml.Unmarshal(data, &config); err != nil {
			return nil, fmt.Errorf("failed to parse config file %s: %w", configFile, err)
		}
	}

	// Apply environment variable overrides
	applyEnvOverrides(&config)

	// Validate and set derived values
	if err := config.validate(); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}

	return &config, nil
}

// validate validates the configuration and sets derived values
func (c *Config) validate() error {
	for _, p := range c.API.TrustedProxies {
		if net.ParseIP(p) == nil {
			if _, _, err := net.ParseCIDR(p); err != nil {
				return fmt.Errorf("api.trusted_proxies: %q is not an IP address or network", p)
			}
		}
	}
	if _, err := c.GPIO.Retention(); err != nil {
		return err
	}
	// With sign-in off, every route (certificate authority, join approval, node
	// changes) answers anyone who can reach the port, so it may only be on this machine.
	if !c.API.AuthEnabled && !isLoopbackHost(c.API.Host) {
		return fmt.Errorf("api.auth_enabled is false while api.host is %q, which other machines can reach and which would let anyone approve nodes and change them. Either set api.auth_enabled: true (the default), or set api.host to 127.0.0.1 to keep authentication off", c.API.Host)
	}
	// Ensure data directory exists
	if c.App.DataDir != "" {
		if err := os.MkdirAll(c.App.DataDir, 0o700); err != nil {
			return fmt.Errorf("failed to create data directory: %w", err)
		}

		// Set database path relative to data directory if not absolute
		if !filepath.IsAbs(c.Database.Path) {
			c.Database.Path = filepath.Join(c.App.DataDir, c.Database.Path)
		}
	}

	if c.API.BinaryDir == "" && c.App.DataDir != "" {
		c.API.BinaryDir = filepath.Join(c.App.DataDir, "binaries")
	}

	// Validate log level
	if _, err := logrus.ParseLevel(c.Log.Level); err != nil {
		return fmt.Errorf("invalid log level '%s': %w", c.Log.Level, err)
	}

	// Validate port ranges
	if c.API.Port < 1 || c.API.Port > 65535 {
		return fmt.Errorf("invalid API port: %d", c.API.Port)
	}
	if c.GRPC.Port < 1 || c.GRPC.Port > 65535 {
		return fmt.Errorf("invalid gRPC port: %d", c.GRPC.Port)
	}

	return nil
}

// getDefaults returns a Config struct with default values based on environment
func getDefaults() Config {
	env := os.Getenv("PI_CONTROLLER_ENVIRONMENT")
	if env == "" {
		env = os.Getenv("ENVIRONMENT")
	}

	// Use secure production defaults unless explicitly set to development
	if env == "development" || env == "dev" {
		return getDevelopmentDefaults()
	}
	return getProductionDefaults()
}

// getDevelopmentDefaults returns development-friendly defaults (less secure, easier setup)
func getDevelopmentDefaults() Config {
	config := getProductionDefaults()

	// Disable TLS for development ease
	config.API.TLSCertFile = ""
	config.API.TLSKeyFile = ""
	config.GRPC.TLSCertFile = ""
	config.GRPC.TLSKeyFile = ""

	return config
}

// getProductionDefaults returns secure production defaults
func getProductionDefaults() Config {
	return Config{
		App: AppConfig{
			Name:        "pi-controller",
			Version:     "dev",
			Environment: "development",
			DataDir:     "./data",
			Debug:       false,
		},
		Database: storage.Config{
			Path:            "pi-controller.db",
			MaxOpenConns:    25,
			MaxIdleConns:    5,
			ConnMaxLifetime: "5m",
			LogLevel:        "warn",
		},
		API: APIConfig{
			Host:         "0.0.0.0",
			Port:         8080,
			ReadTimeout:  "30s",
			WriteTimeout: "30s",
			TLSCertFile:  DefaultTLSCertFile,
			TLSKeyFile:   DefaultTLSKeyFile,
			CORSEnabled:  true,
			AuthEnabled:  true, // Enable authentication by default for security
		},
		GRPC: GRPCConfig{
			Host:        "0.0.0.0",
			Port:        9090,
			TLSCertFile: DefaultTLSCertFile,
			TLSKeyFile:  DefaultTLSKeyFile,
		},
		Log: LogConfig{
			Level:      "info",
			Format:     "json",
			Output:     "stdout",
			MaxSize:    100,
			MaxBackups: 3,
			MaxAge:     28,
			Compress:   true,
		},
		Kubernetes: KubernetesConfig{
			InCluster:      false,
			Namespace:      "default",
			ResyncInterval: "30s",
		},
		GPIO: GPIOConfig{
			Enabled:          true,
			MockMode:         false,
			SampleInterval:   "1s",
			RetentionPeriod:  "24h",
			AllowedPins:      []int{2, 3, 4, 17, 27, 22, 10, 9, 11, 5, 6, 13, 19, 26, 18, 23, 24, 25, 8, 7, 12, 16, 20, 21}, // Safe GPIO pins
			RestrictedPins:   []int{0, 1, 14, 15},                                                                           // System critical pins (I2C, UART)
			DefaultDirection: "input",
			DefaultPullMode:  "none",
		},
		Discovery: DiscoveryConfig{
			Enabled:     true,
			Method:      "mdns",
			Port:        9091,
			Interval:    "30s",
			Timeout:     "5s",
			ServiceName: "pi-controller",
			ServiceType: "_pi-controller._tcp",
		},
		GRPCClient: GRPCClientConfig{
			ServerAddress:     "localhost",
			ServerPort:        9090,
			ConnectionTimeout: "10s",
			RequestTimeout:    "30s",
			MaxMessageSize:    4 * 1024 * 1024, // 4MB
			MaxRetries:        5,
			InitialRetryDelay: "1s",
			MaxRetryDelay:     "60s",
			RetryMultiplier:   2.0,
			HeartbeatInterval: "30s",
			HeartbeatTimeout:  "5s",
			KeepAliveTime:     "30s",
			KeepAliveTimeout:  "5s",
			Insecure:          true,
			NodeID:            "",
			NodeName:          "",
		},
		AgentClient: AgentClientConfig{
			Enabled: true,
			Port:    9091,
			Timeout: "5s",
		},
		AgentServer: AgentServerConfig{
			Address:    "0.0.0.0",
			Port:       9091,
			EnableGPIO: true,
		},
	}
}

// applyEnvOverrides applies environment variable overrides
func applyEnvOverrides(config *Config) {
	// Simple environment variable overrides for key settings
	if env := os.Getenv("PI_CONTROLLER_API_PORT"); env != "" {
		if port := parseIntEnv(env); port > 0 {
			config.API.Port = port
		}
	}
	if env := os.Getenv("PI_CONTROLLER_API_HOST"); env != "" {
		config.API.Host = env
	}
	if env := os.Getenv("PI_CONTROLLER_LOG_LEVEL"); env != "" {
		config.Log.Level = env
	}
	if env := os.Getenv("PI_CONTROLLER_DEBUG"); env == "true" {
		config.App.Debug = true
	}
	if env := os.Getenv("PI_CONTROLLER_PUBLIC_URL"); env != "" {
		config.API.PublicURL = env
	}
	if env := os.Getenv("PI_CONTROLLER_DATA_DIR"); env != "" {
		config.App.DataDir = env
	}
}

// parseIntEnv safely parses an integer from environment variable
func parseIntEnv(env string) int {
	var i int
	if _, err := fmt.Sscanf(env, "%d", &i); err == nil {
		return i
	}
	return 0
}

// GetAddress returns the formatted address for a service
func (c *APIConfig) GetAddress() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// GetAddress returns the formatted address for gRPC service
func (c *GRPCConfig) GetAddress() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// IsTLSEnabled returns true if TLS is configured for API
func (c *APIConfig) IsTLSEnabled() bool {
	return c.TLSCertFile != "" && c.TLSKeyFile != ""
}

// IsTLSEnabled returns true if TLS is configured for gRPC
func (c *GRPCConfig) IsTLSEnabled() bool {
	return c.TLSCertFile != "" && c.TLSKeyFile != ""
}

// Roles the combined `pi` binary can run as. They are the older spelling of
// the serve setting.
const (
	RoleControlPlane = "control-plane"
	RoleClient       = "client"
)

// ValidRole reports whether role names a role the binary can run as.
func ValidRole(role string) bool {
	return role == RoleControlPlane || role == RoleClient
}

// isLoopbackHost reports whether a listen host only accepts connections from
// this machine. An empty host or an unspecified address (0.0.0.0, ::) listens on
// every interface.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
