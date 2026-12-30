package services

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// ErrAgentTooOld means the node's agent does not know the request yet.
var ErrAgentTooOld = errors.New("the node's agent is too old for this view")

// SystemAgent is what NodeSystemService needs from a node's agent.
type SystemAgent interface {
	SystemInventory(ctx context.Context, node *models.Node) (*pb.GetSystemInventoryResponse, error)
	ServiceAction(ctx context.Context, node *models.Node, unit, action string) (*pb.ServiceInfo, error)
	ServiceLogs(ctx context.Context, node *models.Node, unit string, lines int) ([]string, error)
	DiskHealth(ctx context.Context, node *models.Node, refresh bool) (*pb.GetDiskHealthResponse, error)
	Firewall(ctx context.Context, node *models.Node) (*pb.GetFirewallResponse, error)
	SSH(ctx context.Context, node *models.Node) (*pb.GetSSHResponse, error)
	Security(ctx context.Context, node *models.Node) (*pb.GetSecurityResponse, error)
	Sensors(ctx context.Context, node *models.Node) (*pb.GetSensorsResponse, error)
	GetWifi(ctx context.Context, node *models.Node) (*pb.WifiView, error)
	GetBootLine(ctx context.Context, node *models.Node) (*pb.BootLineView, error)
	BootLineAction(ctx context.Context, node *models.Node, req *pb.BootLineRequest) (*pb.BootLineView, error)
	GetPiConfig(ctx context.Context, node *models.Node) (*pb.PiConfigView, error)
	PiConfigAction(ctx context.Context, node *models.Node, req *pb.PiConfigRequest) (*pb.PiConfigView, error)
	Sysctl(ctx context.Context, node *models.Node) (*pb.GetSysctlResponse, error)
	Hosts(ctx context.Context, node *models.Node) (*pb.GetHostsResponse, error)
	Swap(ctx context.Context, node *models.Node) (*pb.GetSwapResponse, error)
	NetworkInfo(ctx context.Context, node *models.Node) (*pb.GetNetworkInfoResponse, error)
	Locale(ctx context.Context, node *models.Node) (*pb.GetLocaleResponse, error)
	Modules(ctx context.Context, node *models.Node) (*pb.GetModulesResponse, error)
	Processes(ctx context.Context, node *models.Node) (*pb.GetProcessesResponse, error)
	Certificates(ctx context.Context, node *models.Node) (*pb.GetCertificatesResponse, error)
	Devices(ctx context.Context, node *models.Node) (*pb.GetDevicesResponse, error)
	Firmware(ctx context.Context, node *models.Node) (*pb.GetFirmwareResponse, error)
	ListFiles(ctx context.Context, node *models.Node, dir string) (*pb.ListFilesResponse, error)
	ReadFile(ctx context.Context, node *models.Node, file string) (*pb.ReadFileResponse, error)
	StorageLayout(ctx context.Context, node *models.Node) (*pb.GetStorageLayoutResponse, error)
	AccessControl(ctx context.Context, node *models.Node) (*pb.GetAccessControlResponse, error)
	Jobs(ctx context.Context, node *models.Node) (*pb.GetJobsResponse, error)
	Logs(ctx context.Context, node *models.Node, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error)
	Accounts(ctx context.Context, node *models.Node) (*pb.GetAccountsResponse, error)
	StartPackageJob(ctx context.Context, node *models.Node, action string, packages []string, allowNetboot bool) (string, error)
	PackageJob(ctx context.Context, node *models.Node, jobID string, fromLine int) (*pb.PackageJobStatus, error)
	PreviewPackageJob(ctx context.Context, node *models.Node, action string, packages []string) (*pb.PackagePreview, error)
	PackageVersions(ctx context.Context, node *models.Node, names []string) (*pb.PackageVersionsResponse, error)
	UnpinRestorePoint(ctx context.Context, node *models.Node, ref string) (*pb.RestorePoint, error)
	DeleteRestorePoint(ctx context.Context, node *models.Node, ref string) (*pb.RestorePoint, error)
	ListRestorePoints(ctx context.Context, node *models.Node) (*pb.ListRestorePointsResponse, error)
	SaveRestorePoint(ctx context.Context, node *models.Node, names []string) (*pb.RestorePoint, error)
	StartPackageRestore(ctx context.Context, node *models.Node, ref string, names []string) (string, error)
	PreviewPackageRestore(ctx context.Context, node *models.Node, ref string, names []string) (*pb.PackagePreview, error)
	PlanPower(ctx context.Context, node *models.Node, req *pb.PowerRequest) (*pb.PowerPlan, error)
	ApplyPower(ctx context.Context, node *models.Node, req *pb.PowerRequest) (*pb.PowerStatus, error)
	PlanSystemChange(ctx context.Context, node *models.Node, ch *pb.SystemChange) (*pb.SystemChangePlan, error)
	ApplySystemChange(ctx context.Context, node *models.Node, ch *pb.SystemChange, confirmSeconds int) (*pb.SystemChangeStatus, error)
	ConfirmSystemChange(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error)
	ConfirmSystemChangeFresh(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error)
	RetrySystemChangeRollback(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error)
	SystemChange(ctx context.Context, node *models.Node, id string) (*pb.SystemChangeStatus, error)
	PlanFormat(ctx context.Context, node *models.Node, req *pb.FormatRequest) (*pb.FormatPlan, error)
	ApplyFormat(ctx context.Context, node *models.Node, req *pb.FormatRequest) (*pb.FormatResult, error)
	PlanPartition(ctx context.Context, node *models.Node, req *pb.PartitionRequest) (*pb.PartitionPlan, error)
	ApplyPartition(ctx context.Context, node *models.Node, req *pb.PartitionRequest) (*pb.PartitionResult, error)
	PlanLvm(ctx context.Context, node *models.Node, req *pb.LvmRequest) (*pb.LvmPlan, error)
	ApplyLvm(ctx context.Context, node *models.Node, req *pb.LvmRequest) (*pb.LvmResult, error)
	PlanRaid(ctx context.Context, node *models.Node, req *pb.RaidRequest) (*pb.RaidPlan, error)
	ApplyRaid(ctx context.Context, node *models.Node, req *pb.RaidRequest) (*pb.RaidResult, error)
}

// NodeSystemInventory is a node's operating system inventory as the API
// returns it.
type NodeSystemInventory struct {
	NodeID      uint                           `json:"node_id"`
	CollectedAt time.Time                      `json:"collected_at"`
	Inventory   *pb.GetSystemInventoryResponse `json:"inventory"`
}

// NodeSystemService reads what is installed and running on a node.
type NodeSystemService struct {
	replication
	db     *storage.Database
	agent  SystemAgent
	shared auditShared
	gate   LeaderGate
	saves  restoreSaves
	// rollouts says whether a rollout is still active; nil when nothing can tell (then a held restore point needs a confirmation).
	rollouts RolloutStates
	inv      *inventoryCache
}

// NewNodeSystemService creates the service. Actions left "started" by a
// controller that stopped mid-call are marked interrupted: nobody is waiting
// for them any more, and the record must not claim they are still running.
func NewNodeSystemService(db *storage.Database, agent SystemAgent) *NodeSystemService {
	s := &NodeSystemService{db: db, agent: agent, inv: newInventoryCache()}
	if err := s.settleOldActions(time.Now()); err != nil {
		log.Printf("node actions: could not settle old records: %v", err)
	}
	return s
}

// packageJobGrace is how long a package job may run before its record is given up on.
const packageJobGrace = 2 * time.Hour

// settleOldActions marks records still "started" from before this start-up.
// Service actions are synchronous, so they were cut off. A package job keeps
// running on its node and is settled when polled, so only an old one is closed,
// as unknown.
func (s *NodeSystemService) settleOldActions(now time.Time) error {
	if err := s.db.DB().Model(&models.NodeAction{}).Where("result = ? AND area <> ?", models.NodeActionStarted, "packages").
		Updates(map[string]any{"result": models.NodeActionInterrupted, "detail": "the controller stopped before the action finished; it may or may not have run"}).Error; err != nil {
		return err
	}
	return s.db.DB().Model(&models.NodeAction{}).Where("result = ? AND area = ? AND created_at < ?", models.NodeActionStarted, "packages", now.Add(-packageJobGrace)).
		Updates(map[string]any{"result": models.NodeActionUnknown, "detail": "the job was never reported finished"}).Error
}

// unitName and serviceActions are checked before anything is recorded, so the
// audit trail never holds arbitrary text from a URL.
var (
	unitName       = regexp.MustCompile(`^[A-Za-z0-9:_.@\\][A-Za-z0-9:_.@\\-]{0,200}\.service$`)
	serviceActions = map[string]bool{"start": true, "stop": true, "restart": true, "enable": true, "disable": true}
)

// timedOut reports whether an agent error means no answer came in time.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	c := status.Code(err)
	return c == codes.DeadlineExceeded || c == codes.Canceled
}

func (s *NodeSystemService) loadNode(id uint) (*models.Node, error) {
	var node models.Node
	if err := s.db.DB().First(&node, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("load node: %w", err)
	}
	return &node, nil
}

// systemAgentError turns what the agent answered into the service errors the API
// already maps to HTTP codes. The agent's own wording is kept: it says why.
func systemAgentError(err error) error {
	st, ok := status.FromError(err)
	switch {
	case ok && st.Code() == codes.Unimplemented:
		return ErrAgentTooOld
	case ok && st.Code() == codes.InvalidArgument:
		return fmt.Errorf("%w: %s", ErrInvalidInput, st.Message())
	case ok && st.Code() == codes.FailedPrecondition:
		return fmt.Errorf("%w: %s", ErrConflict, st.Message())
	case ok && st.Code() == codes.NotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, st.Message())
	}
	return fmt.Errorf("%w: %v", ErrAgentUnavailable, err)
}

// ServiceAction starts, stops, restarts, enables or disables a systemd
// service on a node. Every attempt is recorded in node_actions: the record is
// written first, so an attempt that never finishes is still on file.
func (s *NodeSystemService) ServiceAction(ctx context.Context, nodeID uint, unit, action, actor string) (*pb.ServiceInfo, error) {
	if !unitName.MatchString(unit) {
		return nil, fmt.Errorf("%w: that is not a valid service name", ErrInvalidInput)
	}
	if !serviceActions[action] {
		return nil, fmt.Errorf("%w: unknown action %q", ErrInvalidInput, action)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "services", Action: action, Target: unit, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		// No audit trail, no change.
		return nil, fmt.Errorf("record the action: %w", err)
	}
	svc, err := s.agent.ServiceAction(ctx, node, unit, action)
	result, detail := models.NodeActionOK, ""
	if err != nil {
		result = models.NodeActionFailed
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; the action may have run"
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error()
		}
	}
	if uerr := s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error; uerr != nil && err == nil {
		return svc, fmt.Errorf("the action ran but its record could not be updated: %w", uerr)
	}
	return svc, err
}

// ServiceLogs returns the newest journal lines of one service.
func (s *NodeSystemService) ServiceLogs(ctx context.Context, nodeID uint, unit string, lines int) ([]string, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.ServiceLogs(ctx, node, unit, lines)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// DiskHealth reads the SMART health of a node's disks. It only reads, so it is not recorded.
func (s *NodeSystemService) DiskHealth(ctx context.Context, nodeID uint, refresh bool) (*pb.GetDiskHealthResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.DiskHealth(ctx, node, refresh)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// SSH reads how a node's sshd is set up and who can log in. It only reads, so it is not recorded.
func (s *NodeSystemService) SSH(ctx context.Context, nodeID uint) (*pb.GetSSHResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.SSH(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Sysctl reads the kernel settings the page offers. It only reads, so it is not recorded.
func (s *NodeSystemService) Sysctl(ctx context.Context, nodeID uint) (*pb.GetSysctlResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Sysctl(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Hosts reads a node's hosts file. It only reads, so it is not recorded.
func (s *NodeSystemService) Hosts(ctx context.Context, nodeID uint) (*pb.GetHostsResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Hosts(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Swap reads a node's swap areas. It only reads, so it is not recorded.
func (s *NodeSystemService) Swap(ctx context.Context, nodeID uint) (*pb.GetSwapResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Swap(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Network reads a node's interfaces and routes, for the page that sets an MTU or a static route. It only reads.
func (s *NodeSystemService) Network(ctx context.Context, nodeID uint) (*pb.GetNetworkInfoResponse, error) {
	return readNode(s, nodeID, func(n *models.Node) (*pb.GetNetworkInfoResponse, error) { return s.agent.NetworkInfo(ctx, n) })
}

// recordedRead runs one read of a node's files and records it, so a look at a file is as visible as a change: who, which
// node, which path and whether the node refused, never the content. The record is written first; no audit trail, no read.
func (s *NodeSystemService) recordedRead(nodeID uint, actor, action, target string, read func(*models.Node) (refused string, err error)) error {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return err
	}
	target = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, target)
	if len(target) > 512 {
		target = target[:512]
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "files", Action: action, Target: target, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return fmt.Errorf("record the read: %w", err)
	}
	refused, rerr := read(node)
	result, detail := models.NodeActionOK, ""
	switch {
	case rerr != nil:
		result, detail = models.NodeActionFailed, rerr.Error()
		rerr = systemAgentError(rerr)
	case refused != "":
		result, detail = models.NodeActionRefused, refused
	}
	if uerr := s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error; uerr != nil && rerr == nil {
		return fmt.Errorf("the read happened but its record could not be updated: %w", uerr)
	}
	return rerr
}

// Files lists one folder on a node, for the file browser. It only reads; every listing is recorded.
func (s *NodeSystemService) Files(ctx context.Context, nodeID uint, dir, actor string) (*pb.ListFilesResponse, error) {
	var out *pb.ListFilesResponse
	err := s.recordedRead(nodeID, actor, "list", dir, func(n *models.Node) (string, error) {
		var err error
		if out, err = s.agent.ListFiles(ctx, n, dir); err != nil {
			return "", err
		}
		return out.GetRefused(), nil
	})
	return out, err
}

// FileContent reads one text file on a node. It only reads; every read is recorded (the path and the outcome, never the text).
func (s *NodeSystemService) FileContent(ctx context.Context, nodeID uint, file, actor string) (*pb.ReadFileResponse, error) {
	var out *pb.ReadFileResponse
	err := s.recordedRead(nodeID, actor, "read", file, func(n *models.Node) (string, error) {
		var err error
		if out, err = s.agent.ReadFile(ctx, n, file); err != nil {
			return "", err
		}
		return out.GetUnreadable(), nil
	})
	return out, err
}

// readNode loads the node, asks its agent and turns a failure into the error the API shows.
func readNode[T any](s *NodeSystemService, nodeID uint, ask func(*models.Node) (T, error)) (T, error) {
	var zero T
	node, err := s.loadNode(nodeID)
	if err != nil {
		return zero, err
	}
	out, err := ask(node)
	if err != nil {
		return zero, systemAgentError(err)
	}
	return out, nil
}

// Locale reads a node's language and console keyboard layout. It only reads, so it is not recorded.
func (s *NodeSystemService) Locale(ctx context.Context, nodeID uint) (*pb.GetLocaleResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Locale(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Modules reads a node's kernel modules. It only reads, so it is not recorded.
func (s *NodeSystemService) Modules(ctx context.Context, nodeID uint) (*pb.GetModulesResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Modules(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Devices reads a node's USB and PCI devices. It only reads, so it is not recorded.
func (s *NodeSystemService) Devices(ctx context.Context, nodeID uint) (*pb.GetDevicesResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Devices(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// StorageLayout reads a node's partition tables, LVM volumes and RAID arrays. It only reads, so it is not recorded.
func (s *NodeSystemService) StorageLayout(ctx context.Context, nodeID uint) (*pb.GetStorageLayoutResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.StorageLayout(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Firmware reads a node's firmware versions and updates on offer. It only reads, so it is not recorded.
func (s *NodeSystemService) Firmware(ctx context.Context, nodeID uint) (*pb.GetFirmwareResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Firmware(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// AccessControl reads a node's SELinux and AppArmor state. It only reads, so it is not recorded.
func (s *NodeSystemService) AccessControl(ctx context.Context, nodeID uint) (*pb.GetAccessControlResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.AccessControl(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Certificates reads a node's trusted certificate authorities. It only reads, so it is not recorded.
func (s *NodeSystemService) Certificates(ctx context.Context, nodeID uint) (*pb.GetCertificatesResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Certificates(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Processes reads a node's running processes. It only reads, so it is not recorded.
func (s *NodeSystemService) Processes(ctx context.Context, nodeID uint) (*pb.GetProcessesResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Processes(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Accounts reads a node's users and groups. It only reads, so it is not recorded.
func (s *NodeSystemService) Accounts(ctx context.Context, nodeID uint) (*pb.GetAccountsResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Accounts(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Jobs reads a node's scheduled jobs. It only reads, so it is not recorded.
func (s *NodeSystemService) Jobs(ctx context.Context, nodeID uint) (*pb.GetJobsResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Jobs(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Logs reads the node's journal through the filters. It only reads; the filters are checked again by the node.
func (s *NodeSystemService) Logs(ctx context.Context, nodeID uint, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Logs(ctx, node, req)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Security reads a node's security posture. It only reads, so it is not recorded.
func (s *NodeSystemService) Security(ctx context.Context, nodeID uint) (*pb.GetSecurityResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Security(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Sensors reads a node's temperatures, fans, voltages, power and throttling. It only reads, so it is not recorded.
func (s *NodeSystemService) Sensors(ctx context.Context, nodeID uint) (*pb.GetSensorsResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Sensors(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Firewall reads a node's firewall and what is listening on it. It only reads, so it is not recorded.
func (s *NodeSystemService) Firewall(ctx context.Context, nodeID uint) (*pb.GetFirewallResponse, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.Firewall(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}

// Actions lists the newest recorded actions on a node.
func (s *NodeSystemService) Actions(nodeID uint, limit int) ([]models.NodeAction, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []models.NodeAction
	if err := s.db.DB().Where("node_id = ?", nodeID).Order("id DESC").Limit(limit).Find(&out).Error; err != nil {
		return nil, fmt.Errorf("list actions: %w", err)
	}
	if s.repl != nil {
		if node, err := s.loadNode(nodeID); err == nil {
			out = s.withSharedActions(node, out, limit)
		}
	}
	return out, nil
}

// Inventory asks the node's agent for its disks, mounts, services, updates,
// time sync and DNS.
func (s *NodeSystemService) Inventory(ctx context.Context, nodeID uint) (*NodeSystemInventory, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	return s.inv.get(ctx, node.ID, func(ctx context.Context) (*NodeSystemInventory, error) {
		inv, err := s.agent.SystemInventory(ctx, node)
		if err != nil {
			return nil, systemAgentError(err)
		}
		collected := time.Now().UTC()
		if inv.Timestamp != nil {
			collected = inv.Timestamp.AsTime()
			inv.Timestamp = nil // the API reports it as collected_at
		}
		return &NodeSystemInventory{NodeID: node.ID, CollectedAt: collected, Inventory: inv}, nil
	})
}

// ForgetInventory drops the stored inventory of a node. The API calls it after
// any request that changes that node, so the page reads what the change did.
func (s *NodeSystemService) ForgetInventory(nodeID uint) {
	if s != nil && s.inv != nil {
		s.inv.forget(nodeID)
	}
}

// packageName matches what package managers accept in a name; it cannot start
// with a dash, so a name is never read as an option.
var packageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._:@-]{0,100}$`)

// checkPackageRequest rejects a malformed request before anything is recorded
// or sent, so the audit trail never holds arbitrary text from a request body.
func checkPackageRequest(action string, pkgs []string) error {
	switch action {
	case "refresh", "upgrade_all":
		if len(pkgs) > 0 {
			return fmt.Errorf("%w: %s takes no package names", ErrInvalidInput, action)
		}
		return nil
	case "install", "remove":
	default:
		return fmt.Errorf("%w: unknown action %q", ErrInvalidInput, action)
	}
	if len(pkgs) == 0 || len(pkgs) > 20 {
		return fmt.Errorf("%w: give between 1 and 20 package names", ErrInvalidInput)
	}
	for _, p := range pkgs {
		if !packageName.MatchString(p) {
			return fmt.Errorf("%w: %q is not a valid package name", ErrInvalidInput, p)
		}
	}
	return nil
}

// PackageJobView is a package job as the API returns it.
type PackageJobView struct {
	JobID      string     `json:"job_id"`
	Action     string     `json:"action"`
	Packages   []string   `json:"packages"`
	State      string     `json:"state"` // running, succeeded or failed
	ExitCode   int32      `json:"exit_code"`
	Error      string     `json:"error,omitempty"`
	Lines      []string   `json:"lines"`
	NextLine   int32      `json:"next_line"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// StartPackageJob starts install, remove, refresh or upgrade-all with the
// node's own package manager and records it in the audit trail.
func (s *NodeSystemService) StartPackageJob(ctx context.Context, nodeID uint, action string, pkgs []string, allowNetboot bool, actor string) (string, error) {
	if err := checkPackageRequest(action, pkgs); err != nil {
		return "", err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return "", err
	}
	return s.startAuditedJob(ctx, node, actor, action, strings.Join(pkgs, " "), func() (string, error) {
		return s.agent.StartPackageJob(ctx, node, action, pkgs, allowNetboot)
	})
}

// startAuditedJob records a package action as started, runs start, and settles the record if it did not start.
func (s *NodeSystemService) startAuditedJob(ctx context.Context, node *models.Node, actor, action, target string, start func() (string, error)) (string, error) {
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "packages", Action: action, Target: target, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return "", fmt.Errorf("record the action: %w", err)
	}
	id, err := start()
	if err != nil {
		result, detail := models.NodeActionFailed, ""
		if timedOut(err) {
			result, detail = models.NodeActionUnknown, "no answer in time; the job may have started"
		}
		err = systemAgentError(err)
		if detail == "" {
			detail = err.Error()
		}
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
		return "", err
	}
	_ = s.db.DB().Model(rec).Update("detail", "job "+id).Error
	return id, nil
}

// PackagePreviewView is what a package request would do, from the package
// manager's own dry run.
type PackagePreviewView struct {
	Simulated bool                 `json:"simulated"`
	Removals  []PackageRemovalView `json:"removals"`
	Output    []string             `json:"output"`
	Refused   string               `json:"refused,omitempty"`
}

// PackageRemovalView is one package a change would remove.
type PackageRemovalView struct {
	Name       string `json:"name"`
	Version    string `json:"version,omitempty"`
	KeptReason string `json:"kept_reason,omitempty"`
}

// PreviewPackageJob shows what a package request would do on a node, without
// doing it or recording an action.
func (s *NodeSystemService) PreviewPackageJob(ctx context.Context, nodeID uint, action string, pkgs []string) (*PackagePreviewView, error) {
	if err := checkPackageRequest(action, pkgs); err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PreviewPackageJob(ctx, node, action, pkgs)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return packagePreviewView(p), nil
}

// packagePreviewView is an agent's dry run as the API shows it.
func packagePreviewView(p *pb.PackagePreview) *PackagePreviewView {
	v := &PackagePreviewView{Simulated: p.Simulated, Removals: []PackageRemovalView{}, Output: p.Output, Refused: p.Refused}
	if v.Output == nil {
		v.Output = []string{}
	}
	for _, r := range p.Removals {
		v.Removals = append(v.Removals, PackageRemovalView{Name: r.Name, Version: r.Version, KeptReason: r.KeptReason})
	}
	return v
}

// PackageJob reports a job's state and output from a line on. When it sees
// the job has ended it settles the job's audit record.
func (s *NodeSystemService) PackageJob(ctx context.Context, nodeID uint, jobID string, from int) (*PackageJobView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	st, err := s.agent.PackageJob(ctx, node, jobID, from)
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &PackageJobView{JobID: st.JobId, Action: st.Action, Packages: st.Packages, State: st.State, ExitCode: st.ExitCode,
		Error: st.Error, Lines: st.Lines, NextLine: st.NextLine, StartedAt: st.StartedAt.AsTime()}
	if v.Packages == nil {
		v.Packages = []string{}
	}
	if v.Lines == nil {
		v.Lines = []string{}
	}
	if st.FinishedAt != nil {
		t := st.FinishedAt.AsTime()
		v.FinishedAt = &t
	}
	if st.State != "running" {
		result, detail := models.NodeActionOK, "job "+st.JobId
		if st.State == "failed" {
			result, detail = models.NodeActionFailed, "job "+st.JobId+": "+st.Error
		}
		_ = s.db.DB().Model(&models.NodeAction{}).Where("node_id = ? AND area = ? AND result = ? AND detail = ?", node.ID, "packages", models.NodeActionStarted, "job "+st.JobId).
			Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	return v, nil
}

// Wifi reads a node's Wi-Fi devices, saved networks and the networks in range. It never reads or shows a secret, and
// it only reads, so it is not recorded.
func (s *NodeSystemService) Wifi(ctx context.Context, nodeID uint) (*pb.WifiView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	out, err := s.agent.GetWifi(ctx, node)
	if err != nil {
		return nil, systemAgentError(err)
	}
	return out, nil
}
