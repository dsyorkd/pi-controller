package agent

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// ---- a FAT image builder, enough for the top folder

func lfnChecksum(short []byte) byte {
	var sum byte
	for _, c := range short {
		sum = (sum>>1 | sum<<7) + c
	}
	return sum
}

// fatEntries makes directory entries for the names: an 8.3 entry where the name fits, a long name otherwise.
func fatEntries(names []string, seed int) []byte {
	var out []byte
	for i, n := range names {
		base, ext, _ := strings.Cut(n, ".")
		fits := len(base) <= 8 && len(ext) <= 3 && n == strings.ToUpper(n)
		short := make([]byte, 11)
		for j := range short {
			short[j] = ' '
		}
		if fits {
			copy(short[0:8], strings.ToUpper(base))
			copy(short[8:11], strings.ToUpper(ext))
		} else {
			copy(short[0:8], []byte("LONG~"+string(rune('1'+i+seed))))
			copy(short[8:11], strings.ToUpper(ext))
			u := append(utf16.Encode([]rune(n)), 0)
			for len(u)%13 != 0 {
				u = append(u, 0xFFFF)
			}
			parts := len(u) / 13
			for p := parts; p >= 1; p-- {
				e := make([]byte, 32)
				e[0] = byte(p)
				if p == parts {
					e[0] |= 0x40
				}
				e[11], e[13] = 0x0F, lfnChecksum(short)
				chunk := u[(p-1)*13 : p*13]
				k := 0
				for _, r := range [][2]int{{1, 11}, {14, 26}, {28, 32}} {
					for j := r[0]; j < r[1]; j += 2 {
						binary.LittleEndian.PutUint16(e[j:], chunk[k])
						k++
					}
				}
				out = append(out, e...)
			}
		}
		e := make([]byte, 32)
		copy(e, short)
		e[11] = 0x20
		out = append(out, e...)
	}
	return out
}

// writeFat32 writes a sparse FAT32 image whose top folder holds names.
func writeFat32(t *testing.T, path string, names ...string) {
	t.Helper()
	const total, reserved, fatSz = 70000, 32, 547
	bs := make([]byte, 512)
	binary.LittleEndian.PutUint16(bs[11:], 512)
	bs[13] = 1
	binary.LittleEndian.PutUint16(bs[14:], reserved)
	bs[16] = 1
	binary.LittleEndian.PutUint32(bs[32:], total)
	binary.LittleEndian.PutUint32(bs[36:], fatSz)
	binary.LittleEndian.PutUint32(bs[44:], 2)
	bs[510], bs[511] = 0x55, 0xAA
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.Truncate(total*512))
	_, err = f.WriteAt(bs, 0)
	require.NoError(t, err)
	eoc := make([]byte, 12)
	binary.LittleEndian.PutUint32(eoc[0:], 0x0FFFFFF8)
	binary.LittleEndian.PutUint32(eoc[4:], 0x0FFFFFFF)
	binary.LittleEndian.PutUint32(eoc[8:], 0x0FFFFFFF) // cluster 2: the top folder ends there
	_, err = f.WriteAt(eoc, reserved*512)
	require.NoError(t, err)
	_, err = f.WriteAt(fatEntries(names, 0), (reserved+fatSz)*512)
	require.NoError(t, err)
}

// writeFat16 writes a small FAT16 image with a fixed top folder.
func writeFat16(t *testing.T, path string, names ...string) {
	t.Helper()
	const total, reserved, fatSz, rootEnt = 20000, 1, 79, 512
	bs := make([]byte, 512)
	binary.LittleEndian.PutUint16(bs[11:], 512)
	bs[13] = 1
	binary.LittleEndian.PutUint16(bs[14:], reserved)
	bs[16] = 1
	binary.LittleEndian.PutUint16(bs[17:], rootEnt)
	binary.LittleEndian.PutUint16(bs[19:], total)
	binary.LittleEndian.PutUint16(bs[22:], fatSz)
	bs[510], bs[511] = 0x55, 0xAA
	img := make([]byte, total*512)
	copy(img, bs)
	copy(img[(reserved+fatSz)*512:], fatEntries(names, 0))
	require.NoError(t, os.WriteFile(path, img, 0o600))
}

func TestFatTopNamesReadsShortAndLongNames(t *testing.T) {
	dir := t.TempDir()
	for name, write := range map[string]func(*testing.T, string, ...string){"fat32": writeFat32, "fat16": writeFat16} {
		p := filepath.Join(dir, name)
		write(t, p, "CMDLINE.TXT", "config.txt", "kernel_2712.img", "kernel8.img")
		f, err := os.Open(p)
		require.NoError(t, err)
		got, err := fatTopNames(f)
		_ = f.Close()
		require.NoError(t, err, name)
		assert.ElementsMatch(t, []string{"CMDLINE.TXT", "config.txt", "kernel_2712.img", "kernel8.img"}, got, name)
		assert.True(t, hasBootFiles(got), name)
	}
}

func TestFatTopNamesRefusesWhatIsNotFat(t *testing.T) {
	p := filepath.Join(t.TempDir(), "ext4")
	require.NoError(t, os.WriteFile(p, make([]byte, 4096), 0o600))
	f, err := os.Open(p)
	require.NoError(t, err)
	defer f.Close()
	_, err = fatTopNames(f)
	assert.ErrorIs(t, err, errNotFAT)
}

func TestParseBootOrderReadsFromTheRightUntilStopOrRestart(t *testing.T) {
	cases := map[string][]string{
		"0xf41":   {"sd", "usb"},
		"0xf461":  {"sd", "nvme", "usb"},
		"0xf21":   {"sd", "network"},
		"0x2":     {"network"},
		"0xf4e1":  {"sd"},
		"0xf0411": {"sd", "usb"},
		"0xf441":  {"sd", "usb"},
	}
	for in, want := range cases {
		got, err := parseBootOrder(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"0xf", "0x0", "0xf91", "0xf81"} {
		_, err := parseBootOrder(bad)
		assert.Error(t, err, bad)
	}
}

// ---- a Raspberry Pi in a temporary folder

type piRig struct {
	t   *testing.T
	env sysEnv
}

func newPiRig(t *testing.T, order string) *piRig {
	t.Helper()
	cmds := map[string]string{}
	if order != "" {
		cmds["vcgencmd bootloader_config"] = "[all]\nBOOT_UART=0\nBOOT_ORDER=" + order + "\nNET_INSTALL_ENABLED=1\n"
	}
	e := fakeEnv(t, []string{"vcgencmd"}, cmds)
	r := &piRig{t: t, env: e}
	r.write("/proc/device-tree/model", "Raspberry Pi 4 Model B Rev 1.5\x00")
	r.write("/proc/self/mounts", "")
	return r
}

func (r *piRig) write(p, s string) {
	r.t.Helper()
	full := r.env.fs.path(p)
	require.NoError(r.t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(r.t, os.WriteFile(full, []byte(s), 0o644))
}

// disk adds a disk with one partition; boot is the top folder's names, or nil for a partition that is not FAT.
func (r *piRig) disk(name string, usb bool, boot []string) string {
	r.t.Helper()
	bus := "platform/soc/mmc"
	if usb {
		bus = "pci0000:00/usb1/1-1"
	}
	part := name + "p1"
	if !strings.HasPrefix(name, "mmcblk") && !strings.HasPrefix(name, "nvme") {
		part = name + "1"
	}
	root := r.env.fs.root
	devDir := filepath.Join(root, "sys/devices", bus, "block", name)
	require.NoError(r.t, os.MkdirAll(filepath.Join(devDir, part), 0o755))
	require.NoError(r.t, os.MkdirAll(filepath.Join(root, "sys/block"), 0o755))
	require.NoError(r.t, os.MkdirAll(filepath.Join(root, "sys/class/block"), 0o755))
	require.NoError(r.t, os.Symlink("../devices/"+bus+"/block/"+name, filepath.Join(root, "sys/block", name)))
	require.NoError(r.t, os.Symlink("../../devices/"+bus+"/block/"+name+"/"+part, filepath.Join(root, "sys/class/block", part)))
	require.NoError(r.t, os.MkdirAll(filepath.Join(root, "dev"), 0o755))
	if boot == nil {
		require.NoError(r.t, os.WriteFile(filepath.Join(root, "dev", part), make([]byte, 4096), 0o600))
	} else {
		writeFat32(r.t, filepath.Join(root, "dev", part), boot...)
	}
	return part
}

func (r *piRig) mountBoot(part string) {
	r.write("/proc/self/mounts", "/dev/"+part+" /boot/firmware vfat rw 0 0\n")
}

func (r *piRig) result() *pb.BootFallbackInfo {
	return collectBootFallback(context.Background(), r.env)
}

var piBootFiles = []string{"cmdline.txt", "config.txt", "kernel8.img", "start4.elf"}

func TestBootFallbackIsYesWhenASecondDiskHoldsBootFiles(t *testing.T) {
	r := newPiRig(t, "0xf41")
	r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
	r.disk("sda", true, piBootFiles)
	got := r.result()
	assert.Equal(t, "yes", got.State, got.Reason)
	assert.Equal(t, "sd", got.StartedFrom)
	assert.Equal(t, []string{"sd", "usb"}, got.Order)
	assert.Equal(t, "0xf41", got.BootOrder)
	assert.Equal(t, []string{"usb sda"}, got.Fallbacks)
	assert.Equal(t, "raspberry-pi", got.Platform)
}

func TestBootFallbackIsNoWhenNothingElseHasBootFiles(t *testing.T) {
	t.Run("only the disk it started from", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		got := r.result()
		assert.Equal(t, "no", got.State, got.Reason)
		assert.Empty(t, got.Fallbacks)
	})
	t.Run("a second disk that is not FAT", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		r.disk("sda", true, nil)
		assert.Equal(t, "no", r.result().State)
	})
	t.Run("a second disk of data without a kernel", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		r.disk("sda", true, []string{"photos.zip", "cmdline.txt"})
		assert.Equal(t, "no", r.result().State)
	})
	t.Run("a boot disk that the order does not try", func(t *testing.T) {
		r := newPiRig(t, "0xf1")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		r.disk("sda", true, piBootFiles)
		assert.Equal(t, "no", r.result().State, "USB is not in the order, so it is no way to start")
	})
}

func TestBootFallbackOnANetworkBootedNode(t *testing.T) {
	t.Run("network only: no fallback", func(t *testing.T) {
		r := newPiRig(t, "0xf2")
		r.write("/proc/self/mounts", "10.0.0.2:/srv/root / nfs4 rw 0 0\n")
		got := r.result()
		assert.Equal(t, "no", got.State, got.Reason)
		assert.Equal(t, "network", got.StartedFrom)
	})
	t.Run("a card with boot files behind the network", func(t *testing.T) {
		r := newPiRig(t, "0xf12")
		r.write("/proc/self/mounts", "10.0.0.2:/srv/root / nfs4 rw 0 0\n")
		r.disk("mmcblk0", false, piBootFiles)
		got := r.result()
		assert.Equal(t, "yes", got.State, got.Reason)
		assert.Equal(t, []string{"sd mmcblk0"}, got.Fallbacks)
	})
	t.Run("an empty card slot", func(t *testing.T) {
		r := newPiRig(t, "0xf12")
		r.write("/proc/self/mounts", "10.0.0.2:/srv/root / nfs4 rw 0 0\n")
		assert.Equal(t, "no", r.result().State)
	})
}

func TestBootFallbackIsUnknownWhenItCannotBeProven(t *testing.T) {
	t.Run("the network is also tried", func(t *testing.T) {
		r := newPiRig(t, "0xf21")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		got := r.result()
		assert.Equal(t, "unknown", got.State)
		assert.Contains(t, got.Reason, "network")
	})
	t.Run("a disk cannot be read", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		part := r.disk("sda", true, piBootFiles)
		require.NoError(t, os.Remove(filepath.Join(r.env.fs.root, "dev", part)))
		got := r.result()
		assert.Equal(t, "unknown", got.State)
		assert.Contains(t, got.Reason, "sda")
	})
	t.Run("not a Raspberry Pi", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.write("/proc/device-tree/model", "")
		got := r.result()
		assert.Equal(t, "unknown", got.State)
		assert.Equal(t, "other", got.Platform)
	})
	t.Run("no vcgencmd", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.env.has = func(string) bool { return false }
		assert.Equal(t, "unknown", r.result().State)
	})
	t.Run("vcgencmd fails", func(t *testing.T) {
		assert.Equal(t, "unknown", newPiRig(t, "").result().State)
	})
	t.Run("the order is not set", func(t *testing.T) {
		r := newPiRig(t, "")
		r.env.run = func(context.Context, string, ...string) ([]byte, error) { return []byte("BOOT_UART=0\n"), nil }
		got := r.result()
		assert.Equal(t, "unknown", got.State)
		assert.Contains(t, got.Reason, "BOOT_ORDER")
	})
	t.Run("a mode that is not known", func(t *testing.T) {
		r := newPiRig(t, "0xf91")
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		assert.Equal(t, "unknown", r.result().State)
	})
	t.Run("where it started from is not known", func(t *testing.T) {
		r := newPiRig(t, "0xf41")
		r.disk("mmcblk0", false, piBootFiles)
		got := r.result()
		assert.Equal(t, "unknown", got.State)
		assert.Empty(t, got.StartedFrom)
	})
}

func TestBootFallbackNeverYesWithoutBootFiles(t *testing.T) {
	// Every outcome that is not "yes" must have no fallbacks listed, and "yes" must name at least one.
	for _, order := range []string{"0xf41", "0xf21", "0xf2", "0xf461"} {
		r := newPiRig(t, order)
		r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
		got := r.result()
		if got.State == "yes" {
			assert.NotEmpty(t, got.Fallbacks, order)
		} else {
			assert.Empty(t, got.Fallbacks, order)
		}
		assert.NotEmpty(t, got.Reason, order)
	}
}

func TestBootFallbackGivesUpOnADiskThatNeverAnswersAndDoesNotPileUpReaders(t *testing.T) {
	r := newPiRig(t, "0xf41")
	r.mountBoot(r.disk("mmcblk0", false, piBootFiles))
	r.disk("sda", true, piBootFiles)
	r.env.statWait = 50 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var reads atomic.Int32
	r.env.readBoot = func(sysEnv, string) (bool, error) {
		reads.Add(1)
		<-release // a stalled USB stick: the read never returns
		return true, nil
	}
	start := time.Now()
	got := r.result()
	assert.Less(t, time.Since(start), 2*time.Second, "the inventory is not held by the stuck disk")
	assert.Equal(t, "unknown", got.State)
	assert.Contains(t, got.Reason, "sda (could not be read in time)")
	assert.Empty(t, got.Fallbacks)
	for i := 0; i < 5; i++ {
		assert.Equal(t, "unknown", r.result().State)
	}
	assert.Equal(t, int32(1), reads.Load(), "later inventories do not start another read of the stuck disk")
}
