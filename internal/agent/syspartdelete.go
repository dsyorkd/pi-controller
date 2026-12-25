package agent

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Removing one partition from the table. Nothing in the partition is erased, but the data is no longer reachable
// by name, so the plan names the partition by its start, size and ids, and the confirmation is bound to that plan:
// a different partition (another disk, a table that changed since) has another digest. A partition that is in use
// in any way, that is listed in /etc/fstab, or that holds the system or boot is refused. The table is saved first,
// and putting it back restores the partition as it was.

// planDelete fills the plan for removing a partition and returns what refuses it.
func planDelete(p *pb.PartitionPlan, req *pb.PartitionRequest, doc sfdiskDoc, sector int64, d *fmtNode, e sysEnv) []string {
	part := doc.find(p.Disk, req.GetNumber())
	if part == nil {
		return []string{fmt.Sprintf("the disk has no partition %d", req.GetNumber())}
	}
	if doc.Table.Label == "dos" {
		for _, q := range doc.Table.Partitions {
			if extendedDos(q.Type) {
				return []string{"the disk has an extended partition; removing from a table like that is not done from here"}
			}
		}
	}
	if why := systemPartTypes[strings.ToLower(part.Type)]; why != "" {
		return []string{fmt.Sprintf("%s is %s; it is not removed from here", part.Node, why)}
	}
	if use := partitionUse(d, part.Node); use != "" {
		return []string{fmt.Sprintf("%s is not removed while %s; stop using it first", part.Node, use)}
	}
	if why := partitionFstabRefusal(e, d, part.Node); why != "" {
		return []string{why}
	}
	fs := partitionNodeInfo(d, part.Node)
	what := "no file system was recognised (it may still hold data)"
	if fs != nil && fs.Fstype != "" {
		what = fs.Fstype + " file system"
		if fs.Label != "" {
			what += " labelled " + fs.Label
		}
	}
	p.StartBytes, p.SizeBytes = part.Start*sector, part.Size*sector
	p.Summary = fmt.Sprintf("Remove %s from the partition table", part.Node)
	p.Before = fmt.Sprintf("%s: starts at sector %d, %s, type %s, %s", part.Node, part.Start, fmtSize(part.Size*sector), part.Type, what)
	p.After = fmt.Sprintf("%s of free space where it was; the partitions after it keep their numbers", fmtSize(part.Size*sector))
	p.Ids = append(p.Ids, fmt.Sprintf("%s starts at sector %d and is %d sectors long", part.Node, part.Start, part.Size))
	if part.Name != "" {
		p.Ids = append(p.Ids, fmt.Sprintf("%s partition name %s", part.Node, part.Name))
	}
	p.Warnings = append(p.Warnings,
		"The data in the partition is not erased, but it can no longer be reached through the table, and anything that names the partition (a line in /etc/fstab, /etc/crypttab, a boot entry, a container volume) stops matching. The table as it is now is saved first; putting it back restores the partition as long as nothing was written to that space in between.")
	p.Steps = []string{"save the partition table", fmt.Sprintf("sfdisk --no-reread --delete %s %d", p.Disk, req.GetNumber()), "read the table back and check only that partition is gone",
		fmt.Sprintf("partx --delete --nr %d %s: tell the kernel (or partprobe)", req.GetNumber(), p.Disk)}
	return nil
}

// partitionFstabRefusal says whether /etc/fstab (or fstab.d) lists the partition by its path, id or name.
func partitionFstabRefusal(e sysEnv, d *fmtNode, node string) string {
	ids := map[string]string{}
	for k, v := range diskIdentifiers(e, d) {
		if v == strings.TrimPrefix(node, "/dev/") {
			ids[k] = v
		}
	}
	files, err := fstabFiles(e)
	if err != nil {
		return fmt.Sprintf("could not read /etc/fstab.d (%v), so whether %s is listed there was not checked", err, node)
	}
	root := strings.TrimSuffix(e.fs.root, "/")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Sprintf("could not read %s (%v), so whether %s is listed there was not checked", strings.TrimPrefix(f, root), err, node)
		}
		for _, l := range strings.Split(string(b), "\n") {
			fl := strings.Fields(strings.SplitN(l, "#", 2)[0])
			if len(fl) < 2 {
				continue
			}
			if who := whichDevice(e, ids, fl[0]); who != "" {
				return fmt.Sprintf("%s is listed in %s (%s); remove that line first", node, strings.TrimPrefix(f, root), fl[1])
			}
		}
	}
	return ""
}

// verifyDelete checks that only the planned partition is gone from the table.
func verifyDelete(doc, before sfdiskDoc, p *pb.PartitionPlan, req *pb.PartitionRequest) error {
	if doc.find(p.Disk, req.GetNumber()) != nil {
		return fmt.Errorf("the partition is still in the table")
	}
	// The disk's own id and the GUID of every partition that stays must be the same: boot lines and fstab name them.
	if doc.Table.ID != before.Table.ID {
		return fmt.Errorf("the disk's own id changed from %s to %s", before.Table.ID, doc.Table.ID)
	}
	if len(doc.Table.Partitions) != len(before.Table.Partitions)-1 {
		return fmt.Errorf("the table has %d partitions, expected %d", len(doc.Table.Partitions), len(before.Table.Partitions)-1)
	}
	gone := partitionNode(p.Disk, req.GetNumber())
	for _, o := range before.Table.Partitions {
		if o.Node == gone {
			continue
		}
		found := false
		for _, q := range doc.Table.Partitions {
			if q.Node == o.Node && q.Start == o.Start && q.Size == o.Size && q.Type == o.Type && q.Name == o.Name && q.UUID == o.UUID {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("partition %s is not as it was", o.Node)
		}
	}
	return nil
}

// kernelListsRemoved says, as a step, whether the kernel still lists the partition that was removed. A kernel that
// still lists it means the removed space may still look in use there until the partition is dropped or the node
// restarts.
func kernelListsRemoved(e sysEnv, p *pb.PartitionPlan, number int32) string {
	node := partitionNode(p.Disk, number)
	if sysfsString(e, filepath.Join(sysBlockDir, path.Base(p.Disk), path.Base(node)), "size") == "" {
		return "the kernel no longer lists " + path.Base(node)
	}
	return fmt.Sprintf("the kernel still has %s listed: it is not in the disk's table any more; restart the node, or run partx --delete --nr %d %s once nothing uses it", path.Base(node), number, p.Disk)
}
