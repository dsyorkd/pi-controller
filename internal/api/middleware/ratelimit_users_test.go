package middleware

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
)

func TestSignedInUsersGetALargerBudgetThanAnIP(t *testing.T) {
	l := logrus.New()
	l.SetLevel(logrus.PanicLevel)
	rl := NewRateLimiter(DefaultRateLimitConfig(), l)

	allowed := func(id string) int {
		n := 0
		lim := rl.getLimiter(id)
		for lim.Allow() {
			n++
		}
		return n
	}
	ip := allowed("ip:203.0.113.9")
	user := allowed("user:42")
	token := allowed("auth:ip:203.0.113.9")
	assert.Equal(t, 10, ip)
	assert.Equal(t, 100, user)
	assert.Equal(t, 100, token)
}

func TestBearerHeaderRaisesTheBudgetOnlyOffPublicEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := logrus.New()
	l.SetLevel(logrus.PanicLevel)
	rl := NewRateLimiter(DefaultRateLimitConfig(), l)
	id := func(path string, bearer bool) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", path, nil)
		c.Request.RemoteAddr = "203.0.113.9:1234"
		if bearer {
			c.Request.Header.Set("Authorization", "Bearer x")
		}
		return rl.getClientID(c)
	}
	assert.Equal(t, "auth:ip:203.0.113.9", id("/api/v1/nodes", true))
	assert.Equal(t, "ip:203.0.113.9", id("/api/v1/nodes", false))
	assert.Equal(t, "ip:203.0.113.9", id("/api/v1/auth/login", true))
	assert.Equal(t, "ip:203.0.113.9", id("/api/v1/join", true))
}

func TestCleanupKeepsABusyUsersLimiter(t *testing.T) {
	l := logrus.New()
	l.SetLevel(logrus.PanicLevel)
	rl := NewRateLimiter(DefaultRateLimitConfig(), l)
	lim := rl.getLimiter("user:7")
	for i := 0; i < 95; i++ {
		lim.Allow()
	}
	rl.cleanup()
	assert.Same(t, lim, rl.getLimiter("user:7"))
}

func TestRateLimitHeadersShowTheCallersOwnBudgetAndRetryTime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := logrus.New()
	l.SetLevel(logrus.PanicLevel)
	cfg := DefaultRateLimitConfig()
	cfg.BurstSize = 1
	rl := NewRateLimiter(cfg, l)
	defer rl.Stop()
	r := gin.New()
	r.Use(rl.RateLimit())
	r.GET("/x", func(c *gin.Context) { c.Status(200) })
	call := func(bearer bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/x", nil)
		req.RemoteAddr = "203.0.113.9:1"
		if bearer {
			req.Header.Set("Authorization", "Bearer x")
		}
		r.ServeHTTP(w, req)
		return w
	}
	assert.Equal(t, "60", call(false).Header().Get("X-RateLimit-Limit"))
	w := call(false)
	assert.Equal(t, 429, w.Code)
	assert.Equal(t, "1", w.Header().Get("Retry-After"))
	assert.Equal(t, "600", call(true).Header().Get("X-RateLimit-Limit"))
}

func TestCleanupDropsAnIdleLimiterOnTheFirstPassAndStopEndsTheLoop(t *testing.T) {
	l := logrus.New()
	l.SetLevel(logrus.PanicLevel)
	cfg := DefaultRateLimitConfig()
	cfg.CleanupInterval = time.Hour
	rl := NewRateLimiter(cfg, l)
	rl.getLimiter("ip:1.2.3.4")
	rl.cleanup()
	assert.Empty(t, rl.limiters)
	rl.Stop()
	rl.Stop() // a second call must not panic
}

// A page load of the web UI refreshes the session and opens the live connection. Those two get the signed-in budget
// in a bucket of their own, so a few reloads a minute are not answered with 429, while the sign-in, the join endpoints
// and the agent calls keep the small anonymous budget they always had, and the session traffic cannot use it up.
func TestSessionTrafficGetsItsOwnLargerBucketAndSignInStaysStrict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	l := logrus.New()
	l.SetLevel(logrus.PanicLevel)
	rl := NewRateLimiter(DefaultRateLimitConfig(), l)
	id := func(method, path string) string {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(method, path, nil)
		c.Request.RemoteAddr = "203.0.113.9:1234"
		return rl.getClientID(c)
	}
	for _, p := range []string{"/api/v1/auth/refresh", "/api/v1/auth/signout", "/api/v1/ws"} {
		assert.Equal(t, "session:ip:203.0.113.9", id("POST", p), p)
	}
	for _, p := range []string{"/api/v1/auth/login", "/api/v1/auth/password", "/api/v1/join", "/api/v1/join-tokens", "/api/v1/agent/x"} {
		assert.Equal(t, "ip:203.0.113.9", id("POST", p), p+" stays in the strict bucket")
	}

	allowed := func(client string) int {
		n := 0
		for lim := rl.getLimiter(client); lim.Allow(); {
			n++
		}
		return n
	}
	// Twenty page loads in a moment: a refresh and a live connection each, forty requests.
	session := rl.getLimiter("session:ip:203.0.113.9")
	for i := 0; i < 40; i++ {
		assert.True(t, session.Allow(), "request %d of a burst of page loads", i+1)
	}
	assert.Equal(t, 10, allowed("ip:203.0.113.9"), "the sign-in bucket is untouched by that traffic and no bigger than before")
	assert.Equal(t, 600, rl.budgetFor("session:ip:203.0.113.9"))
	assert.Equal(t, 60, rl.budgetFor("ip:203.0.113.9"))
}
