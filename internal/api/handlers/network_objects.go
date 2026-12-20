package handlers

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// NetworkObjectHandler serves the objects drawn on the network canvas.
type NetworkObjectHandler struct {
	service *services.NetworkObjectService
	logger  logger.Interface
}

// NewNetworkObjectHandler creates the handler.
func NewNetworkObjectHandler(service *services.NetworkObjectService, log logger.Interface) *NetworkObjectHandler {
	return &NetworkObjectHandler{service: service, logger: log.WithField("handler", "network-objects")}
}

func badBody(c *gin.Context) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid request body"})
}

func objectID(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": "Invalid object id"})
		return 0, false
	}
	return uint(id), true
}

// List returns every object, saved and proposed.
func (h *NetworkObjectHandler) List(c *gin.Context) {
	objs, err := h.service.List()
	if err != nil {
		respondServiceError(c, h.logger, err, "Network objects", "Failed to list network objects")
		return
	}
	c.JSON(http.StatusOK, gin.H{"objects": objs})
}

// Create adds a proposed object.
func (h *NetworkObjectHandler) Create(c *gin.Context) {
	var in models.NetworkObject
	if err := c.ShouldBindJSON(&in); err != nil {
		badBody(c)
		return
	}
	obj, err := h.service.Create(&in)
	if err != nil {
		respondServiceError(c, h.logger, err, "Network object", "Failed to create network object")
		return
	}
	c.JSON(http.StatusCreated, obj)
}

// Update changes an object.
func (h *NetworkObjectHandler) Update(c *gin.Context) {
	id, ok := objectID(c)
	if !ok {
		return
	}
	var in models.NetworkObject
	if err := c.ShouldBindJSON(&in); err != nil {
		badBody(c)
		return
	}
	obj, err := h.service.Update(id, &in)
	if err != nil {
		respondServiceError(c, h.logger, err, "Network object", "Failed to update network object")
		return
	}
	c.JSON(http.StatusOK, obj)
}

// Delete removes an object.
func (h *NetworkObjectHandler) Delete(c *gin.Context) {
	id, ok := objectID(c)
	if !ok {
		return
	}
	if err := h.service.Delete(id); err != nil {
		respondServiceError(c, h.logger, err, "Network object", "Failed to delete network object")
		return
	}
	c.Status(http.StatusNoContent)
}

// Commit saves every proposal.
func (h *NetworkObjectHandler) Commit(c *gin.Context) {
	n, err := h.service.Commit()
	if err != nil {
		respondServiceError(c, h.logger, err, "Network plan", "Failed to save the plan")
		return
	}
	c.JSON(http.StatusOK, gin.H{"saved": n})
}

// Discard drops every proposal.
func (h *NetworkObjectHandler) Discard(c *gin.Context) {
	n, err := h.service.Discard()
	if err != nil {
		respondServiceError(c, h.logger, err, "Network plan", "Failed to discard the plan")
		return
	}
	c.JSON(http.StatusOK, gin.H{"discarded": n})
}

// Suggest returns pre-filled values for a new object.
func (h *NetworkObjectHandler) Suggest(c *gin.Context) {
	var req services.SuggestRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		badBody(c)
		return
	}
	s, err := h.service.Suggest(c.Request.Context(), req)
	if err != nil {
		respondServiceError(c, h.logger, err, "Suggestion", "Failed to build a suggestion")
		return
	}
	c.JSON(http.StatusOK, s)
}
