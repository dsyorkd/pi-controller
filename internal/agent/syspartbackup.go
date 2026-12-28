package agent

import (
	"context"
	"fmt"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Moving the backup copy of a GPT to the end of the disk. A disk or card that was cloned onto a larger one keeps its
// backup table where the smaller one ended, and the space after it is not offered to anything. sfdisk --relocate
// gpt-bak-std rewrites the table so that its backup sits at the end of the device and the usable area reaches it.
// No partition moves and nothing in a partition changes, so this can be done with partitions mounted; it is its own
// action so that it has its own plan and its own confirmation.

// gptBackupMisplaced says whether the disk is larger than its GPT says: the backup table is not on the last sectors.
func gptBackupMisplaced(doc sfdiskDoc, diskSectors int64) bool {
	return doc.Table.Label == "gpt" && diskSectors > doc.Table.LastLBA+1+33
}

// planMoveBackup fills the plan for moving the backup table to the end and returns what refuses it.
func planMoveBackup(ctx context.Context, p *pb.PartitionPlan, doc sfdiskDoc, sector int64, e sysEnv) []string {
	if doc.Table.Label != "gpt" {
		return []string{"only a GPT has a backup copy of its table; this disk has a " + strings.ToUpper(doc.Table.Label) + " table"}
	}
	sectors := p.DiskSizeBytes / sector
	if !gptBackupMisplaced(doc, sectors) {
		return []string{"the backup copy of the partition table is already at the end of the disk; there is nothing to move"}
	}
	if out, err := e.run(ctx, "sfdisk", "--help"); err != nil && len(out) == 0 || !strings.Contains(string(out), "--relocate") {
		return []string{"this sfdisk cannot move the backup table (--relocate needs util-linux 2.36 or newer)"}
	}
	newLast := sectors - 34
	p.Summary = fmt.Sprintf("Move the backup copy of the partition table of %s to the end of the disk", p.Disk)
	p.Before = fmt.Sprintf("the table covers sectors up to %d of %d, so %s at the end of the disk is not available", doc.Table.LastLBA, sectors, fmtSize((sectors-doc.Table.LastLBA-34)*sector))
	p.After = fmt.Sprintf("the table covers up to sector %d, the backup copy is on the last sectors of the disk", newLast)
	p.Warnings = append(p.Warnings,
		"No partition is moved, resized or changed, and nothing in a partition is touched; only the table's own header and its backup copy are rewritten. The disk's own id and every partition's id stay the same, and this is checked after the write. The partition table is saved first and put back if the change does not work.",
		"The disk the node runs from (the one holding / or /boot, such as the node's own card) is refused here, as for every partition change.",
		"This makes the free space after the last partition available. Growing a partition into it is a separate change with its own confirmation.")
	p.Steps = []string{"save the partition table", "sfdisk --no-reread --relocate gpt-bak-std " + p.Disk, "read the table back and check the partitions are the same and the table reaches the end"}
	return nil
}

// verifyMoveBackup checks that the partitions are as they were and the table now reaches the end of the disk.
func verifyMoveBackup(doc, before sfdiskDoc, p *pb.PartitionPlan, sector int64) error {
	if len(doc.Table.Partitions) != len(before.Table.Partitions) {
		return fmt.Errorf("the table has %d partitions, expected %d", len(doc.Table.Partitions), len(before.Table.Partitions))
	}
	// The disk's own id and every partition's GUID must be the same: a boot line or an fstab entry may name them.
	if doc.Table.ID != before.Table.ID {
		return fmt.Errorf("the disk's own id changed from %s to %s", before.Table.ID, doc.Table.ID)
	}
	for i, q := range doc.Table.Partitions {
		o := before.Table.Partitions[i]
		if q.UUID != o.UUID {
			return fmt.Errorf("the id (GUID) of partition %s changed from %s to %s", q.Node, o.UUID, q.UUID)
		}
		if q.Start != o.Start || q.Size != o.Size || q.Type != o.Type || q.Name != o.Name {
			return fmt.Errorf("partition %s is not as it was", q.Node)
		}
	}
	if gptBackupMisplaced(doc, p.DiskSizeBytes/sector) {
		return fmt.Errorf("the backup copy of the table is still not at the end of the disk")
	}
	return nil
}
