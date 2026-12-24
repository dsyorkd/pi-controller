package middleware

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// CORS lets browsers on the listed origins call the API. A request from any
// other origin gets no CORS headers, so the browser keeps its response from the
// page that made it. The UI the controller serves is same-origin and does not
// need to be listed. An origin is never echoed back just because it asked.
func CORS(allowed []string) gin.HandlerFunc {
	ok := make(map[string]struct{}, len(allowed))
	for _, o := range allowed {
		ok[strings.ToLower(strings.TrimRight(strings.TrimSpace(o), "/"))] = struct{}{}
	}
	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")
		c.Writer.Header().Add("Vary", "Origin")

		allowedOrigin := false
		if origin != "" {
			if _, hit := ok[strings.ToLower(origin)]; hit {
				allowedOrigin = true
			}
		}
		if allowedOrigin {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Client-Type, X-CSRF-Token, X-Request-ID")
			c.Header("Access-Control-Max-Age", "86400")
		}

		if c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != "" {
			// A preflight: answer it, allowing it only for listed origins.
			if allowedOrigin || origin == "" || sameOrigin(origin, c.Request.Host) {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Next()
	}
}

// sameOrigin reports whether origin names the host the request was sent to.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, host)
}

// SameOrigin reports whether an Origin header names the host the request was made to.
func SameOrigin(origin, host string) bool { return sameOrigin(origin, host) }
