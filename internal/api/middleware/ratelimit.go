package middleware

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

// RateLimitConfig holds rate limiting configuration
type RateLimitConfig struct {
	RequestsPerMinute int           `yaml:"requests_per_minute"`
	BurstSize         int           `yaml:"burst_size"`
	CleanupInterval   time.Duration `yaml:"cleanup_interval"`
	EnableByUser      bool          `yaml:"enable_by_user"`
	EnableByIP        bool          `yaml:"enable_by_ip"`
	WhitelistedIPs    []string      `yaml:"whitelisted_ips"`
}

// DefaultRateLimitConfig returns secure default rate limiting configuration
func DefaultRateLimitConfig() *RateLimitConfig {
	return &RateLimitConfig{
		RequestsPerMinute: 60,
		BurstSize:         10,
		CleanupInterval:   5 * time.Minute,
		EnableByUser:      true,
		EnableByIP:        true,
		// Nobody is exempt by default: behind a reverse proxy on this host every
		// client would otherwise look like loopback and escape the limit.
		WhitelistedIPs: nil,
	}
}

// signedInMultiplier scales the rate limit for callers presenting a token.
const signedInMultiplier = 10

const signedInPrefix = "auth:"

// sessionPrefix marks the bucket for keeping a signed-in browser going: refreshing its session and opening the live
// updates connection. Every page load of the web UI does both, before the page has a token to present, so they cannot
// share the small budget of the sign-in and join endpoints, where guessing is the worry: five reloads in a minute
// would answer 429 to the refresh and the live connection. A refresh token and a session cookie are long random
// values, so a bigger budget here gives a guesser nothing, and the password sign-in, the join endpoints and the agent
// calls keep exactly the budget they had.
const sessionPrefix = "session:"

// isSessionPath is true for the requests that keep a browser's session going (see sessionPrefix).
func isSessionPath(path string) bool {
	switch path {
	case "/api/v1/auth/refresh", "/api/v1/auth/signout", "/api/v1/ws":
		return true
	}
	return false
}

func hasBearer(c *gin.Context) bool {
	return strings.HasPrefix(c.GetHeader("Authorization"), "Bearer ")
}

// isPublicAPIPath is true for endpoints that work without a login.
func isPublicAPIPath(path string) bool {
	for _, p := range []string{"/api/v1/auth/", "/api/v1/join", "/api/v1/agent/"} {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// RateLimiter manages rate limiting for clients
type RateLimiter struct {
	config   *RateLimitConfig
	logger   *logrus.Entry
	limiters map[string]*rate.Limiter
	mutex    sync.RWMutex
	stop     chan struct{}
	stopOnce sync.Once
}

// NewRateLimiter creates a new rate limiter
func NewRateLimiter(config *RateLimitConfig, logger *logrus.Logger) *RateLimiter {
	if config == nil {
		config = DefaultRateLimitConfig()
	}

	rl := &RateLimiter{
		config:   config,
		logger:   logger.WithField("component", "ratelimit"),
		limiters: make(map[string]*rate.Limiter),
		stop:     make(chan struct{}),
	}

	// Start cleanup goroutine
	go rl.cleanupRoutine()

	rl.logger.WithFields(logrus.Fields{
		"requests_per_minute": config.RequestsPerMinute,
		"burst_size":          config.BurstSize,
		"enable_by_user":      config.EnableByUser,
		"enable_by_ip":        config.EnableByIP,
	}).Info("Rate limiter initialized")

	return rl
}

// Stop ends the background cleanup. It is safe to call more than once.
func (rl *RateLimiter) Stop() {
	rl.stopOnce.Do(func() { close(rl.stop) })
}

// budgetFor is how many requests a minute this client may make.
func (rl *RateLimiter) budgetFor(clientID string) int {
	if strings.HasPrefix(clientID, "user:") || strings.HasPrefix(clientID, signedInPrefix) || strings.HasPrefix(clientID, sessionPrefix) {
		return rl.config.RequestsPerMinute * signedInMultiplier
	}
	return rl.config.RequestsPerMinute
}

// RateLimit returns a rate limiting middleware
func (rl *RateLimiter) RateLimit() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Get client identifier
		clientID := rl.getClientID(c)
		if clientID == "" {
			c.Next()
			return
		}

		// Check if IP is whitelisted
		if rl.isWhitelisted(c.ClientIP()) {
			c.Next()
			return
		}

		// Get or create limiter for client
		limiter := rl.getLimiter(clientID)

		// Check if request is allowed
		if !limiter.Allow() {
			rl.logger.WithFields(logrus.Fields{
				"client_id":  clientID,
				"client_ip":  c.ClientIP(),
				"method":     c.Request.Method,
				"path":       c.Request.URL.Path,
				"user_agent": c.GetHeader("User-Agent"),
			}).Warn("Rate limit exceeded")

			// Tell the caller when one more request will be allowed.
			retryAfter := int(math.Ceil(float64(time.Minute) / float64(rl.budgetFor(clientID)) / float64(time.Second)))
			if retryAfter < 1 {
				retryAfter = 1
			}
			c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", rl.budgetFor(clientID)))
			c.Header("X-RateLimit-Remaining", "0")
			c.Header("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(time.Duration(retryAfter)*time.Second).Unix()))
			c.Header("Retry-After", fmt.Sprintf("%d", retryAfter))

			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       "Rate Limit Exceeded",
				"message":     "Too many requests, please slow down",
				"retry_after": retryAfter,
			})
			c.Abort()
			return
		}

		// Add rate limit headers
		remaining := int(limiter.Tokens())
		c.Header("X-RateLimit-Limit", fmt.Sprintf("%d", rl.budgetFor(clientID)))
		c.Header("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
		c.Header("X-RateLimit-Reset", fmt.Sprintf("%d", time.Now().Add(time.Minute).Unix()))

		c.Next()
	}
}

// getClientID returns a client identifier for rate limiting
func (rl *RateLimiter) getClientID(c *gin.Context) string {
	// Prioritize user-based rate limiting if enabled and user is authenticated
	if rl.config.EnableByUser {
		if userID := GetUserID(c); userID != "" {
			return "user:" + userID
		}
	}

	// Fall back to IP-based rate limiting if enabled. This runs before
	// authentication, so a caller that presents a bearer token gets the
	// larger signed-in budget, except on the public endpoints (login, join,
	// agent calls) where a made-up header must not loosen the brute-force limit.
	if rl.config.EnableByIP {
		if isSessionPath(c.Request.URL.Path) {
			return sessionPrefix + "ip:" + c.ClientIP()
		}
		if hasBearer(c) && !isPublicAPIPath(c.Request.URL.Path) {
			return signedInPrefix + "ip:" + c.ClientIP()
		}
		return "ip:" + c.ClientIP()
	}

	return ""
}

// getLimiter gets or creates a rate limiter for a client
func (rl *RateLimiter) getLimiter(clientID string) *rate.Limiter {
	rl.mutex.Lock()
	defer rl.mutex.Unlock()

	// Check if limiter already exists
	if limiter, exists := rl.limiters[clientID]; exists {
		return limiter
	}

	// Create new limiter. A signed-in user is accountable and a page of the
	// UI makes a dozen calls at once and then polls, so users get ten times
	// the budget of an anonymous IP (which is what brute-force limits are for).
	perMinute, burst := rl.budgetFor(clientID), rl.config.BurstSize
	if perMinute != rl.config.RequestsPerMinute {
		burst *= signedInMultiplier
	}
	limiter := rate.NewLimiter(rate.Every(time.Minute/time.Duration(perMinute)), burst)
	rl.limiters[clientID] = limiter

	return limiter
}

// isWhitelisted checks if an IP is whitelisted
func (rl *RateLimiter) isWhitelisted(ip string) bool {
	for _, whitelistedIP := range rl.config.WhitelistedIPs {
		if ip == whitelistedIP {
			return true
		}
	}
	return false
}

// cleanupRoutine periodically cleans up old limiters
func (rl *RateLimiter) cleanupRoutine() {
	ticker := time.NewTicker(rl.config.CleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			rl.cleanup()
		case <-rl.stop:
			return
		}
	}
}

// cleanup removes inactive limiters to prevent memory leaks
func (rl *RateLimiter) cleanup() {
	rl.mutex.Lock()
	defer rl.mutex.Unlock()

	// A limiter whose bucket is full has not been used for a while, and a new
	// one starts full, so dropping it changes nothing for the caller.
	for clientID, limiter := range rl.limiters {
		if limiter.Tokens() >= float64(limiter.Burst()) {
			delete(rl.limiters, clientID)
		}
	}
	rl.logger.Debug("Rate limiter cleanup completed")
}

// GetStats returns rate limiting statistics
func (rl *RateLimiter) GetStats() map[string]interface{} {
	rl.mutex.RLock()
	defer rl.mutex.RUnlock()

	stats := map[string]interface{}{
		"active_limiters":     len(rl.limiters),
		"requests_per_minute": rl.config.RequestsPerMinute,
		"burst_size":          rl.config.BurstSize,
		"cleanup_interval":    rl.config.CleanupInterval.String(),
		"enable_by_user":      rl.config.EnableByUser,
		"enable_by_ip":        rl.config.EnableByIP,
	}

	return stats
}
