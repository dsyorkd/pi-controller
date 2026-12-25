package agent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// USB and PCI devices: what is plugged in or soldered on, and which driver has each. Read only, from sysfs. Names
// come from the device itself (USB strings) or from lspci when it is installed; otherwise the numeric IDs are shown.

const (
	sysUSBDevices = "/sys/bus/usb/devices"
	sysPCIDevices = "/sys/bus/pci/devices"
	lspci         = "lspci"
	maxDevices    = 300
)

var lspciField = regexp.MustCompile(`"([^"]*)"`)

func sysfsString(e sysEnv, dir, name string) string {
	b, err := os.ReadFile(e.fs.path(filepath.Join(dir, name)))
	if err != nil {
		return ""
	}
	return cleanShown(string(b), 0)
}

func driverName(e sysEnv, dir string) string {
	t, err := os.Readlink(e.fs.path(filepath.Join(dir, "driver")))
	if err != nil {
		return ""
	}
	return cleanShown(filepath.Base(t), 0)
}

func readUSB(e sysEnv) (list []*pb.UsbDevice, truncated bool) {
	ents, err := os.ReadDir(e.fs.path(sysUSBDevices))
	if err != nil {
		return nil, false
	}
	for _, en := range ents {
		dir := filepath.Join(sysUSBDevices, en.Name())
		vid := sysfsString(e, dir, "idVendor")
		if vid == "" { // an interface (1-1:1.0) has no ID of its own; only devices are listed
			continue
		}
		if len(list) >= maxDevices {
			return list, true
		}
		list = append(list, &pb.UsbDevice{
			Path: cleanShown(en.Name(), 0), VendorId: vid, ProductId: sysfsString(e, dir, "idProduct"),
			Manufacturer: sysfsString(e, dir, "manufacturer"), Product: sysfsString(e, dir, "product"),
			Speed: sysfsString(e, dir, "speed"), DeviceClass: sysfsString(e, dir, "bDeviceClass"),
			Driver: usbInterfaceDrivers(e, en.Name()),
		})
	}
	return list, false
}

// usbInterfaceDrivers names the drivers bound to a device's interfaces (a USB device has its drivers on those).
func usbInterfaceDrivers(e sysEnv, dev string) string {
	ents, err := os.ReadDir(e.fs.path(sysUSBDevices))
	if err != nil {
		return ""
	}
	seen := map[string]bool{}
	var out []string
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), dev+":") {
			if d := driverName(e, filepath.Join(sysUSBDevices, en.Name())); d != "" && !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

// lspciNames reads `lspci -mm -D` into names per address; it is only a nicety, so a failure gives none.
func lspciNames(ctx context.Context, e sysEnv) map[string][3]string {
	names := map[string][3]string{}
	if !e.has(lspci) {
		return names
	}
	out, err := e.run(ctx, lspci, "-mm", "-D")
	if err != nil {
		return names
	}
	for _, l := range strings.Split(string(out), "\n") {
		addr, rest, ok := strings.Cut(strings.TrimSpace(l), " ")
		if !ok {
			continue
		}
		f := lspciField.FindAllStringSubmatch(rest, -1)
		if len(f) >= 3 {
			names[addr] = [3]string{cleanShown(f[0][1], 0), cleanShown(f[1][1], 0), cleanShown(f[2][1], 0)} // class, vendor, device
		}
	}
	return names
}

func readPCI(ctx context.Context, e sysEnv) (list []*pb.PciDevice, truncated bool) {
	ents, err := os.ReadDir(e.fs.path(sysPCIDevices))
	if err != nil {
		return nil, false
	}
	names := lspciNames(ctx, e)
	for _, en := range ents {
		if len(list) >= maxDevices {
			return list, true
		}
		dir := filepath.Join(sysPCIDevices, en.Name())
		n := names[en.Name()]
		list = append(list, &pb.PciDevice{
			Address: cleanShown(en.Name(), 0), VendorId: strings.TrimPrefix(sysfsString(e, dir, "vendor"), "0x"), DeviceId: strings.TrimPrefix(sysfsString(e, dir, "device"), "0x"),
			ClassCode: strings.TrimPrefix(sysfsString(e, dir, "class"), "0x"), Driver: driverName(e, dir),
			ClassName: n[0], VendorName: n[1], DeviceName: n[2],
		})
	}
	return list, false
}

func collectDevices(ctx context.Context, e sysEnv) *pb.GetDevicesResponse {
	r := &pb.GetDevicesResponse{}
	var t1, t2 bool
	r.Usb, t1 = readUSB(e)
	r.Pci, t2 = readPCI(ctx, e)
	r.Truncated = t1 || t2
	r.UsbKnown = pathExists(e.fs.path(sysUSBDevices))
	r.PciKnown = pathExists(e.fs.path(sysPCIDevices))
	if !r.UsbKnown && !r.PciKnown {
		r.Warnings = append(r.Warnings, "this node shows neither a USB nor a PCI bus under /sys/bus")
	}
	if r.PciKnown && !e.has(lspci) {
		r.Warnings = append(r.Warnings, "lspci is not installed, so PCI devices are shown by number only")
	}
	return r
}

func (s *AgentService) GetDevices(ctx context.Context, _ *pb.GetDevicesRequest) (*pb.GetDevicesResponse, error) {
	return collectDevices(ctx, realSysEnv()), nil
}
