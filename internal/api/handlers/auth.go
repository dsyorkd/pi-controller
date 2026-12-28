package handlers

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// AuthHandler handles login and token refresh.
type AuthHandler struct {
	service *services.AuthService
	logger  logger.Interface
	// viaHTTPS says whether a request arrived over HTTPS as far as the controller can tell, believing a forwarding
	// header only from its trusted proxies. Nil means only a direct TLS connection counts.
	viaHTTPS func(*gin.Context) bool
}

// SetHTTPSCheck sets how the handler decides a request came over HTTPS.
func (h *AuthHandler) SetHTTPSCheck(f func(*gin.Context) bool) { h.viaHTTPS = f }

// NewAuthHandler creates an auth handler.
func NewAuthHandler(service *services.AuthService, logger logger.Interface) *AuthHandler {
	return &AuthHandler{service: service, logger: logger.WithField("handler", "auth")}
}

// LoginRequest is the body for POST /auth/login.
type LoginRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

// RefreshRequest is the body for POST /auth/refresh.
type RefreshRequest struct {
	// RefreshToken is sent by clients that keep it themselves (the CLI, the desktop app, older pages). A browser page
	// leaves it out and the HttpOnly cookie is used instead.
	RefreshToken string `json:"refresh_token"`
}

// Login authenticates a user and returns a token pair.
func (h *AuthHandler) Login(c *gin.Context) {
	var req LoginRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	pair, err := h.service.Login(req.Username, req.Password)
	if err != nil {
		h.auditLogin(c, req.Username, false)
		h.respond(c, err, "Login failed")
		return
	}
	h.auditLogin(c, req.Username, true)
	h.deliver(c, pair)
}

// auditLogin records who tried to sign in, from where, and whether it worked.
// The name is client text, so it is cut short before it is logged.
func (h *AuthHandler) auditLogin(c *gin.Context, username string, ok bool) {
	if len(username) > 64 {
		username = username[:64]
	}
	entry := h.logger.WithFields(map[string]interface{}{
		"event_type": "login",
		"username":   username,
		"client_ip":  c.ClientIP(),
		"request_id": middleware.GetRequestID(c),
		"success":    ok,
	})
	if ok {
		entry.Info("Login succeeded")
		return
	}
	entry.Warn("Login failed")
}

// Refresh exchanges a refresh token for a new token pair. The token comes from the body, or for the web page from
// its HttpOnly cookie. A request that relies on the cookie must say it is the web page (a header another site cannot
// add without the browser asking this controller first) and must come from this controller's own origin.
func (h *AuthHandler) Refresh(c *gin.Context) {
	var req RefreshRequest
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	token := req.RefreshToken
	if token == "" {
		cookie, err := c.Cookie(h.refreshCookieName(c))
		if err != nil || cookie == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "refresh_token is required"})
			return
		}
		if !isWebClient(c) || !fromOwnOrigin(c) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden", "message": "The refresh cookie can only be used by this controller's own page"})
			return
		}
		token = cookie
	}

	pair, err := h.service.Refresh(token)
	if err != nil {
		if services.IsUnauthorized(err) {
			h.clearRefreshCookie(c) // a cookie the controller refuses is no use to keep
		}
		h.respond(c, err, "Token refresh failed")
		return
	}
	h.deliver(c, pair)
}

// deliver sends a token pair. To the web page the refresh token goes only in an HttpOnly cookie, so a script on the
// page can never read it; every other client gets it in the body as before.
func (h *AuthHandler) deliver(c *gin.Context, pair *services.TokenPair) {
	if !isWebClient(c) || !h.canUseCookie(c) {
		c.JSON(http.StatusOK, pair)
		return
	}
	h.setRefreshCookie(c, pair.RefreshToken, h.service.RefreshTTL())
	out := *pair
	out.RefreshToken = ""
	c.JSON(http.StatusOK, out)
}

// Signout ends the session that the refresh cookie belongs to, and clears the cookie, without needing an access token.
// A page left idle past its access token's 15 minutes can still sign out, so the session does not stay good for the
// rest of its seven days. It is refused unless it is the web page's own request, like a refresh with the cookie.
func (h *AuthHandler) Signout(c *gin.Context) {
	if !isWebClient(c) || !fromOwnOrigin(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden", "message": "Signing out with the cookie can only be done by this controller's own page"})
		return
	}
	if token, err := c.Cookie(h.refreshCookieName(c)); err == nil && token != "" {
		if err := h.service.EndSessionOfRefreshToken(token); err != nil && !services.IsUnauthorized(err) {
			respondServiceError(c, h.logger, err, "User", "Logout failed")
			return
		}
	}
	h.clearRefreshCookie(c) // whatever the token was, the browser no longer keeps it
	c.Status(http.StatusNoContent)
}

// callerID is the numeric ID of the signed-in user.
func callerID(c *gin.Context) (uint, bool) {
	if middleware.GetUsername(c) != "" {
		return 0, true // the account is found by name
	}
	id, err := strconv.ParseUint(middleware.GetUserID(c), 10, 32)
	return uint(id), err == nil
}

// Logout ends the session the request was made from and no other. A token from before sessions existed names
// none, so for it this still signs out everywhere.
func (h *AuthHandler) Logout(c *gin.Context) {
	id, ok := callerID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "Invalid credentials"})
		return
	}
	if err := h.service.EndSession(middleware.GetUsername(c), middleware.GetSessionID(c), id); err != nil {
		respondServiceError(c, h.logger, err, "User", "Logout failed")
		return
	}
	h.clearRefreshCookie(c)
	c.Status(http.StatusNoContent)
}

// LogoutAll ends every session of the signed-in user, on every device.
func (h *AuthHandler) LogoutAll(c *gin.Context) {
	id, ok := callerID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "Invalid credentials"})
		return
	}
	if err := h.service.Logout(middleware.GetUsername(c), id); err != nil {
		respondServiceError(c, h.logger, err, "User", "Logout failed")
		return
	}
	h.clearRefreshCookie(c)
	c.Status(http.StatusNoContent)
}

// ChangePasswordRequest is the body for POST /auth/password.
type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password" binding:"required"`
	NewPassword     string `json:"new_password" binding:"required"`
}

// ChangePassword sets a new password, ends every other session and returns a
// fresh token pair for this one.
func (h *AuthHandler) ChangePassword(c *gin.Context) {
	id, ok := callerID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "Invalid credentials"})
		return
	}
	var req ChangePasswordRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	pair, err := h.service.ChangePassword(middleware.GetUsername(c), id, req.CurrentPassword, req.NewPassword)
	if err != nil {
		if services.IsUnauthorized(err) {
			// A wrong current password is a 403, not a 401, so the UI does not log the user out.
			c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden", "message": "Current password is incorrect"})
			return
		}
		respondServiceError(c, h.logger, err, "User", "Password change failed")
		return
	}
	h.deliver(c, pair)
}

// ListUsers returns every account (admin).
func (h *AuthHandler) ListUsers(c *gin.Context) {
	users, err := h.service.ListUsers()
	if err != nil {
		respondServiceError(c, h.logger, err, "User", "Failed to list users")
		return
	}
	c.JSON(http.StatusOK, gin.H{"users": users})
}

// CreateUserRequest is the body for POST /users.
type CreateUserRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
	Role     string `json:"role" binding:"required"`
}

// CreateUser adds an account (admin).
func (h *AuthHandler) CreateUser(c *gin.Context) {
	var req CreateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	user, err := h.service.CreateUser(req.Username, req.Password, req.Role)
	if err != nil {
		respondServiceError(c, h.logger, err, "User", "Failed to create user")
		return
	}
	c.JSON(http.StatusCreated, user)
}

// UpdateUserRequest is the body for PUT /users/:id.
type UpdateUserRequest struct {
	Role     *string `json:"role"`
	Disabled *bool   `json:"disabled"`
	Password *string `json:"password"`
}

// UpdateUser changes an account's role, enabled state or password (admin).
func (h *AuthHandler) UpdateUser(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "invalid user id"})
		return
	}
	var req UpdateUserRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}
	user, err := h.service.UpdateUser(uint(id), services.UserChanges{Role: req.Role, Disabled: req.Disabled, Password: req.Password})
	if err != nil {
		respondServiceError(c, h.logger, err, "User", "Failed to update user")
		return
	}
	c.JSON(http.StatusOK, user)
}

// DeleteUser removes an account (admin).
func (h *AuthHandler) DeleteUser(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "invalid user id"})
		return
	}
	if err := h.service.DeleteUser(uint(id)); err != nil {
		respondServiceError(c, h.logger, err, "User", "Failed to delete user")
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *AuthHandler) respond(c *gin.Context, err error, message string) {
	if services.IsUnauthorized(err) {
		// Deliberately generic: don't reveal whether the account exists.
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "Invalid credentials"})
		return
	}
	h.logger.WithError(err).Error(message)
	if storage.IsBusy(err) {
		respondBusy(c)
		return
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": message})
}
