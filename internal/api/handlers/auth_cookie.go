package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
)

// RefreshCookie is the name of the cookie that holds the web page's refresh token.
const RefreshCookie = "pi_refresh"

// refreshCookiePath keeps the cookie off every request except the sign-in calls that need it.
const refreshCookiePath = "/api/v1/auth"

// WebClientHeader is sent by this controller's own page. A page on another site cannot add it without the browser
// first asking this controller's permission, so a request that has it was written by this controller's page.
const WebClientHeader = "X-Client-Type"

func isWebClient(c *gin.Context) bool { return c.GetHeader(WebClientHeader) == "web" }

// fromOwnOrigin accepts a request whose Origin is this controller's own address. Browsers send Origin on every
// POST; a request without one did not come from a page, so it is not the cross-site case this guards against.
func fromOwnOrigin(c *gin.Context) bool {
	if site := c.GetHeader("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := c.GetHeader("Origin")
	return origin == "" || middleware.SameOrigin(origin, c.Request.Host)
}

func secureRequest(c *gin.Context) bool {
	return c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}

func setRefreshCookie(c *gin.Context, token string, ttl time.Duration) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: RefreshCookie, Value: token, Path: refreshCookiePath,
		MaxAge: int(ttl.Seconds()), HttpOnly: true, Secure: secureRequest(c), SameSite: http.SameSiteStrictMode,
	})
}

func clearRefreshCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: RefreshCookie, Value: "", Path: refreshCookiePath,
		MaxAge: -1, HttpOnly: true, Secure: secureRequest(c), SameSite: http.SameSiteStrictMode,
	})
}
