package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
)

func hardeningManager(t *testing.T, cfg *AuthConfig) *AuthManager {
	t.Helper()
	cfg.JWTSecret = []byte("0123456789abcdef0123456789abcdef")
	am, err := NewAuthManager(cfg, logger.Default())
	require.NoError(t, err)
	return am
}

func TestShortJWTSecretIsRefused(t *testing.T) {
	cfg := DefaultAuthConfig()
	cfg.JWTSecret = []byte("too-short")
	_, err := NewAuthManager(cfg, logger.Default())
	assert.Error(t, err)
}

func TestValidateTokenRefusesWeakTokens(t *testing.T) {
	am := hardeningManager(t, DefaultAuthConfig())
	sign := func(c JWTClaims, m jwt.SigningMethod, key interface{}) string {
		s, err := jwt.NewWithClaims(m, c).SignedString(key)
		require.NoError(t, err)
		return s
	}
	secret := []byte("0123456789abcdef0123456789abcdef")
	good := JWTClaims{UserID: "1", Role: RoleAdmin, TokenType: TokenTypeAccess, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: "pi-controller", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}}
	_, err := am.ValidateToken(sign(good, jwt.SigningMethodHS256, secret))
	assert.NoError(t, err)

	noExp := good
	noExp.ExpiresAt = nil
	_, err = am.ValidateToken(sign(noExp, jwt.SigningMethodHS256, secret))
	assert.Error(t, err, "a token that never expires is refused")

	noType := good
	noType.TokenType = ""
	_, err = am.ValidateToken(sign(noType, jwt.SigningMethodHS256, secret))
	assert.Error(t, err)

	_, err = am.ValidateToken(sign(good, jwt.SigningMethodHS512, secret))
	assert.Error(t, err, "only HS256 is accepted")

	_, err = am.ValidateToken(sign(good, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType))
	assert.Error(t, err)
}

func TestForwardedProtoIsOnlyTrustedFromProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := DefaultAuthConfig()
	cfg.RequireHTTPS = true
	cfg.TrustedProxies = []string{"10.1.2.3"}
	am := hardeningManager(t, cfg)
	r := gin.New()
	r.POST("/login", am.RequireSecureTransport(), func(c *gin.Context) { c.Status(http.StatusOK) })

	call := func(remote, proto string) int {
		req := httptest.NewRequest("POST", "/login", nil)
		req.RemoteAddr = remote + ":5555"
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	assert.Equal(t, http.StatusUpgradeRequired, call("192.0.2.9", ""))
	assert.Equal(t, http.StatusUpgradeRequired, call("192.0.2.9", "https"), "an arbitrary client cannot claim HTTPS")
	assert.Equal(t, http.StatusOK, call("10.1.2.3", "https"))
	assert.Equal(t, http.StatusUpgradeRequired, call("10.1.2.3", "http"))
}
