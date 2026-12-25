package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func devicesNode(t *testing.T, withLspci bool) sysEnv {
	t.Helper()
	bins := []string{}
	cmds := map[string]string{}
	if withLspci {
		bins = append(bins, "lspci")
		cmds["lspci -mm -D"] = "0000:00:02.0 \"VGA compatible controller\" \"Intel Corporation\" \"HD Graphics\" -r07 \"Dell\" \"X\"\n0000:00:1f.2 \"SATA controller\" \"Intel Corporation\" \"AHCI\"\n"
	}
	e := fakeEnv(t, bins, cmds)
	root := e.fs.root
	writeFile(t, root, "sys/bus/usb/devices/1-1/idVendor", "0bda\n")
	writeFile(t, root, "sys/bus/usb/devices/1-1/idProduct", "8153\n")
	writeFile(t, root, "sys/bus/usb/devices/1-1/manufacturer", "Realtek\n")
	writeFile(t, root, "sys/bus/usb/devices/1-1/product", "USB 10/100/1000 LAN\n")
	writeFile(t, root, "sys/bus/usb/devices/1-1/speed", "480\n")
	writeFile(t, root, "sys/bus/usb/devices/1-1:1.0/bInterfaceClass", "ff\n") // an interface: no ID of its own
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sys/bus/usb/drivers/r8152"), 0o755))
	require.NoError(t, os.Symlink("../../../../bus/usb/drivers/r8152", filepath.Join(root, "sys/bus/usb/devices/1-1:1.0/driver")))
	writeFile(t, root, "sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
	writeFile(t, root, "sys/bus/pci/devices/0000:00:02.0/device", "0x5912\n")
	writeFile(t, root, "sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
	writeFile(t, root, "sys/bus/pci/devices/0000:00:1f.2/vendor", "0x8086\n")
	return e
}

func TestUSBDevicesAreListedOnceWithTheDriversOfTheirInterfaces(t *testing.T) {
	r := collectDevices(context.Background(), devicesNode(t, false))
	require.True(t, r.UsbKnown)
	require.Len(t, r.Usb, 1, "the interface is not a device of its own")
	u := r.Usb[0]
	assert.Equal(t, "1-1", u.Path)
	assert.Equal(t, "0bda", u.VendorId)
	assert.Equal(t, "USB 10/100/1000 LAN", u.Product)
	assert.Equal(t, "r8152", u.Driver)
}

func TestPCIDevicesCarryTheirIDsAndTakeNamesFromLspciWhenItIsThere(t *testing.T) {
	r := collectDevices(context.Background(), devicesNode(t, true))
	require.True(t, r.PciKnown)
	require.Len(t, r.Pci, 2)
	g := r.Pci[0]
	assert.Equal(t, "0000:00:02.0", g.Address)
	assert.Equal(t, "8086", g.VendorId)
	assert.Equal(t, "5912", g.DeviceId)
	assert.Equal(t, "030000", g.ClassCode)
	assert.Equal(t, "VGA compatible controller", g.ClassName)
	assert.Equal(t, "Intel Corporation", g.VendorName)
	assert.Equal(t, "HD Graphics", g.DeviceName)
	assert.Empty(t, r.Warnings)

	r = collectDevices(context.Background(), devicesNode(t, false))
	assert.Empty(t, r.Pci[0].VendorName)
	assert.NotEmpty(t, r.Warnings, "numbers only, and it says so")
}

func TestANodeWithNeitherBusSaysSo(t *testing.T) {
	r := collectDevices(context.Background(), fakeEnv(t, nil, nil))
	assert.False(t, r.UsbKnown)
	assert.False(t, r.PciKnown)
	assert.NotEmpty(t, r.Warnings)
}

// The real sysfs of the machine running the tests: whatever it has must be read without an error and with IDs.
func TestTheRealSysfsIsReadable(t *testing.T) {
	if !pathExists(sysPCIDevices) {
		t.Skip("no PCI bus on this machine")
	}
	r := collectDevices(context.Background(), realSysEnv())
	require.True(t, r.PciKnown)
	for _, p := range r.Pci {
		assert.NotEmpty(t, p.Address)
		assert.NotEmpty(t, p.VendorId, p.Address)
	}
}

func TestTextAUsbDeviceChoosesForItselfIsCleanedAndClipped(t *testing.T) {
	hostile := "Evil\nDevice\x00\x1b[31m\u202eelbisiv\u2066x\u2069\u200bZ\ufeff\u2028end" + strings.Repeat("A", 500) + "\xff"
	e := devicesNode(t, false)
	writeFile(t, e.fs.root, "sys/bus/usb/devices/1-1/product", hostile)
	writeFile(t, e.fs.root, "sys/bus/usb/devices/1-1/manufacturer", "\u202e"+hostile)
	r := collectDevices(context.Background(), e)
	require.Len(t, r.Usb, 1)
	for _, s := range []string{r.Usb[0].Product, r.Usb[0].Manufacturer} {
		assert.LessOrEqual(t, len([]rune(s)), 128)
		assert.NotEqual(t, "", s)
		for _, c := range s {
			assert.False(t, unicode.IsControl(c) || unicode.Is(unicode.Cf, c) || unicode.Is(unicode.Zl, c) || c == utf8.RuneError, "%q", c)
		}
	}
	assert.True(t, strings.HasPrefix(r.Usb[0].Product, "Evil Device [31m"), r.Usb[0].Product)
}

func TestCleanShownKeepsOrdinaryTextAndSquashesBlanks(t *testing.T) {
	assert.Equal(t, "USB 10/100/1000 LAN", cleanShown("  USB   10/100/1000\tLAN \n", 0))
	assert.Equal(t, "Zürich Ü 日本", cleanShown("Zürich Ü 日本", 0))
	assert.Equal(t, "", cleanShown("\u202e\u200b\n", 0))
	assert.Equal(t, "abc", cleanShown("abcdef", 3))
	assert.Equal(t, "a b", cleanShown("a\xffb", 0))
}
