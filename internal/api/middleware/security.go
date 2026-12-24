package middleware

import "github.com/gin-gonic/gin"

// contentSecurityPolicy is for the web UI the controller serves: its own
// scripts and styles only (the UI sets some inline styles), no plugins, no
// framing, no cross-origin form posts.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; " +
	"form-action 'self'; frame-ancestors 'none'"

// hstsMaxAge is deliberately short and has no includeSubDomains or preload:
// controllers often use self-signed certificates, and a long HSTS lifetime
// would leave a browser unable to click through if one is replaced.
const hstsMaxAge = "max-age=86400"

// SecureHeaders sets browser-facing protections on every response. HSTS is
// sent only when the request itself arrived over TLS.
func SecureHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		h.Set("X-Permitted-Cross-Domain-Policies", "none")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		if c.Request.TLS != nil {
			h.Set("Strict-Transport-Security", hstsMaxAge)
		}
		c.Next()
	}
}
