package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/config"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
	"github.com/dsyorkd/pi-controller/internal/storage"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeSystemAgent struct {
	inv         *pb.GetSystemInventoryResponse // when set, what the node reports
	err         error
	unreadable  string // when set, a file read is refused with this reason
	calls       []string
	jobState    string
	jobErr      string
	lastLogs    *pb.GetLogsRequest
	lastChange  *pb.SystemChange // the change the node was last asked to plan or apply
	power       *fakePower       // when set, what the node says about a restart
	format      *fakeFormat      // when set, the node's one data disk
	part        *fakePartition   // when set, the node's partition changes
	lvm         *fakeLvm         // when set, the node's LVM changes
	raid        *fakeRaid        // when set, the node's RAID changes
	manyBans    bool             // the fail2ban jail has more bans than the view lists
	zeroSensors bool             // the sensors have readings of exactly zero

	rmu        sync.Mutex    // the calls about restore points, which a save makes from its own goroutine
	rcalls     []string      // what the node was asked about restore points
	saveHold   chan struct{} // when set, a save waits until this is closed
	saveFails  error         // when set, a save fails with this
	unsupposed bool          // the node's package manager cannot make restore points
}

// fakePower is a node that restarts: its boot id changes once a reboot was asked for.
type fakePower struct {
	mu       sync.Mutex
	warnings []string
	boot     string
	down     bool // the node no longer answers
	applied  *pb.PowerRequest
}

func (f *fakeSystemAgent) PlanPower(_ context.Context, _ *models.Node, req *pb.PowerRequest) (*pb.PowerPlan, error) {
	f.calls = append(f.calls, "planpower "+req.Action)
	if f.err != nil {
		return nil, f.err
	}
	if f.power == nil {
		f.power = &fakePower{boot: "boot-1"}
	}
	f.power.mu.Lock()
	defer f.power.mu.Unlock()
	if f.power.down {
		return nil, fmt.Errorf("agent unreachable")
	}
	return &pb.PowerPlan{Action: req.Action, Hostname: "pi-04", BootId: f.power.boot, Warnings: f.power.warnings, ComesBack: "yes", NeedsHostname: req.Action == "shutdown",
		Digest: "digest-" + strings.Join(f.power.warnings, "|")}, nil
}

func (f *fakeSystemAgent) ApplyPower(_ context.Context, _ *models.Node, req *pb.PowerRequest) (*pb.PowerStatus, error) {
	f.calls = append(f.calls, "applypower "+req.Action)
	if f.err != nil {
		return nil, f.err
	}
	f.power.mu.Lock()
	defer f.power.mu.Unlock()
	// Like the node: an acknowledgement covers the plan that was read, and only that.
	if d := req.PlanDigest; d != "digest-"+strings.Join(f.power.warnings, "|") && (d != "" || len(f.power.warnings) > 0) {
		return nil, status.Error(codes.FailedPrecondition, "things changed on the node since you looked, read the plan again")
	}
	f.power.applied = req
	return &pb.PowerStatus{Action: req.Action, BootId: f.power.boot}, nil
}

func (f *fakeSystemAgent) ServiceAction(_ context.Context, _ *models.Node, unit, action string) (*pb.ServiceInfo, error) {
	f.calls = append(f.calls, action+" "+unit)
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ServiceInfo{Name: unit, ActiveState: "active", SubState: "running"}, nil
}

func (f *fakeSystemAgent) StartPackageJob(_ context.Context, _ *models.Node, action string, pkgs []string, _ bool) (string, error) {
	f.calls = append(f.calls, "pkg "+action+" "+strings.Join(pkgs, ","))
	if f.err != nil {
		return "", f.err
	}
	return "7-1", nil
}

func (f *fakeSystemAgent) PreviewPackageJob(_ context.Context, _ *models.Node, action string, pkgs []string) (*pb.PackagePreview, error) {
	f.calls = append(f.calls, "preview "+action+" "+strings.Join(pkgs, ","))
	if f.err != nil {
		return nil, f.err
	}
	return &pb.PackagePreview{Simulated: true, Output: []string{"Remv libfoo1 [1]", "Remv openssh-server [1]"}, Refused: "this change would also remove openssh-server, which is kept installed",
		Removals: []*pb.PackageRemoval{{Name: "libfoo1", Version: "1"}, {Name: "openssh-server", Version: "1", KeptReason: "it is needed"}}}, nil
}

func (f *fakeSystemAgent) restoreCall(call string) {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	f.rcalls = append(f.rcalls, call)
}

func (f *fakeSystemAgent) restoreCalls() []string {
	f.rmu.Lock()
	defer f.rmu.Unlock()
	return append([]string(nil), f.rcalls...)
}

func (f *fakeSystemAgent) PackageVersions(_ context.Context, _ *models.Node, names []string) (*pb.PackageVersionsResponse, error) {
	f.restoreCall("versions " + strings.Join(names, ","))
	if f.err != nil {
		return nil, f.err
	}
	return &pb.PackageVersionsResponse{PackageManager: "apt", RestoreSupported: true, Packages: []*pb.PackageVersionInfo{
		{Name: "curl", InstalledVersion: "7.88.1", CandidateVersion: "7.88.2", OldSource: "repo", Security: "security"},
		{Name: "linux-image-6.1.0-18-arm64", InstalledVersion: "6.1.90", CandidateVersion: "6.1.91", OldSource: "cache", KernelOrFirmware: true, Security: "unknown"},
	}, Restart: &pb.RestartInfo{State: "yes", Reasons: []string{"libc6"}}}, nil
}

func (f *fakeSystemAgent) ListRestorePoints(context.Context, *models.Node) (*pb.ListRestorePointsResponse, error) {
	f.restoreCall("list")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ListRestorePointsResponse{PackageManager: "apt", Supported: !f.unsupposed, Points: []*pb.RestorePoint{
		{Ref: "rp-1-2", PackageManager: "apt", Supported: true, Pinned: true, PinnedBy: "rollout:7", CreatedAt: timestamppb.Now(), Bytes: 12,
			Entries: []*pb.RestorePointEntry{{Name: "curl", OldVersion: "7.88.1", NewVersion: "7.88.2", Saved: true, Source: "file", Bytes: 12}}},
		{Ref: "rp-5-6", PackageManager: "apt", Supported: true, CreatedAt: timestamppb.Now()},
		{Ref: "rp-7-8", PackageManager: "apt", Supported: true, Pinned: true, PinnedBy: "someone else", CreatedAt: timestamppb.Now()},
	}}, nil
}

func (f *fakeSystemAgent) UnpinRestorePoint(_ context.Context, _ *models.Node, ref string) (*pb.RestorePoint, error) {
	f.restoreCall("unpin " + ref)
	return &pb.RestorePoint{Ref: ref}, f.err
}

func (f *fakeSystemAgent) DeleteRestorePoint(_ context.Context, _ *models.Node, ref string) (*pb.RestorePoint, error) {
	f.restoreCall("delete " + ref)
	return &pb.RestorePoint{Ref: ref}, f.err
}

// fakeRollouts says which rollouts are active.
type fakeRollouts map[string]bool

func (f fakeRollouts) RolloutActive(_ context.Context, id string) (bool, bool) {
	active, known := f[id]
	return active, known
}

func (f *fakeSystemAgent) SaveRestorePoint(_ context.Context, _ *models.Node, names []string) (*pb.RestorePoint, error) {
	f.restoreCall("save " + strings.Join(names, ","))
	if f.saveHold != nil {
		<-f.saveHold
	}
	if f.saveFails != nil {
		return nil, f.saveFails
	}
	if f.unsupposed {
		return &pb.RestorePoint{PackageManager: "pacman", Supported: false, UnsupportedReason: "restore points are not supported with pacman"}, nil
	}
	return &pb.RestorePoint{Ref: "rp-3-4", PackageManager: "apt", Supported: true, CreatedAt: timestamppb.Now(),
		Entries: []*pb.RestorePointEntry{{Name: "curl", OldVersion: "7.88.1", Saved: true, Source: "repo"}}}, nil
}

func (f *fakeSystemAgent) StartPackageRestore(_ context.Context, _ *models.Node, ref string, names []string) (string, error) {
	f.restoreCall("restore " + ref + " " + strings.Join(names, ","))
	if f.err != nil {
		return "", f.err
	}
	return "8-1", nil
}

func (f *fakeSystemAgent) PreviewPackageRestore(_ context.Context, _ *models.Node, ref string, names []string) (*pb.PackagePreview, error) {
	f.restoreCall("restore preview " + ref + " " + strings.Join(names, ","))
	if f.err != nil {
		return nil, f.err
	}
	return &pb.PackagePreview{Simulated: true, Output: []string{"Inst curl [7.88.2] (7.88.1 repo [arm64])"}}, nil
}

func (f *fakeSystemAgent) PackageJob(_ context.Context, _ *models.Node, id string, from int) (*pb.PackageJobStatus, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.PackageJobStatus{JobId: "7-1", Action: "install", State: f.jobState, Error: f.jobErr, Lines: []string{"Setting up htop"}, NextLine: int32(from + 1), StartedAt: timestamppb.Now()}, nil
}

func (f *fakeSystemAgent) ServiceLogs(context.Context, *models.Node, string, int) ([]string, error) {
	return []string{"line one", "line two"}, f.err
}

func (f *fakeSystemAgent) DiskHealth(_ context.Context, _ *models.Node, refresh bool) (*pb.GetDiskHealthResponse, error) {
	f.calls = append(f.calls, fmt.Sprintf("disks refresh=%v", refresh))
	return &pb.GetDiskHealthResponse{SmartctlInstalled: true, AgeSeconds: 42, Disks: []*pb.DiskHealth{{Device: "/dev/sda", Verdict: "warning", PercentUsed: -1}}}, f.err
}

func (f *fakeSystemAgent) Firewall(context.Context, *models.Node) (*pb.GetFirewallResponse, error) {
	f.calls = append(f.calls, "firewall")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetFirewallResponse{Backend: "ufw", Active: true, DefaultIncoming: "deny", Rules: []*pb.FirewallRule{{Text: "22/tcp ALLOW IN Anywhere", Action: "allow", Port: "22", Protocol: "tcp", Direction: "in"}},
		Verdict:   "partly",
		Families:  []*pb.FirewallFamily{{Family: "ipv4", State: "protected"}, {Family: "ipv6", State: "open", Detail: "nothing filters"}},
		Exposed:   []*pb.ExposedPort{{Protocol: "tcp", Port: "8080", Target: "172.17.0.2:80", Via: "docker", Family: "ipv4"}},
		Listening: []*pb.ListeningPort{{Protocol: "tcp", Address: "0.0.0.0", Port: 22, Process: "sshd"}}}, nil
}

func (f *fakeSystemAgent) GetBootLine(context.Context, *models.Node) (*pb.BootLineView, error) {
	f.calls = append(f.calls, "bootline")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.BootLineView{Loader: "raspberrypi", FileLine: "quiet", OneTime: true, State: "none"}, nil
}

func (f *fakeSystemAgent) BootLineAction(_ context.Context, _ *models.Node, req *pb.BootLineRequest) (*pb.BootLineView, error) {
	f.calls = append(f.calls, "bootline "+req.Action+" "+req.Setting+"="+req.Value)
	if f.err != nil {
		return nil, f.err
	}
	return &pb.BootLineView{Loader: "raspberrypi", State: "staged", Before: "quiet", After: "quiet loglevel=3"}, nil
}

func (f *fakeSystemAgent) GetPiConfig(context.Context, *models.Node) (*pb.PiConfigView, error) {
	f.calls = append(f.calls, "piconfig")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.PiConfigView{Supported: true, OneTime: true, State: "none", Settings: []*pb.PiConfigSetting{{Id: "i2c", File: "off", Running: "no"}}}, nil
}

func (f *fakeSystemAgent) PiConfigAction(_ context.Context, _ *models.Node, req *pb.PiConfigRequest) (*pb.PiConfigView, error) {
	f.calls = append(f.calls, "piconfig "+req.Action+" "+req.Setting+"="+req.Value)
	if f.err != nil {
		return nil, f.err
	}
	return &pb.PiConfigView{Supported: true, State: "staged", Diff: []string{"+ dtparam=i2c_arm=on"}}, nil
}

func (f *fakeSystemAgent) GetWifi(context.Context, *models.Node) (*pb.WifiView, error) {
	f.calls = append(f.calls, "wifi")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.WifiView{Supported: true, RadioEnabled: true, Devices: []*pb.WifiDevice{{Name: "wlan0", State: "connected", Connection: "Home", Ssid: "Home"}}}, nil
}

func (f *fakeSystemAgent) Sysctl(context.Context, *models.Node) (*pb.GetSysctlResponse, error) {
	f.calls = append(f.calls, "sysctl")
	if f.err != nil {
		return nil, f.err
	}
	keys := []*pb.SysctlKey{{Key: "vm.swappiness", Live: "60", Present: true, Range: "0 to 100"}}
	if c := f.lastChange; c != nil && c.Kind == "sysctl" && c.SysctlAction == "set" {
		v := strings.TrimSpace(c.SysctlValue)
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			v = strconv.FormatInt(n, 10) // a real node reads "08" and "+5" as numbers and reports 8 and 5
		}
		keys = append(keys, &pb.SysctlKey{Key: c.SysctlKey, Live: v, Saved: v, Present: true}) // the node did what it was asked
	}
	return &pb.GetSysctlResponse{CanChange: true, Keys: keys}, nil
}

func (f *fakeSystemAgent) Hosts(context.Context, *models.Node) (*pb.GetHostsResponse, error) {
	f.calls = append(f.calls, "hosts")
	return &pb.GetHostsResponse{Known: true, CanChange: true, Hostname: "pi-01", Entries: []*pb.HostsEntry{{Ip: "10.0.0.9", Names: []string{"nas.lan"}, Line: 3, Ours: true}}}, nil
}

func (f *fakeSystemAgent) NetworkInfo(context.Context, *models.Node) (*pb.GetNetworkInfoResponse, error) {
	return &pb.GetNetworkInfoResponse{Routes: []*pb.NetworkRoute{{Dest: "10.20.0.0/16", Gateway: "192.168.4.1", Interface: "eth0", Metric: 100}}}, nil
}

func (f *fakeSystemAgent) Swap(context.Context, *models.Node) (*pb.GetSwapResponse, error) {
	f.calls = append(f.calls, "swap")
	return &pb.GetSwapResponse{MemoryKb: 1 << 20, CanChange: true, FsType: "ext4", Devices: []*pb.SwapDevice{{Name: "/dev/zram0", Kind: "partition", SizeKb: 1024, Zram: true}}}, nil
}

func (f *fakeSystemAgent) Locale(context.Context, *models.Node) (*pb.GetLocaleResponse, error) {
	f.calls = append(f.calls, "locale")
	return &pb.GetLocaleResponse{Known: true, CanChange: true, Lang: "en_GB.UTF-8", Keymap: "uk", Locales: []string{"C.utf8", "en_GB.utf8"}, Keymaps: []string{"de", "uk"}}, nil
}

func (f *fakeSystemAgent) Modules(context.Context, *models.Node) (*pb.GetModulesResponse, error) {
	f.calls = append(f.calls, "modules")
	return &pb.GetModulesResponse{Known: true, CanChange: true, Loaded: []*pb.ModuleInfo{{Name: "dummy", SizeBytes: 16384}}}, nil
}

func (f *fakeSystemAgent) Certificates(context.Context, *models.Node) (*pb.GetCertificatesResponse, error) {
	f.calls = append(f.calls, "certificates")
	return &pb.GetCertificatesResponse{Known: true, Tool: "update-ca-certificates", CanChange: true, Anchors: []*pb.CertAnchor{{File: "pictl-0123456789abcdef.crt", Subject: "CN=Home CA", Ours: true}}}, nil
}

func (f *fakeSystemAgent) Processes(context.Context, *models.Node) (*pb.GetProcessesResponse, error) {
	f.calls = append(f.calls, "processes")
	return &pb.GetProcessesResponse{Known: true, Total: 1, Processes: []*pb.ProcessInfo{{Pid: 1, User: "root", Name: "systemd", Cmdline: "/sbin/init"}}}, nil
}

func (f *fakeSystemAgent) StorageLayout(context.Context, *models.Node) (*pb.GetStorageLayoutResponse, error) {
	f.calls = append(f.calls, "storage-layout")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetStorageLayoutResponse{Disks: []*pb.StorageDisk{{Path: "/dev/sda", SizeBytes: 1 << 30, Table: "gpt", TableKnown: true}}, RaidKnown: true}, nil
}

func (f *fakeSystemAgent) ListFiles(_ context.Context, _ *models.Node, dir string) (*pb.ListFilesResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.ListFilesResponse{Path: dir, Entries: []*pb.FileEntry{{Name: "hostname", Kind: "file", Size: 5}}}, nil
}

func (f *fakeSystemAgent) ReadFile(_ context.Context, _ *models.Node, file string) (*pb.ReadFileResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.unreadable != "" {
		return &pb.ReadFileResponse{Path: file, Kind: "file", Unreadable: f.unreadable}, nil
	}
	return &pb.ReadFileResponse{Path: file, Kind: "file", Content: "pi-04\n", Sha256: "abc"}, nil
}

func (f *fakeSystemAgent) Firmware(context.Context, *models.Node) (*pb.GetFirmwareResponse, error) {
	f.calls = append(f.calls, "firmware")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetFirmwareResponse{Platform: "x86-uefi", BiosVendor: "American Megatrends", BiosVersion: "F.42"}, nil
}

func (f *fakeSystemAgent) AccessControl(context.Context, *models.Node) (*pb.GetAccessControlResponse, error) {
	f.calls = append(f.calls, "access-control")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetAccessControlResponse{Active: "apparmor", LsmKnown: true, Lsms: []string{"apparmor"}, Apparmor: &pb.AppArmorState{Present: true, Known: true}}, nil
}

func (f *fakeSystemAgent) Devices(context.Context, *models.Node) (*pb.GetDevicesResponse, error) {
	f.calls = append(f.calls, "devices")
	return &pb.GetDevicesResponse{UsbKnown: true, PciKnown: true, Usb: []*pb.UsbDevice{{Path: "1-1", VendorId: "0bda", ProductId: "8153", Product: "USB Ethernet"}}}, nil
}

func (f *fakeSystemAgent) Accounts(context.Context, *models.Node) (*pb.GetAccountsResponse, error) {
	f.calls = append(f.calls, "accounts")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetAccountsResponse{Known: true, CanChange: true, SudoGroup: "sudo", Users: []*pb.AccountUser{{Name: "pi", Uid: 1000, Password: "set"}}}, nil
}

func (f *fakeSystemAgent) Jobs(context.Context, *models.Node) (*pb.GetJobsResponse, error) {
	f.calls = append(f.calls, "jobs")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetJobsResponse{TimersKnown: true, CronKnown: true, Timers: []*pb.JobTimer{{Unit: "backup.timer", NextUnix: 1798000000}}}, nil
}

func (f *fakeSystemAgent) Logs(_ context.Context, _ *models.Node, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error) {
	f.calls = append(f.calls, "logs")
	f.lastLogs = req
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetLogsResponse{Scanned: 1, Entries: []*pb.LogEntry{{Priority: 0, Source: "kernel", Message: "panic"}}}, nil
}

func (f *fakeSystemAgent) Security(context.Context, *models.Node) (*pb.GetSecurityResponse, error) {
	f.calls = append(f.calls, "security")
	if f.err != nil {
		return nil, f.err
	}
	banned := []string{"203.0.113.7"}
	var truncated bool
	banSeconds := int64(600)
	if f.manyBans { // a jail with more bans than the view lists: the first 100 only
		truncated = true
		banned = nil
		for i := 1; i <= 100; i++ {
			banned = append(banned, fmt.Sprintf("198.51.100.%d", i))
		}
	}
	if c := f.lastChange; c != nil && c.Kind == "security" {
		switch c.SecurityAction {
		case "fail2ban_ban":
			if !f.manyBans {
				banned = append(banned, c.SecurityIp) // the node did what it was asked
			}
		case "fail2ban_unban":
			if !f.manyBans {
				banned = nil
			}
		case "fail2ban_set":
			if n, err := strconv.ParseInt(c.JailValue, 10, 64); err == nil && c.JailSetting == "bantime" {
				banSeconds = n
			}
		}
	}
	return &pb.GetSecurityResponse{AutoUpdates: &pb.SecurityAutoUpdates{Tool: "unattended-upgrades", Installed: true, Enabled: true, Known: true},
		Fail2Ban: &pb.SecurityFail2Ban{Installed: true, Active: true, Known: true, Jails: []*pb.SecurityJail{{Name: "sshd", BannedIps: banned, BannedTruncated: truncated, BanSeconds: banSeconds, FindSeconds: 600, MaxRetry: 5, SettingsKnown: true}}},
		Accounts: []*pb.SecurityAccount{{Name: "pi", Uid: 1000, CanLogin: true, State: "ok", NeverExpires: true}}, AccountsKnown: true,
		Warnings: []string{"the account test has an empty password"}}, nil
}

func (f *fakeSystemAgent) Sensors(context.Context, *models.Node) (*pb.GetSensorsResponse, error) {
	f.calls = append(f.calls, "sensors")
	if f.err != nil {
		return nil, f.err
	}
	if f.zeroSensors {
		return &pb.GetSensorsResponse{Readings: []*pb.SensorReading{{Source: "hwmon2", Name: "fan1", Kind: "fan", Value: 0}, {Source: "hwmon3", Name: "in0", Kind: "voltage", Value: 0}},
			Cpu: &pb.CpuFreq{Known: true, CurrentKhz: 600000, MinKhz: 0, MaxKhz: 1800000}, Supplies: []*pb.PowerSupplyInfo{{Name: "BAT0", Type: "Battery", CapacityPercent: 0, OnlineKnown: true}}}, nil
	}
	return &pb.GetSensorsResponse{Pi: true, Readings: []*pb.SensorReading{{Source: "thermal_zone0", Name: "cpu-thermal", Kind: "temperature", Value: 52.5, Unit: "°C"}},
		Throttle: &pb.ThrottleState{Known: true, Raw: "0x50005", Now: []string{"under-voltage"}}, Warnings: []string{"Right now: under-voltage."}}, nil
}

func (f *fakeSystemAgent) SSH(context.Context, *models.Node) (*pb.GetSSHResponse, error) {
	f.calls = append(f.calls, "ssh")
	if f.err != nil {
		return nil, f.err
	}
	return &pb.GetSSHResponse{Installed: true, Service: "ssh.service", ServiceState: "active", Ports: []int32{22}, DropinsRead: true, ConfigValid: true, SettingsKnown: true,
		Settings: []*pb.SSHSetting{{Name: "passwordauthentication", Value: "no", Source: "/etc/ssh/sshd_config.d/10-pi.conf:1"}},
		Users:    []*pb.SSHUser{{Name: "alice", CanLogin: true, Sudo: true, Allowed: true, Keys: []*pb.SSHKey{{Type: "ssh-ed25519", Fingerprint: "SHA256:abc", Comment: "alice@laptop"}}}}}, nil
}

func (f *fakeSystemAgent) PlanSystemChange(_ context.Context, _ *models.Node, ch *pb.SystemChange) (*pb.SystemChangePlan, error) {
	f.calls = append(f.calls, "plan "+ch.Kind)
	f.lastChange = ch
	if f.err != nil {
		return nil, f.err
	}
	if ch.Kind == "mount" {
		return &pb.SystemChangePlan{Summary: "Unmount " + ch.Mountpoint, Before: fmt.Sprintf("allow_shared=%v", ch.AllowShared), InFstab: true, SharedKind: "iSCSI disk"}, nil
	}
	return &pb.SystemChangePlan{Summary: "Rename this node to " + ch.Hostname, Before: "pi-04", After: ch.Hostname, Steps: []string{"write /etc/hostname"}}, nil
}

func (f *fakeSystemAgent) ApplySystemChange(_ context.Context, _ *models.Node, ch *pb.SystemChange, secs int) (*pb.SystemChangeStatus, error) {
	f.calls = append(f.calls, fmt.Sprintf("apply %s %d", ch.Kind, secs))
	f.lastChange = ch
	if f.err != nil {
		return nil, f.err
	}
	return &pb.SystemChangeStatus{ChangeId: "1-a", Kind: ch.Kind, State: "pending_confirm", StartedAt: timestamppb.Now(), Deadline: timestamppb.New(time.Now().Add(time.Duration(secs) * time.Second))}, nil
}

func (f *fakeSystemAgent) ConfirmSystemChange(_ context.Context, _ *models.Node, id string) (*pb.SystemChangeStatus, error) {
	f.calls = append(f.calls, "confirm "+id)
	return &pb.SystemChangeStatus{ChangeId: id, Kind: "hostname", State: "confirmed", StartedAt: timestamppb.Now()}, nil
}

func (f *fakeSystemAgent) ConfirmSystemChangeFresh(_ context.Context, _ *models.Node, id string) (*pb.SystemChangeStatus, error) {
	f.calls = append(f.calls, "confirm-fresh "+id)
	return &pb.SystemChangeStatus{ChangeId: id, Kind: "firewall", State: "confirmed", StartedAt: timestamppb.Now()}, nil
}

func (f *fakeSystemAgent) RetrySystemChangeRollback(_ context.Context, _ *models.Node, id string) (*pb.SystemChangeStatus, error) {
	f.calls = append(f.calls, "retry "+id)
	if f.err != nil {
		return nil, f.err
	}
	return &pb.SystemChangeStatus{ChangeId: id, Kind: "network", State: "reverting", StartedAt: timestamppb.Now()}, nil
}

func (f *fakeSystemAgent) SystemChange(context.Context, *models.Node, string) (*pb.SystemChangeStatus, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pb.SystemChangeStatus{ChangeId: "1-a", Kind: "hostname", State: "confirmed", StartedAt: timestamppb.Now()}, nil
}

func (f *fakeSystemAgent) SystemInventory(_ context.Context, n *models.Node) (*pb.GetSystemInventoryResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.inv != nil {
		return f.inv, nil
	}
	return &pb.GetSystemInventoryResponse{
		Hostname: n.Name, PackageManager: "apt", Architecture: "arm64", Timestamp: timestamppb.Now(),
		BlockDevices: []*pb.BlockDeviceInfo{{Name: "sda", SizeBytes: 500107862016, Type: "disk"}},
	}, nil
}

func systemServer(t *testing.T, agent *fakeSystemAgent) (*Server, *storage.Database) {
	t.Helper()
	return systemServerWith(t, agent)
}

func systemServerWith(t *testing.T, agent *fakeSystemAgent, more ...Option) (*Server, *storage.Database) {
	t.Helper()
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	opts := more
	if agent != nil {
		opts = append(opts, WithSystemAgent(agent))
	}
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s"}, log, db, opts...)
	return srv, db
}

func TestNodeSystemInventoryRoute(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)

	rec := agentCall(srv, "GET", "/api/v1/nodes/1/system", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		NodeID    uint `json:"node_id"`
		Inventory struct {
			Hostname     string `json:"hostname"`
			Architecture string `json:"architecture"`
			BlockDevices []struct {
				Name      string `json:"name"`
				SizeBytes int64  `json:"size_bytes"`
			} `json:"block_devices"`
		} `json:"inventory"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "pi-04", out.Inventory.Hostname)
	assert.Equal(t, int64(500107862016), out.Inventory.BlockDevices[0].SizeBytes)
	assert.NotContains(t, rec.Body.String(), `"timestamp"`)

	assert.Equal(t, http.StatusNotFound, agentCall(srv, "GET", "/api/v1/nodes/99/system", "", "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, agentCall(srv, "GET", "/api/v1/nodes/abc/system", "", "", nil).Code)
}

func TestNodeSystemInventoryAgentDownAndMissing(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{err: errors.New("connection refused")})
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	assert.Equal(t, http.StatusBadGateway, agentCall(srv, "GET", "/api/v1/nodes/1/system", "", "", nil).Code)

	srvOld, dbOld := systemServer(t, &fakeSystemAgent{err: status.Error(codes.Unimplemented, "unknown method GetSystemInventory")})
	require.NoError(t, dbOld.DB().Create(&models.Node{Name: "pi-05", IPAddress: "10.0.0.5", MACAddress: "02:00:00:00:00:05", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	rec := agentCall(srvOld, "GET", "/api/v1/nodes/1/system", "", "", nil)
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
	assert.Contains(t, rec.Body.String(), "too old")

	noAgent, _ := systemServer(t, nil)
	assert.Equal(t, http.StatusNotImplemented, agentCall(noAgent, "GET", "/api/v1/nodes/1/system", "", "", nil).Code)
}

func TestServiceActionIsAuditedAndGuardErrorsMapToHTTP(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)

	rec := agentCall(srv, "POST", "/api/v1/nodes/1/system/services/nginx.service/restart", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"restart nginx.service"}, agent.calls)

	agent.err = status.Error(codes.FailedPrecondition, "ssh.service is kept running because it provides remote login")
	rec = agentCall(srv, "POST", "/api/v1/nodes/1/system/services/ssh.service/stop", "", "", nil)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "remote login")

	agent.err = status.Error(codes.InvalidArgument, "that is not a valid service name")
	assert.Equal(t, http.StatusBadRequest, agentCall(srv, "POST", "/api/v1/nodes/1/system/services/bad/start", "", "", nil).Code)
	agent.err = status.Error(codes.NotFound, "service ghost.service does not exist on this node")
	assert.Equal(t, http.StatusNotFound, agentCall(srv, "POST", "/api/v1/nodes/1/system/services/ghost.service/start", "", "", nil).Code)
	assert.Equal(t, http.StatusNotFound, agentCall(srv, "POST", "/api/v1/nodes/9/system/services/nginx.service/start", "", "", nil).Code)

	var acts []models.NodeAction
	require.NoError(t, db.DB().Order("id").Find(&acts).Error)
	require.Len(t, acts, 3, "every attempt the agent was asked about is on record, including refused ones; a malformed name never is")
	assert.Equal(t, models.NodeActionOK, acts[0].Result)
	assert.Equal(t, "restart", acts[0].Action)
	assert.Equal(t, "nginx.service", acts[0].Target)
	assert.Equal(t, models.NodeActionFailed, acts[1].Result)
	assert.Contains(t, acts[1].Detail, "remote login")

	rec = agentCall(srv, "GET", "/api/v1/nodes/1/system/actions", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"area":"services"`)

	for _, bad := range []string{"abc", "0", "-5", "5000", "99999999999999999999"} {
		assert.Equal(t, http.StatusBadRequest, agentCall(srv, "GET", "/api/v1/nodes/1/system/services/nginx.service/logs?lines="+bad, "", "", nil).Code, bad)
	}
	agent.err = nil
	rec = agentCall(srv, "GET", "/api/v1/nodes/1/system/services/nginx.service/logs?lines=2", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "line two")
}

func TestSystemRoutesNeedTheRightRole(t *testing.T) {
	t.Setenv("PI_CONTROLLER_ENVIRONMENT", "development")
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: filepath.Join(t.TempDir(), "pi.db"), MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	am, err := middleware.NewAuthManager(middleware.DefaultAuthConfig(), log)
	require.NoError(t, err)
	agent := &fakeSystemAgent{}
	srv := New(&config.APIConfig{Host: "localhost", Port: 8080, ReadTimeout: "30s", WriteTimeout: "30s", AuthEnabled: true}, log, db, WithAuthManager(am), WithSystemAgent(agent))
	tokens := map[string]string{}
	for i, role := range []string{"admin", "operator", "viewer"} {
		require.NoError(t, db.DB().Create(&models.User{ID: uint(i + 1), Username: role, PasswordHash: "x", Role: role}).Error)
		tokens[role], err = am.GenerateSessionToken(fmt.Sprint(i+1), role, role, "access", 0)
		require.NoError(t, err)
	}
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)

	for _, c := range []struct {
		method, path, role string
		want               int
	}{
		{"GET", "/api/v1/nodes/1/system/firewall", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/firewall", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/bootline", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/bootline", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/bootline", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/bootline", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/wifi", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/wifi", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/piconfig", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/piconfig", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/piconfig", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/ssh", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/security", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/security", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/sensors", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/accounts", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/accounts", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/swap", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/swap", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/locale", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/locale", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/modules", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/modules", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/certificates", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/certificates", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/processes", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/processes", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/devices", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/devices", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/firmware", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/firmware", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/storage-layout", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/storage-layout", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/access-control", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/access-control", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/disks/partition/plan", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/disks/partition/plan", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/disks/partition", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/disks/partition", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/hosts", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/hosts", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/jobs", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/logs", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/logs", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/sysctl", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/sysctl", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/ssh", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system", "operator", http.StatusOK},
		{"GET", "/api/v1/nodes/1/system/services/nginx.service/logs", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/services/nginx.service/logs", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/services/nginx.service/logs", "admin", http.StatusOK},
		{"POST", "/api/v1/nodes/1/system/services/nginx.service/restart", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/services/nginx.service/restart", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/services/nginx.service/restart", "admin", http.StatusOK},
		{"POST", "/api/v1/nodes/1/system/packages/jobs", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/jobs", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/preview", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/preview", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/versions", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/versions", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/versions", "admin", http.StatusOK},
		{"GET", "/api/v1/nodes/1/system/packages/restore-points", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/restore-points", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/restore-points", "admin", http.StatusOK},
		{"POST", "/api/v1/nodes/1/system/packages/restore-points", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore-points", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore/preview", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore/preview", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore-points/rp-1-2/unpin", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore-points/rp-1-2/unpin", "operator", http.StatusForbidden},
		{"DELETE", "/api/v1/nodes/1/system/packages/restore-points/rp-1-2", "viewer", http.StatusForbidden},
		{"DELETE", "/api/v1/nodes/1/system/packages/restore-points/rp-1-2", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore", "viewer", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/packages/restore", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/jobs/latest", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/jobs/latest", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/packages/jobs/latest", "admin", http.StatusOK},
		{"POST", "/api/v1/nodes/1/system/changes/plan", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/changes/1-aabbccddeeff/retry-rollback", "operator", http.StatusForbidden},
		{"POST", "/api/v1/nodes/1/system/changes", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/changes/latest", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/changes/latest", "viewer", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/changes/latest", "admin", http.StatusOK},
		{"GET", "/api/v1/nodes/1/system/actions", "operator", http.StatusForbidden},
		{"GET", "/api/v1/nodes/1/system/actions", "admin", http.StatusOK},
	} {
		assert.Equal(t, c.want, post(srv, c.method, c.path, tokens[c.role], "").Code, c.method+" "+c.path+" as "+c.role)
	}
	for _, read := range []string{"network", "files?path=/etc", "files/content?path=/etc/hostname"} {
		for role, want := range map[string]int{"viewer": http.StatusForbidden, "operator": http.StatusForbidden, "admin": http.StatusOK} {
			assert.Equal(t, want, post(srv, "GET", "/api/v1/nodes/1/system/"+read, tokens[role], "").Code, read+" as "+role)
		}
	}
	assert.Equal(t, []string{"restart nginx.service"}, agent.calls, "only the admin's request reached the agent")
}

func TestBadServiceRequestsAreNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	assert.Equal(t, http.StatusBadRequest, agentCall(srv, "POST", "/api/v1/nodes/1/system/services/not-a-unit/restart", "", "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, agentCall(srv, "POST", "/api/v1/nodes/1/system/services/nginx.service/mask", "", "", nil).Code)
	assert.Equal(t, http.StatusBadRequest, agentCall(srv, "POST", "/api/v1/nodes/1/system/services/%3Bid.service/start", "", "", nil).Code)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "nothing from a bad request is stored")
	assert.Empty(t, agent.calls, "and nothing reaches the agent")
}

func TestTimeoutIsRecordedAsUnknownNotFailed(t *testing.T) {
	agent := &fakeSystemAgent{err: status.Error(codes.DeadlineExceeded, "context deadline exceeded")}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	agentCall(srv, "POST", "/api/v1/nodes/1/system/services/nginx.service/restart", "", "", nil)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionUnknown, act.Result)
	assert.Contains(t, act.Detail, "may have run")
}

func TestPackageStartTimeoutIsRecordedAsUnknown(t *testing.T) {
	agent := &fakeSystemAgent{err: status.Error(codes.DeadlineExceeded, "context deadline exceeded")}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/jobs", "", `{"action":"install","packages":["htop"]}`)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionUnknown, act.Result)
	assert.Contains(t, act.Detail, "may have started")
}

func TestStartUpSettlesRecordsLeftStarted(t *testing.T) {
	_, db := systemServer(t, &fakeSystemAgent{})
	old := time.Now().Add(-3 * time.Hour)
	fresh := time.Now().Add(-5 * time.Minute)
	rows := []models.NodeAction{
		{NodeID: 1, Area: "services", Action: "restart", Result: models.NodeActionStarted},
		{NodeID: 1, Area: "packages", Action: "install", Result: models.NodeActionStarted, CreatedAt: old},
		{NodeID: 1, Area: "packages", Action: "install", Result: models.NodeActionStarted, CreatedAt: fresh},
		{NodeID: 1, Area: "services", Action: "stop", Result: models.NodeActionOK},
	}
	for i := range rows {
		require.NoError(t, db.DB().Create(&rows[i]).Error)
	}
	services.NewNodeSystemService(db, &fakeSystemAgent{})
	var got []models.NodeAction
	require.NoError(t, db.DB().Order("id").Find(&got).Error)
	assert.Equal(t, models.NodeActionInterrupted, got[0].Result)
	assert.Equal(t, models.NodeActionUnknown, got[1].Result)
	assert.Equal(t, models.NodeActionStarted, got[2].Result, "a recent package job may still be running and is settled when polled")
	assert.Equal(t, models.NodeActionOK, got[3].Result)
}

// rawCall sends a raw body from a fresh client address, so many calls in one
// test do not trip the per-address rate limit.
func rawCall(srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.RemoteAddr = fmt.Sprintf("10.8.%d.%d:40000", (callSeq.Add(1)>>8)&255, callSeq.Load()&255)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	return rec
}

func TestPackageJobsAreAuditedAndSettled(t *testing.T) {
	agent := &fakeSystemAgent{jobState: "running"}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)

	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/jobs", "", `{"action":"install","packages":["htop","curl"]}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "7-1")
	assert.Equal(t, []string{"pkg install htop,curl"}, agent.calls)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/jobs", "", `not json`).Code)
	for _, bad := range []string{`{"action":"purge","packages":["x"]}`, `{"action":"install","packages":["-y"]}`, `{"action":"install","packages":[]}`,
		`{"action":"install","packages":["a;b"]}`, `{"action":"refresh","packages":["x"]}`} {
		assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/jobs", "", bad).Code, bad)
	}
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/jobs/latest?from=-1", "", "").Code)
	assert.Equal(t, []string{"pkg install htop,curl"}, agent.calls, "a bad request never reaches the agent")

	var rows int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&rows).Error)
	assert.Equal(t, int64(1), rows, "bad requests are not recorded")
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "packages", act.Area)
	assert.Equal(t, "htop curl", act.Target)
	assert.Equal(t, models.NodeActionStarted, act.Result)
	assert.Equal(t, "job 7-1", act.Detail)

	// Polling a running job leaves the record open; a finished one settles it.
	rec = rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/jobs/latest?from=3", "", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"next_line":4`)
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionStarted, act.Result)
	agent.jobState, agent.jobErr = "failed", "exited with code 100"
	rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/jobs/7-1", "", "")
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionFailed, act.Result)
	assert.Contains(t, act.Detail, "code 100")

	// A refusal by the agent is recorded as failed and reaches the caller as a conflict.
	agent.err = status.Error(codes.FailedPrecondition, "sudo is kept installed")
	assert.Equal(t, http.StatusConflict, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/jobs", "", `{"action":"remove","packages":["sudo"]}`).Code)
	var last models.NodeAction
	require.NoError(t, db.DB().Order("id DESC").First(&last).Error)
	assert.Equal(t, models.NodeActionFailed, last.Result)
}

func TestPackagePreviewShowsTheWholeEffectAndRecordsNothing(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/preview", "", `{"action":"remove","packages":["libfoo1"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var out struct {
		Simulated bool
		Removals  []struct {
			Name       string
			KeptReason string `json:"kept_reason"`
		}
		Refused string
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.True(t, out.Simulated)
	require.Len(t, out.Removals, 2, "dependants are listed, not only the names asked for")
	assert.Equal(t, "openssh-server", out.Removals[1].Name)
	assert.NotEmpty(t, out.Removals[1].KeptReason)
	assert.Contains(t, out.Refused, "openssh-server")
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "a preview changes nothing, so it is not an audited action")

	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/preview", "", `{"action":"remove","packages":["-y"]}`).Code)
	assert.Equal(t, []string{"preview remove libfoo1"}, agent.calls, "a bad name never reaches the agent")
}

func addNode(t *testing.T, db *storage.Database) {
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
}

func TestSystemChangeIsPlannedAppliedCheckedAndConfirmed(t *testing.T) {
	agent := &fakeSystemAgent{inv: &pb.GetSystemInventoryResponse{Hostname: "pi-zero"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"hostname","hostname":"pi-zero"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "write /etc/hostname")
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "a plan changes nothing and is not recorded")

	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"hostname","hostname":"pi-zero"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"state":"confirmed"`)
	assert.Equal(t, []string{"plan hostname", "apply hostname 120", "confirm 1-a"}, agent.calls)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "system", act.Area)
	assert.Equal(t, "hostname", act.Action)
	assert.Equal(t, "pi-zero", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
}

func TestAChangeThatCannotBeCheckedIsNotConfirmed(t *testing.T) {
	// The node still reports its old name, so the new one did not take.
	agent := &fakeSystemAgent{inv: &pb.GetSystemInventoryResponse{Hostname: "pi-04"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"hostname","hostname":"pi-zero"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "roll it back")
	assert.Equal(t, []string{"apply hostname 120"}, agent.calls, "never confirmed, so the node rolls it back by itself")
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionFailed, act.Result)
	assert.Contains(t, act.Detail, "rolled back")
}

func TestBadSystemChangesAreNotRecordedOrSent(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	for _, body := range []string{`not json`, `{"kind":"reboot"}`, `{"kind":"hostname","hostname":"a\nb"}`,
		`{"kind":"dns","dns_servers":["1.1.1.1","1.1.1.2","1.1.1.3","1.1.1.4","1.1.1.5","1.1.1.6","1.1.1.7","1.1.1.8","1.1.1.9","1.1.1.10","1.1.1.11"]}`,
		`{"kind":"hostname","hostname":"` + strings.Repeat("a", 300) + `"}`} {
		assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body).Code, body)
	}
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n)
	assert.Empty(t, agent.calls)
}

func TestAChangeThatTimesOutIsRecordedAsUnknown(t *testing.T) {
	agent := &fakeSystemAgent{err: status.Error(codes.DeadlineExceeded, "context deadline exceeded")}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"timezone","timezone":"Europe/Berlin"}`)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionUnknown, act.Result)
	assert.Contains(t, act.Detail, "roll back by itself")
}

func TestDiskHealthIsReadOnlyForOperatorsAndNotRecorded(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/disks/health", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"verdict":"warning"`)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n)
}

func TestANetworkChangeIsAppliedAndAuditedWithItsInterface(t *testing.T) {
	agent := &fakeSystemAgent{inv: &pb.GetSystemInventoryResponse{Hostname: "pi-04"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"network","interface":"eth1","ipv4_method":"static","ipv4_address":"10.1.0.50/24","ipv4_gateway":"10.1.0.1","allow_path":true}`
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"apply network 120", "confirm 1-a"}, agent.calls)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "network", act.Action)
	assert.Equal(t, "eth1 static 10.1.0.50/24", act.Target)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"network","interface":"`+strings.Repeat("e", 300)+`"}`).Code)
}

func TestARollBackCanBeTriedAgainByAnAdminAndIsAudited(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/1700000000-aabbccddeeff/retry-rollback", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"state":"reverting"`)
	assert.Equal(t, []string{"retry 1700000000-aabbccddeeff"}, agent.calls)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "retry_rollback", act.Action)
	assert.Equal(t, "1700000000-aabbccddeeff", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
	for _, bad := range []string{"x", "..%2Fetc", "1-a", "1700000000-aabbccddeeffgg"} {
		assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/"+bad+"/retry-rollback", "", "").Code, bad)
	}
}

func TestATriedAgainRollBackThatTheNodeRefusesIsRecordedAsFailed(t *testing.T) {
	agent := &fakeSystemAgent{err: status.Error(codes.FailedPrecondition, "this change is confirmed, so there is nothing to try again")}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/1700000000-aabbccddeeff/retry-rollback", "", "")
	assert.GreaterOrEqual(t, rec.Code, 400)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, models.NodeActionFailed, act.Result)
}

func TestAMountChangeIsAppliedAndAuditedWithItsDevice(t *testing.T) {
	agent := &fakeSystemAgent{inv: &pb.GetSystemInventoryResponse{Hostname: "pi-04", Mounts: []*pb.MountInfo{{Source: "/dev/sda1", Target: "/mnt/data", Fstype: "ext4"}}}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"mount","storage_action":"mount","device":"/dev/sda1","mountpoint":"/mnt/data","persist":true,"read_only":true}`
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"apply mount 120", "confirm 1-a"}, agent.calls)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "mount", act.Action)
	assert.Equal(t, "mount /dev/sda1 at /mnt/data", act.Target)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"mount","storage_action":"mount","device":"`+strings.Repeat("d", 300)+`"}`).Code)
}

func TestAMountThatTheNodeDoesNotListIsNotConfirmed(t *testing.T) {
	agent := &fakeSystemAgent{inv: &pb.GetSystemInventoryResponse{Hostname: "pi-04"}}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"mount","storage_action":"mount","device":"/dev/sda1","mountpoint":"/mnt/data"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotContains(t, strings.Join(agent.calls, ","), "confirm")
}

func TestAMountPlanSaysWhenTheMountIsInFstabOrTheDiskIsShared(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"mount","storage_action":"unmount","mountpoint":"/mnt/old","allow_shared":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"in_fstab":true`)
	assert.Contains(t, rec.Body.String(), `"shared_kind":"iSCSI disk"`)
	assert.Contains(t, rec.Body.String(), "allow_shared=true", "the confirmation reaches the node")
}

func TestTheFirewallViewIsReadOnlyForAdminsAndNotRecorded(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/firewall", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"backend":"ufw"`)
	assert.Contains(t, rec.Body.String(), `"default_incoming":"deny"`)
	assert.Contains(t, rec.Body.String(), `"process":"sshd"`)
	assert.Contains(t, rec.Body.String(), `"verdict":"partly"`)
	assert.Contains(t, rec.Body.String(), `"family":"ipv6","state":"open"`)
	assert.Contains(t, rec.Body.String(), `"via":"docker"`)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n)
}

func TestAFirewallChangeIsConfirmedFromANewConnectionAndAudited(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"firewall","firewall_action":"allow","firewall_port":"8080","firewall_protocol":"tcp","firewall_source":"192.168.1.0/24","firewall_backend":"ufw"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"apply firewall 120", "firewall", "confirm-fresh 1-a"}, agent.calls, "it is not confirmed over the connection that applied it")
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "firewall", act.Action)
	assert.Equal(t, "allow 8080/tcp from 192.168.1.0/24", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
}

func TestAFirewallThatIsNotOnAfterEnablingIsNotConfirmed(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	// The fake firewall is on, so a disable cannot be confirmed.
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"firewall","firewall_action":"disable","firewall_backend":"ufw"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotContains(t, strings.Join(agent.calls, ","), "confirm")
}

func TestAFirewallPlanShowsWhatTheNodeKeepsOpen(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"firewall","firewall_action":"deny","firewall_port":"8081","firewall_protocol":"tcp"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"kept_open":[]`)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"firewall","firewall_port":"`+strings.Repeat("9", 300)+`"}`).Code)
}

func TestTheSSHViewIsAdminOnlyReadOnlyAndNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/ssh", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"fingerprint":"SHA256:abc"`)
	assert.Contains(t, rec.Body.String(), `"source":"/etc/ssh/sshd_config.d/10-pi.conf:1"`)
	assert.Equal(t, []string{"ssh"}, agent.calls)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "reading is not an action")
}

func TestTheSecurityViewIsAdminOnlyReadOnlyAndNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/security", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"tool":"unattended-upgrades"`)
	assert.Contains(t, rec.Body.String(), `empty password`)
	assert.Equal(t, []string{"security"}, agent.calls)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "reading is not an action")
}

func TestTheSecurityViewSaysWhenTheAgentIsTooOld(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{err: status.Error(codes.Unimplemented, "unknown method GetSecurity")})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/security", "", "")
	assert.GreaterOrEqual(t, rec.Code, 400)
}

func TestTheSSHViewSaysWhenTheAgentIsTooOld(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{err: status.Error(codes.Unimplemented, "unknown method GetSSH")})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/ssh", "", "")
	assert.GreaterOrEqual(t, rec.Code, 400)
}

func TestAnSSHChangeIsCheckedOnANewConnectionToTheNewPortThenConfirmedFreshAndAudited(t *testing.T) {
	var dialed []string
	old := services.SSHBannerCheck
	services.SSHBannerCheck = func(_ context.Context, addr string) error { dialed = append(dialed, addr); return nil }
	t.Cleanup(func() { services.SSHBannerCheck = old })
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"ssh","ssh_action":"set","ssh_password_auth":"no","ssh_port":"2222"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"apply ssh 120", "ssh", "confirm-fresh 1-a"}, agent.calls)
	require.Len(t, dialed, 1)
	assert.True(t, strings.HasSuffix(dialed[0], ":2222"), dialed[0])
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "ssh", act.Action)
	assert.Equal(t, "password login no, port 2222 (opened in the firewall for everyone, the old port stays open)", act.Target)
}

func TestAnSSHChangeIsNotConfirmedWhenTheNewPortDoesNotAnswer(t *testing.T) {
	old := services.SSHBannerCheck
	services.SSHBannerCheck = func(context.Context, string) error { return fmt.Errorf("connection refused") }
	t.Cleanup(func() { services.SSHBannerCheck = old })
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"ssh","ssh_action":"set","ssh_port":"2222"}`)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotContains(t, strings.Join(agent.calls, ","), "confirm")
}

func TestClosingTheOldSSHPortIsItsOwnAuditedChangeCheckedOnTheKeptPort(t *testing.T) {
	var dialed []string
	old := services.SSHBannerCheck
	services.SSHBannerCheck = func(_ context.Context, addr string) error { dialed = append(dialed, addr); return nil }
	t.Cleanup(func() { services.SSHBannerCheck = old })
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"ssh","ssh_action":"close_old_ports","ssh_port":"2222"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, dialed, 1)
	assert.True(t, strings.HasSuffix(dialed[0], ":2222"))
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "close the old SSH port, keep 2222", act.Target)
}

func TestAKeyChangeIsAuditedByFingerprintNeverByTheKeyAndTooLongOrMultiLineKeysAreRefused(t *testing.T) {
	old := services.SSHBannerCheck
	services.SSHBannerCheck = func(context.Context, string) error { return nil }
	t.Cleanup(func() { services.SSHBannerCheck = old })
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	fp := "SHA256:" + strings.Repeat("a", 43)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", `{"kind":"ssh","ssh_action":"remove_key","ssh_user":"alice","ssh_fingerprint":"`+fp+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "remove key "+fp+" from alice", act.Target)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"ssh","ssh_action":"add_key","ssh_user":"alice","ssh_key":"ssh-ed25519 AAAA\nssh-ed25519 BBBB"}`).Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"ssh","ssh_action":"add_key","ssh_user":"alice","ssh_key":"`+strings.Repeat("A", 9000)+`"}`).Code)
	n := 0
	for _, c := range agent.calls {
		if strings.HasPrefix(c, "plan") {
			n++
		}
	}
	assert.Zero(t, n, "a refused request never reaches the node")
	assert.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"ssh","ssh_action":"add_key","ssh_user":"alice","ssh_key":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIM"}`).Code)
}

func TestAutomaticUpdatesCanBePlannedAndABadValueIsRefused(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	assert.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"security","security_action":"auto_updates","security_enabled":"yes"}`).Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"security","security_action":"auto_updates","security_enabled":"`+strings.Repeat("y", 300)+`"}`).Code)
}

func TestJailSettingsCarryTheNumberAreVerifiedAndRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"security","security_action":"fail2ban_set","security_jail":"sshd","jail_setting":"bantime","jail_value":"86400"}`
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Less(t, rec.Code, 300, rec.Body.String())
	require.NotNil(t, agent.lastChange)
	assert.Equal(t, "bantime", agent.lastChange.JailSetting)
	assert.Equal(t, "86400", agent.lastChange.JailValue)
	var act models.NodeAction
	require.NoError(t, db.DB().Order("id desc").First(&act).Error)
	assert.Equal(t, "set bantime in sshd to 86400", act.Target)
}

func TestBanningAndLettingBackInAnAddressCarriesTheJailAndIsRecorded(t *testing.T) {
	for _, tc := range []struct{ action, ip, target string }{
		{"fail2ban_ban", "203.0.113.50", "ban 203.0.113.50 in sshd"},
		{"fail2ban_unban", "203.0.113.7", "let 203.0.113.7 back in to sshd"},
	} {
		agent := &fakeSystemAgent{}
		srv, db := systemServer(t, agent)
		addNode(t, db)
		body := `{"kind":"security","security_action":"` + tc.action + `","security_jail":"sshd","security_ip":"` + tc.ip + `"}`
		rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
		require.Less(t, rec.Code, 300, rec.Body.String())
		require.NotNil(t, agent.lastChange)
		assert.Equal(t, "sshd", agent.lastChange.SecurityJail)
		assert.Equal(t, tc.ip, agent.lastChange.SecurityIp)
		var act models.NodeAction
		require.NoError(t, db.DB().Order("id desc").First(&act).Error)
		assert.Equal(t, tc.target, act.Target)
	}
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	long := `{"kind":"security","security_action":"fail2ban_ban","security_jail":"sshd","security_ip":"` + strings.Repeat("1", 300) + `"}`
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", long).Code)
}

func TestKernelLineWritesAreRecordedButAReadAndADryRunAreNot(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	require.Equal(t, http.StatusOK, rawCall(srv, "GET", "/api/v1/nodes/1/system/bootline", "", "").Code)
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/bootline", "", `{"action":"stage","setting":"loglevel","value":"3","dry_run":true}`).Code)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/bootline", "", `{"action":"stage","setting":"loglevel","value":"3"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "boot", act.Area)
	assert.Equal(t, "loglevel", act.Target)
	assert.Contains(t, act.Detail, "loglevel = 3")
	assert.Equal(t, models.NodeActionOK, act.Result)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/bootline", "", `{"action":"reformat"}`).Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/bootline", "", `{"action":"stage","setting":"loglevel","value":"`+strings.Repeat("9", 200)+`"}`).Code)
}

func TestConfigTxtWritesAreRecordedButAReadAndADryRunAreNot(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	require.Equal(t, http.StatusOK, rawCall(srv, "GET", "/api/v1/nodes/1/system/piconfig", "", "").Code)
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/piconfig", "", `{"action":"stage","setting":"i2c","value":"on","dry_run":true}`).Code)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/piconfig", "", `{"action":"stage","setting":"i2c","value":"on"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "boot", act.Area)
	assert.Equal(t, "i2c", act.Target)
	assert.Contains(t, act.Detail, "i2c = on")
	assert.Equal(t, models.NodeActionOK, act.Result)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/piconfig", "", `{"action":"reformat"}`).Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/piconfig", "", `{"action":"stage","setting":"i2c","value":"`+strings.Repeat("9", 200)+`"}`).Code)
}

func TestATrialBootIsARebootAndTheRequestSaysSo(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/power/plan", "", `{"action":"shutdown","trial":true}`).Code)
	assert.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/power/plan", "", `{"action":"reboot","trial":true}`).Code)
}

func TestTheKernelSettingsViewIsAdminOnlyReadOnlyAndNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/sysctl", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "vm.swappiness")
	assert.Equal(t, []string{"sysctl"}, agent.calls)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "reading is not an action")
}

func TestAKernelSettingChangeCarriesTheKeyTheValueAndTheConfirmedWarning(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"sysctl","sysctl_action":"set","sysctl_key":"net.ipv6.conf.all.disable_ipv6","sysctl_value":"1","ack_risk":true}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	require.NotNil(t, agent.lastChange)
	assert.Equal(t, "net.ipv6.conf.all.disable_ipv6", agent.lastChange.SysctlKey)
	assert.Equal(t, "1", agent.lastChange.SysctlValue)
	assert.True(t, agent.lastChange.AckRisk)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Less(t, rec.Code, 300, rec.Body.String())
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "set net.ipv6.conf.all.disable_ipv6 to 1", act.Target)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"sysctl","sysctl_action":"set","sysctl_key":"vm.swappiness","sysctl_value":"1\n2"}`).Code)
}

func TestTheAccountsViewIsAdminOnlyReadOnlyAndNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/accounts", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"name":"pi"`)
	assert.Equal(t, []string{"accounts"}, agent.calls)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "reading is not an action")
}

func TestTheHostsViewIsAdminOnlyAndAHostsChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/hosts", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"nas.lan"`)
	body := `{"kind":"hosts","hosts_action":"add","hosts_ip":"10.0.0.9","hosts_names":["nas.lan","nas"]}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "add", c.HostsAction)
	assert.Equal(t, "10.0.0.9", c.HostsIp)
	assert.Equal(t, []string{"nas.lan", "nas"}, c.HostsNames)
	many := `{"kind":"hosts","hosts_action":"add","hosts_ip":"10.0.0.9","hosts_names":["a","b","c","d","e","f","g","h","i","j","k"]}`
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", many).Code)
}

func TestTheSwapViewIsAdminOnlyAndASwapChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/swap", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "zram0")
	body := `{"kind":"swap","swap_action":"create_file","swap_mb":512}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "create_file", c.SwapAction)
	assert.EqualValues(t, 512, c.SwapMb)
}

func TestTheNetworkViewListsInterfacesAndRoutes(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	body := rawCall(srv, "GET", "/api/v1/nodes/1/system/network", "", "").Body.String()
	assert.Contains(t, body, "10.20.0.0/16")
}

func TestTheFileViewsPassThePathAndTheAnswerBack(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	list := rawCall(srv, "GET", "/api/v1/nodes/1/system/files?path=/etc", "", "").Body.String()
	assert.Contains(t, list, `"path":"/etc"`)
	assert.Contains(t, list, "hostname")
	assert.Contains(t, rawCall(srv, "GET", "/api/v1/nodes/1/system/files", "", "").Body.String(), `"path":"/"`, "no path means the root")
	file := rawCall(srv, "GET", "/api/v1/nodes/1/system/files/content?path=/etc/hostname", "", "").Body.String()
	assert.Contains(t, file, "pi-04")
	assert.Contains(t, file, `"sha256":"abc"`)

	var rows []models.NodeAction
	require.NoError(t, db.DB().Where("area = ?", "files").Order("id").Find(&rows).Error)
	require.Len(t, rows, 3, "every listing and every read is on record")
	assert.Equal(t, []string{"list", "list", "read"}, []string{rows[0].Action, rows[1].Action, rows[2].Action})
	assert.Equal(t, "/etc", rows[0].Target)
	assert.Equal(t, "/etc/hostname", rows[2].Target)
	for _, r := range rows {
		assert.Equal(t, models.NodeActionOK, r.Result)
		assert.NotContains(t, r.Detail, "pi-04", "the text of a file is never recorded")
	}
}

func TestAReadTheNodeRefusesIsRecordedAsRefusedAndAFailedOneAsFailed(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	agent.unreadable = "hidden: this file holds secrets"
	require.Equal(t, http.StatusOK, rawCall(srv, "GET", "/api/v1/nodes/1/system/files/content?path=/etc/shadow", "", "").Code)
	agent.err = status.Error(codes.Unavailable, "gone")
	rawCall(srv, "GET", "/api/v1/nodes/1/system/files?path=/etc", "", "")
	var rows []models.NodeAction
	require.NoError(t, db.DB().Where("area = ?", "files").Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, models.NodeActionRefused, rows[0].Result)
	assert.Equal(t, "/etc/shadow", rows[0].Target)
	assert.Contains(t, rows[0].Detail, "holds secrets")
	assert.Equal(t, models.NodeActionFailed, rows[1].Result)
}

func TestASelfTestChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"smart","smart_action":"start_long","smart_dev":"/dev/sda"}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	require.NotNil(t, agent.lastChange)
	assert.Equal(t, "start_long", agent.lastChange.SmartAction)
	assert.Equal(t, "/dev/sda", agent.lastChange.SmartDev)
}

func TestAWatchdogChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"watchdog","watchdog_action":"set","watchdog_seconds":15}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	require.NotNil(t, agent.lastChange)
	assert.Equal(t, "set", agent.lastChange.WatchdogAction)
	assert.EqualValues(t, 15, agent.lastChange.WatchdogSeconds)
}

func TestTheLocaleViewIsAdminOnlyAndALocaleChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/locale", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "en_GB.UTF-8")
	body := `{"kind":"locale","locale_action":"set_keymap","locale_name":"de"}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "set_keymap", c.LocaleAction)
	assert.Equal(t, "de", c.LocaleName)
}

func TestTheModulesViewIsAdminOnlyAndAModuleChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/modules", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "dummy")
	body := `{"kind":"module","module_action":"load","module_name":"dummy"}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "load", c.ModuleAction)
	assert.Equal(t, "dummy", c.ModuleName)
}

func TestTheCertificatesViewIsAdminOnlyAndACertificateChangeCarriesItsFields(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/certificates", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Home CA")
	body := `{"kind":"certificate","cert_action":"remove","cert_fingerprint":"` + strings.Repeat("ab", 32) + `"}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "remove", c.CertAction)
	assert.Equal(t, strings.Repeat("ab", 32), c.CertFingerprint)
}

func TestTheProcessesViewIsAdminOnly(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/processes", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "systemd")
}

func TestTheStorageLayoutViewIsAdminOnly(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/storage-layout", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "/dev/sda")
}

func TestTheFirmwareViewIsAdminOnly(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/firmware", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "F.42")
}

func TestTheAccessControlViewIsAdminOnly(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/access-control", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "apparmor")
}

func TestTheDevicesViewIsAdminOnly(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/devices", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "USB Ethernet")
}

func TestAnAccountChangeCarriesItsFieldsAndIsRecordedWithoutAnythingSecret(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"account","account_action":"create_user","account_name":"ana","account_comment":"Ana Lyst","account_groups":["devs"],"account_shell":"/bin/bash","account_sudo":"yes","ack_risk":true}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "create_user", c.AccountAction)
	assert.Equal(t, "ana", c.AccountName)
	assert.Equal(t, "Ana Lyst", c.AccountComment)
	assert.Equal(t, []string{"devs"}, c.AccountGroups)
	assert.Equal(t, "/bin/bash", c.AccountShell)
	assert.Equal(t, "yes", c.AccountSudo)
	assert.True(t, c.AckRisk)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Less(t, rec.Code, 300, rec.Body.String())
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "create_user ana", act.Target)
	many := `{"kind":"account","account_action":"create_user","account_name":"ana","account_groups":["a","b","c","d","e","f","g","h","i","j","k"]}`
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", many).Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"account","account_action":"create_user","account_name":"a\nb"}`).Code)
}

func TestAKernelSettingTypedWithALeadingZeroOrSignIsStillSeenAsDone(t *testing.T) {
	for _, typed := range []string{"08", "+5", " 5"} {
		agent := &fakeSystemAgent{}
		srv, db := systemServer(t, agent)
		addNode(t, db)
		body := `{"kind":"sysctl","sysctl_action":"set","sysctl_key":"net.core.somaxconn","sysctl_value":"` + typed + `"}`
		rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
		require.Less(t, rec.Code, 300, typed+": "+rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "not ", typed)
	}
}

func TestJobsAndLogsAreAdminOnlyReadOnlyAndNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/jobs", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "backup.timer")
	rec = rawCall(srv, "GET", "/api/v1/nodes/1/system/logs?unit=ssh.service&priority=3&since=6h&boot=previous&kernel=true&text=fail&lines=50", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"priority":0`, "emergency is a real priority, not a missing one")
	assert.Contains(t, rec.Body.String(), `"time_ms":0`)
	l := agent.lastLogs
	require.NotNil(t, l)
	assert.Equal(t, "ssh.service", l.Unit)
	assert.EqualValues(t, 3, l.Priority)
	assert.Equal(t, "6h", l.Since)
	assert.Equal(t, "previous", l.Boot)
	assert.True(t, l.Kernel)
	assert.Equal(t, "fail", l.Text)
	assert.EqualValues(t, 50, l.Lines)
	for _, q := range []string{"priority=9", "priority=x", "lines=0", "lines=5000", "text=a%0Ab"} {
		assert.Equal(t, http.StatusBadRequest, rawCall(srv, "GET", "/api/v1/nodes/1/system/logs?"+q, "", "").Code, q)
	}
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "reading is not an action")
}

func TestAReadingOfExactlyZeroIsSentNotLeftOut(t *testing.T) {
	srv, db := systemServer(t, &fakeSystemAgent{zeroSensors: true})
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/sensors", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		Readings []map[string]any `json:"readings"`
		Supplies []map[string]any `json:"supplies"`
		CPU      map[string]any   `json:"cpu"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Readings, 2)
	for _, r := range got.Readings {
		v, present := r["value"]
		assert.True(t, present, "a stopped fan or a 0 V rail has a value: %v", r)
		assert.Equal(t, float64(0), v)
	}
	assert.Equal(t, float64(0), got.Supplies[0]["capacity_percent"], "a battery at 0% is not unknown")
	assert.Contains(t, got.Supplies[0], "online_known")
	assert.Equal(t, float64(0), got.CPU["min_khz"])
}

func TestTheSensorsViewNeedsAnOperatorIsReadOnlyAndNotRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/sensors", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "cpu-thermal")
	assert.Contains(t, rec.Body.String(), "0x50005")
	assert.Equal(t, []string{"sensors"}, agent.calls)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "reading is not an action")
}

func TestABanPastTheFirstHundredIsNotRolledBackForNotBeingInTheShortList(t *testing.T) {
	agent := &fakeSystemAgent{manyBans: true}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"security","security_action":"fail2ban_ban","security_jail":"sshd","security_ip":"203.0.113.250"}`
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Less(t, rec.Code, 300, rec.Body.String())

	// Letting an address in is still checked against the list: one that is listed was not let in.
	agent = &fakeSystemAgent{manyBans: true}
	srv, db = systemServer(t, agent)
	addNode(t, db)
	body = `{"kind":"security","security_action":"fail2ban_unban","security_jail":"sshd","security_ip":"198.51.100.5"}`
	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	assert.GreaterOrEqual(t, rec.Code, 400, "the address is still in the list, so the change did not take")
}

func TestAWifiPassphraseReachesTheNodeAndNothingElse(t *testing.T) {
	const secret = "correct-horse-battery"
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"wifi","interface":"wlan0","wifi_action":"connect","wifi_ssid":"Cafe","wifi_passphrase":"` + secret + `"}`
	plan := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body)
	require.Less(t, plan.Code, 300, plan.Body.String())
	assert.NotContains(t, plan.Body.String(), secret)
	require.NotNil(t, agent.lastChange)
	assert.Equal(t, secret, agent.lastChange.WifiPassphrase, "the node gets it")

	apply := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Less(t, apply.Code, 300, apply.Body.String())
	assert.NotContains(t, apply.Body.String(), secret)

	var rows []models.NodeAction
	require.NoError(t, db.DB().Find(&rows).Error)
	require.NotEmpty(t, rows)
	for _, r := range rows {
		assert.NotContains(t, fmt.Sprintf("%+v", r), secret, "the audit trail does not hold it")
	}
	assert.Equal(t, "join Cafe on wlan0", rows[0].Target)

	// Printing a request never shows it either.
	req := services.SystemChangeRequest{Kind: "wifi", WifiPassphrase: secret}
	assert.NotContains(t, fmt.Sprintf("%v %+v %#v %s", req, req, req, req), secret)

	// Too long a passphrase and a line break are refused without echoing it.
	for _, bad := range []string{strings.Repeat("x", 129), "line\nbreak-pass"} {
		rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"wifi","interface":"wlan0","wifi_action":"connect","wifi_ssid":"Cafe","wifi_passphrase":"`+bad+`"}`)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.NotContains(t, rec.Body.String(), bad)
	}
}

func TestTheWifiViewIsAdminOnlyAndReadOnly(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/wifi", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "wlan0")
	assert.Equal(t, []string{"wifi"}, agent.calls)
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n)
}

func TestAnAppArmorModeChangeCarriesItsFieldsToTheAgent(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"mac","mac_action":"aa_complain","mac_name":"/usr/sbin/cupsd"}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "mac", c.Kind)
	assert.Equal(t, "aa_complain", c.MacAction)
	assert.Equal(t, "/usr/sbin/cupsd", c.MacName)
	long := `{"kind":"mac","mac_action":"aa_complain","mac_name":"` + strings.Repeat("a", 300) + `"}`
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", long).Code)
}

func TestLatestChangeIsEmptyForANodeNothingHasChanged(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)

	rec := agentCall(srv, "GET", "/api/v1/nodes/1/system/changes/latest", "", "", nil)
	require.Equal(t, http.StatusOK, rec.Code, "a node with a change gets it")
	assert.Contains(t, rec.Body.String(), `"state":"confirmed"`)

	agent.err = status.Error(codes.NotFound, "no change has been made on this node")
	rec = agentCall(srv, "GET", "/api/v1/nodes/1/system/changes/latest", "", "", nil)
	assert.Equal(t, http.StatusNoContent, rec.Code, "nothing changed yet is an answer, not a missing page")
	assert.Empty(t, rec.Body.String())

	assert.Equal(t, http.StatusNotFound, agentCall(srv, "GET", "/api/v1/nodes/9/system/changes/latest", "", "", nil).Code, "a node that does not exist is still 404")

	agent.err = status.Error(codes.Unavailable, "gone")
	assert.Equal(t, http.StatusBadGateway, agentCall(srv, "GET", "/api/v1/nodes/1/system/changes/latest", "", "", nil).Code, "other failures are still failures")
}

func TestABootloaderChannelChangeCarriesItsFieldsToTheAgent(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"firmware","firmware_action":"set_channel","firmware_channel":"latest","ack_risk":true}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "firmware", c.Kind)
	assert.Equal(t, "set_channel", c.FirmwareAction)
	assert.Equal(t, "latest", c.FirmwareChannel)
}

func TestAStagedBootloaderUpdateIsRequestedAndCancelledByAction(t *testing.T) {
	for _, action := range []string{"stage", "cancel"} {
		agent := &fakeSystemAgent{}
		srv, db := systemServer(t, agent)
		addNode(t, db)
		body := `{"kind":"firmware","firmware_action":"` + action + `","ack_risk":true}`
		require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
		require.NotNil(t, agent.lastChange)
		assert.Equal(t, action, agent.lastChange.FirmwareAction)
		assert.Empty(t, agent.lastChange.FirmwareChannel)
	}
}

func TestACPUGovernorChangeCarriesItsFieldsToTheAgent(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"cpu","cpu_action":"set_governor","cpu_governor":"powersave"}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "cpu", c.Kind)
	assert.Equal(t, "set_governor", c.CpuAction)
	assert.Equal(t, "powersave", c.CpuGovernor)
}

func TestAJournaldChangeCarriesItsFieldsToTheAgent(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"journald","journald_action":"set_limits","journald_max_use_mb":512,"journald_max_age_days":30,"ack_risk":true}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "journald", c.Kind)
	assert.Equal(t, "set_limits", c.JournaldAction)
	assert.Equal(t, int32(512), c.JournaldMaxUseMb)
	assert.Equal(t, int32(30), c.JournaldMaxAgeDays)
}

func TestARouteChangeCarriesItsFieldsToTheAgent(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"route","route_action":"route_add","route_dev":"eth1","route_dest":"10.20.0.0/16","route_via":"172.16.0.5","route_metric":50,"route_mtu":1400}`
	require.Equal(t, http.StatusOK, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", body).Code)
	c := agent.lastChange
	require.NotNil(t, c)
	assert.Equal(t, "route", c.Kind)
	assert.Equal(t, "route_add", c.RouteAction)
	assert.Equal(t, "eth1", c.RouteDev)
	assert.Equal(t, "10.20.0.0/16", c.RouteDest)
	assert.Equal(t, "172.16.0.5", c.RouteVia)
	assert.Equal(t, int32(50), c.RouteMetric)
	assert.Equal(t, int32(1400), c.RouteMtu)
}

func TestASavedFileReachesTheNodeWithItsTextAndOnlyThePathIsRecorded(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	body := `{"kind":"file","file_action":"write","file_path":"/etc/motd","file_content":"line one\nline two with a secret-looking token\n","file_base_sha256":"` + strings.Repeat("a", 64) + `"}`
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/changes", "", body)
	require.Less(t, rec.Code, 300, rec.Body.String())
	require.NotNil(t, agent.lastChange)
	assert.Equal(t, "write", agent.lastChange.FileAction)
	assert.Equal(t, "/etc/motd", agent.lastChange.FilePath)
	assert.Equal(t, "line one\nline two with a secret-looking token\n", agent.lastChange.FileContent, "line breaks in the text are kept")
	assert.Equal(t, strings.Repeat("a", 64), agent.lastChange.FileBaseSha256)
	var act models.NodeAction
	require.NoError(t, db.DB().Order("id desc").First(&act).Error)
	assert.Equal(t, "save /etc/motd", act.Target)
	assert.NotContains(t, act.Detail+act.Target, "secret-looking", "the text is never in the audit record")

	// a text with a NUL byte, or one that is too long, never reaches the node
	agent.calls = nil
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"file","file_action":"write","file_path":"/etc/motd","file_content":"a\u0000b"}`).Code)
	big := strings.Repeat("x", 256<<10+1)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/changes/plan", "", `{"kind":"file","file_action":"write","file_path":"/etc/motd","file_content":"`+big+`"}`).Code)
	assert.Empty(t, agent.calls)
}

func TestPackageVersionsAndRestorePointsAreListedForAdminsOnly(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/versions?names=curl,wget", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var v struct {
		PackageManager   string `json:"package_manager"`
		RestoreSupported bool   `json:"restore_supported"`
		Packages         []struct {
			Name             string
			InstalledVersion string `json:"installed_version"`
			OldSource        string `json:"old_source"`
			KernelOrFirmware bool   `json:"kernel_or_firmware"`
			Security         string
		}
		Restart struct {
			State   string
			Reasons []string
		}
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v))
	assert.True(t, v.RestoreSupported)
	require.Len(t, v.Packages, 2)
	assert.True(t, v.Packages[1].KernelOrFirmware)
	assert.Equal(t, "security", v.Packages[0].Security, "the kind of update comes through")
	assert.Equal(t, "unknown", v.Packages[1].Security)
	assert.Equal(t, "yes", v.Restart.State)
	assert.Equal(t, []string{"libc6"}, v.Restart.Reasons)
	assert.Equal(t, []string{"versions curl,wget"}, agent.restoreCalls())
	for _, bad := range []string{"names=-y", "names=a%3Bb", "names=" + strings.Repeat("a,", 60) + "a"} {
		assert.Equal(t, http.StatusBadRequest, rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/versions?"+bad, "", "").Code, bad)
	}
	assert.Len(t, agent.restoreCalls(), 1, "a bad name never reaches the agent")

	rec = rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/restore-points", "", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var l struct {
		Points []struct {
			Ref      string
			Pinned   bool
			PinnedBy string `json:"pinned_by"`
		}
		Save *struct{ State string }
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &l))
	require.Len(t, l.Points, 3)
	assert.True(t, l.Points[0].Pinned, "a point a rollout holds is shown as held")
	assert.Equal(t, "rollout:7", l.Points[0].PinnedBy, "and by which rollout")
	assert.False(t, l.Points[1].Pinned)
	assert.Nil(t, l.Save)
}

func TestARestorePointIsSavedInTheBackgroundOnePerNodeAndAudited(t *testing.T) {
	agent := &fakeSystemAgent{saveHold: make(chan struct{})}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore-points", "", `{"packages":["curl"]}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	// It runs on its own: a second one at once is refused, and the list says it is running.
	assert.Equal(t, http.StatusConflict, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore-points", "", `{}`).Code)
	assert.Contains(t, rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/restore-points", "", "").Body.String(), `"state":"running"`)
	close(agent.saveHold)
	require.Eventually(t, func() bool {
		return strings.Contains(rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/restore-points", "", "").Body.String(), `"state":"succeeded"`)
	}, 5*time.Second, 10*time.Millisecond)
	body := rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/restore-points", "", "").Body.String()
	assert.Contains(t, body, "rp-3-4")
	var act models.NodeAction
	require.Eventually(t, func() bool {
		require.NoError(t, db.DB().First(&act).Error)
		return act.Result == models.NodeActionOK
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "packages", act.Area)
	assert.Equal(t, "save_restore_point", act.Action)
	assert.Equal(t, "curl", act.Target)
	assert.Contains(t, act.Detail, "rp-3-4")

	// A failed save is shown, and a new one may start.
	agent.saveHold, agent.saveFails = nil, status.Error(codes.Internal, "the disk is full")
	require.Equal(t, http.StatusAccepted, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore-points", "", ``).Code)
	require.Eventually(t, func() bool {
		return strings.Contains(rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/restore-points", "", "").Body.String(), `"state":"failed"`)
	}, 5*time.Second, 10*time.Millisecond)
	// A package manager that cannot make them says so instead of "succeeded".
	agent.saveFails, agent.unsupposed = nil, true
	require.Equal(t, http.StatusAccepted, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore-points", "", ``).Code)
	require.Eventually(t, func() bool {
		return strings.Contains(rawCall(srv, "GET", "/api/v1/nodes/1/system/packages/restore-points", "", "").Body.String(), "not supported with pacman")
	}, 5*time.Second, 10*time.Millisecond)

	for _, bad := range []string{`not json`, `{"packages":["-y"]}`, `{"packages":["a;b"]}`} {
		assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore-points", "", bad).Code, bad)
	}
}

func TestGoingBackToARestorePointIsPreviewedThenStartedAndAudited(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	rec := rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore/preview", "", `{"ref":"rp-1-2","packages":["curl"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Inst curl")
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "a preview changes nothing, so it is not audited")

	rec = rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore", "", `{"ref":"rp-1-2","packages":["curl"]}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "8-1")
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "downgrade", act.Action)
	assert.Equal(t, "rp-1-2 curl", act.Target)
	assert.Equal(t, "job 8-1", act.Detail)
	assert.Equal(t, []string{"restore preview rp-1-2 curl", "restore rp-1-2 curl"}, agent.restoreCalls())

	// Bad input never reaches the agent.
	for _, path := range []string{"restore", "restore/preview"} {
		for _, bad := range []string{`{"ref":"x","packages":["curl"]}`, `{"ref":"rp-1-2","packages":[]}`, `{"ref":"rp-1-2","packages":["-y"]}`, `{"ref":"../rp-1-2","packages":["curl"]}`, `nope`} {
			assert.Equal(t, http.StatusBadRequest, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/"+path, "", bad).Code, path+" "+bad)
		}
	}
	assert.Len(t, agent.restoreCalls(), 2)

	// The agent refusing it (for example, it would change another package) reaches the caller and the audit record.
	agent.err = status.Error(codes.FailedPrecondition, "this change would also change pictl-demo, which was not asked for")
	assert.Equal(t, http.StatusConflict, rawCall(srv, "POST", "/api/v1/nodes/1/system/packages/restore", "", `{"ref":"rp-1-2","packages":["curl"]}`).Code)
	var last models.NodeAction
	require.NoError(t, db.DB().Order("id DESC").First(&last).Error)
	assert.Equal(t, models.NodeActionFailed, last.Result)
}

func TestAHeldRestorePointIsUnpinnedOrDeletedOnlyWhenNoActiveRolloutNeedsItOrTheyConfirm(t *testing.T) {
	agent := &fakeSystemAgent{}
	srv, db := systemServer(t, agent)
	addNode(t, db)
	base := "/api/v1/nodes/1/system/packages/restore-points/"
	for _, c := range []struct{ method, path string }{{"POST", base + "rp-1-2/unpin"}, {"DELETE", base + "rp-1-2"}} {
		// Nothing can say whether rollout 7 is still active: the person must confirm.
		rec := rawCall(srv, c.method, c.path, "", "")
		require.Equal(t, http.StatusConflict, rec.Code, c.method+" "+rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"needs_confirm":true`)
		assert.Contains(t, rec.Body.String(), "rollout 7")
	}
	assert.Equal(t, []string{"list", "list"}, agent.restoreCalls(), "nothing was changed on the node")
	var n int64
	require.NoError(t, db.DB().Model(&models.NodeAction{}).Count(&n).Error)
	assert.Zero(t, n, "a refused request is not an action")

	// Confirmed: it goes ahead and the audit record says what was overridden.
	require.Equal(t, http.StatusNoContent, rawCall(srv, "DELETE", base+"rp-1-2?confirm=true", "", "").Code)
	var act models.NodeAction
	require.NoError(t, db.DB().First(&act).Error)
	assert.Equal(t, "delete_restore_point", act.Action)
	assert.Equal(t, "rp-1-2 rollout:7", act.Target)
	assert.Equal(t, models.NodeActionOK, act.Result)
	assert.Contains(t, act.Detail, "confirmed over")
	assert.Contains(t, agent.restoreCalls(), "delete rp-1-2")

	// With a way to ask: an active rollout or one that cannot be read needs a confirmation, a finished one does not.
	rollouts := fakeRollouts{"7": true}
	srv2, db2 := systemServerWith(t, agent, WithRolloutStates(rollouts))
	addNode(t, db2)
	assert.Equal(t, http.StatusConflict, rawCall(srv2, "POST", base+"rp-1-2/unpin", "", "").Code)
	rollouts["7"] = false
	assert.Equal(t, http.StatusNoContent, rawCall(srv2, "POST", base+"rp-1-2/unpin", "", "").Code)
	delete(rollouts, "7") // no record of the rollout, or it cannot be read: it may still be needed
	assert.Equal(t, http.StatusConflict, rawCall(srv2, "DELETE", base+"rp-1-2", "", "").Code)
	assert.Equal(t, http.StatusNoContent, rawCall(srv2, "DELETE", base+"rp-1-2?confirm=true", "", "").Code)
	// A restore point nobody holds needs no confirmation; one held by something this page cannot check does.
	assert.Equal(t, http.StatusNoContent, rawCall(srv2, "DELETE", base+"rp-5-6", "", "").Code)
	assert.Equal(t, http.StatusConflict, rawCall(srv2, "DELETE", base+"rp-7-8", "", "").Code)
	assert.Equal(t, http.StatusNotFound, rawCall(srv2, "DELETE", base+"rp-9-9", "", "").Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv2, "DELETE", base+"x", "", "").Code)
	assert.Equal(t, http.StatusBadRequest, rawCall(srv2, "POST", base+"..%2Fx/unpin", "", "").Code)
}

func TestInventoryIsReusedBrieflyAndForgottenAfterAChangeToTheNode(t *testing.T) {
	agent := &fakeSystemAgent{inv: &pb.GetSystemInventoryResponse{Hostname: "before", PackageManager: "apt", Timestamp: timestamppb.Now()}}
	srv, db := systemServer(t, agent)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "10.0.0.4", MACAddress: "02:00:00:00:00:04", Role: models.NodeRoleWorker, Status: models.NodeStatusReady}).Error)
	read := func() string {
		rec := agentCall(srv, "GET", "/api/v1/nodes/1/system", "", "", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	assert.Contains(t, read(), `"before"`)
	// The node reports something else, but a second look at once reuses the first answer, so the node is not asked again.
	agent.inv = &pb.GetSystemInventoryResponse{Hostname: "after", PackageManager: "apt", Timestamp: timestamppb.Now()}
	assert.Contains(t, read(), `"before"`)
	// A change made through the API to this node makes the next read ask the node.
	require.Equal(t, http.StatusOK, agentCall(srv, "POST", "/api/v1/nodes/1/system/services/nginx.service/restart", "", "", nil).Code)
	assert.Contains(t, read(), `"after"`)
}
