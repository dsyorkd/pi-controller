package agent

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Kernel modules: what is loaded, what loads at start, and loading, unloading and keeping a module across restarts.
// "Keeping" is one file of our own (/etc/modules-load.d/pi-controller.conf); other files and /etc/modules are shown
// as they are and never edited. A module is only unloaded when nothing uses it.

const (
	procModules   = "/proc/modules"
	modprobe      = "modprobe"
	modinfo       = "modinfo"
	rmmod         = "rmmod"
	sysModule     = "/sys/module"
	modulesLoadD  = "/etc/modules-load.d"
	modulesOurs   = "/etc/modules-load.d/pi-controller.conf"
	modulesMarker = "# Written by Pi Controller. Changes made from the node's page rewrite this file."
	maxModuleList = 600
)

var moduleNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_\-]{0,55}$`)

// moduleKey makes names that the kernel treats as equal (a dash is an underscore) compare equal.
func moduleKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "-", "_")
}

type loadedModule struct {
	name   string
	size   int64
	refcnt int64
	usedBy []string
	state  string
}

func readModules(e sysEnv) []loadedModule {
	f, err := os.Open(e.fs.path(procModules))
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []loadedModule
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		if len(fl) < 4 {
			continue
		}
		m := loadedModule{name: fl[0], state: "live"}
		m.size, _ = strconv.ParseInt(fl[1], 10, 64)
		m.refcnt, _ = strconv.ParseInt(fl[2], 10, 64)
		for _, u := range strings.Split(strings.Trim(fl[3], ","), ",") {
			if u != "" && u != "-" {
				m.usedBy = append(m.usedBy, u)
			}
		}
		if len(fl) > 4 {
			m.state = fl[4]
		}
		out = append(out, m)
	}
	return out
}

// persistedModules reads the names under /etc/modules-load.d and /etc/modules, with the file each came from.
func persistedModules(e sysEnv) (list []*pb.ModulePersisted, ours map[string]bool) {
	ours = map[string]bool{}
	files := []string{"/etc/modules"}
	if ents, err := os.ReadDir(e.fs.path(modulesLoadD)); err == nil {
		for _, en := range ents {
			if !en.IsDir() && strings.HasSuffix(en.Name(), ".conf") {
				files = append(files, modulesLoadD+"/"+en.Name())
			}
		}
	}
	sort.Strings(files[1:])
	for _, f := range files {
		b, err := os.ReadFile(e.fs.path(f))
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimSpace(l)
			if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
				continue
			}
			name := strings.Fields(l)[0]
			list = append(list, &pb.ModulePersisted{Name: name, File: f, Ours: f == modulesOurs})
			if f == modulesOurs {
				ours[moduleKey(name)] = true
			}
		}
	}
	return list, ours
}

func collectModules(_ context.Context, e sysEnv) *pb.GetModulesResponse {
	r := &pb.GetModulesResponse{}
	mods := readModules(e)
	if mods == nil && !pathExists(e.fs.path(procModules)) {
		r.Warnings = append(r.Warnings, procModules+" could not be read, so loaded modules are not shown")
	} else {
		r.Known = true
	}
	sort.Slice(mods, func(i, j int) bool { return mods[i].name < mods[j].name })
	if len(mods) > maxModuleList {
		mods, r.Truncated = mods[:maxModuleList], true
	}
	for _, m := range mods {
		r.Loaded = append(r.Loaded, &pb.ModuleInfo{Name: m.name, SizeBytes: m.size, UsedCount: m.refcnt, UsedBy: m.usedBy, State: m.state})
	}
	r.Persisted, _ = persistedModules(e)
	r.CanChange = r.Known && e.has(modprobe)
	if !e.has(modprobe) {
		r.Warnings = append(r.Warnings, "modprobe is missing, so modules are only listed")
	}
	if netboot, _ := detectNetboot(e.fs); netboot {
		r.Netboot = true
	}
	return r
}

func (s *AgentService) GetModules(ctx context.Context, _ *pb.GetModulesRequest) (*pb.GetModulesResponse, error) {
	return collectModules(ctx, realSysEnv()), nil
}

type moduleChange struct{}

func cleanModule(c *pb.SystemChange) (action, name string, err error) {
	action, name = c.GetModuleAction(), strings.TrimSpace(c.GetModuleName())
	switch action {
	case "load", "unload", "persist", "unpersist":
	default:
		return "", "", status.Error(codes.InvalidArgument, `the action must be "load", "unload", "persist" or "unpersist"`)
	}
	if !moduleNameRe.MatchString(name) {
		return "", "", status.Error(codes.InvalidArgument, "give a module name of letters, digits, dashes and underscores, not starting with a dash")
	}
	return action, name, nil
}

func findLoaded(e sysEnv, name string) *loadedModule {
	for _, m := range readModules(e) {
		if moduleKey(m.name) == moduleKey(name) {
			mm := m
			return &mm
		}
	}
	return nil
}

// moduleBoundTo says what a loaded module is doing that its use count does not show: drivers bound to hardware
// (/sys/module/<n>/drivers/*), or interface types it provides to the network stack (rtnl-link-* aliases, as bridge,
// bonding, wireguard and veth have). Empty means nothing was found.
func moduleBoundTo(ctx context.Context, e sysEnv, name string) string {
	if ents, err := os.ReadDir(e.fs.path(filepath.Join(sysModule, moduleKey(name), "drivers"))); err == nil && len(ents) > 0 {
		var bus []string
		for _, en := range ents {
			bus = append(bus, en.Name())
		}
		return "it has a driver bound to hardware (" + strings.Join(bus, ", ") + ")"
	}
	if e.has(modinfo) {
		if out, err := e.run(ctx, modinfo, "-F", "alias", name); err == nil && strings.Contains(string(out), "rtnl-link-") {
			return "it provides a kind of network interface (an rtnl-link alias)"
		}
	}
	return ""
}

// moduleKnown says whether the node has this module (as a file or built into the kernel).
func moduleKnown(ctx context.Context, e sysEnv, name string) (known, builtin bool) {
	if !e.has(modinfo) {
		return false, false
	}
	out, err := e.run(ctx, modinfo, "-F", "filename", name)
	if err != nil {
		return false, false
	}
	return true, strings.Contains(string(out), "(builtin)")
}

func (moduleChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	action, name, err := cleanModule(c)
	if err != nil {
		return nil, err
	}
	p := &pb.SystemChangePlan{Summary: strings.ToUpper(action[:1]) + action[1:] + " the kernel module " + name}
	if !e.has(modprobe) || !e.has(rmmod) {
		p.Refused = "modprobe or rmmod is missing on this node"
		return p, nil
	}
	loaded := findLoaded(e, name)
	_, ours := persistedModules(e)
	if (action == "persist" || action == "unpersist") && !oursIsOurs(e) {
		p.Refused = modulesOurs + " exists but was not written by Pi Controller, so it is left alone"
		return p, nil
	}
	switch action {
	case "load":
		known, builtin := moduleKnown(ctx, e, name)
		switch {
		case loaded != nil:
			p.Refused = name + " is already loaded"
		case !known:
			p.Refused = "this node has no module called " + name + " (modinfo does not know it)"
		case builtin:
			p.Refused = name + " is built into the kernel"
		}
		p.Summary, p.Before, p.After = "Load the kernel module "+name, "not loaded", "loaded"
		p.Steps = []string{"modprobe " + name}
		p.Warnings = []string{"A module runs inside the kernel. Load only modules you know. It stays loaded until the node restarts unless you also keep it."}
	case "unload":
		p.Summary, p.Before, p.After = "Unload the kernel module "+name, "loaded", "not loaded"
		switch {
		case loaded == nil:
			p.Refused = name + " is not loaded"
		case loaded.refcnt > 0 || len(loaded.usedBy) > 0:
			p.Refused = fmt.Sprintf("%s is in use (%d users: %s), so it is not unloaded", name, loaded.refcnt, strings.Join(loaded.usedBy, ", "))
		}
		if p.Refused == "" {
			if why := moduleBoundTo(ctx, e, name); why != "" {
				p.Refused = name + " is not unloaded: " + why + ", which the use count does not show"
			}
		}
		if netboot, _ := detectNetboot(e.fs); netboot {
			p.Refused = "this node starts from the network, and unloading a module could cut the node off from its disk"
		}
		p.Steps = []string{"rmmod " + name}
		p.Warnings = []string{"A module that something else loads again at start will be back after a restart. Drivers for hardware in use may stop that hardware."}
	case "persist":
		known, _ := moduleKnown(ctx, e, name)
		p.Summary, p.Before, p.After = "Load "+name+" at every start", "not listed", "listed in "+modulesOurs
		switch {
		case ours[moduleKey(name)]:
			p.Refused = name + " is already kept from here"
		case loaded == nil:
			p.Refused = name + " is not loaded now. Load it and see that the node is well first, then keep it: a module that fails at start can stop the node from coming up."
		case !known:
			p.Refused = "this node has no module called " + name
		}
		p.Steps = []string{"add " + name + " to " + modulesOurs}
	case "unpersist":
		p.Summary, p.Before, p.After = "Stop loading "+name+" at start", "listed", "not listed"
		if !ours[moduleKey(name)] {
			p.Refused = name + " was not kept from here, so it is left to whoever listed it"
		}
		p.Steps = []string{"remove " + name + " from " + modulesOurs}
		p.Warnings = []string{"The module stays loaded until the node restarts."}
	}
	return p, nil
}

// oursIsOurs says whether our file is absent or starts with our marker; a file of the same name that someone else
// wrote is never rewritten.
func oursIsOurs(e sysEnv) bool {
	b, err := os.ReadFile(e.fs.path(modulesOurs))
	if err != nil {
		return os.IsNotExist(err)
	}
	return strings.HasPrefix(string(b), modulesMarker)
}

func ourModuleLines(e sysEnv) []string {
	b, err := os.ReadFile(e.fs.path(modulesOurs))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func writeOurModules(s *stepper, names []string) error {
	body := modulesMarker + "\n" + strings.Join(names, "\n")
	if len(names) > 0 {
		body += "\n"
	}
	return s.writeFile(modulesOurs, []byte(body), 0o644)
}

func (moduleChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	action, name, err := cleanModule(c)
	if err != nil {
		return err
	}
	switch action {
	case "load":
		// rmmod, not modprobe -r: modprobe -r also removes idle modules the loaded one depends on, which were loaded before.
		return s.run(ctx, []string{rmmod, name}, modprobe, name)
	case "unload":
		return s.run(ctx, []string{modprobe, name}, rmmod, name)
	case "persist":
		return writeOurModules(s, append(ourModuleLines(e), name))
	}
	var keep []string
	for _, l := range ourModuleLines(e) {
		if moduleKey(l) != moduleKey(name) {
			keep = append(keep, l)
		}
	}
	return writeOurModules(s, keep)
}

func (moduleChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	action, name, err := cleanModule(c)
	if err != nil {
		return err
	}
	_, ours := persistedModules(e)
	switch action {
	case "load":
		if findLoaded(e, name) == nil {
			return fmt.Errorf("%s is not loaded", name)
		}
	case "unload":
		if findLoaded(e, name) != nil {
			return fmt.Errorf("%s is still loaded", name)
		}
	case "persist":
		if !ours[moduleKey(name)] {
			return fmt.Errorf("%s is not listed in %s", name, modulesOurs)
		}
	case "unpersist":
		if ours[moduleKey(name)] {
			return fmt.Errorf("%s is still listed in %s", name, modulesOurs)
		}
	}
	return nil
}

// moduleUndoSkippable says whether an undo of a load has nothing to do: taking out a module that is not loaded
// (the load itself failed, or it was taken out already). rmmod then exits with an error that is only on the
// error stream, which is not kept.
func moduleUndoSkippable(e sysEnv, argv []string) bool {
	return len(argv) == 2 && filepath.Base(argv[0]) == rmmod && findLoaded(e, argv[1]) == nil
}
