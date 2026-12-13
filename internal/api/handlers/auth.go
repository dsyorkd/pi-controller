package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// AuthHandler handles login and token refresh.
type AuthHandler struct {
	service *services.AuthService
	logger  logger.Interface
}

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
	RefreshToken string `json:"refresh_token" binding:"required"`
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
		h.respond(c, err, "Login failed")
		return
	}
	c.JSON(http.StatusOK, pair)
}

// Refresh exchanges a refresh token for a new token pair.
func (h *AuthHandler) Refresh(c *gin.Context) {
	var req RefreshRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	pair, err := h.service.Refresh(req.RefreshToken)
	if err != nil {
		h.respond(c, err, "Token refresh failed")
		return
	}
	c.JSON(http.StatusOK, pair)
}

func (h *AuthHandler) respond(c *gin.Context, err error, message string) {
	if services.IsUnauthorized(err) {
		// Deliberately generic: don't reveal whether the account exists.
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized", "message": "Invalid credentials"})
		return
	}
	h.logger.WithError(err).Error(message)
	c.JSON(http.StatusInternalServerError, gin.H{"error": "Internal Server Error", "message": message})
}
