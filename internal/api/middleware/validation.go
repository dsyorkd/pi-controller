package middleware

import (
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/gin-gonic/gin"
)

// ValidationConfig holds validation configuration
type ValidationConfig struct {
	MaxQueryLimit  int      `yaml:"max_query_limit"`
	AllowedMethods []string `yaml:"allowed_methods"`
}

// DefaultValidationConfig returns secure validation defaults
func DefaultValidationConfig() *ValidationConfig {
	return &ValidationConfig{
		MaxQueryLimit:  1000, // Prevent excessive queries
		AllowedMethods: []string{"GET", "HEAD", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"},
	}
}

// Validator provides request validation middleware
type Validator struct {
	config *ValidationConfig
	logger logger.Interface
}

// NewValidator creates a new request validator
func NewValidator(config *ValidationConfig, logger logger.Interface) *Validator {
	if config == nil {
		config = DefaultValidationConfig()
	}

	return &Validator{
		config: config,
		logger: logger.WithField("component", "validator"),
	}
}

// ValidateRequest provides comprehensive request validation
func (v *Validator) ValidateRequest() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Check request method
		if !v.isAllowedMethod(c.Request.Method) {
			v.logger.WithField("method", c.Request.Method).Warn("Invalid HTTP method")
			c.JSON(http.StatusMethodNotAllowed, gin.H{
				"error":   "Method Not Allowed",
				"message": "HTTP method not allowed",
			})
			c.Abort()
			return
		}

		// Reject path traversal attempts
		if containsPathTraversal(c.Request.URL.Path) || containsPathTraversal(c.Request.URL.RawPath) {
			v.logger.WithField("path", c.Request.URL.Path).Warn("Path traversal attempt")
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "Bad Request",
				"message": "path contains invalid sequences",
			})
			c.Abort()
			return
		}

		// Validate request headers
		if err := v.validateHeaders(c); err != nil {
			v.logger.WithError(err).Warn("Invalid request headers")
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "Bad Request",
				"message": err.Error(),
			})
			c.Abort()
			return
		}

		// Validate query parameters
		if err := v.validateQueryParams(c); err != nil {
			v.logger.WithError(err).Warn("Invalid query parameters")
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "Bad Request",
				"message": err.Error(),
			})
			c.Abort()
			return
		}

		c.Next()
	}
}

// containsPathTraversal reports whether a (possibly percent-encoded) path
// contains directory traversal sequences.
func containsPathTraversal(p string) bool {
	if p == "" {
		return false
	}
	decoded, err := url.PathUnescape(p)
	if err != nil {
		decoded = p
	}
	for _, candidate := range []string{p, decoded} {
		candidate = strings.ReplaceAll(strings.ToLower(candidate), "\\", "/")
		for _, seg := range strings.Split(candidate, "/") {
			if seg == ".." {
				return true
			}
		}
	}
	return false
}

// validateHeaders validates HTTP headers for security issues
func (v *Validator) validateHeaders(c *gin.Context) error {
	// Check Content-Type for POST/PUT requests
	if c.Request.Method == "POST" || c.Request.Method == "PUT" || c.Request.Method == "PATCH" {
		if contentType := c.GetHeader("Content-Type"); contentType != "" {
			media, _, err := mime.ParseMediaType(contentType)
			if err != nil || (media != "application/json" && media != "multipart/form-data") {
				return fmt.Errorf("unsupported content type: %s", contentType)
			}
		}
	}

	// Validate User-Agent (block empty or suspicious ones)
	userAgent := c.GetHeader("User-Agent")
	if userAgent == "" {
		v.logger.Warn("Request with empty User-Agent")
	}

	return nil
}

// validateQueryParams validates query parameters
func (v *Validator) validateQueryParams(c *gin.Context) error {
	// Validate common query parameters
	if limitStr := c.Query("limit"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil {
			return fmt.Errorf("invalid limit parameter: must be a number")
		}
		if limit < 0 || limit > v.config.MaxQueryLimit {
			return fmt.Errorf("limit parameter outside valid range (0-%d)", v.config.MaxQueryLimit)
		}
	}

	if offsetStr := c.Query("offset"); offsetStr != "" {
		offset, err := strconv.Atoi(offsetStr)
		if err != nil {
			return fmt.Errorf("invalid offset parameter: must be a number")
		}
		if offset < 0 {
			return fmt.Errorf("offset parameter must be non-negative")
		}
	}

	return nil
}

// isAllowedMethod checks if HTTP method is allowed
func (v *Validator) isAllowedMethod(method string) bool {
	for _, allowed := range v.config.AllowedMethods {
		if method == allowed {
			return true
		}
	}
	return false
}
