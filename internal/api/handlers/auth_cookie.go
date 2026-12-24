package handlers

import (
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
)

// refreshCookieBase starts the name of the cookie that holds the web page's refresh token. The port is added to it
// (see refreshCookieName): browsers share cookies between ports of one host, so two controllers on one machine would
// otherwise overwrite and delete each other's.
const refreshCookieBase = "pi_refresh"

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

// canUseCookie says whether a Secure cookie will be kept for this request: over HTTPS (as the controller sees it,
// through its trusted proxies only), or to this machine itself, which browsers treat as secure. Over plain http to
// another address a Secure cookie would be dropped, so the page then gets the token in the body, as before, rather
// than being signed out on every reload.
func (h *AuthHandler) canUseCookie(c *gin.Context) bool {
	if h.viaHTTPS != nil && h.viaHTTPS(c) {
		return true
	}
	host, _, err := net.SplitHostPort(c.Request.Host)
	if err != nil {
		host = strings.Trim(c.Request.Host, "[]")
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// refreshCookieName is pi_refresh_<port of the address the page was loaded from>.
func (h *AuthHandler) refreshCookieName(c *gin.Context) string {
	_, port, err := net.SplitHostPort(c.Request.Host)
	if err != nil || port == "" {
		port = "80"
		if h.viaHTTPS != nil && h.viaHTTPS(c) {
			port = "443"
		}
	}
	return refreshCookieBase + "_" + port
}

func (h *AuthHandler) setRefreshCookie(c *gin.Context, token string, ttl time.Duration) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: h.refreshCookieName(c), Value: token, Path: refreshCookiePath,
		MaxAge: int(ttl.Seconds()), HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

func (h *AuthHandler) clearRefreshCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: h.refreshCookieName(c), Value: "", Path: refreshCookiePath,
		MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}
