package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// partLab is a node with one data disk whose partition table lives in memory and is changed by a stand-in for
// sfdisk, so the tests see exactly what would be written.
type partLab struct {
	sysEnv
	mu          sync.Mutex
	disk        fmtNode
	table       sfdiskDoc
	cmds        []string
	scripts     []string
	failOn      string     // an sfdisk argument whose write fails
	argv        [][]string // every command with its arguments as they were passed
	extState    string     // what dumpe2fs says about the file system ("" is clean)
	extFeat     string     // the features dumpe2fs lists
	keepTableID bool
	changeIDs   bool        // a relocate that also changes the disk id and a partition GUID
	noRelocate  bool        // an sfdisk without --relocate
	skewWrite   bool        // a write that "works" but leaves a different table
	onSfdisk    func(n int) // runs before the nth sfdisk --json answer
	reads       int
}

const (
	labDiskBytes = 100 * partMiB // 204800 sectors of 512 bytes
	labSector    = int64(512)
)

func newPartLab(t *testing.T, label string) *partLab {
	t.Helper()
	l := &partLab{}
	l.disk = fmtNode{Name: "sdb", Path: "/dev/sdb", Type: "disk", Size: flexInt(labDiskBytes), Model: "Test disk", Serial: "SER-1", Tran: "usb",
		Children: []fmtNode{{Name: "sdb1", Path: "/dev/sdb1", Type: "part", Size: flexInt(10 * partMiB), Fstype: "ext4", UUID: "u1", PartUUID: "pu1"}}}
	l.table.Table.Label = label
	l.table.Table.ID = "table-1"
	l.table.Table.SectorSize = labSector
	if label == "gpt" {
		l.table.Table.FirstLBA, l.table.Table.LastLBA = 34, 204766
	}
	l.table.Table.Partitions = []sfdiskPart{{Node: "/dev/sdb1", Start: 2048, Size: 20480, Type: partTypeNames["linux"][map[bool]int{true: 0, false: 1}[label == "gpt"]], Name: "first"}}
	l.sysEnv = fakeEnv(t, []string{"lsblk", "blkid", "sfdisk", "partprobe", "partx", "resize2fs", "xfs_growfs", "dumpe2fs", "udevadm", "fuser"}, nil)
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/sda2 / ext4 rw 0 0\n")
	l.run = l.runFake
	l.runIn = l.runInFake
	old := partitionTableDir
	partitionTableDir = "/var/lib/test/partition-tables"
	t.Cleanup(func() { partitionTableDir = old })
	return l
}

func (l *partLab) runFake(_ context.Context, name string, args ...string) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := name + " " + strings.Join(args, " ")
	l.cmds = append(l.cmds, key)
	l.argv = append(l.argv, append([]string{name}, args...))
	switch name {
	case "dumpe2fs":
		st := l.extState
		if st == "" {
			st = "clean"
		}
		return []byte("Filesystem features:      " + l.extFeat + "\nFilesystem state:         " + st + "\n"), nil
	case "lsblk":
		b, _ := json.Marshal(map[string]any{"blockdevices": []fmtNode{l.disk}})
		return b, nil
	case "blkid":
		return nil, errors.New("exit status 2")
	case "fuser":
		return nil, errors.New("exit status 1")
	case "partx", "resize2fs", "xfs_growfs":
		if l.failOn == name {
			return []byte(name + ": boom"), errors.New("exit status 1")
		}
		return nil, nil
	case "sfdisk":
		return l.sfdisk(args)
	}
	return nil, nil
}

func (l *partLab) sfdisk(args []string) ([]byte, error) {
	if args[0] == "--no-reread" { // every write goes without the kernel re-read, so that a disk in use is accepted
		args = args[1:]
	}
	switch args[0] {
	case "--json":
		l.reads++
		if l.onSfdisk != nil {
			l.onSfdisk(l.reads)
		}
		b, _ := json.Marshal(l.table)
		return b, nil
	case "--dump":
		b, _ := json.Marshal(l.table)
		return b, nil
	case "--delete":
		if l.failOn == "--delete" {
			return []byte("sfdisk: boom"), errors.New("exit status 1")
		}
		n, _ := strconv.Atoi(args[2])
		if l.skewWrite {
			return nil, nil
		}
		var keep []sfdiskPart
		for _, q := range l.table.Table.Partitions {
			if q.Node != partitionNode(args[1], int32(n)) {
				keep = append(keep, q)
			}
		}
		l.table.Table.Partitions = keep
		if l.changeIDs && len(keep) > 0 {
			keep[0].UUID = "changed-guid"
		}
		return nil, nil
	case "--help":
		if l.noRelocate {
			return []byte("Usage: sfdisk [options] <dev>\n"), nil
		}
		return []byte(" --relocate <oper> <dev>           move partition header\n"), nil
	case "--relocate":
		if l.failOn == "--relocate" {
			return []byte("sfdisk: boom"), errors.New("exit status 1")
		}
		if l.changeIDs {
			if !l.keepTableID {
				l.table.Table.ID = "CHANGED-DISK-ID"
			}
			if len(l.table.Table.Partitions) > 0 {
				l.table.Table.Partitions[0].UUID = "changed-guid"
			}
		}
		if !l.skewWrite {
			l.table.Table.LastLBA = int64(l.disk.Size)/512 - 34
		}
		return nil, nil
	case "--part-label", "--part-type":
		if l.failOn != "" && args[0] == l.failOn {
			return []byte("sfdisk: boom"), errors.New("exit status 1")
		}
		n, _ := strconv.Atoi(args[2])
		for i := range l.table.Table.Partitions {
			if l.table.Table.Partitions[i].Node == partitionNode(args[1], int32(n)) {
				if args[0] == "--part-label" {
					l.table.Table.Partitions[i].Name = args[3]
				} else if !l.skewWrite {
					l.table.Table.Partitions[i].Type = args[3]
				}
			}
		}
	}
	return nil, nil
}

var reScript = regexp.MustCompile(`start=(\d+), size=(\d+), type=([^,\s]+)(?:, name="([^"]*)")?`)

func (l *partLab) runInFake(_ context.Context, stdin, name string, args ...string) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cmds = append(l.cmds, "IN "+name+" "+strings.Join(args, " "))
	l.scripts = append(l.scripts, stdin)
	if len(args) == 2 && args[0] == "--no-reread" { // putting a saved table back
		var saved sfdiskDoc
		if err := json.Unmarshal([]byte(stdin), &saved); err != nil {
			return nil, err
		}
		l.table = saved
		return nil, nil
	}
	if len(args) == 4 && args[1] == "-N" { // growing one partition: only its size changes
		if l.failOn == "-N" {
			return []byte("sfdisk: boom"), errors.New("exit status 1")
		}
		n, _ := strconv.Atoi(args[2])
		size, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(stdin, "size="), "\n"), 10, 64)
		for i := range l.table.Table.Partitions {
			if l.table.Table.Partitions[i].Node == partitionNode(args[3], int32(n)) && !l.skewWrite {
				l.table.Table.Partitions[i].Size = size
			}
		}
		return nil, nil
	}
	if l.failOn == "--append" {
		return []byte("sfdisk: boom"), errors.New("exit status 1")
	}
	m := reScript.FindStringSubmatch(stdin)
	if m == nil {
		return []byte("bad script"), errors.New("exit status 1")
	}
	start, _ := strconv.ParseInt(m[1], 10, 64)
	size, _ := strconv.ParseInt(m[2], 10, 64)
	if l.skewWrite {
		size += 2048
	}
	n := len(l.table.Table.Partitions) + 1
	l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: partitionNode(args[len(args)-1], int32(n)), Start: start, Size: size, Type: m[3], Name: m[4]})
	return nil, nil
}

func (l *partLab) ran() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.cmds, "\n")
}

func (l *partLab) req(mut ...func(*pb.PartitionRequest)) *pb.PartitionRequest {
	r := &pb.PartitionRequest{Action: "add", Disk: "/dev/sdb", GapStartBytes: 22528 * labSector, SizeBytes: 20 * partMiB}
	for _, m := range mut {
		m(r)
	}
	return r
}

// confirmed plans the request and answers it the way a person who read the plan would.
func (l *partLab) confirmed(t *testing.T, r *pb.PartitionRequest) *pb.PartitionRequest {
	t.Helper()
	p, err := planPartition(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	r.Serial, r.Wwn, r.PlanDigest, r.Ack = p.Serial, p.Wwn, p.Digest, true
	return r
}

func (l *partLab) writes() []string {
	var w []string
	for _, c := range strings.Split(l.ran(), "\n") {
		if strings.HasPrefix(c, "IN ") || strings.HasPrefix(c, "sfdisk --no-reread --part-") {
			w = append(w, c)
		}
	}
	return w
}

func TestAddingAPartitionWritesOneAlignedEntryAndSavesTheTableFirst(t *testing.T) {
	l := newPartLab(t, "gpt")
	r := l.confirmed(t, l.req(func(r *pb.PartitionRequest) { r.Label = "scratch"; r.TypeId = "linux" }))
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	assert.False(t, res.Restored)
	// The gap starts at sector 22528 (11 MiB), already aligned; 20 MiB is 40960 sectors.
	require.Len(t, l.scripts, 1)
	assert.Equal(t, `start=22528, size=40960, type=0fc63daf-8483-4772-8e79-3d69d8477de4, name="scratch"`+"\n", l.scripts[0])
	require.Len(t, l.table.Table.Partitions, 2)
	assert.Equal(t, "/dev/sdb2", l.table.Table.Partitions[1].Node)
	saved, err := os.ReadFile(filepath.Join(l.fs.root, res.SavedTable))
	require.NoError(t, err, "the table is saved first")
	assert.Contains(t, string(saved), "table-1")
	st, _ := os.Stat(filepath.Join(l.fs.root, res.SavedTable))
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	assert.Less(t, strings.Index(l.ran(), "sfdisk --dump"), strings.Index(l.ran(), "IN sfdisk --no-reread --append"), "saved before written")
}

func TestAddingWithNoSizeTakesTheRestOfTheGapRoundedDownToAMiB(t *testing.T) {
	l := newPartLab(t, "gpt")
	p, err := planPartition(context.Background(), l.sysEnv, l.req(func(r *pb.PartitionRequest) { r.SizeBytes = 0 }))
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	assert.EqualValues(t, 11*partMiB, p.StartBytes)
	// The gap runs to the last usable sector (204766); the end rounds down to 99 MiB.
	assert.EqualValues(t, (99-11)*partMiB, p.SizeBytes)
	assert.Contains(t, p.After, "a new")
}

func TestAddRefusals(t *testing.T) {
	cases := map[string]struct {
		table string
		mut   func(r *pb.PartitionRequest)
		prep  func(l *partLab)
		want  string
	}{
		"not in a gap":     {"gpt", func(r *pb.PartitionRequest) { r.GapStartBytes = 5 * partMiB }, nil, "no free space starting there"},
		"too big":          {"gpt", func(r *pb.PartitionRequest) { r.SizeBytes = 200 * partMiB }, nil, "does not fit"},
		"not whole MiB":    {"gpt", func(r *pb.PartitionRequest) { r.SizeBytes = partMiB + 512 }, nil, "whole number of MiB"},
		"negative":         {"gpt", func(r *pb.PartitionRequest) { r.SizeBytes = -1 }, nil, "cannot be negative"},
		"bad gpt type":     {"gpt", func(r *pb.PartitionRequest) { r.TypeId = "83" }, nil, "GPT disk is linux"},
		"bad dos type":     {"dos", func(r *pb.PartitionRequest) { r.TypeId = "0fc63daf-8483-4772-8e79-3d69d8477de4" }, nil, "DOS disk is linux"},
		"bad name":         {"gpt", func(r *pb.PartitionRequest) { r.Label = "bad;name" }, nil, "a name is up to 36"},
		"dos has no names": {"dos", func(r *pb.PartitionRequest) { r.Label = "x" }, nil, "no partition names"},
		"four dos": {"dos", nil, func(l *partLab) {
			for i := 2; i <= 4; i++ {
				l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: fmt.Sprintf("/dev/sdb%d", i), Start: int64(i) * 100000, Size: 10, Type: "83"})
			}
		}, "four partitions"},
		"dos extended": {"dos", nil, func(l *partLab) {
			l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: "/dev/sdb2", Start: 30000, Size: 1000, Type: "5"})
		}, "extended partition"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := newPartLab(t, c.table)
			if c.prep != nil {
				c.prep(l)
			}
			muts := []func(*pb.PartitionRequest){}
			if c.mut != nil {
				muts = append(muts, c.mut)
			}
			p, err := planPartition(context.Background(), l.sysEnv, l.req(muts...))
			require.NoError(t, err)
			assert.Contains(t, strings.Join(p.Refusals, "; "), c.want)
		})
	}
}

func TestSettingANameAndAType(t *testing.T) {
	l := newPartLab(t, "gpt")
	r := l.confirmed(t, &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "photos"})
	_, err := applyPartition(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	assert.Equal(t, "photos", l.table.Table.Partitions[0].Name)
	assert.Equal(t, []string{"sfdisk --no-reread --part-label /dev/sdb 1 photos"}, l.writes())

	l = newPartLab(t, "gpt")
	r = l.confirmed(t, &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "swap"})
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	assert.Equal(t, "0657fd6d-a4ab-43c4-84e5-0933c84b4f4f", l.table.Table.Partitions[0].Type)

	l = newPartLab(t, "dos")
	r = l.confirmed(t, &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "swap"})
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	assert.Equal(t, "82", l.table.Table.Partitions[0].Type)
}

func TestLabelAndTypeRefusals(t *testing.T) {
	cases := map[string]struct {
		table string
		req   *pb.PartitionRequest
		want  string
	}{
		"dos has no names":  {"dos", &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "x"}, "only a GPT disk has partition names"},
		"no such partition": {"gpt", &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 9, Label: "x"}, "no partition 9"},
		"bad name":          {"gpt", &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "$(reboot)"}, "a name is up to 36"},
		"efi type":          {"gpt", &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"}, "boot or system partition type"},
		"root type":         {"gpt", &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "4f68bce3-e8cd-4db1-96e7-fbcaf984b709"}, "boot or system partition type"},
		"extended":          {"dos", &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "5"}, "extended partition type"},
		"garbage type":      {"gpt", &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "linux; rm -rf /"}, "type on a GPT disk"},
		"unknown action":    {"gpt", &pb.PartitionRequest{Action: "format", Disk: "/dev/sdb", Number: 1}, "the action must be"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := newPartLab(t, c.table)
			p, err := planPartition(context.Background(), l.sysEnv, c.req)
			if err != nil {
				assert.Contains(t, err.Error(), c.want)
				return
			}
			assert.Contains(t, strings.Join(p.Refusals, "; "), c.want)
		})
	}
}

func TestTheSystemDiskAndNetworkDisksAreNeverChanged(t *testing.T) {
	cases := map[string]struct {
		mut  func(l *partLab)
		want string
	}{
		"mounted at /":              {func(l *partLab) { l.disk.Children[0].Mountpoint = "/" }, "holds the node's system"},
		"mounted at /boot/firmware": {func(l *partLab) { l.disk.Children[0].Mountpoint = "/boot/firmware" }, "holds the node's system"},
		"EFI partition":             {func(l *partLab) { l.disk.Children[0].PartType = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b" }, "holds the node's system"},
		"labelled bootfs":           {func(l *partLab) { l.disk.Children[0].Label = "bootfs" }, "holds the node's system"},
		"iscsi":                     {func(l *partLab) { l.disk.Tran = "iscsi" }, "over the network"},
		"read only":                 {func(l *partLab) { l.disk.RO = true }, "read-only"},
		"no size":                   {func(l *partLab) { l.disk.Size = 0 }, "no size"},
		"a partition, not a disk":   {func(l *partLab) { l.disk.Type = "part" }, "not a whole disk"},
		"loop":                      {func(l *partLab) { l.disk.Type = "loop" }, "not a whole disk"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := newPartLab(t, "gpt")
			c.mut(l)
			p, err := planPartition(context.Background(), l.sysEnv, l.req())
			require.NoError(t, err)
			assert.Contains(t, strings.Join(p.Refusals, "; "), c.want)
			_, err = applyPartition(context.Background(), l.sysEnv, &pb.PartitionRequest{Action: "add", Disk: "/dev/sdb", GapStartBytes: 22528 * labSector, SizeBytes: 20 * partMiB, Serial: p.Serial, PlanDigest: p.Digest, Ack: true})
			require.Error(t, err)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err))
			assert.Empty(t, l.writes(), "nothing is written to a refused disk")
		})
	}
}

func TestTheRootFileSystemsDiskIsRefusedEvenWhenItsPartitionLooksUnused(t *testing.T) {
	l := newPartLab(t, "gpt")
	// The root file system is on /dev/sdb1 as far as sysfs says, whatever lsblk printed.
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/sdb1 / ext4 rw 0 0\n")
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/devices/pci/block/sdb/sdb1"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.fs.root, "sys/devices/pci/block/sdb/sdb1/partition"), []byte("1\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "sys/class/block"), 0o755))
	require.NoError(t, os.Symlink("../../devices/pci/block/sdb/sdb1", filepath.Join(l.fs.root, "sys/class/block/sdb1")))
	p, err := planPartition(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, "; "), "root file system is on this disk")
}

func TestApplyNeedsTheTickTheSerialAndTheSameDigest(t *testing.T) {
	l := newPartLab(t, "gpt")
	good := func() *pb.PartitionRequest { return l.confirmed(t, l.req()) }
	cases := map[string]func(r *pb.PartitionRequest){
		"no tick":      func(r *pb.PartitionRequest) { r.Ack = false },
		"wrong serial": func(r *pb.PartitionRequest) { r.Serial = "OTHER" },
		"wrong digest": func(r *pb.PartitionRequest) { r.PlanDigest = "abc" },
		"changed ask":  func(r *pb.PartitionRequest) { r.SizeBytes = 30 * partMiB },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			r := good()
			mut(r)
			_, err := applyPartition(context.Background(), l.sysEnv, r)
			require.Error(t, err)
			assert.Empty(t, l.writes())
		})
	}
}

func TestATableThatChangesBetweenThePlanAndTheWriteIsNotWritten(t *testing.T) {
	l := newPartLab(t, "gpt")
	r := l.confirmed(t, l.req())
	// The disk gets another partition after the person read the plan; the second plan inside apply notices.
	l.onSfdisk = func(n int) {
		if n == 2 {
			l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: "/dev/sdb2", Start: 22528, Size: 2048, Type: "83"})
		}
	}
	_, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Empty(t, l.writes())
}

func TestAFailedWritePutsTheSavedTableBack(t *testing.T) {
	for _, c := range []struct {
		name string
		prep func(l *partLab)
		req  func() *pb.PartitionRequest
	}{
		{"sfdisk fails", func(l *partLab) { l.failOn = "--append" }, nil},
		{"the table does not read back as planned", func(l *partLab) { l.skewWrite = true }, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newPartLab(t, "gpt")
			before, _ := json.Marshal(l.table)
			r := l.confirmed(t, l.req())
			c.prep(l)
			res, err := applyPartition(context.Background(), l.sysEnv, r)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "saved partition table was put back")
			require.NotNil(t, res)
			assert.True(t, res.Restored)
			after, _ := json.Marshal(l.table)
			assert.JSONEq(t, string(before), string(after), "the table is as it was")
		})
	}
	t.Run("a failed rename", func(t *testing.T) {
		l := newPartLab(t, "gpt")
		r := l.confirmed(t, &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "swap"})
		l.skewWrite = true // the type does not change, so the read back differs
		res, err := applyPartition(context.Background(), l.sysEnv, r)
		require.Error(t, err)
		assert.True(t, res.Restored)
	})
}

func TestTheTableIsNotWrittenWhenItCannotBeSavedFirst(t *testing.T) {
	l := newPartLab(t, "gpt")
	r := l.confirmed(t, l.req())
	// Make the save folder impossible: a file where the folder should be.
	require.NoError(t, os.MkdirAll(filepath.Join(l.fs.root, "var/lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.fs.root, "var/lib/test"), []byte("x"), 0o600))
	_, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing was written")
	assert.Empty(t, l.writes())
}

func TestNodesOfDeviceNamesAndRestartsAndMissingTools(t *testing.T) {
	assert.Equal(t, "/dev/sdb1", partitionNode("/dev/sdb", 1))
	assert.Equal(t, "/dev/nvme0n1p2", partitionNode("/dev/nvme0n1", 2))
	assert.Equal(t, "/dev/mmcblk0p1", partitionNode("/dev/mmcblk0", 1))

	l := newPartLab(t, "gpt")
	old := restartPending
	restartPending = func() string { return "reboot" }
	t.Cleanup(func() { restartPending = old })
	p, err := planPartition(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "reboot of this node is about to start")
	restartPending = old

	l.has = func(b string) bool { return b != "sfdisk" }
	_, err = planPartition(context.Background(), l.sysEnv, l.req())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sfdisk is not installed")

	_, err = planPartition(context.Background(), l.sysEnv, &pb.PartitionRequest{Action: "add", Disk: "../etc/passwd"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestADiskWithNoPartitionTableIsRefusedAndOnlyOneChangeRunsAtATime(t *testing.T) {
	l := newPartLab(t, "")
	p, err := planPartition(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "no GPT or DOS partition table")

	l = newPartLab(t, "gpt")
	r := l.confirmed(t, l.req())
	release, busy := diskWorkStart("a partition change on /dev/sdc")
	require.Empty(t, busy)
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	release()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a partition change on /dev/sdc is running")
}

func TestAFourKiloByteDiskUsesItsOwnSectorCount(t *testing.T) {
	l := newPartLab(t, "gpt")
	l.table.Table.SectorSize = 4096
	l.table.Table.FirstLBA, l.table.Table.LastLBA = 6, 25594
	l.table.Table.Partitions[0].Start, l.table.Table.Partitions[0].Size = 256, 2560
	r := l.req(func(r *pb.PartitionRequest) { r.GapStartBytes = 2816 * 4096; r.SizeBytes = 20 * partMiB })
	r = l.confirmed(t, r)
	_, err := applyPartition(context.Background(), l.sysEnv, r)
	require.NoError(t, err)
	assert.Equal(t, "start=2816, size=5120, type=0fc63daf-8483-4772-8e79-3d69d8477de4\n", l.scripts[0])
}

func TestTwoChangesInTheSameSecondKeepTheirOwnSavedTables(t *testing.T) {
	l := newPartLab(t, "gpt")
	first, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "one"}))
	require.NoError(t, err)
	second, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "two"}))
	require.NoError(t, err)
	require.NotEqual(t, first.SavedTable, second.SavedTable)
	a, _ := os.ReadFile(filepath.Join(l.fs.root, first.SavedTable))
	b, _ := os.ReadFile(filepath.Join(l.fs.root, second.SavedTable))
	assert.Contains(t, string(a), `"first"`)
	assert.Contains(t, string(b), `"one"`)
}

func TestTheDigestChangesWithAnythingTheAskChanges(t *testing.T) {
	l := newPartLab(t, "gpt")
	digest := func(r *pb.PartitionRequest) string {
		p, err := planPartition(context.Background(), l.sysEnv, r)
		require.NoError(t, err)
		return p.Digest
	}
	base := digest(&pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "one"})
	assert.Equal(t, base, digest(&pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "one"}))
	assert.NotEqual(t, base, digest(&pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "two"}))
	typ := digest(&pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "swap"})
	assert.NotEqual(t, typ, digest(&pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "data"}))
	add := digest(l.req(func(r *pb.PartitionRequest) { r.Label = "a" }))
	assert.NotEqual(t, add, digest(l.req(func(r *pb.PartitionRequest) { r.Label = "b" })))
	assert.NotEqual(t, add, digest(l.req(func(r *pb.PartitionRequest) { r.Label = "a"; r.TypeId = "swap" })))
	assert.NotEqual(t, add, digest(l.req(func(r *pb.PartitionRequest) { r.Label = "a"; r.SizeBytes = 30 * partMiB })))
}

func TestTheDigestIsASHA256Fingerprint(t *testing.T) {
	l := newPartLab(t, "gpt")
	p, err := planPartition(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Len(t, p.Digest, 64, "SHA-256 in hex")
}

func TestEveryWriteGoesWithoutTheKernelReReadSoADiskInUseIsAccepted(t *testing.T) {
	l := newPartLab(t, "gpt")
	l.disk.Children[0].Mountpoint = "/mnt/data"
	p, err := planPartition(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	assert.Contains(t, strings.Join(p.Warnings, ";"), "sdb1 on this disk is mounted")
	_, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	_, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req(func(r *pb.PartitionRequest) { r.Action, r.Number, r.Label = "label", 1, "renamed" })))
	require.NoError(t, err)
	for _, w := range l.writes() {
		assert.Contains(t, w, "--no-reread", w)
	}
	assert.GreaterOrEqual(t, len(l.writes()), 2)
}

func TestAPartitionInUseKeepsItsTypeAndAnyUseIsSaidOnRename(t *testing.T) {
	uses := map[string]func(n *fmtNode){
		"swap":    func(n *fmtNode) { n.Fstype, n.Mountpoint = "swap", "[SWAP]" },
		"mounted": func(n *fmtNode) { n.Mountpoint = "/mnt/data" },
		"raid":    func(n *fmtNode) { n.Fstype = "linux_raid_member" },
		"lvm":     func(n *fmtNode) { n.Fstype = "LVM2_member" },
		"luks":    func(n *fmtNode) { n.Fstype = "crypto_LUKS" },
		"holder":  func(n *fmtNode) { n.Children = []fmtNode{{Name: "md0", Path: "/dev/md0", Type: "raid1"}} },
	}
	for name, use := range uses {
		l := newPartLab(t, "gpt")
		use(&l.disk.Children[0])
		p, err := planPartition(context.Background(), l.sysEnv, l.req(func(r *pb.PartitionRequest) { r.Action, r.Number, r.TypeId = "type", 1, "data" }))
		require.NoError(t, err, name)
		assert.Contains(t, strings.Join(p.Refusals, ";"), "is not changed while", name)
		before := len(l.writes())
		r := l.req(func(r *pb.PartitionRequest) { r.Action, r.Number, r.TypeId = "type", 1, "data" })
		r.Serial, r.Ack, r.PlanDigest = p.Serial, true, p.Digest
		_, err = applyPartition(context.Background(), l.sysEnv, r)
		require.Error(t, err, name)
		assert.Len(t, l.writes(), before, name+": nothing written")

		p, err = planPartition(context.Background(), l.sysEnv, l.req(func(r *pb.PartitionRequest) { r.Action, r.Number, r.Label = "label", 1, "x" }))
		require.NoError(t, err, name)
		assert.Empty(t, p.Refusals, name)
		assert.Contains(t, strings.Join(p.Warnings, ";"), "is in use", name)
	}
}

func TestOnlyTheNewestSavedTablesOfADiskAreKept(t *testing.T) {
	l := newPartLab(t, "gpt")
	dir := l.fs.path(partitionTableDir)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i := 0; i < 25; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("sdb-%019d-0.sfdisk", 1000+i)), []byte("x"), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sdc-0000000000000000001-0.sfdisk"), []byte("x"), 0o600))
	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	names, _ := filepath.Glob(filepath.Join(dir, "sdb-*.sfdisk"))
	assert.Len(t, names, keepSavedTables)
	_, err = os.Stat(filepath.Join(dir, "sdb-0000000000000001000-0.sfdisk"))
	assert.True(t, os.IsNotExist(err), "the oldest is gone")
	_, err = os.Stat(l.fs.path(res.SavedTable))
	assert.NoError(t, err, "the new one is kept")
	_, err = os.Stat(filepath.Join(dir, "sdc-0000000000000000001-0.sfdisk"))
	assert.NoError(t, err, "another disk's tables are left alone")
	assert.Contains(t, strings.Join(res.Steps, ";"), "newest 20 saved tables")
}

func TestAFormatAndAPartitionChangeNeverRunTogether(t *testing.T) {
	l := newPartLab(t, "gpt")
	r := l.confirmed(t, l.req())

	// A format running: the partition change is refused before anything is written.
	release, busy := diskWorkStart("formatting /dev/sdb")
	require.Empty(t, busy)
	_, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "formatting /dev/sdb is running")
	assert.Empty(t, l.writes())

	// A partition change running: a format is refused as well, and so is a settings change.
	release()
	release, busy = diskWorkStart("a partition change on /dev/sdb")
	require.Empty(t, busy)
	defer release()
	_, busy2 := diskWorkStart("formatting /dev/sdc")
	assert.Equal(t, "a partition change on /dev/sdb", busy2)
}

func TestNoDiskChangeStartsWhileASettingsChangeWaitsOrRollsBack(t *testing.T) {
	l := newPartLab(t, "gpt")
	old := changeInFlight
	changeInFlight = func() string {
		return "a settings change (set the hostname) is still waiting to be confirmed or rolled back"
	}
	t.Cleanup(func() { changeInFlight = old })

	p, err := planPartition(context.Background(), l.sysEnv, l.req())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "still waiting to be confirmed or rolled back")

	// Even with a tick made before the settings change began, the write does not start.
	changeInFlight = func() string { return "" }
	r := l.confirmed(t, l.req())
	changeInFlight = func() string {
		return "a settings change (set the hostname) is still waiting to be confirmed or rolled back"
	}
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Empty(t, l.writes())
}

func TestAFailedWriteDoesNotOverwriteATableSomethingElseMadeInBetween(t *testing.T) {
	l := newPartLab(t, "gpt")
	r := l.confirmed(t, l.req())
	l.failOn = "--append"
	// While the change fails, another tool makes a new table (a new id) on the disk.
	l.onSfdisk = func(reads int) {
		if reads >= 5 {
			l.table.Table.ID = "table-2-from-a-format"
		}
	}
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.False(t, res.Restored)
	assert.Contains(t, err.Error(), "was not put back")
	assert.Equal(t, "table-2-from-a-format", l.table.Table.ID, "the newer table is left alone")
	for _, c := range strings.Split(l.ran(), "\n") {
		assert.NotEqual(t, "IN sfdisk --no-reread /dev/sdb", c, "no restore was run")
	}
}

func TestTheResultSaysWhetherTheKernelListsTheNewPartition(t *testing.T) {
	// The kernel does not list it (a disk in use is not re-read): the result says so.
	l := newPartLab(t, "gpt")
	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the kernel does not list the new partition (sdb2) yet")

	// The kernel lists it at the planned start: the result says that.
	l = newPartLab(t, "gpt")
	writeFile(t, l.fs.root, "sys/block/sdb/sdb2/start", "22528\n")
	writeFile(t, l.fs.root, "sys/block/sdb/sdb2/size", "40960\n")
	res, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the kernel lists the new partition (sdb2)")

	// A rename or a type change adds no partition, so nothing is said about it.
	l = newPartLab(t, "gpt")
	res, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "x"}))
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(res.Steps, ";"), "the kernel")
}

func TestARefusedPlanIsNeverAppliedEvenWithAMatchingDigestAndTick(t *testing.T) {
	l := newPartLab(t, "gpt")
	l.disk.Children[0].Mountpoint = "/mnt/data" // a type change of a mounted partition is refused
	ask := func() *pb.PartitionRequest {
		return &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "swap"}
	}
	p, err := planPartition(context.Background(), l.sysEnv, ask())
	require.NoError(t, err)
	require.NotEmpty(t, p.Refusals)

	// The refusals are not in the fingerprint, so the digest of the same plan without them is the same: the
	// refusal alone must stop the write.
	assert.Equal(t, partDigest(&pb.PartitionPlan{Action: p.Action, Disk: p.Disk, Name: p.Name, DiskSizeBytes: p.DiskSizeBytes, Model: p.Model, Serial: p.Serial,
		Wwn: p.Wwn, Transport: p.Transport, Table: p.Table, StartBytes: p.StartBytes, SizeBytes: p.SizeBytes, Summary: p.Summary, Before: p.Before, After: p.After,
		Ids: p.Ids, Steps: p.Steps}, snapshotTable(l.table)), p.Digest)

	r := ask()
	r.Serial, r.Wwn, r.PlanDigest, r.Ack = p.Serial, p.Wwn, p.Digest, true
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "this disk is not changed")
	assert.Empty(t, l.writes(), "nothing was saved or written")
	assert.NotContains(t, l.ran(), "sfdisk --dump")
}

// growLab is a disk whose first partition holds a mounted ext4 file system, with free space after it.
func growLab(t *testing.T, label string) *partLab {
	l := newPartLab(t, label)
	l.disk.Children[0].Fstype, l.disk.Children[0].Mountpoint = "ext4", "/mnt/data"
	return l
}

func growReq(mut ...func(*pb.PartitionRequest)) *pb.PartitionRequest {
	r := &pb.PartitionRequest{Action: "grow", Disk: "/dev/sdb", Number: 1}
	for _, m := range mut {
		m(r)
	}
	return r
}

func TestGrowingThePartitionAndItsFileSystemSaysItCannotBeUndoneAndNeedsTheTick(t *testing.T) {
	l := growLab(t, "gpt")
	p, err := planPartition(context.Background(), l.sysEnv, growReq())
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	assert.Contains(t, p.Summary, "Grow /dev/sdb1 and its ext4 file system by 88.0 MiB")
	assert.Contains(t, strings.Join(p.Warnings, ";"), "Growing a file system cannot be undone")
	assert.EqualValues(t, 98*partMiB, p.SizeBytes, "the new size ends on the 99 MiB boundary, as the free space does")
	assert.Contains(t, strings.Join(p.Steps, ";"), "resize2fs /dev/sdb1")

	// No tick, no write.
	r := growReq()
	r.Serial, r.PlanDigest = p.Serial, p.Digest
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Empty(t, l.writes())

	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, growReq()))
	require.NoError(t, err)
	assert.EqualValues(t, 200704, l.table.Table.Partitions[0].Size)
	assert.EqualValues(t, 2048, l.table.Table.Partitions[0].Start, "the start does not move")
	assert.Equal(t, "size=200704\n", l.scripts[len(l.scripts)-1])
	ran := l.ran()
	for _, want := range []string{"sfdisk --dump", "IN sfdisk --no-reread -N 1 /dev/sdb", "partx --update --nr 1 /dev/sdb", "resize2fs /dev/sdb1"} {
		assert.Contains(t, ran, want)
	}
	assert.Less(t, strings.Index(ran, "sfdisk --dump"), strings.Index(ran, "IN sfdisk --no-reread -N"), "the table is saved first")
	assert.Less(t, strings.Index(ran, "partx --update"), strings.Index(ran, "resize2fs"), "the kernel knows the size before the file system grows")
	assert.Contains(t, strings.Join(res.Steps, ";"), "the file system now fills the partition")
	assert.False(t, res.Restored)
}

func TestAnXFSFileSystemIsGrownThroughItsMountPoint(t *testing.T) {
	l := growLab(t, "dos")
	l.disk.Children[0].Fstype = "xfs"
	_, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, growReq()))
	require.NoError(t, err)
	assert.Contains(t, l.ran(), "xfs_growfs /mnt/data")
	assert.NotContains(t, l.ran(), "resize2fs")
}

func TestGrowRefusals(t *testing.T) {
	cases := map[string]struct {
		mut  func(l *partLab)
		want string
	}{
		"not mounted":   {func(l *partLab) { l.disk.Children[0].Mountpoint = "" }, "is not mounted; mount it first"},
		"btrfs":         {func(l *partLab) { l.disk.Children[0].Fstype = "btrfs" }, "is not grown from here"},
		"no filesystem": {func(l *partLab) { l.disk.Children[0].Fstype, l.disk.Children[0].Mountpoint = "", "" }, "nothing to grow"},
		"swap":          {func(l *partLab) { l.disk.Children[0].Fstype, l.disk.Children[0].Mountpoint = "swap", "[SWAP]" }, "is not grown from here"},
		"holder": {func(l *partLab) {
			l.disk.Children[0].Children = []fmtNode{{Name: "md0", Path: "/dev/md0", Type: "raid1"}}
		}, "another device (md0) is built on"},
		"no resize tool": {func(l *partLab) {
			l.sysEnv = fakeEnv(t, []string{"lsblk", "blkid", "sfdisk", "partx", "dumpe2fs"}, nil)
			l.run, l.runIn = l.runFake, l.runInFake
		}, "resize2fs is not installed"},
		"no partx": {func(l *partLab) {
			l.sysEnv = fakeEnv(t, []string{"lsblk", "blkid", "sfdisk", "resize2fs", "dumpe2fs"}, nil)
			l.run, l.runIn = l.runFake, l.runInFake
		}, "partx is not installed"},
		"not the last": {func(l *partLab) {
			l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: "/dev/sdb2", Start: 22528, Size: 2048, Type: partTypeNames["linux"][0]})
		}, "is not the last partition"},
		"no space after": {func(l *partLab) { l.table.Table.Partitions[0].Size = 202000 }, "no free space of at least 1 MiB right after"},
		"extended": {func(l *partLab) {
			l.table.Table.Label = "dos"
			l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: "/dev/sdb2", Start: 22528, Size: 2048, Type: "5"})
		}, "extended partition"},
		"no such partition": {func(l *partLab) {}, "has no partition 7"},
	}
	for name, c := range cases {
		l := growLab(t, "gpt")
		c.mut(l)
		req := growReq()
		if name == "no such partition" {
			req.Number = 7
		}
		p, err := planPartition(context.Background(), l.sysEnv, req)
		require.NoError(t, err, name)
		assert.Contains(t, strings.Join(p.Refusals, ";"), c.want, name)
	}
}

func TestTheDiskHoldingTheSystemIsNeverGrown(t *testing.T) {
	l := growLab(t, "gpt")
	l.disk.Children[0].Mountpoint = "/"
	p, err := planPartition(context.Background(), l.sysEnv, growReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "holds the node's system")
	r := growReq()
	r.Serial, r.PlanDigest, r.Ack = p.Serial, p.Digest, true
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Empty(t, l.writes())
	assert.NotContains(t, l.ran(), "resize2fs")
}

func TestWhenTheKernelCannotTakeTheNewSizeTheSavedTableIsPutBack(t *testing.T) {
	l := growLab(t, "gpt")
	r := l.confirmed(t, growReq())
	l.failOn = "partx"
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.EqualValues(t, 20480, l.table.Table.Partitions[0].Size, "the table is as it was")
	assert.NotContains(t, l.ran(), "resize2fs", "the file system is not touched")
	assert.Contains(t, err.Error(), "the kernel could not be put back on the old size", "partx failed again, and the result says so")
	assert.Contains(t, err.Error(), "partx --update --nr 1 /dev/sdb")

	// The kernel answers but lists another size.
	l = growLab(t, "gpt")
	r = l.confirmed(t, growReq())
	writeFile(t, l.fs.root, "sys/block/sdb/sdb1/size", "20480\n")
	res, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.NotContains(t, l.ran(), "resize2fs")
	updates := 0
	for _, a := range l.argv {
		if len(a) > 1 && a[0] == "partx" && a[1] == "--update" {
			updates++
		}
	}
	assert.Equal(t, 2, updates, "the kernel is told the new size, then the old one again after the restore")
	assert.Contains(t, strings.Join(res.Steps, ";"), "told the kernel the old size again")
}

func TestWhenTheFileSystemCannotBeGrownThePartitionStaysLargerAndTheResultSaysHowToFinish(t *testing.T) {
	l := growLab(t, "gpt")
	r := l.confirmed(t, growReq())
	l.failOn = "resize2fs"
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.False(t, res.Restored, "the kernel already has the larger partition, so the table is not put back")
	assert.EqualValues(t, 200704, l.table.Table.Partitions[0].Size)
	assert.Contains(t, err.Error(), "the partition was made larger, but resize2fs failed")
	assert.Contains(t, err.Error(), "run resize2fs /dev/sdb1")
	assert.Contains(t, err.Error(), "saved in")
}

func TestAGrowThatDoesNotReadBackAsPlannedIsPutBack(t *testing.T) {
	l := growLab(t, "gpt")
	r := l.confirmed(t, growReq())
	l.skewWrite = true // sfdisk "works" but the size does not change
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.Equal(t, 1, strings.Count(l.ran(), "partx --update"), "the kernel was not told the new size; the only update is the one after the restore")
	assert.Less(t, strings.Index(l.ran(), "IN sfdisk --no-reread /dev/sdb"), strings.Index(l.ran(), "partx --update"))
}

func TestANewPartitionIsAddedToTheKernelWithPartxAndOnlyThatOne(t *testing.T) {
	l := newPartLab(t, "gpt")
	_, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	assert.Contains(t, l.ran(), "partx --add --nr 2 /dev/sdb")
	assert.NotContains(t, l.ran(), "partprobe", "partprobe does not add a partition while another one of the disk is mounted")

	// Without partx the old way is the fallback, and a rename never needs the kernel told of a new partition.
	l = newPartLab(t, "gpt")
	l.sysEnv = fakeEnv(t, []string{"lsblk", "blkid", "sfdisk", "partprobe", "udevadm", "fuser"}, nil)
	writeFile(t, l.fs.root, "proc/self/mounts", "/dev/sda2 / ext4 rw 0 0\n")
	l.run, l.runIn = l.runFake, l.runInFake
	_, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	assert.Contains(t, l.ran(), "partprobe /dev/sdb")
	assert.NotContains(t, l.ran(), "partx")
}

func TestTheResultSaysWhenTheKernelHasADifferentPartitionWithThatNumber(t *testing.T) {
	l := newPartLab(t, "gpt")
	// An earlier partx --add left a partition 2 in the kernel that a later restore of the table removed from the disk.
	writeFile(t, l.fs.root, "sys/block/sdb/sdb2/start", "22528\n")
	writeFile(t, l.fs.root, "sys/block/sdb/sdb2/size", "2048\n")
	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, l.req()))
	require.NoError(t, err)
	got := strings.Join(res.Steps, ";")
	assert.Contains(t, got, "the kernel has a different partition with this number (sdb2: start 22528, size 2048 sectors)")
	assert.NotContains(t, got, "the kernel lists the new partition")
}

func TestARenameOrTypeChangeOnADiskInUseSaysTheKernelStillHasTheOldTable(t *testing.T) {
	for _, r := range []*pb.PartitionRequest{
		{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "renamed"},
		{Action: "type", Disk: "/dev/sdb", Number: 1, TypeId: "swap"},
	} {
		// Not in use: the kernel can be told, so nothing is said.
		l := newPartLab(t, "gpt")
		res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, r))
		require.NoError(t, err)
		assert.NotContains(t, strings.Join(res.Steps, ";"), "the kernel still has the old table", r.Action)
	}
	// In use: a partition of the disk is mounted. The label change is allowed (a type change of it is refused), and
	// the result says the kernel keeps the old table.
	l := newPartLab(t, "gpt")
	l.disk.Children[0].Mountpoint = "/mnt/data"
	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, &pb.PartitionRequest{Action: "label", Disk: "/dev/sdb", Number: 1, Label: "renamed"}))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the kernel still has the old table for this disk because a partition of it is in use: the new name shows")
	// Another partition of the disk in use, and a type change of one that is not.
	l = newPartLab(t, "gpt")
	l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: "/dev/sdb2", Start: 22528, Size: 2048, Type: partTypeNames["linux"][0], Name: "second"})
	l.disk.Children = append(l.disk.Children, fmtNode{Name: "sdb2", Path: "/dev/sdb2", Type: "part", Size: flexInt(partMiB)})
	l.disk.Children[0].Mountpoint = "/mnt/data"
	res, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, &pb.PartitionRequest{Action: "type", Disk: "/dev/sdb", Number: 2, TypeId: "swap"}))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the new type shows")
}

func TestTheFileSystemIsGrownWithItsArgumentsAsAListNotSplitOnSpaces(t *testing.T) {
	l := growLab(t, "gpt")
	l.disk.Children[0].Fstype, l.disk.Children[0].Mountpoint = "xfs", "/mnt/my data -d /etc"
	_, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, growReq()))
	require.NoError(t, err)
	found := false
	for _, a := range l.argv {
		if a[0] == "xfs_growfs" {
			found = true
			assert.Equal(t, []string{"xfs_growfs", "/mnt/my data -d /etc"}, a)
		}
	}
	assert.True(t, found)
}

func TestAGrowIsRefusedBeforeAnythingIsWrittenForAReadOnlyMountOrAnUncleanFileSystem(t *testing.T) {
	cases := map[string]struct {
		mut  func(l *partLab)
		want string
	}{
		"read-only mount": {func(l *partLab) {
			writeFile(t, l.fs.root, "proc/self/mounts", "/dev/sdb1 /mnt/data ext4 ro,relatime 0 0\n")
		}, "is mounted read-only at /mnt/data"},
		"errors":      {func(l *partLab) { l.extState = "clean with errors" }, "is not clean (state: clean with errors)"},
		"error count": {func(l *partLab) { l.extState = "clean\nFS Error count:           3" }, "has recorded 3 errors"},
	}
	for name, c := range cases {
		l := growLab(t, "gpt")
		c.mut(l)
		p, err := planPartition(context.Background(), l.sysEnv, growReq())
		require.NoError(t, err, name)
		assert.Contains(t, strings.Join(p.Refusals, ";"), c.want, name)
		r := growReq()
		r.Serial, r.PlanDigest, r.Ack = p.Serial, p.Digest, true
		_, err = applyPartition(context.Background(), l.sysEnv, r)
		require.Error(t, err, name)
		assert.Empty(t, l.writes(), name)
	}
}

func TestAGPTDiskWhoseBackupTableIsNotAtTheEndIsRefusedAndTheCauseIsNamed(t *testing.T) {
	l := growLab(t, "gpt")
	l.table.Table.LastLBA = 100000 // the table was made for a smaller disk, as after cloning onto a larger card
	p, err := planPartition(context.Background(), l.sysEnv, growReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "the backup copy of this disk's partition table is not at the end of the disk")
	assert.Contains(t, strings.Join(p.Refusals, ";"), "cloned onto a larger one")
}

func TestAMountedExtFileSystemThatCarriesNeedsRecoveryIsGrownBecauseThatIsNormalWhileItIsMounted(t *testing.T) {
	l := growLab(t, "gpt")
	l.extFeat = "has_journal ext_attr needs_recovery extent" // what dumpe2fs lists for a healthy mounted ext4
	p, err := planPartition(context.Background(), l.sysEnv, growReq())
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
}

// delLab is a disk with two partitions, the second holding an unmounted ext4 file system.
func delLab(t *testing.T, label string) *partLab {
	l := newPartLab(t, label)
	l.table.Table.Partitions = append(l.table.Table.Partitions, sfdiskPart{Node: "/dev/sdb2", Start: 22528, Size: 40960, Type: partTypeNames["linux"][map[bool]int{true: 0, false: 1}[label == "gpt"]], Name: "second"})
	l.disk.Children = append(l.disk.Children, fmtNode{Name: "sdb2", Path: "/dev/sdb2", Type: "part", Size: flexInt(20 * partMiB), Fstype: "ext4", UUID: "uuid-two", PartUUID: "puuid-two", Label: "scratch"})
	return l
}

func delReq(n int32) *pb.PartitionRequest {
	return &pb.PartitionRequest{Action: "delete", Disk: "/dev/sdb", Number: n}
}

func TestRemovingAPartitionNamesItByItsPlaceAndIdsSavesTheTableFirstAndNeedsTheTick(t *testing.T) {
	l := delLab(t, "gpt")
	p, err := planPartition(context.Background(), l.sysEnv, delReq(2))
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	assert.Contains(t, p.Summary, "Remove /dev/sdb2 from the partition table")
	assert.Contains(t, p.Before, "starts at sector 22528")
	assert.Contains(t, p.Before, "ext4 file system labelled scratch")
	ids := strings.Join(p.Ids, ";")
	assert.Contains(t, ids, "/dev/sdb2 starts at sector 22528 and is 40960 sectors long")
	assert.Contains(t, ids, "sdb2 partition id puuid-two")
	assert.Contains(t, strings.Join(p.Warnings, ";"), "can no longer be reached through the table")

	r := delReq(2)
	r.Serial, r.PlanDigest = p.Serial, p.Digest
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err, "no tick, no write")
	assert.Empty(t, l.writes())

	// A tick for the plan of partition 2 does not remove partition 1.
	r = delReq(1)
	r.Serial, r.PlanDigest, r.Ack = p.Serial, p.Digest, true
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Len(t, l.table.Table.Partitions, 2)

	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, delReq(2)))
	require.NoError(t, err)
	ran := l.ran()
	assert.Contains(t, ran, "sfdisk --no-reread --delete /dev/sdb 2")
	assert.Less(t, strings.Index(ran, "sfdisk --dump"), strings.Index(ran, "--delete /dev/sdb 2"))
	assert.Contains(t, ran, "partx --delete --nr 2 /dev/sdb")
	require.Len(t, l.table.Table.Partitions, 1)
	assert.Equal(t, "/dev/sdb1", l.table.Table.Partitions[0].Node)
	assert.False(t, res.Restored)
}

func TestRemovingAPartitionIsRefusedWhileItIsInUseListedInFstabOrASystemPartition(t *testing.T) {
	cases := map[string]struct {
		mut  func(l *partLab)
		want string
	}{
		"mounted": {func(l *partLab) { l.disk.Children[1].Mountpoint = "/mnt/x" }, "is not removed while it is mounted at /mnt/x"},
		"swap":    {func(l *partLab) { l.disk.Children[1].Fstype, l.disk.Children[1].Mountpoint = "swap", "[SWAP]" }, "used as swap"},
		"lvm":     {func(l *partLab) { l.disk.Children[1].Fstype = "LVM2_member" }, "physical volume of LVM"},
		"raid":    {func(l *partLab) { l.disk.Children[1].Fstype = "linux_raid_member" }, "member of a RAID array"},
		"holder": {func(l *partLab) {
			l.disk.Children[1].Children = []fmtNode{{Name: "md0", Path: "/dev/md0", Type: "raid1"}}
		}, "another device (md0) is built on it"},
		"fstab by uuid": {func(l *partLab) {
			writeFile(t, l.fs.root, "etc/fstab", "UUID=uuid-two /srv/data ext4 defaults 0 2\n")
		}, "is listed in /etc/fstab (/srv/data)"},
		"fstab by path": {func(l *partLab) {
			writeFile(t, l.fs.root, "etc/fstab", "/dev/sdb2 /srv/data ext4 defaults 0 2\n")
		}, "is listed in /etc/fstab"},
		"fstab by partuuid": {func(l *partLab) {
			writeFile(t, l.fs.root, "etc/fstab", "PARTUUID=puuid-two /srv/data ext4 defaults 0 2\n")
		}, "is listed in /etc/fstab"},
		"efi system partition": {func(l *partLab) { l.table.Table.Partitions[1].Type = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B" }, "it is not removed from here"},
		"no such partition":    {func(l *partLab) {}, "has no partition 9"},
		"extended on dos": {func(l *partLab) {
			l.table.Table.Label = "dos"
			l.table.Table.Partitions[1].Type = "5"
		}, "extended partition"},
	}
	for name, c := range cases {
		l := delLab(t, "gpt")
		c.mut(l)
		n := int32(2)
		if name == "no such partition" {
			n = 9
		}
		p, err := planPartition(context.Background(), l.sysEnv, delReq(n))
		require.NoError(t, err, name)
		assert.Contains(t, strings.Join(p.Refusals, ";"), c.want, name)
	}
	// A line in fstab for the other partition does not stop this one.
	l := delLab(t, "gpt")
	writeFile(t, l.fs.root, "etc/fstab", "UUID=something-else / ext4 defaults 0 1\n")
	p, err := planPartition(context.Background(), l.sysEnv, delReq(2))
	require.NoError(t, err)
	assert.Empty(t, p.Refusals)
}

func TestARemoveThatFailsOrLeavesTheTableDifferentPutsTheSavedTableBack(t *testing.T) {
	l := delLab(t, "gpt")
	r := l.confirmed(t, delReq(2))
	l.failOn = "--delete"
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.Len(t, l.table.Table.Partitions, 2)

	l = delLab(t, "gpt")
	r = l.confirmed(t, delReq(2))
	l.skewWrite = true // sfdisk "works" but the partition is still there
	res, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the partition is still in the table")
}

func TestARemovedPartitionIsDroppedFromTheKernelAloneEvenWithAnotherOneMounted(t *testing.T) {
	l := delLab(t, "gpt")
	l.disk.Children[0].Mountpoint = "/mnt/data"
	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, delReq(2)))
	require.NoError(t, err)
	assert.Contains(t, l.ran(), "partx --delete --nr 2 /dev/sdb")
	assert.NotContains(t, l.ran(), "partprobe")
	assert.NotContains(t, strings.Join(res.Steps, ";"), "the kernel still has the old table")
}

// cloneLab is a disk whose GPT was made for a smaller disk: the usable area ends well before the end.
func cloneLab(t *testing.T) *partLab {
	l := newPartLab(t, "gpt")
	l.table.Table.LastLBA = 100000
	return l
}

func moveReq() *pb.PartitionRequest {
	return &pb.PartitionRequest{Action: "movebackup", Disk: "/dev/sdb"}
}

func TestMovingTheBackupTableSavesTheTableFirstChangesNothingElseAndNeedsTheTick(t *testing.T) {
	l := cloneLab(t)
	p, err := planPartition(context.Background(), l.sysEnv, moveReq())
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	assert.Contains(t, p.Summary, "Move the backup copy of the partition table of /dev/sdb to the end of the disk")
	assert.Contains(t, strings.Join(p.Warnings, ";"), "No partition is moved, resized or changed")

	r := moveReq()
	r.Serial, r.PlanDigest = p.Serial, p.Digest
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err, "no tick, no write")
	assert.NotContains(t, l.ran(), "--relocate")

	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, moveReq()))
	require.NoError(t, err)
	ran := l.ran()
	assert.Contains(t, ran, "sfdisk --no-reread --relocate gpt-bak-std /dev/sdb")
	assert.Less(t, strings.Index(ran, "sfdisk --dump"), strings.Index(ran, "--relocate gpt-bak-std"))
	assert.EqualValues(t, int64(l.disk.Size)/512-34, l.table.Table.LastLBA)
	assert.Len(t, l.table.Table.Partitions, 1)
	assert.NotContains(t, ran, "partprobe")
	assert.NotContains(t, ran, "partx")
	assert.False(t, res.Restored)
}

func TestMovingTheBackupTableRefusals(t *testing.T) {
	l := newPartLab(t, "gpt") // already at the end
	p, err := planPartition(context.Background(), l.sysEnv, moveReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "already at the end of the disk")

	l = newPartLab(t, "dos")
	p, err = planPartition(context.Background(), l.sysEnv, moveReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "only a GPT has a backup copy")

	l = cloneLab(t)
	l.noRelocate = true
	p, err = planPartition(context.Background(), l.sysEnv, moveReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "--relocate needs util-linux 2.36")
}

func TestAMoveOfTheBackupTableThatFailsOrDoesNotReadBackPutsTheSavedTableBack(t *testing.T) {
	l := cloneLab(t)
	r := l.confirmed(t, moveReq())
	l.failOn = "--relocate"
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)

	l = cloneLab(t)
	r = l.confirmed(t, moveReq())
	l.skewWrite = true // sfdisk "works" but the table still stops short
	res, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.Contains(t, strings.Join(res.Steps, ";"), "still not at the end of the disk")
}

func TestTheGrowRefusalForAMisplacedBackupTableNamesTheMoveAsTheWayOut(t *testing.T) {
	l := growLab(t, "gpt")
	l.table.Table.LastLBA = 100000
	p, err := planPartition(context.Background(), l.sysEnv, growReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "move the backup partition table")
}

func TestAMoveThatChangesTheDiskIdOrAPartitionGUIDFailsAndNamesWhatChanged(t *testing.T) {
	// A changed GUID with the table id as it was: the saved table is put back.
	l := cloneLab(t)
	l.table.Table.ID = "DISK-ID"
	l.table.Table.Partitions[0].UUID = "guid-one"
	r := l.confirmed(t, moveReq())
	l.changeIDs = true
	l.keepTableID = true
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the id (GUID) of partition /dev/sdb1 changed from guid-one to changed-guid")
	assert.Equal(t, "guid-one", l.table.Table.Partitions[0].UUID)

	// A changed disk id: the table is no longer the one that was saved, so it is not overwritten, and the error says so.
	l = cloneLab(t)
	l.table.Table.ID = "DISK-ID"
	l.table.Table.Partitions[0].UUID = "guid-one"
	r = l.confirmed(t, moveReq())
	l.changeIDs = true
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the disk's own id changed from DISK-ID to CHANGED-DISK-ID")
	assert.Contains(t, err.Error(), "the saved table was not put back")
}

func TestMovingTheBackupTableOnTheDiskHoldingTheSystemIsRefusedAndNothingIsWritten(t *testing.T) {
	l := cloneLab(t)
	l.disk.Children[0].Mountpoint = "/"
	p, err := planPartition(context.Background(), l.sysEnv, moveReq())
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "holds the node's system")
	assert.Contains(t, strings.Join(p.Warnings, ";"), "the node's own card")
	r := moveReq()
	r.Serial, r.PlanDigest, r.Ack = p.Serial, p.Digest, true
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.NotContains(t, l.ran(), "--relocate")
	assert.NotContains(t, l.ran(), "sfdisk --dump")
}

func TestARemovedPartitionThatTheKernelStillListsIsSaidInAStepThatStartsWithTheKernel(t *testing.T) {
	l := delLab(t, "gpt")
	writeFile(t, l.fs.root, "sys/block/sdb/sdb2/size", "40960\n")
	res, err := applyPartition(context.Background(), l.sysEnv, l.confirmed(t, delReq(2)))
	require.NoError(t, err)
	got := ""
	for _, s := range res.Steps {
		if strings.HasPrefix(s, "the kernel ") {
			got = s
		}
	}
	assert.Contains(t, got, "the kernel still has sdb2 listed")
	assert.Contains(t, got, "partx --delete --nr 2 /dev/sdb")

	l = delLab(t, "gpt")
	res, err = applyPartition(context.Background(), l.sysEnv, l.confirmed(t, delReq(2)))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(res.Steps, ";"), "the kernel no longer lists sdb2")
}

func TestARemoveThatChangesTheDiskIdOrAnotherPartitionsGUIDIsPutBack(t *testing.T) {
	l := delLab(t, "gpt")
	l.table.Table.ID = "DISK-ID"
	l.table.Table.Partitions[0].UUID = "guid-one"
	r := l.confirmed(t, delReq(2))
	l.changeIDs = true
	res, err := applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.True(t, res.Restored)
	assert.Contains(t, strings.Join(res.Steps, ";"), "partition /dev/sdb1 is not as it was")
	assert.Len(t, l.table.Table.Partitions, 2)
}

func TestRemovingAPartitionOnTheDiskHoldingTheSystemIsRefusedAndNothingIsWritten(t *testing.T) {
	l := delLab(t, "gpt")
	l.disk.Children[0].Mountpoint = "/"
	p, err := planPartition(context.Background(), l.sysEnv, delReq(2))
	require.NoError(t, err)
	assert.Contains(t, strings.Join(p.Refusals, ";"), "holds the node's system")
	r := delReq(2)
	r.Serial, r.PlanDigest, r.Ack = p.Serial, p.Digest, true
	_, err = applyPartition(context.Background(), l.sysEnv, r)
	require.Error(t, err)
	assert.Empty(t, l.writes())
	assert.NotContains(t, l.ran(), "--delete")
	assert.NotContains(t, l.ran(), "sfdisk --dump")
}

func TestThePlanDoesNotSayEmptyWhenNoFileSystemWasRecognised(t *testing.T) {
	l := delLab(t, "gpt")
	l.disk.Children[1].Fstype = ""
	p, err := planPartition(context.Background(), l.sysEnv, delReq(2))
	require.NoError(t, err)
	require.Empty(t, p.Refusals)
	assert.Contains(t, p.Before, "no file system was recognised (it may still hold data)")
	assert.NotContains(t, strings.ToLower(p.Before+p.After+strings.Join(p.Warnings, ";")), "empty")
}

func TestTheSavedTableIsPutBackEvenWhenTheTimeForTheChangeRanOut(t *testing.T) {
	l := newPartLab(t, "gpt")
	before, _ := json.Marshal(l.table)
	r := l.confirmed(t, l.req())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := l.runIn
	l.runIn = func(c context.Context, stdin, name string, args ...string) ([]byte, error) {
		if err := c.Err(); err != nil {
			return nil, err // a command given a context that has run out does not run
		}
		out, err := orig(c, stdin, name, args...)
		if strings.Contains(strings.Join(args, " "), "--append") {
			cancel() // the time for the change runs out while sfdisk is writing
			return out, errors.New("signal: killed")
		}
		return out, err
	}
	res, err := applyPartition(ctx, l.sysEnv, r)
	require.Error(t, err)
	require.NotNil(t, res)
	assert.True(t, res.Restored, "%v", res.Steps)
	after, _ := json.Marshal(l.table)
	assert.JSONEq(t, string(before), string(after))
}
