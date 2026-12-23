package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/gin-gonic/gin"
)

var (
	// Safe name pattern: alphanumeric, hyphens, underscores, dots
	safeNamePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	// Safe IP pattern for IPv4
	ipv4Pattern = regexp.MustCompile(`^(?:[0-9]{1,3}\.){3}[0-9]{1,3}$`)
	// Safe hostname pattern
	hostnamePattern = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)
)

// ValidationConfig holds validation configuration
type ValidationConfig struct {
	MaxNameLength  int      `yaml:"max_name_length"`
	MaxDescLength  int      `yaml:"max_description_length"`
	MaxQueryLimit  int      `yaml:"max_query_limit"`
	AllowedMethods []string `yaml:"allowed_methods"`
	EnableSQLCheck bool     `yaml:"enable_sql_check"`
	EnableXSSCheck bool     `yaml:"enable_xss_check"`
}

// DefaultValidationConfig returns secure validation defaults
func DefaultValidationConfig() *ValidationConfig {
	return &ValidationConfig{
		MaxNameLength:  63,   // DNS-safe length
		MaxDescLength:  255,  // Reasonable description length
		MaxQueryLimit:  1000, // Prevent excessive queries
		AllowedMethods: []string{"GET", "HEAD", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"},
		EnableSQLCheck: true,
		EnableXSSCheck: true,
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

		// Reject oversized bodies up front
		if c.Request.ContentLength > maxValidatedBodyBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{
				"error":   "Request Entity Too Large",
				"message": "request body too large",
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

		// Validate JSON request bodies
		if err := v.validateBody(c); err != nil {
			v.logger.WithError(err).Warn("Invalid request body")
			status := http.StatusBadRequest
			if errors.Is(err, errBodyTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			c.JSON(status, gin.H{
				"error":   http.StatusText(status),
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

var errBodyTooLarge = errors.New("request body too large")

// opaqueBodyFields are JSON fields exempt from injection-pattern scanning.
var opaqueBodyFields = map[string]struct{}{
	"password":      {},
	"refresh_token": {},
	// Kubernetes manifests and Helm values are YAML documents that go to a
	// cluster, never to SQL or HTML, and full of quotes and keywords.
	"manifest": {},
	"values":   {},
	// A Grafana dashboard is a JSON document with quotes, brackets and query
	// text. The agent hands it to the container as an environment variable and
	// checks that it parses, so it never reaches SQL or HTML.
	"dashboard": {},
}

// opaqueRouteFields are fields exempt from scanning on particular routes only. A
// certificate request is PEM text, whose dashes look like an SQL comment; on
// these routes it is parsed as a certificate request and never reaches SQL or
// HTML. Elsewhere a field of that name is scanned like any other.
var opaqueRouteFields = map[string]map[string]struct{}{
	"/api/v1/fleet/enrol": {"csr": {}},
	"/api/v1/ca/requests": {"csr": {}},
}

// maxValidatedBodyBytes bounds how much of a request body is inspected.
const maxValidatedBodyBytes = 1 << 20

// validateBody scans string values in JSON bodies for injection patterns. The
// body is restored so downstream handlers can still read it.
func (v *Validator) validateBody(c *gin.Context) error {
	if c.Request.Body == nil || c.Request.ContentLength == 0 {
		return nil
	}
	if !strings.Contains(c.GetHeader("Content-Type"), "application/json") {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxValidatedBodyBytes+1))
	if err != nil {
		return fmt.Errorf("failed to read request body")
	}
	if len(raw) > maxValidatedBodyBytes {
		return errBodyTooLarge
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))

	var payload interface{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil // malformed JSON is reported by the handler's binder
	}
	return v.scanFields("body", payload, opaqueRouteFields[c.Request.URL.Path])
}

// scanValue walks decoded JSON and checks every string for malicious patterns.
func (v *Validator) scanValue(path string, val interface{}) error {
	return v.scanFields(path, val, nil)
}

// scanFields is scanValue with extra field names that are exempt on this route.
func (v *Validator) scanFields(path string, val interface{}, extra map[string]struct{}) error {
	switch t := val.(type) {
	case string:
		if v.suspicious(t) {
			return fmt.Errorf("field %s contains potentially malicious content", path)
		}
	case map[string]interface{}:
		for k, child := range t {
			if exemptField(k, extra) {
				continue
			}
			if err := v.scanFields(path+"."+k, child, extra); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, child := range t {
			if err := v.scanFields(path, child, extra); err != nil {
				return err
			}
		}
	}
	return nil
}

// suspicious reports whether a string looks like an injection attempt.
func (v *Validator) suspicious(s string) bool {
	return (v.config.EnableSQLCheck && v.containsSQLInjection(s)) ||
		(v.config.EnableXSSCheck && v.containsXSS(s))
}

// exemptField reports whether a field's value is opaque: credentials (hashed or
// verified, never interpolated, and legitimately full of quotes and semicolons),
// and the fields this route lists in extra.
func exemptField(name string, extra map[string]struct{}) bool {
	key := strings.ToLower(name)
	if _, skip := opaqueBodyFields[key]; skip {
		return true
	}
	_, skip := extra[key]
	return skip
}

// ValidateName validates resource names (clusters, nodes, etc.)
func (v *Validator) ValidateName(name string, resourceType string) error {
	if name == "" {
		return fmt.Errorf("%s name is required", resourceType)
	}

	if len(name) > v.config.MaxNameLength {
		return fmt.Errorf("%s name exceeds maximum length of %d characters", resourceType, v.config.MaxNameLength)
	}

	// Markup is reported as invalid characters; SQL-looking input as malicious.
	if v.config.EnableXSSCheck && v.containsXSS(name) {
		return fmt.Errorf("%s name contains invalid characters. Only alphanumeric, dots, hyphens and underscores allowed", resourceType)
	}

	if v.config.EnableSQLCheck && v.containsSQLInjection(name) {
		return fmt.Errorf("%s name contains potentially malicious content", resourceType)
	}

	if !safeNamePattern.MatchString(name) {
		return fmt.Errorf("%s name contains invalid characters. Only alphanumeric, dots, hyphens and underscores allowed", resourceType)
	}

	return nil
}

// ValidateDescription validates description fields
func (v *Validator) ValidateDescription(desc string) error {
	if len(desc) > v.config.MaxDescLength {
		return fmt.Errorf("description exceeds maximum length of %d characters", v.config.MaxDescLength)
	}

	// Check for XSS patterns
	if v.config.EnableXSSCheck && v.containsXSS(desc) {
		return fmt.Errorf("description contains potentially malicious content")
	}

	// Check for SQL injection patterns
	if v.config.EnableSQLCheck && v.containsSQLInjection(desc) {
		return fmt.Errorf("description contains potentially malicious content")
	}

	return nil
}

// ValidateHostname validates hostname/IP input
func (v *Validator) ValidateHostname(hostname string) error {
	if hostname == "" {
		return fmt.Errorf("hostname is required")
	}

	// Check if it's an IPv4 address
	if ipv4Pattern.MatchString(hostname) {
		return nil // Valid IPv4
	}

	// Check if it's a valid hostname
	if !hostnamePattern.MatchString(hostname) {
		return fmt.Errorf("invalid hostname format")
	}

	if len(hostname) > 253 {
		return fmt.Errorf("hostname too long")
	}

	return nil
}

// ValidateGPIOPin validates GPIO pin numbers
func (v *Validator) ValidateGPIOPin(pin int) error {
	// Raspberry Pi GPIO pin range validation
	if pin < 0 || pin > 27 {
		return fmt.Errorf("GPIO pin %d is outside valid range (0-27)", pin)
	}

	// Check system critical pins
	systemPins := []int{0, 1, 14, 15} // I2C, UART
	for _, systemPin := range systemPins {
		if pin == systemPin {
			return fmt.Errorf("GPIO pin %d is a system-critical pin and cannot be controlled", pin)
		}
	}

	return nil
}

// ValidatePort validates network port numbers
func (v *Validator) ValidatePort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port %d is outside valid range (1-65535)", port)
	}

	// Check for privileged ports (< 1024) in production
	if port < 1024 {
		v.logger.WithField("port", port).Warn("Using privileged port")
	}

	return nil
}

// validateHeaders validates HTTP headers for security issues
func (v *Validator) validateHeaders(c *gin.Context) error {
	// Check Content-Type for POST/PUT requests
	if c.Request.Method == "POST" || c.Request.Method == "PUT" || c.Request.Method == "PATCH" {
		contentType := c.GetHeader("Content-Type")
		if contentType != "" && !strings.HasPrefix(contentType, "application/json") && !strings.HasPrefix(contentType, "multipart/form-data") {
			return fmt.Errorf("unsupported content type: %s", contentType)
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
	// Inspect the raw query string first: Go drops parameters containing ';'
	// from the parsed map, which would let them slip past the checks below.
	if raw := c.Request.URL.RawQuery; raw != "" {
		decoded, err := url.QueryUnescape(raw)
		if err != nil {
			decoded = raw
		}
		if (v.config.EnableSQLCheck && v.containsSQLInjection(decoded)) ||
			(v.config.EnableXSSCheck && v.containsXSS(decoded)) {
			return fmt.Errorf("query string contains potentially malicious content")
		}
	}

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

	// Check all query parameters for potential injection
	for key, values := range c.Request.URL.Query() {
		for _, value := range values {
			if v.config.EnableSQLCheck && v.containsSQLInjection(value) {
				return fmt.Errorf("query parameter %s contains potentially malicious content", key)
			}
			if v.config.EnableXSSCheck && v.containsXSS(value) {
				return fmt.Errorf("query parameter %s contains potentially malicious content", key)
			}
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

// containsSQLInjection checks for SQL injection patterns
func (v *Validator) containsSQLInjection(input string) bool {
	lowerInput := strings.ToLower(input)

	// Common SQL injection patterns
	sqlPatterns := []string{
		"'", "\"", ";", "--", "/*", "*/", "xp_", "sp_",
		"union", "select", "insert", "update", "delete", "drop", "create", "alter",
		"exec", "execute", "script", "javascript:", "vbscript:", "onload", "onerror",
	}

	for _, pattern := range sqlPatterns {
		if strings.Contains(lowerInput, pattern) {
			return true
		}
	}

	return false
}

// containsXSS checks for XSS patterns
func (v *Validator) containsXSS(input string) bool {
	lowerInput := strings.ToLower(input)

	// Common XSS patterns
	xssPatterns := []string{
		"<script", "</script>", "javascript:", "vbscript:", "onload=", "onerror=",
		"onmouseover=", "onfocus=", "onblur=", "onchange=", "onsubmit=",
		"<iframe", "<object", "<embed", "<form", "eval(", "alert(",
	}

	for _, pattern := range xssPatterns {
		if strings.Contains(lowerInput, pattern) {
			return true
		}
	}

	return false
}

// SanitizeInput removes potentially dangerous characters from input
func (v *Validator) SanitizeInput(input string) string {
	// Remove control characters
	input = strings.Map(func(r rune) rune {
		if r < 32 && r != 9 && r != 10 && r != 13 { // Allow tab, LF, CR
			return -1
		}
		return r
	}, input)

	// Trim whitespace
	return strings.TrimSpace(input)
}
