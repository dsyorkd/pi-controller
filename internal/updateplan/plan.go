// Package updateplan turns what each node reports into an ordered, read-only
// plan for a rolling update of a fleet or cluster. It does no I/O: the rollout
// engine feeds it node facts and follows the plan it returns.
package updateplan

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Role is a node's part in its K3s cluster.
type Role string

// Roles a node can have.
const (
	RoleNone   Role = ""
	RoleWorker Role = "worker"
	RoleServer Role = "server"
)

// Scope says which package updates a rollout applies.
type Scope string

// Update scopes.
const (
	ScopeSecurity Scope = "security"
	ScopeAll      Scope = "all"
)

// MaxNamedPackages is how many packages one security-only step can name: the node's agent takes them in one job,
// so that one dry run and one transaction cover all of them.
const MaxNamedPackages = 200

// Node is what one node reports before a rollout.
type Node struct {
	Name            string `json:"name"`
	Arch            string `json:"arch"`
	Cluster         string `json:"cluster"` // empty when the node is in no cluster
	Role            Role   `json:"role"`
	Ready           bool   `json:"ready"`        // kubelet Ready (cluster nodes) or agent reachable
	EtcdHealthy     bool   `json:"etcd_healthy"` // embedded etcd member healthy (servers only)
	PkgManager      string `json:"pkg_manager"`
	SecurityUpdates int    `json:"security_updates"`
	OtherUpdates    int    `json:"other_updates"`
	// UnknownUpdates are updates the node cannot class as security or other. They are never
	// counted as "other": a security-only plan leaves them out and says so.
	UnknownUpdates int `json:"unknown_updates"`
	// SecurityPackages are the packages a security-only step upgrades, and nothing else.
	SecurityPackages []string `json:"security_packages"`
	// PulledIn are installed packages, among SecurityPackages, that are there only because upgrading the security
	// ones needs them too (their dependencies). They are upgraded and saved in the restore point with the rest.
	PulledIn []string `json:"pulled_in"`
	// PulledInInstalls are packages the security upgrade would install new. A restore point cannot take a new
	// package away again, so a security-only step is refused for a node that would get any.
	PulledInInstalls []string `json:"pulled_in_installs"`
	// SecurityKernel and SecurityDataMigrating are KernelUpdate and DataMigrating for the
	// security updates alone.
	SecurityKernel         bool     `json:"security_kernel_update"`
	SecurityKernelPackages []string `json:"security_kernel_packages"`
	SecurityDataMigrating  []string `json:"security_data_migrating"`
	RebootRequired         bool     `json:"reboot_required"`
	// RestartUnknown: the node cannot tell whether it must restart. It is not restarted.
	RestartUnknown bool     `json:"restart_unknown"`
	K3sVersion     string   `json:"k3s_version"` // e.g. v1.34.1+k3s1, empty when not installed
	Netboot        bool     `json:"netboot"`
	ServesAPI      bool     `json:"serves_api"`       // the node serving this UI/API
	KernelUpdate   bool     `json:"kernel_update"`    // a kernel or firmware package is among the updates
	DataMigrating  []string `json:"data_migrating"`   // packages whose upgrade migrates data (databases...)
	RestorePointOK bool     `json:"restore_point_ok"` // old versions can be saved or fetched, disk space is enough
	// ClusterInit: this server started its cluster (--cluster-init). JoinKnown: its agent could tell how it joined.
	// After a minor K3s upgrade the whole cluster is rolled back by restoring one server's snapshot while the others
	// set their datastore aside and rejoin; a server that started the cluster cannot rejoin, so it has to be the one
	// that restores, which is the one updated first.
	ClusterInit bool `json:"cluster_init"`
	JoinKnown   bool `json:"join_known"`
}

// Options are the rollout settings. Every field is a setting; the defaults come
// from DefaultOptions.
type Options struct {
	Scope               Scope           `json:"scope"`
	TargetK3s           string          `json:"target_k3s"`         // wanted K3s version, empty = leave K3s alone
	AllowMinorK3s       bool            `json:"allow_minor_k3s"`    // minor bumps need an explicit yes
	MaxUnavailable      int             `json:"max_unavailable"`    // workers taken down at once
	AutoReboot          bool            `json:"auto_reboot"`        // reboot by itself when an update needs it
	AllowLowQuorum      bool            `json:"allow_low_quorum"`   // a cluster with fewer than 3 servers may lose its API or quorum while a server updates
	ConfirmedAPIHost    bool            `json:"confirmed_api_host"` // the person agreed to updating the UI node
	ConfirmedNetboot    map[string]bool `json:"confirmed_netboot"`
	ConfirmedMigrations map[string]bool `json:"confirmed_migrations"`
	AcceptNoRollback    map[string]bool `json:"accept_no_rollback"` // node name -> proceed without a restore point
	AutoRollbackFailing bool            `json:"auto_rollback_failing"`
	SoakSeconds         int             `json:"soak_seconds"`
}

// DefaultOptions returns the recommended defaults.
func DefaultOptions() Options {
	return Options{Scope: ScopeSecurity, MaxUnavailable: 1, AutoReboot: true, SoakSeconds: 120}
}

// Step is one node's work in a plan.
type Step struct {
	Node     string `json:"node"`
	Packages bool   `json:"packages"` // upgrade packages
	K3s      bool   `json:"k3s"`      // upgrade K3s
	Reboot   bool   `json:"reboot"`
	// PackageNames limits the package upgrade to these packages (a security-only step).
	// Empty means everything that is upgradable.
	PackageNames []string `json:"package_names,omitempty"`
	SkipKernel   bool     `json:"skip_kernel"` // upgrade userland only: kernel and firmware packages are left alone
	// Irreversible: part of this step cannot be undone from a restore point (K3s minor
	// upgrade, data-migrating packages). Never rolled back automatically.
	Irreversible bool `json:"irreversible"`
	// NoRestorePoint: the person accepted updating this node with no way back.
	NoRestorePoint bool     `json:"no_restore_point"`
	NeedsAsk       []string `json:"needs_ask"`   // confirmations still missing (the node is held until given)
	NoRollback     []string `json:"no_rollback"` // what cannot be undone for this node
	Reason         string   `json:"reason"`
}

// Batch is a set of nodes updated at the same time. Servers are always alone.
type Batch struct {
	Cluster string `json:"cluster"`
	Steps   []Step `json:"steps"`
}

// Refusal is a node (or cluster) the plan will not touch, and why.
type Refusal struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
}

// Plan is the read-only result.
type Plan struct {
	Batches  []Batch   `json:"batches"`
	Refusals []Refusal `json:"refusals"`
	Warnings []string  `json:"warnings"`
}

// Build orders the nodes. It never changes its inputs.
func Build(nodes []Node, o Options) Plan {
	if o.MaxUnavailable < 1 {
		o.MaxUnavailable = 1
	}
	var p Plan
	byCluster := map[string][]Node{}
	var names []string
	seen := map[string]bool{}
	apiHost := ""
	for _, n := range nodes {
		if seen[n.Name] {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s is listed more than once (several clusters); it is planned once, at its first place", n.Name))
			continue
		}
		seen[n.Name] = true
		if n.ServesAPI {
			apiHost = n.Name
		}
		if _, ok := byCluster[n.Cluster]; !ok {
			names = append(names, n.Cluster)
		}
		byCluster[n.Cluster] = append(byCluster[n.Cluster], n)
	}
	sort.Strings(names)
	keep := map[string]bool{}
	for _, c := range names {
		for _, k := range planCluster(&p, c, byCluster[c], o) {
			keep[k] = true
		}
	}
	if !keep[apiHost] {
		moveToEnd(&p, apiHost)
	}
	p.Warnings = append(p.Warnings, unclassifiedWarnings(nodes, o)...)
	p.Warnings = append(p.Warnings, pulledInWarnings(nodes, o)...)
	return p
}

// moveToEnd makes the node that serves this UI and API the last step of the whole
// plan: the rollout is driven from it, and it goes down when it is updated.
func moveToEnd(p *Plan, name string) {
	if name == "" {
		return
	}
	var last *Step
	for i := range p.Batches {
		var keep []Step
		for _, st := range p.Batches[i].Steps {
			if st.Node == name {
				st := st
				last = &st
				continue
			}
			keep = append(keep, st)
		}
		p.Batches[i].Steps = keep
	}
	if last == nil {
		return
	}
	var batches []Batch
	cluster := ""
	for _, b := range p.Batches {
		if len(b.Steps) > 0 {
			batches = append(batches, b)
		}
	}
	for _, b := range p.Batches {
		if len(b.Steps) == 0 && cluster == "" {
			cluster = b.Cluster
		}
	}
	p.Batches = append(batches, Batch{Cluster: cluster, Steps: []Step{*last}})
}

// planCluster plans one cluster. It returns the nodes that must stay where they
// are in the plan instead of moving to the very end.
func planCluster(p *Plan, cluster string, ns []Node, o Options) (stay []string) {
	var workers, servers, loose []Node
	for _, n := range ns {
		switch {
		case cluster == "" || n.Role == RoleNone:
			loose = append(loose, n)
		case n.Role == RoleServer:
			servers = append(servers, n)
		default:
			workers = append(workers, n)
		}
	}
	byName := func(s []Node) {
		sort.SliceStable(s, func(i, j int) bool {
			if s[i].ServesAPI != s[j].ServesAPI {
				return !s[i].ServesAPI // the API host goes last
			}
			return s[i].Name < s[j].Name
		})
	}
	byName(workers)
	byName(servers)
	byName(loose)
	initFirst := "" // the server that started the cluster, when this plan updates it ahead of the others
	if cluster != "" && len(servers) > 1 && minorOnServers(servers, o) {
		servers = initServerFirst(p, cluster, servers)
		if servers[0].ClusterInit {
			initFirst = servers[0].Name
		}
	}

	if cluster != "" && len(servers) > 0 {
		for _, w := range append(append([]Node{}, workers...), servers...) {
			if !w.Ready {
				p.Refusals = append(p.Refusals, Refusal{w.Name, "node is not Ready; fix it before a rollout starts"})
			}
		}
		for _, s := range servers {
			if len(servers) > 1 && !s.EtcdHealthy {
				p.Refusals = append(p.Refusals, Refusal{s.Name, "etcd member is not healthy; updating another server could lose quorum"})
			}
		}
		if hasRefusal(p, cluster, servers, workers) {
			p.Warnings = append(p.Warnings, fmt.Sprintf("cluster %q: nothing is planned until the refusals above are fixed", cluster))
			return nil
		}
	}

	addLoose := func() { addBatches(p, cluster, loose, o, o.MaxUnavailable) }
	addServers := func() []Step {
		if len(servers) > 0 && len(servers) < 3 && !o.AllowLowQuorum && anyWork(servers, o) {
			why := "only server of its cluster: the cluster API will be down while it updates. Confirm to continue"
			if len(servers) == 2 {
				why = "a two-server cluster needs both etcd members: updating either one loses quorum. Confirm to continue"
			}
			for _, s := range servers {
				if hasWork(s, o) {
					p.Refusals = append(p.Refusals, Refusal{s.Name, why})
				}
			}
			return nil
		}
		return addBatches(p, cluster, servers, o, 1) // strictly one at a time
	}
	addWorkers := func(o Options) { addBatches(p, cluster, workers, o, o.MaxUnavailable) }
	addLoose()
	if !anyK3s(servers, workers, o) {
		addWorkers(o)
		addServers()
		checkK3sSkew(p, servers, workers, o)
		return nil
	}
	// K3s: servers first, an agent must never be newer than the servers.
	planned := map[string]bool{}
	for _, st := range addServers() {
		planned[st.Node] = st.K3s
	}
	wo := o
	for _, sv := range servers {
		if wantK3s(sv, o) && !planned[sv.Name] {
			wo.TargetK3s = ""
			p.Warnings = append(p.Warnings, fmt.Sprintf("cluster %q: the K3s update of server %s is not planned, so workers get package updates only (an agent must not be newer than the servers)", cluster, sv.Name))
			break
		}
	}
	addWorkers(wo)
	for _, sv := range servers {
		switch {
		case sv.ServesAPI && len(workers) > 0:
			// it stays ahead of the workers; the plan cannot end with it
			stay = append(stay, sv.Name)
			why := ""
			if sv.Name == initFirst {
				why = " and the other servers (it started the cluster)"
			}
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s serves this UI and is a server in a K3s update: it is updated before the workers%s, so the rollout must be handed to another node first", sv.Name, why))
		case sv.ServesAPI && sv.Name == initFirst:
			// it must be the first server so the cluster can be rolled back whole, also with no workers to be ahead of
			stay = append(stay, sv.Name)
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s serves this UI and started the cluster, so it is updated first in this minor K3s upgrade, ahead of the other servers: the rollout must be handed to another node first", sv.Name))
		}
	}
	checkK3sSkew(p, servers, workers, o)
	return stay
}

func hasRefusal(p *Plan, cluster string, groups ...[]Node) bool {
	in := map[string]bool{}
	for _, g := range groups {
		for _, n := range g {
			in[n.Name] = true
		}
	}
	for _, r := range p.Refusals {
		if in[r.Node] {
			return true
		}
	}
	return false
}

func anyWork(ns []Node, o Options) bool {
	for _, n := range ns {
		if hasWork(n, o) {
			return true
		}
	}
	return false
}

func anyK3s(a, b []Node, o Options) bool {
	for _, g := range [][]Node{a, b} {
		for _, n := range g {
			if wantK3s(n, o) {
				return true
			}
		}
	}
	return false
}

func hasWork(n Node, o Options) bool {
	return wantPackages(n, o) || wantK3s(n, o) || n.RebootRequired
}

func wantPackages(n Node, o Options) bool {
	if n.SecurityUpdates > 0 {
		return true
	}
	return o.Scope == ScopeAll && (n.OtherUpdates > 0 || n.UnknownUpdates > 0)
}

// kernelFor says whether a kernel or firmware package is among what this scope upgrades.
func kernelFor(n Node, o Options) bool {
	if o.Scope == ScopeAll {
		return n.KernelUpdate
	}
	return n.SecurityKernel
}

// MigratingFor lists the data-migrating packages this scope would upgrade.
func (n Node) MigratingFor(scope Scope) []string {
	if scope == ScopeAll {
		return n.DataMigrating
	}
	return n.SecurityDataMigrating
}

func wantK3s(n Node, o Options) bool {
	return o.TargetK3s != "" && n.K3sVersion != "" && n.K3sVersion != o.TargetK3s
}

func addBatches(p *Plan, cluster string, ns []Node, o Options, width int) (planned []Step) {
	var cur []Step
	flush := func() {
		if len(cur) > 0 {
			p.Batches = append(p.Batches, Batch{Cluster: cluster, Steps: cur})
			cur = nil
		}
	}
	for _, n := range ns {
		st, refuse := stepFor(n, o)
		if refuse != "" {
			p.Refusals = append(p.Refusals, Refusal{n.Name, refuse})
			continue
		}
		if st == nil {
			continue
		}
		cur = append(cur, *st)
		planned = append(planned, *st)
		if len(cur) >= width {
			flush()
		}
	}
	flush()
	return planned
}

func stepFor(n Node, o Options) (*Step, string) {
	if !hasWork(n, o) {
		return nil, ""
	}
	st := &Step{Node: n.Name, Packages: wantPackages(n, o), K3s: wantK3s(n, o)}
	if st.Packages && o.Scope != ScopeAll {
		if len(n.PulledInInstalls) > 0 {
			return nil, fmt.Sprintf("upgrading its security packages would also install new packages (%s), and a rollback cannot take a new package away again; choose all updates instead", strings.Join(n.PulledInInstalls, ", "))
		}
		if len(n.SecurityPackages) > MaxNamedPackages {
			return nil, fmt.Sprintf("%d security updates are more than one safe step takes (%d); choose all updates instead", len(n.SecurityPackages), MaxNamedPackages)
		}
		st.PackageNames = append([]string(nil), n.SecurityPackages...)
	}
	if n.Role != RoleNone && !n.Ready {
		return nil, "node is not Ready"
	}
	if st.K3s && o.TargetK3s != "" {
		switch minorChange(n.K3sVersion, o.TargetK3s) {
		case -2:
			return nil, "cannot read the K3s versions; not planned"
		case -1:
			return nil, "target K3s is older than the installed one: downgrades are a rollback, not an update"
		case 1:
			if skipsMinor(n.K3sVersion, o.TargetK3s) {
				return nil, "K3s upgrades one minor version at a time: update to the next minor first, then this one"
			}
			if !o.AllowMinorK3s {
				return nil, "K3s minor version change needs an explicit yes (it cannot be undone without a datastore restore)"
			}
			st.Irreversible = true
			st.NoRollback = append(st.NoRollback, "K3s minor upgrade: Kubernetes cannot downgrade a minor; undo means restoring the datastore snapshot and loses newer cluster changes")
		}
	}
	migrating := n.MigratingFor(o.Scope)
	reboot := n.RebootRequired || (st.Packages && kernelFor(n, o))
	st.Reboot = reboot
	if reboot && !o.AutoReboot {
		st.NeedsAsk = append(st.NeedsAsk, "reboot")
	}
	if n.ServesAPI && !o.ConfirmedAPIHost {
		st.NeedsAsk = append(st.NeedsAsk, "this node serves the UI and API; it goes last and the UI disconnects")
	}
	if n.Netboot && st.Packages && kernelFor(n, o) && !o.ConfirmedNetboot[n.Name] {
		// userland only: the boot server may not know the new kernel
		st.SkipKernel = true
		st.Reboot = n.RebootRequired
		if o.Scope != ScopeAll {
			// no kernel or firmware package among the names
			skip := map[string]bool{}
			for _, k := range n.SecurityKernelPackages {
				skip[k] = true
			}
			var keep []string
			for _, p := range st.PackageNames {
				if !skip[p] {
					keep = append(keep, p)
				}
			}
			st.PackageNames = keep
			if len(keep) == 0 {
				st.Packages = false
			}
		}
	}
	if len(migrating) > 0 && st.Packages && !o.ConfirmedMigrations[n.Name] {
		st.NeedsAsk = append(st.NeedsAsk, "packages that migrate data are skipped unless confirmed: "+strings.Join(migrating, ", "))
	}
	if len(migrating) > 0 && o.ConfirmedMigrations[n.Name] {
		st.Irreversible = true
		st.NoRollback = append(st.NoRollback, "data migrating packages cannot be undone: "+strings.Join(migrating, ", "))
	}
	if !n.RestorePointOK && !o.AcceptNoRollback[n.Name] {
		return nil, "cannot save a restore point (old versions or disk space); confirm to proceed with no rollback"
	}
	if !n.RestorePointOK {
		st.NoRestorePoint = true
		st.NoRollback = append(st.NoRollback, "no restore point: packages and K3s cannot be rolled back on this node")
	}
	if !st.Packages && !st.K3s && !st.Reboot {
		return nil, "" // only a kernel update was waiting and this node may not take it unconfirmed
	}
	return st, ""
}

// checkK3sSkew warns when workers would end up newer than the servers.
func checkK3sSkew(p *Plan, servers, workers []Node, o Options) {
	if o.TargetK3s == "" || len(servers) == 0 {
		return
	}
	for _, w := range workers {
		if w.K3sVersion != "" && cmpVersion(w.K3sVersion, o.TargetK3s) > 0 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%s runs K3s %s, newer than the target %s", w.Name, w.K3sVersion, o.TargetK3s))
		}
	}
}

// minorChange compares K3s versions: 0 same minor, 1 minor bump, -1 downgrade, -2 unreadable.
func minorChange(from, to string) int {
	a, ok1 := parse(from)
	b, ok2 := parse(to)
	if !ok1 || !ok2 {
		return -2
	}
	if a[0] == b[0] && a[1] == b[1] && a[2] == b[2] && b[3] < a[3] {
		return -1 // same release, older K3s build
	}
	switch {
	case b[0] != a[0] || b[1] > a[1]:
		if b[0] < a[0] {
			return -1
		}
		return 1
	case b[1] < a[1]:
		return -1
	case b[2] < a[2]:
		return -1
	}
	return 0
}

// skipsMinor reports a bump of more than one minor version (or a major bump).
func skipsMinor(from, to string) bool {
	a, _ := parse(from)
	b, _ := parse(to)
	return b[0] != a[0] || b[1]-a[1] > 1
}

func cmpVersion(a, b string) int {
	x, ok1 := parse(a)
	y, ok2 := parse(b)
	if !ok1 || !ok2 {
		return 0
	}
	for i := 0; i < 4; i++ {
		if x[i] != y[i] {
			if x[i] > y[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

// parse reads v1.34.1+k3s2 into [1 34 1 2].
func parse(v string) ([4]int, bool) {
	var out [4]int
	v = strings.TrimPrefix(v, "v")
	v, build, _ := strings.Cut(v, "+")
	if b, ok := strings.CutPrefix(build, "k3s"); ok {
		out[3], _ = strconv.Atoi(b)
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, s := range parts {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// unclassifiedWarnings says what a plan leaves out or cannot tell, so nobody reads a
// security-only plan as "fully patched".
func unclassifiedWarnings(nodes []Node, o Options) []string {
	var out []string
	var parts []string
	total := 0
	for _, n := range nodes {
		if o.Scope != ScopeAll && n.UnknownUpdates > 0 {
			parts = append(parts, fmt.Sprintf("%s (%d)", n.Name, n.UnknownUpdates))
			total += n.UnknownUpdates
		}
	}
	if total > 0 {
		out = append(out, fmt.Sprintf("%d updates could not be classed as security or other updates and are left out of this security-only plan: %s. The nodes are not fully patched after it.", total, strings.Join(parts, ", ")))
	}
	var notRestarted, restartedForKernel []string
	for _, n := range nodes {
		if !n.RestartUnknown || !wantPackages(n, o) {
			continue
		}
		if kernelFor(n, o) {
			restartedForKernel = append(restartedForKernel, n.Name)
		} else {
			notRestarted = append(notRestarted, n.Name)
		}
	}
	if len(notRestarted) > 0 {
		out = append(out, "these nodes cannot tell whether they need a restart, so they are not restarted by this plan: "+strings.Join(notRestarted, ", "))
	}
	if len(restartedForKernel) > 0 {
		out = append(out, "these nodes cannot tell whether they need a restart, but they are restarted anyway because a kernel update is among the updates: "+strings.Join(restartedForKernel, ", "))
	}
	return out
}

// pulledInWarnings says, per node of a security-only plan, which more packages the security upgrade brings along.
func pulledInWarnings(nodes []Node, o Options) []string {
	var out []string
	if o.Scope == ScopeAll {
		return out
	}
	for _, n := range nodes {
		if len(n.PulledIn) > 0 && wantPackages(n, o) {
			out = append(out, fmt.Sprintf("%s: upgrading its security packages also upgrades %d package%s they need (%s). They are in the plan and in the restore point.", n.Name, len(n.PulledIn), plural(len(n.PulledIn)), strings.Join(n.PulledIn, ", ")))
		}
	}
	return out
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// minorOnServers says the plan upgrades at least one server of the cluster by a K3s minor version.
func minorOnServers(servers []Node, o Options) bool {
	if o.TargetK3s == "" || !o.AllowMinorK3s {
		return false
	}
	for _, s := range servers {
		if wantK3s(s, o) && minorChange(s.K3sVersion, o.TargetK3s) == 1 {
			return true
		}
	}
	return false
}

// initServerFirst puts the server that started the cluster ahead of the other servers. A minor K3s upgrade is undone
// by restoring the oldest snapshot, the one taken before the first server was upgraded; the others then rejoin, which
// the server that started the cluster cannot do. So it goes first, and its snapshot is the one that restores. A
// server whose agent cannot say how it joined is named: the upgrade could then not be rolled back as a whole.
func initServerFirst(p *Plan, cluster string, servers []Node) []Node {
	var first, rest []Node
	for _, s := range servers {
		if s.ClusterInit {
			first = append(first, s)
		} else {
			rest = append(rest, s)
		}
	}
	for _, s := range servers {
		if !s.JoinKnown {
			p.Warnings = append(p.Warnings, fmt.Sprintf("cluster %q: the agent of server %s could not say how it joined the cluster, so after this minor K3s upgrade the cluster may not be possible to roll back as a whole", cluster, s.Name))
		}
	}
	if len(first) > 1 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("cluster %q: %d servers say they started the cluster (--cluster-init); only one can restore, so the cluster cannot be rolled back as a whole after a minor K3s upgrade", cluster, len(first)))
	}
	if len(first) == 1 && servers[0].Name != first[0].Name {
		p.Warnings = append(p.Warnings, fmt.Sprintf("cluster %q: server %s started the cluster, so it is updated first in this minor K3s upgrade; that keeps a rollback of the whole cluster possible", cluster, first[0].Name))
	}
	return append(first, rest...)
}
