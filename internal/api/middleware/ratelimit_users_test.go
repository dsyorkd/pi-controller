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
	rl.lastClean = time.Now().Add(-time.Hour)
	rl.cleanup()
	assert.Same(t, lim, rl.getLimiter("user:7"))
}
