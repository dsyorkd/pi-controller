package agent

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Growing the last partition of a disk into the free space after it, and the file system on it. The partition
// entry is the only thing in the table that changes. A file system that has been grown is not shrunk back from
// here, so this cannot be undone once it has run; the plan says so and the confirmation tick covers it.
//
// Only a partition that is the last on the disk and has free space right after it is grown, and only one that holds
// an ext2, ext3, ext4 or xfs file system that is mounted (both grow while mounted). Anything else is refused. The
// disk holding / or /boot is refused as for every partition change.

const growWait = 10 * time.Minute

// growFsKinds are the file systems that are grown here, with the tool that grows each.
var growFsKinds = map[string]string{"ext2": "resize2fs", "ext3": "resize2fs", "ext4": "resize2fs", "xfs": "xfs_growfs"}

// partitionNodeInfo finds the lsblk entry of a partition node.
func partitionNodeInfo(d *fmtNode, node string) *fmtNode {
	var found *fmtNode
	walkFmt(d, func(n *fmtNode) {
		if found == nil && (n.Path == node || "/dev/"+n.Name == node) {
			found = n
		}
	})
	return found
}

// planGrow fills the plan for growing a partition and returns what refuses it.
func planGrow(ctx context.Context, p *pb.PartitionPlan, req *pb.PartitionRequest, doc sfdiskDoc, sector int64, d *fmtNode, e sysEnv) []string {
	part := doc.find(p.Disk, req.GetNumber())
	if part == nil {
		return []string{fmt.Sprintf("the disk has no partition %d", req.GetNumber())}
	}
	if doc.Table.Label == "dos" {
		for _, q := range doc.Table.Partitions {
			if extendedDos(q.Type) {
				return []string{"the disk has an extended partition; growing a partition on a table like that is not done from here"}
			}
		}
	}
	end := part.Start + part.Size
	for _, q := range doc.Table.Partitions {
		if q.Node != part.Node && q.Start+q.Size > end {
			return []string{fmt.Sprintf("%s is not the last partition on the disk; only the last one is grown, and nothing is moved", part.Node)}
		}
	}
	if doc.Table.Label == "gpt" && p.DiskSizeBytes/sector > doc.Table.LastLBA+1+33 {
		return []string{"the backup copy of this disk's partition table is not at the end of the disk, which is what is left after the disk or card was cloned onto a larger one; the space after the table's end cannot be used until the backup table is moved to the end (sgdisk -e), which is not done from here yet"}
	}
	gapEnd := int64(0)
	for _, g := range freeGaps(doc, sector, p.DiskSizeBytes/sector) {
		if g.StartBytes == end*sector {
			gapEnd = (g.StartBytes + g.SizeBytes) / sector
		}
	}
	// The new end is on a 1 MiB boundary, so the partition stays aligned.
	mib := int64(partMiB) / sector
	newEnd := gapEnd / mib * mib
	if gapEnd == 0 || (newEnd-end)*sector < partMiB {
		return []string{fmt.Sprintf("there is no free space of at least 1 MiB right after %s", part.Node)}
	}
	if r := growFsRefusal(ctx, d, part.Node, e); r != "" {
		return []string{r}
	}
	fs := partitionNodeInfo(d, part.Node)
	oldBytes, newBytes := part.Size*sector, (newEnd-part.Start)*sector
	p.StartBytes, p.SizeBytes = part.Start*sector, newBytes
	p.Summary = fmt.Sprintf("Grow %s and its %s file system by %s", part.Node, fs.Fstype, fmtSize(newBytes-oldBytes))
	p.Before = fmt.Sprintf("%s, %s file system mounted at %s", fmtSize(oldBytes), fs.Fstype, fs.Mountpoint)
	p.After = fmt.Sprintf("%s, the file system fills it", fmtSize(newBytes))
	p.Warnings = append(p.Warnings,
		"Growing a file system cannot be undone: it is not shrunk back from here. The partition table is saved first and put back if the partition cannot be made larger, but not once the file system has been grown.",
		"A power cut or a failure between the two steps leaves the partition larger and the file system at its old size, which still works; the result says how to finish.")
	p.Steps = []string{"save the partition table", fmt.Sprintf("sfdisk --no-reread -N %d %s: make the partition end at %d", req.GetNumber(), p.Disk, newEnd),
		fmt.Sprintf("partx --update --nr %d %s: tell the kernel the new size", req.GetNumber(), p.Disk), growCommand(fs, part.Node), "read the table back and check the size"}
	return nil
}

// growArgs is the tool and the arguments that grow the file system on a partition. The arguments stay a list: a
// mount point may hold a space or anything else a shell would split.
func growArgs(fs *fmtNode, node string) (string, []string) {
	if growFsKinds[fs.Fstype] == "xfs_growfs" {
		return "xfs_growfs", []string{fs.Mountpoint}
	}
	return "resize2fs", []string{node}
}

// growCommand is the same command as one line, for the plan and the result, never to be run.
func growCommand(fs *fmtNode, node string) string {
	tool, args := growArgs(fs, node)
	return tool + " " + strings.Join(args, " ")
}

// growFsRefusal says why the file system on a partition is not grown, or "".
func growFsRefusal(ctx context.Context, d *fmtNode, node string, e sysEnv) string {
	fs := partitionNodeInfo(d, node)
	if fs == nil {
		return node + " could not be found on the disk"
	}
	tool, ok := growFsKinds[fs.Fstype]
	switch {
	case !ok && fs.Fstype == "":
		return node + " has no file system that was seen, so there is nothing to grow"
	case !ok:
		return fmt.Sprintf("the %s on %s is not grown from here (only ext2, ext3, ext4 and xfs are)", fs.Fstype, node)
	case len(fs.Children) > 0:
		return fmt.Sprintf("another device (%s) is built on %s", fs.Children[0].Name, node)
	case fs.Mountpoint == "":
		return node + " is not mounted; mount it first, because its file system is grown while it is mounted"
	case fs.Mountpoint == "[SWAP]":
		return node + " is used as swap"
	case !e.has(tool):
		return tool + " is not installed, so the file system cannot be grown"
	case !e.has("partx"):
		return "partx is not installed, so the kernel cannot be told the partition is larger"
	}
	if why := growMountRefusal(e, node, fs.Mountpoint); why != "" {
		return why
	}
	if tool == "resize2fs" {
		return growExtRefusal(ctx, e, node)
	}
	return ""
}

// growMountRefusal says why a file system mounted read-only is not grown: the resize would fail after the table was
// already written.
func growMountRefusal(e sysEnv, node, mountpoint string) string {
	mounts, err := parseMounts(e.fs)
	if err != nil {
		return fmt.Sprintf("could not read /proc/self/mounts (%v), so whether %s is mounted read-only was not checked", err, node)
	}
	for _, m := range mounts {
		if m.target != mountpoint || (m.source != node && !strings.HasPrefix(m.source, "/dev/")) {
			continue
		}
		for _, o := range strings.Split(m.options, ",") {
			if o == "ro" {
				return fmt.Sprintf("%s is mounted read-only at %s; a file system is only grown while it can be written", node, mountpoint)
			}
		}
	}
	return ""
}

// growExtRefusal says why an ext file system that is not clean, or has recorded errors, is not grown: it should be
// checked first.
func growExtRefusal(ctx context.Context, e sysEnv, node string) string {
	if !e.has("dumpe2fs") {
		return "dumpe2fs is not installed, so whether the file system is clean could not be checked"
	}
	out, err := e.run(ctx, "dumpe2fs", "-h", node)
	if err != nil && len(out) == 0 {
		return fmt.Sprintf("the state of the file system on %s could not be read (%v)", node, err)
	}
	state := ""
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "Filesystem state:"); ok {
			state = strings.TrimSpace(v)
		}
		// needs_recovery is not looked at: a journalled ext file system carries it the whole time it is mounted read-write.
		if v, ok := strings.CutPrefix(line, "FS Error count:"); ok && strings.TrimSpace(v) != "0" {
			return fmt.Sprintf("the file system on %s has recorded %s errors; check it first, then grow it", node, strings.TrimSpace(v))
		}
	}
	if state != "clean" {
		if state == "" {
			state = "unknown"
		}
		return fmt.Sprintf("the file system on %s is not clean (state: %s); check it first, then grow it", node, state)
	}
	return ""
}

// growAfterTable runs what follows a verified table write: tell the kernel, then grow the file system. It returns
// an error when the kernel could not take the new size (the saved table is then put back by the caller, since
// nothing else changed) and a note when the file system could not be grown (the partition stays larger).
func growAfterTable(ctx context.Context, e sysEnv, p *pb.PartitionPlan, req *pb.PartitionRequest, sector int64, res *pb.PartitionResult) (kernelErr error, fsNote string) {
	n := fmt.Sprint(req.GetNumber())
	res.Steps = append(res.Steps, "partx --update --nr "+n+" "+p.Disk)
	if out, err := e.run(ctx, "partx", "--update", "--nr", n, p.Disk); err != nil {
		return fmt.Errorf("the kernel did not take the new size (%v: %s)", err, strings.TrimSpace(firstLine(string(out), nil))), ""
	}
	node := partitionNode(p.Disk, req.GetNumber())
	want := fmt.Sprint(p.SizeBytes / sector)
	if got := sysfsString(e, filepath.Join(sysBlockDir, path.Base(p.Disk), path.Base(node)), "size"); got != "" && got != want {
		return fmt.Errorf("the kernel lists %s with %s sectors, not the %s that were written", node, got, want), ""
	}
	d, err := readFormatDisk(ctx, e, p.Disk)
	if err != nil {
		return nil, "the disk could not be read again (" + err.Error() + "), so the file system was not grown; the partition is now larger"
	}
	fs := partitionNodeInfo(d, node)
	if fs == nil || growFsKinds[fs.Fstype] == "" || fs.Mountpoint == "" {
		return nil, "the file system could not be found mounted again, so it was not grown; the partition is now larger"
	}
	cmd := growCommand(fs, node)
	res.Steps = append(res.Steps, cmd)
	tool, args := growArgs(fs, node)
	gctx, cancel := context.WithTimeout(ctx, growWait)
	defer cancel()
	if out, err := e.runWide(gctx, tool, args...); err != nil {
		return nil, fmt.Sprintf("%s failed (%v: %s). The partition is now larger, and the file system still works at its old size; run %s once the cause is fixed", tool, err, strings.TrimSpace(firstLine(string(out), nil)), cmd)
	}
	res.Steps = append(res.Steps, "the file system now fills the partition")
	return nil, ""
}
