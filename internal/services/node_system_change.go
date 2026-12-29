package services

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// SystemChangeRequest is one typed change to a node's name, time or DNS.
type SystemChangeRequest struct {
	Kind         string   `json:"kind"` // hostname, timezone, ntp, dns or network
	Hostname     string   `json:"hostname,omitempty"`
	Timezone     string   `json:"timezone,omitempty"`
	NTPServers   []string `json:"ntp_servers,omitempty"`
	DNSServers   []string `json:"dns_servers,omitempty"`
	DNSSearch    []string `json:"dns_search,omitempty"`
	AllowNetboot bool     `json:"allow_netboot,omitempty"`
	// network (and, optionally, dns on a node whose DNS belongs to a connection)
	Interface   string `json:"interface,omitempty"`
	IPv4Method  string `json:"ipv4_method,omitempty"` // dhcp or static
	IPv4Address string `json:"ipv4_address,omitempty"`
	IPv4Gateway string `json:"ipv4_gateway,omitempty"`
	AllowPath   bool   `json:"allow_path,omitempty"` // the person accepted that the node could lose its connection
	// mount
	StorageAction string `json:"storage_action,omitempty"` // mount or unmount
	Device        string `json:"device,omitempty"`
	Mountpoint    string `json:"mountpoint,omitempty"`
	Persist       bool   `json:"persist,omitempty"`      // keep the mount across restarts (an fstab line)
	ReadOnly      bool   `json:"read_only,omitempty"`    // mount it read-only
	AllowShared   bool   `json:"allow_shared,omitempty"` // the person confirmed no other machine writes to a shared (iSCSI, FC, NBD) disk
	// firewall (the node keeps its own tool: ufw, firewalld or nftables, and never switches it)
	FirewallAction   string `json:"firewall_action,omitempty"` // allow, deny, remove, enable or disable
	FirewallPort     string `json:"firewall_port,omitempty"`   // 8080 or 8000:8100
	FirewallProtocol string `json:"firewall_protocol,omitempty"`
	FirewallSource   string `json:"firewall_source,omitempty"`  // an address or network the rule is limited to
	FirewallBackend  string `json:"firewall_backend,omitempty"` // the tool the person saw, so a change made against another is refused
	// ssh (one drop-in file of the node's own; the node refuses what could leave nobody able to log in)
	SSHAction       string `json:"ssh_action,omitempty"`        // set or close_old_ports
	SSHPasswordAuth string `json:"ssh_password_auth,omitempty"` // yes or no
	SSHRootLogin    string `json:"ssh_root_login,omitempty"`    // no or prohibit-password
	SSHPort         string `json:"ssh_port,omitempty"`
	SSHUser         string `json:"ssh_user,omitempty"`        // add_key and remove_key: the account
	SSHKey          string `json:"ssh_key,omitempty"`         // add_key: one public key line, never a private key
	SSHFingerprint  string `json:"ssh_fingerprint,omitempty"` // remove_key: SHA256:...
	// security
	SecurityAction  string `json:"security_action,omitempty"`  // auto_updates
	SecurityEnabled string `json:"security_enabled,omitempty"` // yes or no
	SecurityJail    string `json:"security_jail,omitempty"`    // fail2ban_ban and fail2ban_unban: the jail
	SecurityIP      string `json:"security_ip,omitempty"`      // and the one address
	JailSetting     string `json:"jail_setting,omitempty"`     // fail2ban_set and fail2ban_reset: bantime, findtime or maxretry
	JailValue       string `json:"jail_value,omitempty"`       // fail2ban_set: the number
	// kernel settings
	SysctlAction string `json:"sysctl_action,omitempty"` // set or remove
	SysctlKey    string `json:"sysctl_key,omitempty"`
	SysctlValue  string `json:"sysctl_value,omitempty"`
	AckRisk      bool   `json:"ack_risk,omitempty"` // the person read the warning that came with the plan
	// wifi (the node's NetworkManager; the passphrase goes to the node and nowhere else)
	WifiAction     string `json:"wifi_action,omitempty"` // connect or use_saved
	WifiSSID       string `json:"wifi_ssid,omitempty"`
	WifiPassphrase string `json:"wifi_passphrase,omitempty"`
	WifiSecurity   string `json:"wifi_security,omitempty"` // open, wpa-psk or sae
	WifiHidden     bool   `json:"wifi_hidden,omitempty"`
	WifiProfile    string `json:"wifi_profile,omitempty"` // use_saved: the saved network's uuid
	// accounts (the node's own tools; no password is ever set from here)
	AccountAction  string   `json:"account_action,omitempty"` // create_user, delete_user, disable_user, enable_user, set_shell, add_to_group, remove_from_group, set_sudo, create_group or delete_group
	AccountName    string   `json:"account_name,omitempty"`   // the user, or the group for create_group and delete_group
	AccountGroup   string   `json:"account_group,omitempty"`
	AccountShell   string   `json:"account_shell,omitempty"`
	AccountComment string   `json:"account_comment,omitempty"`
	AccountGroups  []string `json:"account_groups,omitempty"`
	AccountSudo    string   `json:"account_sudo,omitempty"` // yes or no
	// the hosts file
	HostsAction string   `json:"hosts_action,omitempty"` // add or remove
	HostsIP     string   `json:"hosts_ip,omitempty"`
	HostsNames  []string `json:"hosts_names,omitempty"`
	// swap
	SwapAction string `json:"swap_action,omitempty"` // create_file or remove_file
	SwapMB     int32  `json:"swap_mb,omitempty"`
	// locale and keyboard
	LocaleAction string `json:"locale_action,omitempty"` // set_locale or set_keymap
	LocaleName   string `json:"locale_name,omitempty"`
	// kernel modules
	ModuleAction string `json:"module_action,omitempty"` // load, unload, persist or unpersist
	ModuleName   string `json:"module_name,omitempty"`
	// SELinux and AppArmor
	MacAction string `json:"mac_action,omitempty"` // aa_complain or aa_enforce (AppArmor); se_enforce, se_permissive, se_bool_on or se_bool_off (SELinux, until the next restart)
	MacName   string `json:"mac_name,omitempty"`   // the AppArmor profile
	// firmware: a Raspberry Pi bootloader's release channel, or a staged update (flashed by the firmware at the next boot, never by this)
	FirmwareAction  string `json:"firmware_action,omitempty"`  // set_channel, stage or cancel
	FirmwareChannel string `json:"firmware_channel,omitempty"` // default or latest
	// the CPU frequency governor, until the node restarts
	CPUAction   string `json:"cpu_action,omitempty"`   // set_governor
	CPUGovernor string `json:"cpu_governor,omitempty"` // the governor as the kernel lists it
	// the system journal's size and age limits
	JournaldAction     string `json:"journald_action,omitempty"`       // set_limits or clear_limits
	JournaldMaxUseMB   int32  `json:"journald_max_use_mb,omitempty"`   // the most disk the journal may use
	JournaldMaxAgeDays int32  `json:"journald_max_age_days,omitempty"` // the oldest entry kept
	// an interface's MTU and static routes, until the node restarts
	WatchdogAction  string `json:"watchdog_action,omitempty"`  // set or remove
	WatchdogSeconds int32  `json:"watchdog_seconds,omitempty"` // set: the timeout
	SmartAction     string `json:"smart_action,omitempty"`     // start_short, start_long or abort
	SmartDev        string `json:"smart_dev,omitempty"`        // the whole disk
	RouteAction     string `json:"route_action,omitempty"`     // mtu_set, route_add or route_del
	RouteDev        string `json:"route_dev,omitempty"`        // the interface
	RouteMTU        int32  `json:"route_mtu,omitempty"`        // mtu_set: bytes
	RouteDest       string `json:"route_dest,omitempty"`       // the network, 10.20.0.0/16
	RouteVia        string `json:"route_via,omitempty"`        // the gateway
	RouteMetric     int32  `json:"route_metric,omitempty"`     // route_add: the metric
	// trusted certificate authorities
	CertAction      string `json:"cert_action,omitempty"`      // add or remove
	CertPEM         string `json:"cert_pem,omitempty"`         // add: one CA certificate in PEM form
	CertFingerprint string `json:"cert_fingerprint,omitempty"` // remove: SHA-256 of a certificate added from here
	// the file editor
	FileAction     string `json:"file_action,omitempty"`      // write
	FilePath       string `json:"file_path,omitempty"`        // an absolute path
	FileContent    string `json:"file_content,omitempty"`     // write: the whole new text; never logged or audited
	FileBaseSHA256 string `json:"file_base_sha256,omitempty"` // write: the checksum of the text that was opened; empty for a new file
}

// String is what a log line or an error shows for a request: never the passphrase.
func (r SystemChangeRequest) String() string { return "system change " + r.Kind }

// GoString keeps %#v from printing the passphrase too.
func (r SystemChangeRequest) GoString() string { return r.String() }

// SystemChangePlanView is what a change would do, from the node's own check.
type SystemChangePlanView struct {
	Summary    string   `json:"summary"`
	Before     string   `json:"before"`
	After      string   `json:"after"`
	Steps      []string `json:"steps"`
	Warnings   []string `json:"warnings"`
	Refused    string   `json:"refused,omitempty"`
	InFstab    bool     `json:"in_fstab,omitempty"`    // an unmount: the mount has a line in /etc/fstab
	SharedKind string   `json:"shared_kind,omitempty"` // a mount: an iSCSI, Fibre Channel or NBD disk other machines may use
	NeedsAck   bool     `json:"needs_ack,omitempty"`   // set by the plans that ask for a tick: the page shows it, and the node refuses to apply without ack_risk
	KeptOpen   []string `json:"kept_open"`             // a firewall change: what the node keeps reachable whatever the rule says, and why
}

// SystemChangeView is a change's state on the node.
type SystemChangeView struct {
	ChangeID         string     `json:"change_id"`
	Kind             string     `json:"kind"`
	Summary          string     `json:"summary"`
	State            string     `json:"state"` // applying, pending_confirm, reverting, confirmed, reverted or failed
	Detail           string     `json:"detail,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	Deadline         *time.Time `json:"deadline,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	CanRetryRollback bool       `json:"can_retry_rollback,omitempty"` // the roll back did not finish and can be tried again
}

const (
	maxChangeList  = 10
	maxChangeValue = 253
	maxChangeFile  = 256 << 10 // the file editor's text
	maxChangeCert  = 16384     // one CA certificate in PEM form
	maxChangeKey   = 8192      // a public key line (a 4096-bit RSA key is about 750 characters)
	changeConfirm  = 120       // seconds the node waits for a confirmation before rolling back
)

var changeKinds = map[string]bool{"hostname": true, "timezone": true, "ntp": true, "dns": true, "network": true, "mount": true, "firewall": true, "ssh": true, "security": true, "sysctl": true, "wifi": true, "account": true, "hosts": true, "swap": true, "locale": true, "module": true, "certificate": true, "mac": true, "firmware": true, "cpu": true, "journald": true, "route": true, "smart": true, "watchdog": true, "file": true}

// toPB checks a request's shape (the node checks its meaning) so the audit
// trail and the agent only ever see short, plain values.
func (r SystemChangeRequest) toPB() (*pb.SystemChange, error) {
	if !changeKinds[r.Kind] {
		return nil, fmt.Errorf("%w: unknown change %q", ErrInvalidInput, r.Kind)
	}
	for _, list := range [][]string{r.NTPServers, r.DNSServers, r.DNSSearch, r.AccountGroups, r.HostsNames} {
		if len(list) > maxChangeList {
			return nil, fmt.Errorf("%w: too many values", ErrInvalidInput)
		}
	}
	// Every value is limited in length and may not hold a line break.
	for _, list := range [][]string{r.NTPServers, r.DNSServers, r.DNSSearch, {r.Hostname, r.Timezone, r.Interface, r.IPv4Method, r.IPv4Address, r.IPv4Gateway, r.StorageAction, r.Device, r.Mountpoint, r.FirewallAction, r.FirewallPort, r.FirewallProtocol, r.FirewallSource, r.FirewallBackend, r.SSHAction, r.SSHPasswordAuth, r.SSHRootLogin, r.SSHPort, r.SSHUser, r.SSHFingerprint, r.SecurityAction, r.SecurityEnabled, r.SysctlAction, r.SysctlKey, r.SysctlValue, r.SecurityJail, r.SecurityIP, r.JailSetting, r.JailValue, r.WifiAction, r.WifiSSID, r.WifiSecurity, r.WifiProfile, r.AccountAction, r.AccountName, r.AccountGroup, r.AccountShell, r.AccountComment, r.AccountSudo, r.HostsAction, r.HostsIP, r.SwapAction, r.LocaleAction, r.LocaleName, r.ModuleAction, r.ModuleName, r.CertAction, r.CertFingerprint, r.MacAction, r.MacName, r.FirmwareAction, r.FirmwareChannel, r.CPUAction, r.CPUGovernor, r.JournaldAction, r.RouteAction, r.RouteDev, r.RouteDest, r.RouteVia, r.SmartAction, r.SmartDev, r.WatchdogAction, r.FileAction, r.FilePath, r.FileBaseSHA256}, r.AccountGroups, r.HostsNames} {
		for _, v := range list {
			if len(v) > maxChangeValue || strings.ContainsAny(v, "\r\n\x00") {
				return nil, fmt.Errorf("%w: a value is too long or has a line break", ErrInvalidInput)
			}
		}
	}
	if len(r.WifiPassphrase) > 128 || strings.ContainsAny(r.WifiPassphrase, "\r\n\x00") {
		return nil, fmt.Errorf("%w: the passphrase is too long or has a line break", ErrInvalidInput)
	}
	if len(r.FileContent) > maxChangeFile || strings.ContainsRune(r.FileContent, 0) {
		return nil, fmt.Errorf("%w: the text is too long (256 KB at most) or is not text", ErrInvalidInput)
	}
	if len(r.CertPEM) > maxChangeCert || strings.ContainsRune(r.CertPEM, 0) {
		return nil, fmt.Errorf("%w: give one certificate in PEM form, up to 16 KB", ErrInvalidInput)
	}
	if len(r.SSHKey) > maxChangeKey || strings.ContainsAny(r.SSHKey, "\r\n\x00") {
		return nil, fmt.Errorf("%w: give one public key on one line", ErrInvalidInput)
	}
	return &pb.SystemChange{Kind: r.Kind, Hostname: r.Hostname, Timezone: r.Timezone, NtpServers: r.NTPServers,
		DnsServers: r.DNSServers, DnsSearch: r.DNSSearch, AllowNetboot: r.AllowNetboot,
		Interface: r.Interface, Ipv4Method: r.IPv4Method, Ipv4Address: r.IPv4Address, Ipv4Gateway: r.IPv4Gateway, AllowPath: r.AllowPath,
		StorageAction: r.StorageAction, Device: r.Device, Mountpoint: r.Mountpoint, Persist: r.Persist, ReadOnly: r.ReadOnly, AllowShared: r.AllowShared,
		FirewallAction: r.FirewallAction, FirewallPort: r.FirewallPort, FirewallProtocol: r.FirewallProtocol, FirewallSource: r.FirewallSource, FirewallBackend: r.FirewallBackend,
		SshAction: r.SSHAction, SshPasswordAuth: r.SSHPasswordAuth, SshRootLogin: r.SSHRootLogin, SshPort: r.SSHPort, SshUser: r.SSHUser, SshKey: r.SSHKey, SshFingerprint: r.SSHFingerprint, SecurityAction: r.SecurityAction, SecurityEnabled: r.SecurityEnabled,
		SysctlAction: r.SysctlAction, SysctlKey: r.SysctlKey, SysctlValue: r.SysctlValue, AckRisk: r.AckRisk, SecurityJail: r.SecurityJail, SecurityIp: r.SecurityIP, JailSetting: r.JailSetting, JailValue: r.JailValue,
		WifiAction: r.WifiAction, WifiSsid: r.WifiSSID, WifiPassphrase: r.WifiPassphrase, WifiSecurity: r.WifiSecurity, WifiHidden: r.WifiHidden, WifiProfile: r.WifiProfile,
		AccountAction: r.AccountAction, AccountName: r.AccountName, AccountGroup: r.AccountGroup, AccountShell: r.AccountShell, AccountComment: r.AccountComment, AccountGroups: r.AccountGroups, AccountSudo: r.AccountSudo, HostsAction: r.HostsAction, HostsIp: r.HostsIP, HostsNames: r.HostsNames, SwapAction: r.SwapAction, SwapMb: r.SwapMB, LocaleAction: r.LocaleAction, LocaleName: r.LocaleName, ModuleAction: r.ModuleAction, ModuleName: r.ModuleName, CertAction: r.CertAction, CertPem: r.CertPEM, CertFingerprint: r.CertFingerprint, MacAction: r.MacAction, MacName: r.MacName, FirmwareAction: r.FirmwareAction, FirmwareChannel: r.FirmwareChannel, CpuAction: r.CPUAction, CpuGovernor: r.CPUGovernor, JournaldAction: r.JournaldAction, JournaldMaxUseMb: r.JournaldMaxUseMB, JournaldMaxAgeDays: r.JournaldMaxAgeDays, RouteAction: r.RouteAction, RouteDev: r.RouteDev, RouteMtu: r.RouteMTU, RouteDest: r.RouteDest, RouteVia: r.RouteVia, RouteMetric: r.RouteMetric, SmartAction: r.SmartAction, SmartDev: r.SmartDev, WatchdogAction: r.WatchdogAction, WatchdogSeconds: r.WatchdogSeconds, FileAction: r.FileAction, FilePath: r.FilePath, FileContent: r.FileContent, FileBaseSha256: r.FileBaseSHA256}, nil
}

// target is a short description for the audit trail.
func (r SystemChangeRequest) target() string {
	switch r.Kind {
	case "hostname":
		return r.Hostname
	case "timezone":
		return r.Timezone
	case "ntp":
		return strings.Join(r.NTPServers, " ")
	case "mount":
		if r.StorageAction == "unmount" {
			return "unmount " + r.Mountpoint
		}
		return "mount " + r.Device + " at " + r.Mountpoint
	case "firewall":
		t := r.FirewallAction
		if r.FirewallPort != "" {
			t += " " + r.FirewallPort + "/" + r.FirewallProtocol
		}
		if r.FirewallSource != "" {
			t += " from " + r.FirewallSource
		}
		return t
	case "mac":
		return r.MacAction + " " + r.MacName
	case "firmware":
		switch r.FirmwareAction {
		case "stage":
			return "stage a bootloader update, flashed at the next boot"
		case "cancel":
			return "cancel the staged bootloader update"
		}
		return "set the bootloader release channel to " + r.FirmwareChannel
	case "cpu":
		return "set the CPU frequency governor to " + r.CPUGovernor
	case "file":
		return "save " + r.FilePath
	case "watchdog":
		if r.WatchdogAction == "remove" {
			return "remove the hardware watchdog"
		}
		return fmt.Sprintf("restart the node after %d seconds without an answer from the system", r.WatchdogSeconds)
	case "smart":
		return strings.ReplaceAll(r.SmartAction, "_", " ") + " self-test on " + r.SmartDev
	case "route":
		return strings.ReplaceAll(r.RouteAction, "_", " ") + " on " + r.RouteDev
	case "journald":
		return strings.ReplaceAll(r.JournaldAction, "_", " ") + " for the system journal"
	case "module":
		return r.ModuleAction + " the kernel module " + r.ModuleName
	case "certificate":
		return r.CertAction + " a trusted certificate authority" + certSummaryPrint(r)
	case "locale":
		if r.LocaleAction == "set_keymap" {
			return "set the console keyboard layout to " + r.LocaleName
		}
		return "set the system language to " + r.LocaleName
	case "swap":
		if r.SwapAction == "create_file" {
			return fmt.Sprintf("make a %d MB swap file", r.SwapMB)
		}
		return "take away the swap file"
	case "hosts":
		return r.HostsAction + " " + r.HostsIP + " " + strings.Join(r.HostsNames, " ")
	case "account":
		t := r.AccountAction + " " + r.AccountName
		if r.AccountGroup != "" {
			t += " " + r.AccountGroup
		}
		return t
	case "sysctl":
		if r.SysctlAction == "remove" {
			return "stop setting " + r.SysctlKey
		}
		return "set " + r.SysctlKey + " to " + r.SysctlValue
	case "wifi":
		if r.WifiAction == "use_saved" {
			return "switch " + r.Interface + " to a saved network"
		}
		return "join " + r.WifiSSID + " on " + r.Interface
	case "security":
		switch r.SecurityAction {
		case "fail2ban_ban":
			return "ban " + r.SecurityIP + " in " + r.SecurityJail
		case "fail2ban_unban":
			return "let " + r.SecurityIP + " back in to " + r.SecurityJail
		case "fail2ban_set":
			return "set " + r.JailSetting + " in " + r.SecurityJail + " to " + r.JailValue
		case "fail2ban_reset":
			return "stop setting " + r.JailSetting + " in " + r.SecurityJail + " from here"
		}
		if r.SecurityEnabled == "yes" {
			return "turn on automatic security updates"
		}
		return "turn off automatic security updates"
	case "ssh":
		switch r.SSHAction {
		case "add_key":
			if fp := publicKeyFingerprint(r.SSHKey); fp != "" {
				return "add key " + fp + " for " + r.SSHUser
			}
			return "add a key for " + r.SSHUser
		case "remove_key":
			return "remove key " + r.SSHFingerprint + " from " + r.SSHUser
		}
		if r.SSHAction == "close_old_ports" {
			return "close the old SSH port, keep " + r.SSHPort
		}
		var parts []string
		if r.SSHPasswordAuth != "" {
			parts = append(parts, "password login "+r.SSHPasswordAuth)
		}
		if r.SSHRootLogin != "" {
			parts = append(parts, "root login "+r.SSHRootLogin)
		}
		if r.SSHPort != "" {
			parts = append(parts, "port "+r.SSHPort+" (opened in the firewall for everyone, the old port stays open)")
		}
		return strings.Join(parts, ", ")
	case "network":
		t := r.Interface + " " + r.IPv4Method
		if r.IPv4Address != "" {
			t += " " + r.IPv4Address
		}
		return t
	}
	return strings.Join(r.DNSServers, " ")
}

func changeView(st *pb.SystemChangeStatus) *SystemChangeView {
	v := &SystemChangeView{ChangeID: st.ChangeId, Kind: st.Kind, Summary: st.Summary, State: st.State, Detail: st.Detail, StartedAt: st.StartedAt.AsTime(), CanRetryRollback: st.CanRetryRollback}
	if st.Deadline != nil {
		t := st.Deadline.AsTime()
		v.Deadline = &t
	}
	if st.FinishedAt != nil {
		t := st.FinishedAt.AsTime()
		v.FinishedAt = &t
	}
	return v
}

// PlanSystemChange shows what a change would do on a node, without doing it.
func (s *NodeSystemService) PlanSystemChange(ctx context.Context, nodeID uint, req SystemChangeRequest) (*SystemChangePlanView, error) {
	ch, err := req.toPB()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	p, err := s.agent.PlanSystemChange(ctx, node, ch)
	if err != nil {
		return nil, systemAgentError(err)
	}
	v := &SystemChangePlanView{Summary: p.Summary, Before: p.Before, After: p.After, Steps: p.Steps, Warnings: p.Warnings, Refused: p.Refused, InFstab: p.InFstab, SharedKind: p.SharedKind, NeedsAck: p.NeedsAck, KeptOpen: p.KeptOpen}
	if v.KeptOpen == nil {
		v.KeptOpen = []string{}
	}
	if v.Steps == nil {
		v.Steps = []string{}
	}
	if v.Warnings == nil {
		v.Warnings = []string{}
	}
	return v, nil
}

// ApplySystemChange applies a change and confirms it once the node has been
// read again with the new settings in effect. If that cannot be done the node
// rolls the change back by itself at its deadline. Every attempt is audited,
// record first.
func (s *NodeSystemService) ApplySystemChange(ctx context.Context, nodeID uint, req SystemChangeRequest, actor string) (*SystemChangeView, error) {
	ch, err := req.toPB()
	if err != nil {
		return nil, err
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "system", Action: req.Kind, Target: req.target(), Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	settle := func(result, detail string) {
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	st, err := s.agent.ApplySystemChange(ctx, node, ch, changeConfirm)
	if err != nil {
		if timedOut(err) {
			settle(models.NodeActionUnknown, "no answer in time; the change may have been applied and will roll back by itself unless it is confirmed")
		} else {
			settle(models.NodeActionFailed, systemAgentError(err).Error())
		}
		return nil, systemAgentError(err)
	}
	// The node answers over the same connection: read it again with the new settings, then keep the change.
	if err := s.verifyChange(ctx, node, req); err != nil {
		settle(models.NodeActionFailed, "applied but not confirmed, so it will be rolled back: "+err.Error())
		return changeView(st), fmt.Errorf("%w: the change was applied but could not be checked afterwards (%v), so the node will roll it back at %s",
			ErrConflict, err, st.Deadline.AsTime().UTC().Format("15:04:05 UTC"))
	}
	confirm := s.agent.ConfirmSystemChange
	if req.Kind == "firewall" || req.Kind == "ssh" {
		// The connection that applied it may be one the new rules let through; confirm from a new one.
		confirm = s.agent.ConfirmSystemChangeFresh
	}
	done, err := confirm(ctx, node, st.ChangeId)
	if err != nil {
		settle(models.NodeActionUnknown, "applied and checked, but confirming it failed; the node may roll it back: "+err.Error())
		return changeView(st), systemAgentError(err)
	}
	settle(models.NodeActionOK, "change "+done.ChangeId)
	return changeView(done), nil
}

// verifyChange reads the node's inventory and checks what can be checked.
func (s *NodeSystemService) verifyChange(ctx context.Context, node *models.Node, req SystemChangeRequest) error {
	inv, err := s.agent.SystemInventory(ctx, node)
	if err != nil {
		return fmt.Errorf("the node did not answer: %w", err)
	}
	switch req.Kind {
	case "hostname":
		if !strings.EqualFold(inv.Hostname, strings.TrimSpace(req.Hostname)) {
			return fmt.Errorf("the node still reports the name %q", inv.Hostname)
		}
	case "timezone":
		if inv.GetTime().GetTimezone() != strings.TrimSpace(req.Timezone) {
			return fmt.Errorf("the node reports the time zone %q", inv.GetTime().GetTimezone())
		}
	case "ntp":
		if inv.GetTime().GetService() == "systemd-timesyncd" && strings.Join(inv.GetTime().GetServers(), " ") != strings.Join(trimAll(req.NTPServers), " ") {
			return fmt.Errorf("the node reports other time servers")
		}
	case "mount":
		var at *pb.MountInfo
		for _, m := range inv.GetMounts() {
			if m.GetTarget() == strings.TrimSpace(req.Mountpoint) {
				at = m
			}
		}
		if req.StorageAction == "unmount" && at != nil {
			return fmt.Errorf("the node still has %s mounted", req.Mountpoint)
		}
		if req.StorageAction == "mount" && (at == nil || at.GetSource() != strings.TrimSpace(req.Device)) {
			return fmt.Errorf("the node does not list %s mounted at %s", req.Device, req.Mountpoint)
		}
	case "firewall":
		fw, err := s.agent.Firewall(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's firewall could not be read: %w", err)
		}
		switch req.FirewallAction {
		case "enable":
			if !fw.GetActive() {
				return fmt.Errorf("the firewall is not on")
			}
		case "disable":
			if fw.GetActive() {
				return fmt.Errorf("the firewall is still on")
			}
		}
	case "ssh":
		return s.verifySSH(ctx, node, req)
	case "security":
		return s.verifySecurity(ctx, node, req)
	case "sysctl":
		return s.verifySysctl(ctx, node, req)
	case "hosts":
		return s.verifyHosts(ctx, node, req)
	case "module":
		r, err := s.agent.Modules(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's kernel modules could not be read: %w", err)
		}
		on := false
		for _, m := range r.GetLoaded() {
			if strings.EqualFold(strings.ReplaceAll(m.GetName(), "-", "_"), strings.ReplaceAll(req.ModuleName, "-", "_")) {
				on = true
			}
		}
		if req.ModuleAction == "load" && !on {
			return fmt.Errorf("the node does not list %s as loaded", req.ModuleName)
		}
		if req.ModuleAction == "unload" && on {
			return fmt.Errorf("%s is still loaded", req.ModuleName)
		}
		return nil
	case "cpu":
		r, err := s.agent.Sensors(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's CPU state could not be read: %w", err)
		}
		if got := r.GetCpu().GetGovernor(); got != req.CPUGovernor {
			return fmt.Errorf("the node reports the governor %q, not %q", got, req.CPUGovernor)
		}
		return nil
	case "firmware":
		r, err := s.agent.Firmware(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's firmware state could not be read: %w", err)
		}
		switch req.FirmwareAction {
		case "stage", "cancel":
			if got := r.GetPi().GetStaged(); got != (req.FirmwareAction == "stage") {
				return fmt.Errorf("the node reports a staged bootloader update as %t after %s", got, req.FirmwareAction)
			}
			return nil
		}
		if got := r.GetPi().GetRelease(); got != req.FirmwareChannel {
			return fmt.Errorf("the node reports the release channel %q, not %q", got, req.FirmwareChannel)
		}
		return nil
	case "mac":
		r, err := s.agent.AccessControl(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's SELinux and AppArmor state could not be read: %w", err)
		}
		if strings.HasPrefix(req.MacAction, "se_") {
			se := r.GetSelinux()
			switch req.MacAction {
			case "se_enforce", "se_permissive":
				want := map[string]string{"se_enforce": "enforcing", "se_permissive": "permissive"}[req.MacAction]
				if se.GetMode() != want {
					return fmt.Errorf("the node reports SELinux as %s, not %s", se.GetMode(), want)
				}
				return nil
			}
			wantOn := req.MacAction == "se_bool_on"
			for _, b := range se.GetBooleans() {
				if b.GetName() == req.MacName {
					if b.GetOn() != wantOn {
						return fmt.Errorf("the node lists %s as %t", req.MacName, b.GetOn())
					}
					return nil
				}
			}
			return fmt.Errorf("the node does not list the boolean %s", req.MacName)
		}
		want := map[string]string{"aa_complain": "complain", "aa_enforce": "enforce"}[req.MacAction]
		for _, pr := range r.GetApparmor().GetProfiles() {
			if pr.GetName() == req.MacName {
				if pr.GetMode() != want {
					return fmt.Errorf("the node lists %s in %s mode", req.MacName, pr.GetMode())
				}
				return nil
			}
		}
		return fmt.Errorf("the node does not list the profile %s", req.MacName)
	case "certificate":
		r, err := s.agent.Certificates(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's trusted certificates could not be read: %w", err)
		}
		if fp := certRequestPrint(req); fp != "" {
			has := false
			for _, a := range r.GetAnchors() {
				if a.GetFingerprint() == fp {
					has = true
				}
			}
			if req.CertAction == "add" && !has {
				return fmt.Errorf("the node does not list the certificate %s", fp)
			}
			if req.CertAction == "remove" && has {
				return fmt.Errorf("the node still lists the certificate %s", fp)
			}
		}
		return nil
	case "locale":
		r, err := s.agent.Locale(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's language and keyboard could not be read: %w", err)
		}
		if req.LocaleAction == "set_keymap" && r.GetKeymap() != req.LocaleName {
			return fmt.Errorf("the node reports the keyboard layout %q", r.GetKeymap())
		}
		if req.LocaleAction == "set_locale" && !strings.EqualFold(strings.ReplaceAll(r.GetLang(), "utf8", "utf-8"), strings.ReplaceAll(strings.ToLower(req.LocaleName), "utf8", "utf-8")) {
			return fmt.Errorf("the node reports the language %q", r.GetLang())
		}
		return nil
	case "swap":
		r, err := s.agent.Swap(ctx, node)
		if err != nil {
			return fmt.Errorf("the node's swap could not be read: %w", err)
		}
		on := false
		for _, d := range r.GetDevices() {
			if d.GetOurs() {
				on = true
			}
		}
		if req.SwapAction == "remove_file" && on {
			return fmt.Errorf("the swap file is still in use")
		}
		if req.SwapAction == "create_file" && !on {
			return fmt.Errorf("the node does not list the swap file as in use")
		}
	case "dns":
		// systemd-resolved lists its local stub here, so only a plain resolv.conf can be compared.
		if inv.GetDns().GetResolver() == "static" {
			have := map[string]bool{}
			for _, d := range inv.GetDns().GetServers() {
				have[d] = true
			}
			for _, d := range trimAll(req.DNSServers) {
				if !have[d] {
					return fmt.Errorf("the node does not list the DNS server %s", d)
				}
			}
		}
	}
	return nil
}

func trimAll(in []string) []string {
	var out []string
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// LatestSystemChange reports the most recent change on a node. It returns nil, with no error, for a node on which
// nothing has been changed yet: that is an ordinary state, not a missing thing.
func (s *NodeSystemService) LatestSystemChange(ctx context.Context, nodeID uint) (*SystemChangeView, error) {
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	st, err := s.agent.SystemChange(ctx, node, "")
	if err != nil {
		if gs, ok := status.FromError(err); ok && gs.Code() == codes.NotFound {
			return nil, nil
		}
		return nil, systemAgentError(err)
	}
	return changeView(st), nil
}

var changeIDPattern = regexp.MustCompile(`^[0-9]{1,12}-[0-9a-f]{12}$`)

// RetryRollback asks the node to run the roll back of a change again, after the
// cause of the first failure (a service that was down, a link that was cut) has
// been put right. The attempt is audited.
func (s *NodeSystemService) RetryRollback(ctx context.Context, nodeID uint, changeID, actor string) (*SystemChangeView, error) {
	if !changeIDPattern.MatchString(changeID) {
		return nil, fmt.Errorf("%w: that is not a change id", ErrInvalidInput)
	}
	node, err := s.loadNode(nodeID)
	if err != nil {
		return nil, err
	}
	rec := &models.NodeAction{Actor: actor, NodeID: node.ID, NodeName: node.Name, Area: "system", Action: "retry_rollback", Target: changeID, Result: models.NodeActionStarted}
	if err := s.db.DB().Create(rec).Error; err != nil {
		return nil, fmt.Errorf("record the action: %w", err)
	}
	settle := func(result, detail string) {
		_ = s.db.DB().Model(rec).Updates(map[string]any{"result": result, "detail": detail}).Error
	}
	st, err := s.agent.RetrySystemChangeRollback(ctx, node, changeID)
	if err != nil {
		if timedOut(err) {
			settle(models.NodeActionUnknown, "no answer in time; the roll back may be running")
		} else {
			settle(models.NodeActionFailed, systemAgentError(err).Error())
		}
		return nil, systemAgentError(err)
	}
	settle(models.NodeActionOK, "rolling back again")
	return changeView(st), nil
}

// SSHBannerCheck opens a new connection to the node's SSH port and reads sshd's greeting. It is a variable so
// tests can stand in for the network.
var SSHBannerCheck = func(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: 4 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "SSH-" {
		return fmt.Errorf("%s did not greet like an SSH server", addr)
	}
	return nil
}

// verifySSH reads the node's SSH view again and then logs in as far as it can without a password: it connects
// to the SSH port from here, a new connection, and reads sshd's greeting. Only then is the change confirmed, so
// a node that cannot be reached on the port it now uses rolls back by itself.
func (s *NodeSystemService) verifySSH(ctx context.Context, node *models.Node, req SystemChangeRequest) error {
	r, err := s.agent.SSH(ctx, node)
	if err != nil {
		return fmt.Errorf("the node's SSH setup could not be read: %w", err)
	}
	if !r.GetSettingsKnown() {
		return fmt.Errorf("the node would not say what sshd does now")
	}
	want := map[string]string{"passwordauthentication": req.SSHPasswordAuth, "permitrootlogin": req.SSHRootLogin}
	for _, set := range r.GetSettings() {
		if w := want[set.GetName()]; w != "" {
			got := set.GetValue()
			if got == "without-password" {
				got = "prohibit-password"
			}
			if got != w {
				return fmt.Errorf("sshd reports %s %s", set.GetName(), got)
			}
		}
	}
	var port int
	if req.SSHPort != "" {
		p, err := strconv.ParseUint(req.SSHPort, 10, 16)
		if err != nil || p == 0 {
			return fmt.Errorf("bad port")
		}
		port = int(p)
	} else if ports := r.GetPorts(); len(ports) > 0 {
		port = int(ports[0])
	}
	if port == 0 {
		return fmt.Errorf("the node did not say which port sshd listens on")
	}
	if node.IPAddress == "" {
		return fmt.Errorf("node has no IP address")
	}
	// A new connection to the port the node now uses; any one of its ports answering is not enough when a new one was asked for.
	return SSHBannerCheck(ctx, net.JoinHostPort(node.IPAddress, strconv.Itoa(port)))
}

// publicKeyFingerprint is the SHA256 fingerprint of a pasted public key, or "" when the text is not exactly one
// public key (a private key or anything else is never repeated). A fingerprint is public, so the audit may hold it.
func publicKeyFingerprint(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return ""
	}
	pub, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(strings.TrimSpace(string(rest))) > 0 {
		return ""
	}
	return ssh.FingerprintSHA256(pub)
}

// verifySecurity reads the node's security view again and checks that automatic security updates are as asked.
func (s *NodeSystemService) verifySecurity(ctx context.Context, node *models.Node, req SystemChangeRequest) error {
	r, err := s.agent.Security(ctx, node)
	if err != nil {
		return fmt.Errorf("the node's security settings could not be read: %w", err)
	}
	if req.SecurityAction == "fail2ban_ban" || req.SecurityAction == "fail2ban_unban" {
		for _, j := range r.GetFail2Ban().GetJails() {
			if j.GetName() == req.SecurityJail {
				want := strings.TrimSpace(req.SecurityIP)
				if a, err := netip.ParseAddr(want); err == nil {
					want = a.Unmap().String() // the node lists addresses the way Go writes them
				}
				banned := false
				for _, ip := range j.GetBannedIps() {
					banned = banned || ip == want
				}
				if banned != (req.SecurityAction == "fail2ban_ban") && !(j.GetBannedTruncated() && !banned) {
					// A jail with more than 100 bans lists only the first 100, so an address missing from the list
					// is not proof that it is not banned; the node has already checked it against its full list.
					return fmt.Errorf("the node reports %s %s in %s", req.SecurityIP, map[bool]string{true: "banned", false: "not banned"}[banned], req.SecurityJail)
				}
				return nil
			}
		}
		return fmt.Errorf("the node does not list the jail %s", req.SecurityJail)
	}
	if req.SecurityAction == "fail2ban_set" || req.SecurityAction == "fail2ban_reset" {
		return verifyJailSetting(r, req)
	}
	au := r.GetAutoUpdates()
	if !au.GetKnown() {
		return fmt.Errorf("the node could not say whether automatic updates are on")
	}
	if au.GetEnabled() != (req.SecurityEnabled == "yes") {
		return fmt.Errorf("the node reports automatic updates %s", map[bool]string{true: "on", false: "off"}[au.GetEnabled()])
	}
	return nil
}

// verifyJailSetting checks the jail's number as the node reports it. A reset has no number to compare: the node
// has already checked that its own line is gone, and what the jail falls back to is up to fail2ban's other files.
func verifyJailSetting(r *pb.GetSecurityResponse, req SystemChangeRequest) error {
	for _, j := range r.GetFail2Ban().GetJails() {
		if j.GetName() != req.SecurityJail {
			continue
		}
		if !j.GetSettingsKnown() {
			return fmt.Errorf("the node could not say what %s has now", req.SecurityJail)
		}
		if req.SecurityAction == "fail2ban_reset" {
			return nil
		}
		want, err := strconv.ParseInt(strings.TrimSpace(req.JailValue), 10, 64)
		if err != nil {
			return fmt.Errorf("the value %q is not a number", req.JailValue)
		}
		var got int64
		switch req.JailSetting {
		case "bantime":
			got = j.GetBanSeconds()
		case "findtime":
			got = j.GetFindSeconds()
		default:
			got = int64(j.GetMaxRetry())
		}
		if got != want {
			return fmt.Errorf("the node reports %s in %s as %d, not %d", req.JailSetting, req.SecurityJail, got, want)
		}
		return nil
	}
	return fmt.Errorf("the node does not list the jail %s", req.SecurityJail)
}

// verifySysctl reads the kernel settings again and checks that the one that was changed is as asked.
func (s *NodeSystemService) verifySysctl(ctx context.Context, node *models.Node, req SystemChangeRequest) error {
	// The node reads "08", "+5" and " 5" as the number they are and reports it as 8 or 5, so compare numbers.
	if n, err := strconv.ParseInt(strings.TrimSpace(req.SysctlValue), 10, 64); err == nil {
		req.SysctlValue = strconv.FormatInt(n, 10)
	}
	r, err := s.agent.Sysctl(ctx, node)
	if err != nil {
		return fmt.Errorf("the node's kernel settings could not be read: %w", err)
	}
	for _, k := range r.GetKeys() {
		if k.GetKey() != req.SysctlKey {
			continue
		}
		if req.SysctlAction == "remove" {
			if k.GetSaved() != "" {
				return fmt.Errorf("%s is still set by Pi Controller", k.GetKey())
			}
			return nil
		}
		if k.GetLive() != req.SysctlValue {
			return fmt.Errorf("the node reports %s = %s, not %s", k.GetKey(), k.GetLive(), req.SysctlValue)
		}
		if k.GetSaved() != req.SysctlValue {
			return fmt.Errorf("the node's file does not hold %s = %s", k.GetKey(), req.SysctlValue)
		}
		return nil
	}
	return fmt.Errorf("the node does not list %s", req.SysctlKey)
}

// verifyHosts reads the hosts file again and checks that the line is there, or gone.
func (s *NodeSystemService) verifyHosts(ctx context.Context, node *models.Node, req SystemChangeRequest) error {
	r, err := s.agent.Hosts(ctx, node)
	if err != nil {
		return fmt.Errorf("the node's hosts file could not be read: %w", err)
	}
	want := map[string]bool{}
	for _, n := range req.HostsNames {
		want[strings.ToLower(strings.TrimSpace(n))] = true
	}
	for _, e := range r.GetEntries() {
		if !e.GetOurs() || len(e.GetNames()) != len(want) {
			continue
		}
		same := true
		for _, n := range e.GetNames() {
			if !want[strings.ToLower(n)] {
				same = false
			}
		}
		if same && net.ParseIP(e.GetIp()) != nil && net.ParseIP(e.GetIp()).Equal(net.ParseIP(strings.TrimSpace(req.HostsIP))) {
			if req.HostsAction == "remove" {
				return fmt.Errorf("the node still has that line in its hosts file")
			}
			return nil
		}
	}
	if req.HostsAction == "remove" {
		return nil
	}
	return fmt.Errorf("the node's hosts file does not hold the new line")
}
