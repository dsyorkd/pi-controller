package middleware

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// AuthorizationHeader is the header name for authorization
	AuthorizationHeader = "Authorization"
	// UserIDKey is the context key for user ID
	UserIDKey = "user_id"
	// UserRoleKey is the context key for user role
	UserRoleKey = "user_role"
	// TokenTypeKey is the context key for token type
	TokenTypeKey = "token_type"
	// TokenExpiryKey is the context key for the time the access token expires
	TokenExpiryKey = "token_expires_at"
	// UsernameKey is the context key for the signed-in account name
	UsernameKey = "username"
	// SessionIDKey holds the sign-in the request's token belongs to, empty for tokens that name none.
	SessionIDKey = "session_id"
	// SessionAliveKey is the context key for a func() bool reporting whether the session still stands
	SessionAliveKey = "session_alive"
)

// Role constants for authorization
const (
	RoleAdmin    = "admin"
	RoleOperator = "operator"
	RoleViewer   = "viewer"
)

// Token types
const (
	TokenTypeAccess  = "access"
	TokenTypeRefresh = "refresh"
	TokenTypeAPI     = "api"
)

// JWTClaims represents JWT claims structure
type JWTClaims struct {
	UserID    string `json:"user_id"`
	Role      string `json:"role"`
	TokenType string `json:"token_type"`
	// Version is the user's TokenVersion when the token was issued.
	Version int `json:"ver,omitempty"`
	// Username names the account. User IDs are local to a node, so anything
	// that must hold across a fleet looks the account up by name.
	Username string `json:"usr,omitempty"`
	// SessionID names the sign-in the token belongs to. Tokens from before sessions existed carry none.
	SessionID string `json:"sid,omitempty"`
	jwt.RegisteredClaims
}

// AuthConfig holds authentication configuration
type AuthConfig struct {
	JWTSecret          []byte        `yaml:"jwt_secret"`
	JWTSecretFromFile  string        `yaml:"jwt_secret_file"`
	AccessTokenExpiry  time.Duration `yaml:"access_token_expiry"`
	RefreshTokenExpiry time.Duration `yaml:"refresh_token_expiry"`
	APIKeyExpiry       time.Duration `yaml:"api_key_expiry"`
	EnableIPWhitelist  bool          `yaml:"enable_ip_whitelist"`
	AllowedIPs         []string      `yaml:"allowed_ips"`
	RateLimitPerMinute int           `yaml:"rate_limit_per_minute"`
	RequireHTTPS       bool          `yaml:"require_https"`
	EnableAuditLog     bool          `yaml:"enable_audit_log"`
	// TrustedProxies are the addresses or networks whose X-Forwarded-Proto
	// header is believed when RequireHTTPS is on. Anyone else can set that
	// header to anything, so it is ignored for them.
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// DefaultAuthConfig returns environment-aware default authentication configuration
func DefaultAuthConfig() *AuthConfig {
	env := os.Getenv("PI_CONTROLLER_ENVIRONMENT")
	if env == "" {
		env = os.Getenv("ENVIRONMENT")
	}

	// Use secure production defaults unless explicitly set to development
	requireHTTPS := true
	if env == "development" || env == "dev" {
		requireHTTPS = false // Allow HTTP for development ease
	}

	return &AuthConfig{
		AccessTokenExpiry:  15 * time.Minute,
		RefreshTokenExpiry: 7 * 24 * time.Hour,
		APIKeyExpiry:       90 * 24 * time.Hour,
		EnableIPWhitelist:  false,
		AllowedIPs:         []string{"127.0.0.1", "::1"},
		RateLimitPerMinute: 100,
		RequireHTTPS:       requireHTTPS,
		EnableAuditLog:     true,
	}
}

// AuthManager handles JWT authentication and authorization
type AuthManager struct {
	config *AuthConfig
	logger logger.Interface

	mu     sync.RWMutex
	secret []byte
	// verifyOnly are further keys that tokens are accepted under but never signed with, while the signing key is
	// being changed.
	verifyOnly [][]byte

	sessionCheck SessionCheck
	ready        func() bool
	proxyOnce    sync.Once
	proxyNets    []*net.IPNet
}

// SessionCheck decides whether a signed token still stands for a live session.
// It returns the user's current role, so a role change or a disabled account
// takes effect at once rather than when the token expires.
type SessionCheck func(claims *JWTClaims) (role string, ok bool)

// SetReady installs a check that says whether this node's accounts are as
// current as the fleet's. Until it returns true, sign-in and authenticated
// requests are answered with 503, so that a session that was ended elsewhere is
// not accepted by a node that has not yet heard about it.
func (am *AuthManager) SetReady(f func() bool) {
	am.mu.Lock()
	am.ready = f
	am.mu.Unlock()
}

// Ready reports whether the node may answer sign-in and session checks. With no
// check installed (no replication) it is always true.
func (am *AuthManager) Ready() bool {
	am.mu.RLock()
	f := am.ready
	am.mu.RUnlock()
	return f == nil || f()
}

// RequireReady answers 503 until the node has caught up with the fleet.
func (am *AuthManager) RequireReady() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !am.Ready() {
			c.Header("Retry-After", "5")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Service Unavailable", "message": "This node is catching up with the fleet; try again in a few seconds"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// SetSessionCheck installs the check Auth runs on every access token.
func (am *AuthManager) SetSessionCheck(f SessionCheck) {
	am.mu.Lock()
	am.sessionCheck = f
	am.mu.Unlock()
}

// CheckSession reports whether the session behind validated claims is still
// alive and returns the role the account has now. Tokens that are not user
// sessions, and managers with no check installed, pass unchanged.
func (am *AuthManager) CheckSession(claims *JWTClaims) (string, bool) {
	check := am.currentSessionCheck()
	if check == nil || claims.TokenType != TokenTypeAccess {
		return claims.Role, true
	}
	return check(claims)
}

func (am *AuthManager) currentSessionCheck() SessionCheck {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return am.sessionCheck
}

// signingSecret returns the current signing secret.
func (am *AuthManager) signingSecret() []byte {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return am.secret
}

// verifyKeys returns the signing key first, then the keys that are only accepted.
func (am *AuthManager) verifyKeys() [][]byte {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return append([][]byte{am.secret}, am.verifyOnly...)
}

// SetSecret replaces the signing secret, for example when the fleet shares one
// key. Tokens signed with the old secret stop working.
func (am *AuthManager) SetSecret(secret []byte) { am.SetKeys(secret) }

// SetKeys signs with sign from now on and accepts tokens signed with sign or with any of acceptAlso. It is how the
// signing key is changed without signing everyone out at once: the old key goes in acceptAlso until it retires.
func (am *AuthManager) SetKeys(sign []byte, acceptAlso ...[]byte) {
	more := make([][]byte, 0, len(acceptAlso))
	for _, k := range acceptAlso {
		more = append(more, append([]byte(nil), k...))
	}
	am.mu.Lock()
	am.secret = append([]byte(nil), sign...)
	am.verifyOnly = more
	am.mu.Unlock()
}

// Keys returns the signing key and the keys accepted besides it, as copies.
func (am *AuthManager) Keys() (sign []byte, acceptAlso [][]byte) {
	k := am.verifyKeys()
	for i := range k {
		k[i] = append([]byte(nil), k[i]...)
	}
	return k[0], k[1:]
}

// NewAuthManager creates a new authentication manager
func NewAuthManager(config *AuthConfig, logger logger.Interface) (*AuthManager, error) {
	if config == nil {
		config = DefaultAuthConfig()
	}

	am := &AuthManager{
		config: config,
		logger: logger.WithField("component", "auth"),
	}

	// Load JWT secret
	if err := am.loadSecret(); err != nil {
		return nil, fmt.Errorf("failed to load JWT secret: %w", err)
	}

	am.logger.Info("Authentication manager initialized successfully")
	return am, nil
}

// MinJWTSecretBytes is the shortest signing secret accepted.
const MinJWTSecretBytes = 32

// loadSecret loads the JWT secret from config or file, generates if missing
func (am *AuthManager) loadSecret() error {
	// Try to load from file first
	if am.config.JWTSecretFromFile != "" {
		data, err := os.ReadFile(am.config.JWTSecretFromFile)
		if err != nil {
			return fmt.Errorf("failed to read JWT secret file: %w", err)
		}
		if len(data) < MinJWTSecretBytes {
			return fmt.Errorf("JWT secret file %s holds %d bytes; at least %d are needed (generate one with `openssl rand -hex 32`). Changing the secret logs everyone out", am.config.JWTSecretFromFile, len(data), MinJWTSecretBytes)
		}
		am.secret = data
		am.logger.Info("JWT secret loaded from file")
		return nil
	}

	// Use provided secret
	if len(am.config.JWTSecret) > 0 {
		if len(am.config.JWTSecret) < MinJWTSecretBytes {
			return fmt.Errorf("the JWT secret (PI_CONTROLLER_JWT_SECRET) is %d bytes; at least %d are needed (generate one with `openssl rand -hex 32`). Changing the secret logs everyone out", len(am.config.JWTSecret), MinJWTSecretBytes)
		}
		am.secret = am.config.JWTSecret
		am.logger.Info("JWT secret loaded from config")
		return nil
	}

	// Generate secure random secret
	secret := make([]byte, 64)
	if _, err := rand.Read(secret); err != nil {
		return fmt.Errorf("failed to generate JWT secret: %w", err)
	}
	am.secret = secret

	am.logger.Warn("Generated new JWT secret - tokens will be invalidated on restart")
	am.logger.Info("Consider setting JWT_SECRET environment variable or jwt_secret_file config")

	return nil
}

// AccessTokenTTL returns the configured lifetime of access tokens.
func (am *AuthManager) AccessTokenTTL() time.Duration {
	return am.config.AccessTokenExpiry
}

// RefreshTokenTTL is how long a refresh token, and so a session, lasts.
func (am *AuthManager) RefreshTokenTTL() time.Duration {
	return am.config.RefreshTokenExpiry
}

// GenerateToken generates a JWT token for the given user
func (am *AuthManager) GenerateToken(userID, role, tokenType string) (string, error) {
	return am.GenerateSessionToken(userID, "", role, tokenType, 0)
}

// GenerateSessionToken is GenerateToken for a user session: the token carries
// the user's current token version so it can be revoked.
func (am *AuthManager) GenerateSessionToken(userID, username, role, tokenType string, version int) (string, error) {
	return am.GenerateSessionTokenFor(userID, username, role, tokenType, version, "", "")
}

// GenerateSessionTokenFor is GenerateSessionToken for a token that belongs to a session: it carries the session's
// ID and, for a refresh token, the identifier that rotation checks.
func (am *AuthManager) GenerateSessionTokenFor(userID, username, role, tokenType string, version int, sessionID, jti string) (string, error) {
	now := time.Now().UTC()
	var expiry time.Duration

	switch tokenType {
	case TokenTypeAccess:
		expiry = am.config.AccessTokenExpiry
	case TokenTypeRefresh:
		expiry = am.config.RefreshTokenExpiry
	case TokenTypeAPI:
		expiry = am.config.APIKeyExpiry
	default:
		return "", fmt.Errorf("invalid token type: %s", tokenType)
	}

	claims := JWTClaims{
		UserID:    userID,
		Role:      role,
		TokenType: tokenType,
		Version:   version,
		Username:  username,
		SessionID: sessionID,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        jti,
			Issuer:    "pi-controller",
			Subject:   userID,
			ExpiresAt: jwt.NewNumericDate(now.Add(expiry)),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString(am.signingSecret())
	if err != nil {
		return "", fmt.Errorf("failed to sign token: %w", err)
	}

	if am.config.EnableAuditLog {
		am.logger.WithFields(map[string]interface{}{
			"user_id":    userID,
			"role":       role,
			"token_type": tokenType,
			"expires_at": now.Add(expiry),
		}).Info("JWT token generated")
	}

	return tokenString, nil
}

// ValidateToken validates a JWT token and returns claims
func (am *AuthManager) ValidateToken(tokenString string) (*JWTClaims, error) {
	// Parse token with validation: under the signing key, then under any key that is only accepted.
	var token *jwt.Token
	var err error
	for _, key := range am.verifyKeys() {
		token, err = jwt.ParseWithClaims(tokenString, &JWTClaims{}, func(token *jwt.Token) (interface{}, error) {
			return key, nil
		}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired(), jwt.WithIssuer("pi-controller"))
		if err == nil || !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to parse token: %w", err)
	}

	claims, ok := token.Claims.(*JWTClaims)
	if !ok || !token.Valid {
		return nil, errors.New("invalid token claims")
	}

	// Additional validation
	if claims.UserID == "" {
		return nil, errors.New("missing user ID in token")
	}

	if claims.Role == "" {
		return nil, errors.New("missing role in token")
	}

	switch claims.TokenType {
	case TokenTypeAccess, TokenTypeRefresh, TokenTypeAPI:
	default:
		return nil, fmt.Errorf("invalid token type: %q", claims.TokenType)
	}

	// Validate role
	if !isValidRole(claims.Role) {
		return nil, fmt.Errorf("invalid role: %s", claims.Role)
	}

	return claims, nil
}

// Auth provides JWT authentication middleware
func (am *AuthManager) Auth() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Check HTTPS requirement
		if !am.secureTransport(c) {
			am.auditLog(c, "auth_failure", "HTTPS required", "")
			c.JSON(http.StatusUpgradeRequired, gin.H{
				"error":   "HTTPS Required",
				"message": "This API requires HTTPS",
			})
			c.Abort()
			return
		}

		// Check IP whitelist if enabled
		if am.config.EnableIPWhitelist && !am.isIPAllowed(c.ClientIP()) {
			am.auditLog(c, "auth_failure", "IP not whitelisted", "")
			c.JSON(http.StatusForbidden, gin.H{
				"error":   "Forbidden",
				"message": "IP address not allowed",
			})
			c.Abort()
			return
		}

		if !am.Ready() {
			c.Header("Retry-After", "5")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Service Unavailable", "message": "This node is catching up with the fleet; try again in a few seconds"})
			c.Abort()
			return
		}

		tokenString, failure := bearerToken(c)
		if failure != "" {
			am.auditLog(c, "auth_failure", failure, "")
			message := "Authorization header is required"
			switch failure {
			case "Invalid authorization header format":
				message = "Invalid authorization header format. Use: Bearer <token>"
			case "Empty token":
				message = "Token is required"
			}
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": message,
			})
			c.Abort()
			return
		}

		// Validate token
		claims, err := am.ValidateToken(tokenString)
		if err != nil {
			am.auditLog(c, "auth_failure", fmt.Sprintf("Token validation failed: %v", err), "")
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": "Invalid or expired token",
			})
			c.Abort()
			return
		}

		// Refresh tokens may only be exchanged at the refresh endpoint
		if claims.TokenType == TokenTypeRefresh {
			am.auditLog(c, "auth_failure", "Refresh token used as access token", claims.UserID)
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": "Invalid or expired token",
			})
			c.Abort()
			return
		}

		// A signed token only counts while the session behind it is alive. The
		// role comes from the account, not the token, so changes apply at once.
		role, alive := am.CheckSession(claims)
		if !alive {
			am.auditLog(c, "auth_failure", "Session ended", claims.UserID)
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": "Invalid or expired token",
			})
			c.Abort()
			return
		}

		// Set context values
		c.Set(UserIDKey, claims.UserID)
		c.Set(UserRoleKey, role)
		c.Set(UsernameKey, claims.Username)
		c.Set(SessionIDKey, claims.SessionID)
		// Long-lived connections (WebSockets) ask again from time to time whether the session still stands.
		c.Set(SessionAliveKey, func() bool { _, ok := am.CheckSession(claims); return ok })
		c.Set(TokenTypeKey, claims.TokenType)
		if claims.ExpiresAt != nil {
			c.Set(TokenExpiryKey, claims.ExpiresAt.Time)
		}

		am.auditLog(c, "auth_success", "Authentication successful", claims.UserID)
		c.Next()
	}
}

// secureTransport reports whether the request arrived over TLS, or whether TLS
// is not required. X-Forwarded-Proto is believed only from a trusted proxy.
func (am *AuthManager) secureTransport(c *gin.Context) bool {
	return !am.config.RequireHTTPS || am.ViaHTTPS(c)
}

// ViaHTTPS reports whether the request arrived over TLS, directly or through a trusted proxy that says so. Anyone else
// can send X-Forwarded-Proto with any value, so it is believed only from the configured proxies.
func (am *AuthManager) ViaHTTPS(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	if c.Request.Header.Get("X-Forwarded-Proto") != "https" {
		return false
	}
	host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil {
		host = c.Request.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range am.trustedProxyNets() {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (am *AuthManager) trustedProxyNets() []*net.IPNet {
	am.proxyOnce.Do(func() {
		for _, p := range am.config.TrustedProxies {
			if !strings.Contains(p, "/") {
				if ip := net.ParseIP(p); ip != nil {
					if ip.To4() != nil {
						p += "/32"
					} else {
						p += "/128"
					}
				}
			}
			if _, n, err := net.ParseCIDR(p); err == nil {
				am.proxyNets = append(am.proxyNets, n)
			}
		}
	})
	return am.proxyNets
}

// RequireSecureTransport refuses plain-HTTP requests when HTTPS is required.
// Put it in front of login and refresh, which are public but carry passwords
// and tokens.
func (am *AuthManager) RequireSecureTransport() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !am.secureTransport(c) {
			c.JSON(http.StatusUpgradeRequired, gin.H{"error": "HTTPS Required", "message": "This API requires HTTPS"})
			c.Abort()
			return
		}
		c.Next()
	}
}

// webSocketTokenProtocol is the Sec-WebSocket-Protocol value that precedes the
// access token. Browsers cannot set an Authorization header on a WebSocket, and
// putting the token in the URL would leak it into access logs, so a browser
// client offers the protocols ["bearer", "<access token>"] instead.
const webSocketTokenProtocol = "bearer"

// bearerToken extracts the access token from the request. It returns a
// non-empty failure description when no usable token is present.
func bearerToken(c *gin.Context) (token, failure string) {
	authHeader := c.GetHeader(AuthorizationHeader)
	if authHeader == "" {
		if strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
			protocols := strings.Split(c.GetHeader("Sec-WebSocket-Protocol"), ",")
			for i, p := range protocols {
				if strings.TrimSpace(p) == webSocketTokenProtocol && i+1 < len(protocols) {
					if t := strings.TrimSpace(protocols[i+1]); t != "" {
						return t, ""
					}
				}
			}
		}
		return "", "Missing authorization header"
	}
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return "", "Invalid authorization header format"
	}
	token = strings.TrimPrefix(authHeader, "Bearer ")
	if token == "" {
		return "", "Empty token"
	}
	return token, ""
}

// RequireRole creates a middleware that requires specific role
func (am *AuthManager) RequireRole(requiredRole string) gin.HandlerFunc {
	return func(c *gin.Context) {
		userRole, exists := c.Get(UserRoleKey)
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": "Authentication required",
			})
			c.Abort()
			return
		}

		role, ok := userRole.(string)
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":   "Internal Server Error",
				"message": "Invalid role format",
			})
			c.Abort()
			return
		}

		if !am.hasPermission(role, requiredRole) {
			userID := GetUserID(c)
			am.auditLog(c, "authz_failure", fmt.Sprintf("Insufficient permissions: required %s, has %s", requiredRole, role), userID)
			c.JSON(http.StatusForbidden, gin.H{
				"error":   "Forbidden",
				"message": fmt.Sprintf("Requires %s role", requiredRole),
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

// hasPermission checks if user role has permission for required role
func (am *AuthManager) hasPermission(userRole, requiredRole string) bool {
	// Admin can access everything
	if userRole == RoleAdmin {
		return true
	}

	// Operator can access operator and viewer endpoints
	if userRole == RoleOperator && (requiredRole == RoleOperator || requiredRole == RoleViewer) {
		return true
	}

	// Viewer can only access viewer endpoints
	if userRole == RoleViewer && requiredRole == RoleViewer {
		return true
	}

	return false
}

// isIPAllowed checks if IP is in whitelist
func (am *AuthManager) isIPAllowed(clientIP string) bool {
	for _, allowedIP := range am.config.AllowedIPs {
		if clientIP == allowedIP {
			return true
		}
	}
	return false
}

// auditLog logs authentication events for security monitoring
func (am *AuthManager) auditLog(c *gin.Context, eventType, message, userID string) {
	if !am.config.EnableAuditLog {
		return
	}

	entry := am.logger.WithFields(map[string]interface{}{
		"event_type": eventType,
		"message":    message,
		"user_id":    userID,
		"client_ip":  c.ClientIP(),
		"user_agent": c.GetHeader("User-Agent"),
		"method":     c.Request.Method,
		"path":       c.Request.URL.Path,
		"request_id": requestIDOf(c),
	})
	// Every authenticated request succeeds this way; keep it out of the way of
	// the events worth reading.
	if eventType == "auth_success" {
		entry.Debug("Auth event")
		return
	}
	entry.Info("Auth event")
}

// isValidRole validates user role
func isValidRole(role string) bool {
	validRoles := []string{RoleAdmin, RoleOperator, RoleViewer}
	for _, validRole := range validRoles {
		if role == validRole {
			return true
		}
	}
	return false
}

// GetUserID returns the user ID from the gin context
func GetUserID(c *gin.Context) string {
	if userID, exists := c.Get(UserIDKey); exists {
		if uid, ok := userID.(string); ok {
			return uid
		}
	}
	return ""
}

// GetUserRole returns the user role from the gin context
func GetUserRole(c *gin.Context) string {
	if role, exists := c.Get(UserRoleKey); exists {
		if r, ok := role.(string); ok {
			return r
		}
	}
	return ""
}

// GetTokenType returns the token type from the gin context
func GetTokenType(c *gin.Context) string {
	if tokenType, exists := c.Get(TokenTypeKey); exists {
		if tt, ok := tokenType.(string); ok {
			return tt
		}
	}
	return ""
}

// GenerateSecureAPIKey generates a secure API key for external integrations
func GenerateSecureAPIKey() (string, error) {
	// Generate 32 bytes of random data
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", err)
	}

	// Encode as hex with prefix
	return "pk_" + hex.EncodeToString(bytes), nil
}

// SecureCompare performs constant-time string comparison to prevent timing attacks
func SecureCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// EnsureSecretFile makes sure a JWT signing secret exists at path, creating a
// random one (mode 0600) if it does not. This keeps tokens valid across
// restarts and lets the REST and gRPC servers share one signing key. An
// existing file must be a regular file that is not accessible to group/other.
func EnsureSecretFile(path string) error {
	info, err := os.Stat(path)
	switch {
	case err == nil:
		if !info.Mode().IsRegular() {
			return fmt.Errorf("JWT secret path %s is not a regular file", path)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("JWT secret file %s has permissions %v; restrict it to the owner (chmod 600)", path, info.Mode().Perm())
		}
		return nil
	case !os.IsNotExist(err):
		return fmt.Errorf("failed to stat JWT secret file: %w", err)
	}

	secret := make([]byte, 64)
	if _, err := rand.Read(secret); err != nil {
		return fmt.Errorf("failed to generate JWT secret: %w", err)
	}

	// O_EXCL so we never clobber a secret created concurrently.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return fmt.Errorf("failed to create JWT secret file: %w", err)
	}
	defer f.Close()

	if _, err := f.WriteString(hex.EncodeToString(secret)); err != nil {
		return fmt.Errorf("failed to write JWT secret file: %w", err)
	}
	return nil
}

// requestIDOf returns the ID the RequestID middleware assigned to this request,
// falling back to the client-supplied header.
func requestIDOf(c *gin.Context) string {
	if id, ok := c.Get("request_id"); ok {
		if s, ok := id.(string); ok {
			return s
		}
	}
	return c.GetHeader("X-Request-ID")
}

// GetSessionID returns the sign-in the request's token belongs to, empty for tokens that name none.
func GetSessionID(c *gin.Context) string {
	if v, ok := c.Get(SessionIDKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// GetUsername returns the signed-in account name, empty for tokens without one.
func GetUsername(c *gin.Context) string {
	if v, ok := c.Get(UsernameKey); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}
