package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// GPIOHandler handles GPIO-related API operations
type GPIOHandler struct {
	service *services.GPIOService
	logger  logger.Interface
}

// NewGPIOHandler creates a new GPIO handler
func NewGPIOHandler(service *services.GPIOService, logger logger.Interface) *GPIOHandler {
	return &GPIOHandler{
		service: service,
		logger:  logger.WithField("handler", "gpio"),
	}
}

func (h *GPIOHandler) fail(c *gin.Context, err error, message string) {
	respondServiceError(c, h.logger, err, "GPIO device", message)
}

// List returns GPIO devices
func (h *GPIOHandler) List(c *gin.Context) {
	limit, offset := parsePaging(c)
	opts := services.GPIOListOptions{Limit: limit, Offset: offset}

	nodeID, ok := queryUint(c, "node_id")
	if !ok {
		return
	}
	opts.NodeID = nodeID
	if v := c.Query("device_type"); v != "" {
		t := models.GPIODeviceType(v)
		opts.DeviceType = &t
	}
	if v := c.Query("direction"); v != "" {
		d := models.GPIODirection(v)
		opts.Direction = &d
	}
	if v := c.Query("status"); v != "" {
		s := models.GPIOStatus(v)
		opts.Status = &s
	}

	devices, total, err := h.service.List(opts)
	if err != nil {
		h.fail(c, err, "Failed to list GPIO devices")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"devices": devices,
		"count":   len(devices),
		"total":   total,
		"limit":   limit,
		"offset":  offset,
	})
}

// Create creates a GPIO device
func (h *GPIOHandler) Create(c *gin.Context) {
	var req services.CreateGPIODeviceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	device, err := h.service.Create(req)
	if err != nil {
		h.fail(c, err, "Failed to create GPIO device")
		return
	}

	h.logger.WithField("device_id", device.ID).Info("Created GPIO device")
	c.JSON(http.StatusCreated, device)
}

// Get returns a GPIO device by ID
func (h *GPIOHandler) Get(c *gin.Context) {
	id, ok := parseID(c, "GPIO device")
	if !ok {
		return
	}

	device, err := h.service.GetByID(id)
	if err != nil {
		h.fail(c, err, "Failed to get GPIO device")
		return
	}
	c.JSON(http.StatusOK, device)
}

// Update updates a GPIO device
func (h *GPIOHandler) Update(c *gin.Context) {
	id, ok := parseID(c, "GPIO device")
	if !ok {
		return
	}

	var req services.UpdateGPIODeviceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	device, err := h.service.Update(id, req)
	if err != nil {
		h.fail(c, err, "Failed to update GPIO device")
		return
	}

	h.logger.WithField("device_id", device.ID).Info("Updated GPIO device")
	c.JSON(http.StatusOK, device)
}

// Delete deletes a GPIO device
func (h *GPIOHandler) Delete(c *gin.Context) {
	id, ok := parseID(c, "GPIO device")
	if !ok {
		return
	}

	if err := h.service.Delete(id); err != nil {
		h.fail(c, err, "Failed to delete GPIO device")
		return
	}

	h.logger.WithField("device_id", id).Info("Deleted GPIO device")
	c.Status(http.StatusNoContent)
}

// Read reads the current value of a GPIO device
func (h *GPIOHandler) Read(c *gin.Context) {
	id, ok := parseID(c, "GPIO device")
	if !ok {
		return
	}

	device, err := h.service.Read(id)
	if err != nil {
		h.fail(c, err, "Failed to read GPIO device")
		return
	}
	c.JSON(http.StatusOK, device)
}

// WriteRequest is the body for writing a GPIO value
type WriteRequest struct {
	Value *int `json:"value" binding:"required"`
}

// Write writes a value to a GPIO device
func (h *GPIOHandler) Write(c *gin.Context) {
	id, ok := parseID(c, "GPIO device")
	if !ok {
		return
	}

	var req WriteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Bad Request", "message": err.Error()})
		return
	}

	if err := h.service.Write(id, *req.Value); err != nil {
		h.fail(c, err, "Failed to write GPIO device")
		return
	}

	h.logger.WithFields(map[string]interface{}{"device_id": id, "value": *req.Value}).Info("Wrote GPIO device")
	c.JSON(http.StatusOK, gin.H{"message": "Value written", "device_id": id, "value": *req.Value})
}

// GetReadings returns historical readings for a GPIO device
func (h *GPIOHandler) GetReadings(c *gin.Context) {
	id, ok := parseID(c, "GPIO device")
	if !ok {
		return
	}

	limit, offset := parsePaging(c)
	filter := services.GPIOReadingFilter{DeviceID: id, Limit: limit, Offset: offset}

	start, ok := queryTime(c, "start_time")
	if !ok {
		return
	}
	end, ok := queryTime(c, "end_time")
	if !ok {
		return
	}
	filter.StartTime, filter.EndTime = start, end

	readings, total, err := h.service.GetReadings(filter)
	if err != nil {
		h.fail(c, err, "Failed to get GPIO readings")
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"readings": readings,
		"count":    len(readings),
		"total":    total,
		"limit":    limit,
		"offset":   offset,
	})
}
