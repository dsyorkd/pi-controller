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
