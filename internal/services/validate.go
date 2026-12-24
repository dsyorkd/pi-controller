package services

import (
	"fmt"
	"net"

	"github.com/dsyorkd/pi-controller/internal/models"
)

// The request structs carry `validate:` tags for documentation, but nothing
// reads them, so the rules live here and run before anything is stored.

func invalid(format string, args ...interface{}) error {
	return fmt.Errorf("%w: "+format, append([]interface{}{ErrInvalidInput}, args...)...)
}

func checkName(kind, name string) error {
	if !nodeNamePattern.MatchString(name) {
		return invalid("%s must be 1-63 characters of letters, digits, dots, hyphens or underscores", kind)
	}
	return nil
}

func checkIP(ip string) error {
	if net.ParseIP(ip) == nil {
		return invalid("ip_address %q is not an IP address", ip)
	}
	return nil
}

func checkMAC(mac string) error {
	if _, err := net.ParseMAC(mac); err != nil {
		return invalid("mac_address %q is not a MAC address", mac)
	}
	return nil
}

func checkRole(r models.NodeRole) error {
	if r != models.NodeRoleMaster && r != models.NodeRoleWorker {
		return invalid("role must be master or worker")
	}
	return nil
}

func checkStatus(s models.NodeStatus) error {
	switch s {
	case models.NodeStatusDiscovered, models.NodeStatusProvisioning, models.NodeStatusReady,
		models.NodeStatusNotReady, models.NodeStatusMaintenance, models.NodeStatusFailed, models.NodeStatusUnknown:
		return nil
	}
	return invalid("status %q is not a node status", s)
}

func checkLen(field, v string, max int) error {
	if len(v) > max {
		return invalid("%s is longer than %d characters", field, max)
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func (r CreateNodeRequest) validate() error {
	return firstErr(
		checkName("name", r.Name), checkIP(r.IPAddress), checkMAC(r.MACAddress), checkRole(r.Role),
		checkLen("architecture", r.Architecture, 50), checkLen("model", r.Model, 100), checkLen("serial_number", r.SerialNumber, 100),
		checkPositive("cpu_cores", int64(r.CPUCores), false), checkPositive("memory", r.Memory, false),
	)
}

func checkPositive(field string, v int64, required bool) error {
	// Zero means "not reported yet" unless the field is required.
	if v < 1 && (required || v != 0) {
		return invalid("%s must be at least 1", field)
	}
	return nil
}

func (r UpdateNodeRequest) validate() error {
	var errs []error
	if r.Name != nil {
		errs = append(errs, checkName("name", *r.Name))
	}
	if r.IPAddress != nil {
		errs = append(errs, checkIP(*r.IPAddress))
	}
	if r.MACAddress != nil {
		errs = append(errs, checkMAC(*r.MACAddress))
	}
	if r.Status != nil {
		errs = append(errs, checkStatus(*r.Status))
	}
	if r.Role != nil {
		errs = append(errs, checkRole(*r.Role))
	}
	for field, v := range map[string]*string{
		"architecture": r.Architecture, "model": r.Model, "serial_number": r.SerialNumber, "os_version": r.OSVersion,
		"kernel_version": r.KernelVersion, "kube_version": r.KubeVersion, "node_name": r.NodeName,
	} {
		if v != nil {
			errs = append(errs, checkLen(field, *v, 100))
		}
	}
	if r.CPUCores != nil {
		errs = append(errs, checkPositive("cpu_cores", int64(*r.CPUCores), true))
	}
	if r.Memory != nil {
		errs = append(errs, checkPositive("memory", *r.Memory, true))
	}
	return firstErr(errs...)
}

func checkDirection(d models.GPIODirection) error {
	if d != models.GPIODirectionInput && d != models.GPIODirectionOutput {
		return invalid("direction must be input or output")
	}
	return nil
}

func checkPull(p models.GPIOPullMode) error {
	switch p {
	case "", models.GPIOPullNone, models.GPIOPullUp, models.GPIOPullDown:
		return nil
	}
	return invalid("pull_mode must be none, up or down")
}

func (r CreateGPIODeviceRequest) validate() error {
	if r.PinNumber < 0 || r.PinNumber > 40 {
		return invalid("pin_number must be between 0 and 40")
	}
	switch r.DeviceType {
	case "", models.GPIODeviceTypeDigital, models.GPIODeviceTypeAnalog, models.GPIODeviceTypePWM, models.GPIODeviceTypeSPI, models.GPIODeviceTypeI2C:
	default:
		return invalid("device_type is not a known type")
	}
	return firstErr(checkLen("name", r.Name, 100), checkNonEmpty("name", r.Name), checkLen("description", r.Description, 500),
		checkDirection(r.Direction), checkPull(r.PullMode))
}

func checkNonEmpty(field, v string) error {
	if v == "" {
		return invalid("%s is required", field)
	}
	return nil
}

func (r UpdateGPIODeviceRequest) validate() error {
	var errs []error
	if r.Name != nil {
		errs = append(errs, checkNonEmpty("name", *r.Name), checkLen("name", *r.Name, 100))
	}
	if r.Description != nil {
		errs = append(errs, checkLen("description", *r.Description, 500))
	}
	if r.Direction != nil {
		errs = append(errs, checkDirection(*r.Direction))
	}
	if r.PullMode != nil {
		errs = append(errs, checkPull(*r.PullMode))
	}
	if r.Status != nil {
		switch *r.Status {
		case models.GPIOStatusActive, models.GPIOStatusInactive, models.GPIOStatusError:
		default:
			errs = append(errs, invalid("status must be active, inactive or error"))
		}
	}
	return firstErr(errs...)
}
