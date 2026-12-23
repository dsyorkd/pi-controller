package middleware

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// MaxRequestBodyBytes is the most any request body may be. The largest real
// bodies are manifests and kubeconfigs; nothing legitimate comes near it.
const MaxRequestBodyBytes = 4 << 20

// BodyLimit stops a request body at max bytes whatever its content type or
// transfer encoding. A request that declares more is refused at once; one that
// sends more than it declared (or uses chunked encoding) is cut off when it
// reaches the limit, so a handler can never be made to buffer an unbounded body.
func BodyLimit(max int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.ContentLength > max {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{
				"error":   "Request Entity Too Large",
				"message": "request body too large",
			})
			return
		}
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, max)
		}
		c.Next()
	}
}
