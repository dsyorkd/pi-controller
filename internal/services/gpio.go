package services

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/errors"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// GPIOService handles GPIO device business logic
type GPIOService struct {
	events
	db     *storage.Database
	logger logger.Interface
	agent  AgentGPIO
}

// AgentGPIO performs GPIO operations on a node's agent. When a GPIOService has
// no AgentGPIO, reads and writes only touch the database (development and
// tests); with one, they act on the real pin and fail if the agent is
// unreachable.
type AgentGPIO interface {
	ReadGPIO(ctx context.Context, nodeAddr string, dev *models.GPIODevice) (int, error)
	WriteGPIO(ctx context.Context, nodeAddr string, dev *models.GPIODevice, value int) error
}

// SetAgent makes the service perform hardware operations through agent.
func (s *GPIOService) SetAgent(agent AgentGPIO) { s.agent = agent }

// NewGPIOService creates a new GPIO service
func NewGPIOService(db *storage.Database, logger logger.Interface) *GPIOService {
	return &GPIOService{
		db:     db,
		logger: logger.WithField("service", "gpio"),
	}
}

// CreateGPIODeviceRequest represents the request to create a GPIO device
type CreateGPIODeviceRequest struct {
	Name        string                `json:"name" validate:"required,min=1,max=100"`
	Description string                `json:"description" validate:"max=500"`
	NodeID      uint                  `json:"node_id" validate:"required"`
	PinNumber   int                   `json:"pin_number" validate:"required,min=0,max=40"`
	Direction   models.GPIODirection  `json:"direction" validate:"required,oneof=input output"`
	PullMode    models.GPIOPullMode   `json:"pull_mode" validate:"oneof=none up down"`
	DeviceType  models.GPIODeviceType `json:"device_type" validate:"oneof=digital analog pwm spi i2c"`
	Config      models.GPIOConfig     `json:"config"`
}

// UpdateGPIODeviceRequest represents the request to update a GPIO device
type UpdateGPIODeviceRequest struct {
	Name        *string               `json:"name,omitempty" validate:"omitempty,min=1,max=100"`
	Description *string               `json:"description,omitempty" validate:"omitempty,max=500"`
	Direction   *models.GPIODirection `json:"direction,omitempty" validate:"omitempty,oneof=input output"`
	PullMode    *models.GPIOPullMode  `json:"pull_mode,omitempty" validate:"omitempty,oneof=none up down"`
	Status      *models.GPIOStatus    `json:"status,omitempty" validate:"omitempty,oneof=active inactive error"`
	Config      *models.GPIOConfig    `json:"config,omitempty"`
}

// GPIOListOptions represents options for listing GPIO devices
type GPIOListOptions struct {
	NodeID     *uint
	DeviceType *models.GPIODeviceType
	Direction  *models.GPIODirection
	Status     *models.GPIOStatus
	Limit      int
	Offset     int
}

// GPIOReadingFilter represents filtering options for GPIO readings
type GPIOReadingFilter struct {
	DeviceID  uint
	StartTime *time.Time
	EndTime   *time.Time
	Limit     int
	Offset    int
}

// List returns a paginated list of GPIO devices
func (s *GPIOService) List(opts GPIOListOptions) ([]models.GPIODevice, int64, error) {
	var devices []models.GPIODevice
	var total int64

	query := s.db.DB().Model(&models.GPIODevice{})

	// Apply filters
	if opts.NodeID != nil {
		query = query.Where("node_id = ?", *opts.NodeID)
	}
	if opts.DeviceType != nil {
		query = query.Where("device_type = ?", *opts.DeviceType)
	}
	if opts.Direction != nil {
		query = query.Where("direction = ?", *opts.Direction)
	}
	if opts.Status != nil {
		query = query.Where("status = ?", *opts.Status)
	}

	// Get total count
	if err := query.Count(&total).Error; err != nil {
		s.logger.WithError(err).Error("Failed to count GPIO devices")
		return nil, 0, errors.Wrapf(err, "failed to count GPIO devices")
	}

	// Apply pagination
	if opts.Limit > 0 {
		query = query.Limit(opts.Limit)
	}
	if opts.Offset > 0 {
		query = query.Offset(opts.Offset)
	}

	// Include relationships
	query = query.Preload("Node")

	// Execute query
	if err := query.Find(&devices).Error; err != nil {
		s.logger.WithError(err).Error("Failed to fetch GPIO devices")
		return nil, 0, errors.Wrapf(err, "failed to fetch GPIO devices")
	}

	s.logger.WithFields(map[string]interface{}{
		"count": len(devices),
		"total": total,
	}).Debug("Fetched GPIO devices")

	return devices, total, nil
}

// GetByID returns a GPIO device by ID
func (s *GPIOService) GetByID(id uint) (*models.GPIODevice, error) {
	var device models.GPIODevice

	if err := s.db.DB().Preload("Node").First(&device, id).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to fetch GPIO device")
		return nil, errors.Wrapf(err, "failed to fetch GPIO device")
	}

	return &device, nil
}

// GetByNodeAndPin returns a GPIO device by node ID and pin number
func (s *GPIOService) GetByNodeAndPin(nodeID uint, pinNumber int) (*models.GPIODevice, error) {
	var device models.GPIODevice

	if err := s.db.DB().Preload("Node").Where("node_id = ? AND pin_number = ?", nodeID, pinNumber).First(&device).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, ErrNotFound
		}
		s.logger.WithFields(map[string]interface{}{
			"node_id":    nodeID,
			"pin_number": pinNumber,
			"error":      err,
		}).Error("Failed to fetch GPIO device by node and pin")
		return nil, errors.Wrapf(err, "failed to fetch GPIO device")
	}

	return &device, nil
}

// Create creates a new GPIO device
func (s *GPIOService) Create(req CreateGPIODeviceRequest) (*models.GPIODevice, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	// Validate node exists
	var node models.Node
	if err := s.db.DB().First(&node, req.NodeID).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, errors.Wrapf(ErrNotFound, "node with ID %d not found", req.NodeID)
		}
		return nil, errors.Wrapf(err, "failed to validate node")
	}

	// Check if pin is already in use on this node
	if _, err := s.GetByNodeAndPin(req.NodeID, req.PinNumber); err != ErrNotFound {
		if err == nil {
			return nil, errors.Wrapf(ErrAlreadyExists, "pin %d is already in use on node %d", req.PinNumber, req.NodeID)
		}
		return nil, err
	}

	device := models.GPIODevice{
		Name:        req.Name,
		Description: req.Description,
		NodeID:      req.NodeID,
		PinNumber:   req.PinNumber,
		Direction:   req.Direction,
		PullMode:    req.PullMode,
		DeviceType:  req.DeviceType,
		Status:      models.GPIOStatusActive,
		Config:      req.Config,
	}

	if err := s.db.DB().Create(&device).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"name":       req.Name,
			"node_id":    req.NodeID,
			"pin_number": req.PinNumber,
			"error":      err,
		}).Error("Failed to create GPIO device")
		return nil, errors.Wrapf(err, "failed to create GPIO device")
	}

	s.logger.WithFields(map[string]interface{}{
		"id":         device.ID,
		"name":       device.Name,
		"node_id":    device.NodeID,
		"pin_number": device.PinNumber,
	}).Info("GPIO device created successfully")

	s.publish(TopicGPIO, EventGPIOCreated, &device)
	return &device, nil
}

// Update updates an existing GPIO device
func (s *GPIOService) Update(id uint, req UpdateGPIODeviceRequest) (*models.GPIODevice, error) {
	if err := req.validate(); err != nil {
		return nil, err
	}
	device, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}

	// Update fields
	if req.Name != nil {
		device.Name = *req.Name
	}
	if req.Description != nil {
		device.Description = *req.Description
	}
	if req.Direction != nil {
		device.Direction = *req.Direction
	}
	if req.PullMode != nil {
		device.PullMode = *req.PullMode
	}
	if req.Status != nil {
		device.Status = *req.Status
	}
	if req.Config != nil {
		device.Config = *req.Config
	}

	if err := s.db.DB().Save(device).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to update GPIO device")
		return nil, errors.Wrapf(err, "failed to update GPIO device")
	}

	s.logger.WithFields(map[string]interface{}{
		"id":   device.ID,
		"name": device.Name,
	}).Info("GPIO device updated successfully")

	s.publish(TopicGPIO, EventGPIOUpdated, device)
	return device, nil
}

// Delete deletes a GPIO device
func (s *GPIOService) Delete(id uint) error {
	device, err := s.GetByID(id)
	if err != nil {
		return err
	}

	// Delete associated readings first
	if err := s.db.DB().Where("device_id = ?", id).Delete(&models.GPIOReading{}).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"device_id": id,
			"error":     err,
		}).Error("Failed to delete GPIO readings")
		return errors.Wrapf(err, "failed to delete GPIO readings")
	}

	// Delete the device
	if err := s.db.DB().Delete(&models.GPIODevice{}, id).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"id":    id,
			"error": err,
		}).Error("Failed to delete GPIO device")
		return errors.Wrapf(err, "failed to delete GPIO device")
	}

	s.logger.WithFields(map[string]interface{}{
		"id":   id,
		"name": device.Name,
	}).Info("GPIO device deleted successfully")

	s.publish(TopicGPIO, EventGPIODeleted, deletedPayload{ID: id})
	return nil
}

// Read reads the current value of a GPIO device
func (s *GPIOService) Read(id uint) (*models.GPIODevice, error) {
	device, err := s.GetByID(id)
	if err != nil {
		return nil, err
	}

	if !device.IsActive() {
		return nil, errors.Wrapf(ErrValidationFailed, "GPIO device %d is not active", id)
	}

	if s.agent != nil {
		value, err := s.agent.ReadGPIO(context.Background(), device.Node.IPAddress, device)
		if err != nil {
			s.logger.WithFields(map[string]interface{}{"device_id": id, "error": err}).Error("Agent GPIO read failed")
			return nil, errors.Wrapf(ErrAgentUnavailable, "%v", err)
		}
		device.SetValue(value)
		if err := s.db.DB().Model(device).UpdateColumn("value", device.Value).Error; err != nil {
			return nil, errors.Wrapf(err, "failed to store GPIO value")
		}
	}

	// A read that finds the value it found last time stores nothing: polling
	// must not grow the table (a viewer may read as often as the rate limit allows).
	if _, err := s.db.RecordGPIOReading(device.ID, float64(device.Value), true); err != nil {
		s.logger.WithFields(map[string]interface{}{
			"device_id": id,
			"error":     err,
		}).Error("Failed to create GPIO reading")
		return nil, errors.Wrapf(err, "failed to create GPIO reading")
	}

	s.logger.WithFields(map[string]interface{}{
		"device_id": id,
		"value":     device.Value,
	}).Debug("GPIO device read successfully")

	s.publish(TopicGPIO, EventGPIOValue, GPIOValueEvent{DeviceID: device.ID, NodeID: device.NodeID, PinNumber: device.PinNumber, Value: device.Value})
	return device, nil
}

// Write writes a value to a GPIO device
func (s *GPIOService) Write(id uint, value int) error {
	device, err := s.GetByID(id)
	if err != nil {
		return err
	}

	if !device.IsActive() {
		return errors.Wrapf(ErrValidationFailed, "GPIO device %d is not active", id)
	}

	if !device.IsOutput() {
		return errors.Wrapf(ErrValidationFailed, "GPIO device %d is not configured as output", id)
	}

	if s.agent != nil {
		if err := s.agent.WriteGPIO(context.Background(), device.Node.IPAddress, device, value); err != nil {
			s.logger.WithFields(map[string]interface{}{"device_id": id, "value": value, "error": err}).Error("Agent GPIO write failed")
			return errors.Wrapf(ErrAgentUnavailable, "%v", err)
		}
	}

	// Update device value
	device.SetValue(value)
	if err := s.db.DB().Save(device).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"device_id": id,
			"value":     value,
			"error":     err,
		}).Error("Failed to update GPIO device value")
		return errors.Wrapf(err, "failed to update GPIO device value")
	}

	// Create a reading record
	reading := models.GPIOReading{
		DeviceID:  device.ID,
		Value:     float64(value),
		Timestamp: time.Now(),
	}

	if err := s.db.DB().Create(&reading).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"device_id": id,
			"value":     value,
			"error":     err,
		}).Error("Failed to create GPIO reading after write")
		// Don't return error here as the write was successful
	}

	s.logger.WithFields(map[string]interface{}{
		"device_id": id,
		"value":     value,
	}).Info("GPIO device written successfully")

	s.publish(TopicGPIO, EventGPIOValue, GPIOValueEvent{DeviceID: device.ID, NodeID: device.NodeID, PinNumber: device.PinNumber, Value: value})
	return nil
}

// GetReadings returns GPIO readings for a device with optional filtering
func (s *GPIOService) GetReadings(filter GPIOReadingFilter) ([]models.GPIOReading, int64, error) {
	var readings []models.GPIOReading
	var total int64

	query := s.db.DB().Model(&models.GPIOReading{}).Where("device_id = ?", filter.DeviceID)

	// Apply time range filters
	if filter.StartTime != nil {
		query = query.Where("timestamp >= ?", *filter.StartTime)
	}
	if filter.EndTime != nil {
		query = query.Where("timestamp <= ?", *filter.EndTime)
	}

	// Get total count
	if err := query.Count(&total).Error; err != nil {
		s.logger.WithError(err).Error("Failed to count GPIO readings")
		return nil, 0, errors.Wrapf(err, "failed to count GPIO readings")
	}

	// Apply pagination and ordering
	query = query.Order("timestamp DESC")
	if filter.Limit > 0 {
		query = query.Limit(filter.Limit)
	}
	if filter.Offset > 0 {
		query = query.Offset(filter.Offset)
	}

	// Execute query
	if err := query.Find(&readings).Error; err != nil {
		s.logger.WithFields(map[string]interface{}{
			"device_id": filter.DeviceID,
			"error":     err,
		}).Error("Failed to fetch GPIO readings")
		return nil, 0, errors.Wrapf(err, "failed to fetch GPIO readings")
	}

	s.logger.WithFields(map[string]interface{}{
		"device_id": filter.DeviceID,
		"count":     len(readings),
		"total":     total,
	}).Debug("Fetched GPIO readings")

	return readings, total, nil
}

// RunRetention deletes readings older than retention now and then every hour
// until ctx ends. A retention of zero keeps readings forever. The first pass
// logs what it removed and which cutoff it used. It does not trim for one
// retention period after the clock was stepped (see retentionGuard).
func (s *GPIOService) RunRetention(ctx context.Context, retention time.Duration) {
	if retention <= 0 {
		s.logger.Info(`GPIO readings are kept forever (gpio.retention_period is "0")`)
		return
	}
	go func() {
		guard := newRetentionGuard(retention, time.Now, steadyClock())
		trim, watch := time.NewTicker(time.Hour), time.NewTicker(retentionWatchEvery)
		defer trim.Stop()
		defer watch.Stop()
		s.trimIfSafe(ctx, retention, guard, true)
		for {
			select {
			case <-ctx.Done():
				return
			case <-watch.C:
				guard.observe()
			case <-trim.C:
				s.trimIfSafe(ctx, retention, guard, false)
			}
		}
	}()
}

// trimIfSafe runs one trim unless the clock was stepped within the last retention period.
func (s *GPIOService) trimIfSafe(ctx context.Context, retention time.Duration, g *retentionGuard, first bool) {
	g.observe()
	if !g.safe() {
		s.logger.Warn("GPIO readings are not trimmed for now: the clock was stepped, and readings stamped before the step may be newer than they look")
		return
	}
	n, err := s.CleanupOldReadingsContext(ctx, retention)
	if first && err == nil {
		s.logger.Infof(`GPIO readings older than %s (before %s) were trimmed: %d deleted. Each device keeps its newest reading, and a reading is stored only when the value changes. Set gpio.retention_period to "0" to keep everything.`,
			retention, time.Now().Add(-retention).UTC().Format(time.RFC3339), n)
	}
}

// retentionWatchEvery is how often the guard compares the wall clock with the steady one.
const retentionWatchEvery = time.Minute

// retentionStepSlack is how far the two clocks may drift apart between two looks before it counts as a step.
const retentionStepSlack = time.Minute

// steadyClock returns the time since now on the process's monotonic clock.
func steadyClock() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// retentionGuard keeps readings from being deleted because of a clock step. A Pi without a battery clock can stamp
// readings with a date weeks old and then step to the right one: those readings then look older than the retention
// period though they were taken minutes ago, and a trim would delete them for good. Once a step is seen (the wall
// clock moved by a different amount than the steady one) nothing is trimmed for one retention period, by which time
// every reading stamped before the step really is that old. A late trim does no harm.
type retentionGuard struct {
	retention time.Duration
	wall      func() time.Time
	mono      func() time.Duration

	lastWall  time.Time
	lastMono  time.Duration
	quietTill time.Duration // steady-clock reading before which nothing is trimmed
	stepped   bool
}

func newRetentionGuard(retention time.Duration, wall func() time.Time, mono func() time.Duration) *retentionGuard {
	return &retentionGuard{retention: retention, wall: wall, mono: mono, lastWall: wall(), lastMono: mono()}
}

// observe compares how far the wall clock and the steady clock moved since the last look.
func (g *retentionGuard) observe() {
	wall, mono := g.wall(), g.mono()
	moved, steady := wall.Sub(g.lastWall), mono-g.lastMono
	if moved-steady > retentionStepSlack || steady-moved > retentionStepSlack {
		g.stepped, g.quietTill = true, mono+g.retention
	}
	g.lastWall, g.lastMono = wall, mono
}

// safe says whether a trim may run now.
func (g *retentionGuard) safe() bool { return !g.stepped || g.mono() >= g.quietTill }

// retentionBatch is how many rows one delete removes, so a large first clean-up
// does not hold the database for long.
const retentionBatch = 1000

// CleanupOldReadings removes GPIO readings older than the specified duration,
// except that every device keeps its newest reading however old it is.
func (s *GPIOService) CleanupOldReadings(olderThan time.Duration) (int64, error) {
	return s.CleanupOldReadingsContext(context.Background(), olderThan)
}

// CleanupOldReadingsContext is CleanupOldReadings in batches, stopping between
// batches when ctx ends.
func (s *GPIOService) CleanupOldReadingsContext(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoffTime := time.Now().Add(-olderThan)
	var total int64
	for ctx.Err() == nil {
		var ids []uint
		// A row goes only if the same device has a newer one (the id breaks ties).
		if err := s.db.DB().Raw(`SELECT r.id FROM gpio_readings r WHERE r.timestamp < ? AND EXISTS (
			SELECT 1 FROM gpio_readings n WHERE n.device_id = r.device_id
			AND (n.timestamp > r.timestamp OR (n.timestamp = r.timestamp AND n.id > r.id))) LIMIT ?`,
			cutoffTime, retentionBatch).Scan(&ids).Error; err != nil {
			s.logger.WithError(err).Error("Failed to cleanup old GPIO readings")
			return total, errors.Wrapf(err, "failed to cleanup old GPIO readings")
		}
		if len(ids) == 0 {
			break
		}
		res := s.db.DB().Where("id IN ?", ids).Delete(&models.GPIOReading{})
		if res.Error != nil {
			s.logger.WithError(res.Error).Error("Failed to cleanup old GPIO readings")
			return total, errors.Wrapf(res.Error, "failed to cleanup old GPIO readings")
		}
		total += res.RowsAffected
	}
	if total > 0 {
		s.logger.WithFields(map[string]interface{}{"deleted_count": total, "cutoff_time": cutoffTime}).Debug("Cleaned up old GPIO readings")
	}
	return total, ctx.Err()
}
