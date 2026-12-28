package agent

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/pkg/gpio"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// GPIOService implements the PiAgent GPIO gRPC service
type GPIOService struct {
	pb.UnimplementedPiAgentServiceServer
	controller *gpio.Controller
	logger     logger.Interface
	started    time.Time
}

// NewGPIOService creates a new GPIO service instance
func NewGPIOService(logger logger.Interface) (*GPIOService, error) {
	// Create GPIO configuration with secure defaults
	gpioConfig := gpio.DefaultConfig()
	if !gpio.HardwareAvailable() {
		// No GPIO hardware on this host: run against the mock backend so the
		// agent still works on any machine.
		gpioConfig.MockMode = true
		logger.Warn("No GPIO hardware detected, using mock GPIO backend")
	}
	securityConfig := gpio.DefaultSecurityConfig()

	// For agent mode, we can be less restrictive since it's running on the node
	securityConfig.Level = gpio.SecurityLevelPermissive
	securityConfig.RequireUserContext = false // Agent operations are system-level

	// Initialize GPIO controller
	logrusLogger := logrus.New()
	controller := gpio.NewController(gpioConfig, securityConfig, logrusLogger)

	return &GPIOService{
		controller: controller,
		logger:     logger.WithField("component", "gpio-service"),
		started:    time.Now(),
	}, nil
}

// Initialize initializes the GPIO service
func (s *GPIOService) Initialize(ctx context.Context) error {
	s.logger.Info("Initializing GPIO service")

	if err := s.controller.Initialize(ctx); err != nil {
		s.logger.WithError(err).Error("Failed to initialize GPIO controller")
		return fmt.Errorf("failed to initialize GPIO controller: %w", err)
	}

	s.logger.Info("GPIO service initialized successfully")
	return nil
}

// Close shuts down the GPIO service
func (s *GPIOService) Close() error {
	s.logger.Info("Shutting down GPIO service")

	if err := s.controller.Close(); err != nil {
		s.logger.WithError(err).Error("Failed to close GPIO controller")
		return fmt.Errorf("failed to close GPIO controller: %w", err)
	}

	s.logger.Info("GPIO service shut down successfully")
	return nil
}

// ConfigureGPIOPin configures a GPIO pin
func (s *GPIOService) ConfigureGPIOPin(ctx context.Context, req *pb.ConfigureGPIOPinRequest) (*pb.ConfigureGPIOPinResponse, error) {
	s.logger.WithFields(map[string]interface{}{
		"pin":       req.Pin,
		"direction": req.Direction.String(),
		"pull_mode": req.PullMode.String(),
	}).Info("Configuring GPIO pin")

	// Convert protobuf types to internal types
	config := gpio.PinConfig{
		Pin:       int(req.Pin),
		Direction: convertDirection(req.Direction),
		PullMode:  convertPullMode(req.PullMode),
	}

	// Handle PWM configuration if provided
	if req.PwmFrequency > 0 {
		config.PWMFrequency = int(req.PwmFrequency)
		config.PWMDutyCycle = int(req.PwmDutyCycle)
	}

	// Configure the pin (using empty userID for system operations)
	if err := s.controller.ConfigurePin(config, "agent"); err != nil {
		s.logger.WithError(err).WithField("pin", req.Pin).Error("Failed to configure GPIO pin")
		return &pb.ConfigureGPIOPinResponse{
			Success: false,
			Message: fmt.Sprintf("Failed to configure pin: %v", err),
		}, nil
	}

	return &pb.ConfigureGPIOPinResponse{
		Success:      true,
		Message:      "Pin configured successfully",
		ConfiguredAt: timestamppb.Now(),
	}, nil
}

// ReadGPIOPin reads a GPIO pin value
func (s *GPIOService) ReadGPIOPin(ctx context.Context, req *pb.ReadGPIOPinRequest) (*pb.ReadGPIOPinResponse, error) {
	s.logger.WithField("pin", req.Pin).Debug("Reading GPIO pin")

	value, err := s.controller.ReadPin(int(req.Pin), "agent")
	if err != nil {
		s.logger.WithError(err).WithField("pin", req.Pin).Error("Failed to read GPIO pin")
		return nil, fmt.Errorf("failed to read pin %d: %w", req.Pin, err)
	}

	return &pb.ReadGPIOPinResponse{
		Pin:       req.Pin,
		Value:     int32(value),
		Timestamp: timestamppb.Now(),
	}, nil
}

// WriteGPIOPin writes a value to a GPIO pin
func (s *GPIOService) WriteGPIOPin(ctx context.Context, req *pb.WriteGPIOPinRequest) (*pb.WriteGPIOPinResponse, error) {
	s.logger.WithFields(map[string]interface{}{
		"pin":   req.Pin,
		"value": req.Value,
	}).Debug("Writing GPIO pin")

	value := gpio.Low
	if req.Value > 0 {
		value = gpio.High
	}

	if err := s.controller.WritePin(int(req.Pin), value, "agent"); err != nil {
		s.logger.WithError(err).WithFields(map[string]interface{}{
			"pin":   req.Pin,
			"value": req.Value,
		}).Error("Failed to write GPIO pin")
		return nil, fmt.Errorf("failed to write pin %d: %w", req.Pin, err)
	}

	return &pb.WriteGPIOPinResponse{
		Pin:       req.Pin,
		Value:     req.Value,
		Timestamp: timestamppb.Now(),
	}, nil
}

// SetGPIOPWM configures PWM on a GPIO pin
func (s *GPIOService) SetGPIOPWM(ctx context.Context, req *pb.SetGPIOPWMRequest) (*pb.SetGPIOPWMResponse, error) {
	s.logger.WithFields(map[string]interface{}{
		"pin":        req.Pin,
		"frequency":  req.Frequency,
		"duty_cycle": req.DutyCycle,
	}).Info("Setting GPIO PWM")

	if err := s.controller.SetPWM(int(req.Pin), int(req.Frequency), int(req.DutyCycle), "agent"); err != nil {
		s.logger.WithError(err).WithFields(map[string]interface{}{
			"pin":        req.Pin,
			"frequency":  req.Frequency,
			"duty_cycle": req.DutyCycle,
		}).Error("Failed to set GPIO PWM")
		return &pb.SetGPIOPWMResponse{
			Success: false,
			Message: fmt.Sprintf("Failed to set PWM: %v", err),
			Pin:     req.Pin,
		}, nil
	}

	return &pb.SetGPIOPWMResponse{
		Success:      true,
		Message:      "PWM configured successfully",
		Pin:          req.Pin,
		Frequency:    req.Frequency,
		DutyCycle:    req.DutyCycle,
		ConfiguredAt: timestamppb.Now(),
	}, nil
}

// ListConfiguredPins returns all configured GPIO pins
func (s *GPIOService) ListConfiguredPins(ctx context.Context, req *pb.ListConfiguredPinsRequest) (*pb.ListConfiguredPinsResponse, error) {
	s.logger.Debug("Listing configured GPIO pins")

	pins, err := s.controller.ListConfiguredPins()
	if err != nil {
		s.logger.WithError(err).Error("Failed to list configured pins")
		return nil, fmt.Errorf("failed to list configured pins: %w", err)
	}

	pbPins := make([]*pb.GPIOPinState, len(pins))
	for i, pin := range pins {
		pbPins[i] = &pb.GPIOPinState{
			Pin:         int32(pin.Pin),
			Direction:   convertDirectionToPB(pin.Direction),
			PullMode:    convertPullModeToPB(pin.PullMode),
			Value:       int32(pin.Value),
			LastUpdated: timestamppb.New(pin.Timestamp),
		}
	}

	return &pb.ListConfiguredPinsResponse{
		Pins: pbPins,
	}, nil
}

// AgentHealth returns the health status of the agent
func (s *GPIOService) AgentHealth(ctx context.Context, req *pb.AgentHealthRequest) (*pb.AgentHealthResponse, error) {
	status := "ok"
	gpioAvailable := s.controller.IsAvailable()

	if !gpioAvailable {
		status = "gpio_unavailable"
	}

	return &pb.AgentHealthResponse{
		Status:        status,
		Timestamp:     timestamppb.Now(),
		Version:       buildVersion(),
		Uptime:        time.Since(s.started).Round(time.Second).String(),
		GpioAvailable: gpioAvailable,
	}, nil
}

// buildVersion is the module version this binary was built from, or "dev".
func buildVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

// GetSystemInfo returns system information measured on this machine.
func (s *GPIOService) GetSystemInfo(ctx context.Context, req *pb.GetSystemInfoRequest) (*pb.GetSystemInfoResponse, error) {
	resp := &pb.GetSystemInfoResponse{
		Platform:     runtime.GOOS,
		Architecture: runtime.GOARCH,
		CpuCores:     int32(runtime.NumCPU()),
		Timestamp:    timestamppb.Now(),
	}
	if info, err := host.InfoWithContext(ctx); err == nil {
		resp.Hostname = info.Hostname
		resp.KernelVersion = info.KernelVersion
	}
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		resp.MemoryTotal = int64(vm.Total)
		resp.MemoryAvailable = int64(vm.Available)
	}
	if avg, err := load.AvgWithContext(ctx); err == nil {
		resp.LoadAverage_1M, resp.LoadAverage_5M, resp.LoadAverage_15M = float32(avg.Load1), float32(avg.Load5), float32(avg.Load15)
	}
	return resp, nil
}

// Helper functions to convert between protobuf and internal types

func convertDirection(dir pb.AgentGPIODirection) gpio.PinDirection {
	switch dir {
	case pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_INPUT:
		return gpio.DirectionInput
	case pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_OUTPUT:
		return gpio.DirectionOutput
	default:
		return gpio.DirectionInput
	}
}

func convertPullMode(pull pb.AgentGPIOPullMode) gpio.PullMode {
	switch pull {
	case pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_NONE:
		return gpio.PullNone
	case pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_UP:
		return gpio.PullUp
	case pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_DOWN:
		return gpio.PullDown
	default:
		return gpio.PullNone
	}
}

func convertDirectionToPB(dir gpio.PinDirection) pb.AgentGPIODirection {
	switch dir {
	case gpio.DirectionInput:
		return pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_INPUT
	case gpio.DirectionOutput:
		return pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_OUTPUT
	default:
		return pb.AgentGPIODirection_AGENT_GPIO_DIRECTION_UNSPECIFIED
	}
}

func convertPullModeToPB(pull gpio.PullMode) pb.AgentGPIOPullMode {
	switch pull {
	case gpio.PullNone:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_NONE
	case gpio.PullUp:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_UP
	case gpio.PullDown:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_DOWN
	default:
		return pb.AgentGPIOPullMode_AGENT_GPIO_PULL_MODE_UNSPECIFIED
	}
}
