package agent

import (
	"bufio"
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Locale and keyboard: the language the node speaks (LANG) and the console keyboard layout, read and set through
// localectl. A name is only accepted when the node itself lists it (locale -a, localectl list-keymaps), so nothing
// a person types is ever used as anything but one of those names.

const (
	localectl      = "localectl"
	localeLangKey  = "LANG"
	debianVersion  = "/etc/debian_version"
	maxLocaleList  = 400
	maxKeymapList  = 800
	maxLocaleNameN = 64
)

var localeNameRe = regexp.MustCompile(`^[A-Za-z0-9_.@\-]{1,64}$`)

// localeKey puts utf8 spelled either way on one footing: en_US.UTF-8 and en_US.utf8 are the same locale.
func localeKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "utf-8", "utf8")
}

// localeFiles are the files localectl keeps the language in, depending on the distribution.
var localeFiles = []string{"/etc/locale.conf", "/etc/default/locale"}

// keymapByLocalectl says whether localectl can set the console keyboard layout here. Debian (and so Raspberry Pi OS
// and Ubuntu) patches localectl to refuse it ("Setting X11 and console keymaps is not supported in Debian").
func keymapByLocalectl(e sysEnv) bool { return !pathExists(e.fs.path(debianVersion)) }

type localeNow struct {
	lang   string
	keymap string
	layout string
	ok     bool
}

// readLocale asks localectl what is set now.
func readLocale(ctx context.Context, e sysEnv) localeNow {
	var n localeNow
	if !e.has(localectl) || !useSystemd(e) {
		return n
	}
	out, err := e.run(ctx, localectl, "status")
	if err != nil {
		return n
	}
	n.ok = true
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(l, "System Locale:"):
			for _, f := range strings.Fields(strings.TrimPrefix(l, "System Locale:")) {
				if v, ok := strings.CutPrefix(f, localeLangKey+"="); ok {
					n.lang = v
				}
			}
		case strings.HasPrefix(l, "VC Keymap:"):
			n.keymap = strings.TrimSpace(strings.TrimPrefix(l, "VC Keymap:"))
		case strings.HasPrefix(l, "X11 Layout:"):
			n.layout = strings.TrimSpace(strings.TrimPrefix(l, "X11 Layout:"))
		}
	}
	for _, p := range []*string{&n.keymap, &n.layout} {
		if *p == "(unset)" || *p == "n/a" {
			*p = ""
		}
	}
	return n
}

func nameList(ctx context.Context, e sysEnv, limit int, name string, args ...string) ([]string, bool) {
	if !e.has(name) {
		return nil, false
	}
	out, err := e.run(ctx, name, args...)
	if err != nil {
		return nil, false
	}
	var list []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" && localeNameRe.MatchString(l) {
			list = append(list, l)
		}
	}
	sort.Strings(list)
	return list, len(list) > limit
}

func collectLocale(ctx context.Context, e sysEnv) *pb.GetLocaleResponse {
	r := &pb.GetLocaleResponse{}
	n := readLocale(ctx, e)
	if !n.ok {
		r.Warnings = append(r.Warnings, "localectl is not available here (or this node does not run systemd), so the language and keyboard are not shown or changed")
		return r
	}
	r.Known, r.CanChange = true, true
	r.Lang, r.Keymap, r.X11Layout = n.lang, n.keymap, n.layout
	r.CanChangeKeymap = keymapByLocalectl(e)
	if !r.CanChangeKeymap {
		r.Warnings = append(r.Warnings, "this node's localectl cannot set the keyboard layout (Debian-based systems use /etc/default/keyboard and setupcon instead), so only the language can be changed from here")
	}
	locales, cut := nameList(ctx, e, maxLocaleList, "locale", "-a")
	if cut {
		locales = locales[:maxLocaleList]
	}
	r.Locales = locales
	keymaps, cutK := nameList(ctx, e, maxKeymapList, localectl, "list-keymaps")
	if cutK {
		keymaps = keymaps[:maxKeymapList]
	}
	r.Keymaps = keymaps
	r.Truncated = cut || cutK
	if len(locales) == 0 {
		r.Warnings = append(r.Warnings, "no locales are generated on this node, so the language cannot be changed from here")
	}
	return r
}

func (s *AgentService) GetLocale(ctx context.Context, _ *pb.GetLocaleRequest) (*pb.GetLocaleResponse, error) {
	return collectLocale(ctx, realSysEnv()), nil
}

type localeChange struct{}

func cleanLocale(c *pb.SystemChange) (action, name string, err error) {
	action = c.GetLocaleAction()
	name = strings.TrimSpace(c.GetLocaleName())
	if action != "set_locale" && action != "set_keymap" {
		return "", "", status.Error(codes.InvalidArgument, `the action must be "set_locale" or "set_keymap"`)
	}
	if !localeNameRe.MatchString(name) || len(name) > maxLocaleNameN {
		return "", "", status.Error(codes.InvalidArgument, "give a name such as en_GB.UTF-8 or de, with letters, digits, dots, dashes, underscores and @ only")
	}
	return action, name, nil
}

// pick returns the name as the node spells it, or "" if the node does not list it.
func pick(list []string, name string, fold bool) string {
	for _, l := range list {
		if l == name || (fold && localeKey(l) == localeKey(name)) {
			return l
		}
	}
	return ""
}

func (localeChange) plan(ctx context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	action, name, err := cleanLocale(c)
	if err != nil {
		return nil, err
	}
	n := readLocale(ctx, e)
	p := &pb.SystemChangePlan{}
	if !n.ok {
		p.Summary = "Change the language or keyboard"
		p.Refused = "localectl is not available here, or this node does not run systemd"
		return p, nil
	}
	if action == "set_locale" {
		list, _ := nameList(ctx, e, maxLocaleList, "locale", "-a")
		have := pick(list, name, true)
		p.Summary, p.Before, p.After = "Set the system language to "+name, n.lang, name
		switch {
		case have == "":
			p.Refused = name + " is not generated on this node (locale -a does not list it). Generate it first, then come back."
		case localeKey(have) == localeKey(n.lang):
			p.Refused = "the language is already " + n.lang
		default:
			p.After = have
			p.Summary = "Set the system language to " + have
		}
		p.Steps = []string{"localectl set-locale LANG=" + p.After}
		p.Warnings = []string{"Sessions already open keep the old language until they are started again. The date, number and sorting rules of programs started afterwards follow the new one."}
		return p, nil
	}
	list, _ := nameList(ctx, e, maxKeymapList, localectl, "list-keymaps")
	have := pick(list, name, false)
	p.Summary, p.Before, p.After = "Set the console keyboard layout to "+name, n.keymap, name
	switch {
	case !keymapByLocalectl(e):
		p.Refused = "this node's localectl cannot set the keyboard layout (it is a Debian-based system); only the language can be changed from here"
	case have == "":
		p.Refused = name + " is not a keyboard layout this node lists (localectl list-keymaps)"
	case have == n.keymap:
		p.Refused = "the console keyboard layout is already " + n.keymap
	}
	p.Steps = []string{"localectl --no-convert set-keymap " + name}
	p.Warnings = []string{"This changes the layout of the node's own screen and keyboard (the text console). It does not change how keys are read over SSH, and it needs a restart of the console to show everywhere."}
	return p, nil
}

func (localeChange) apply(ctx context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	action, name, err := cleanLocale(c)
	if err != nil {
		return err
	}
	n := readLocale(ctx, e)
	if action == "set_locale" {
		list, _ := nameList(ctx, e, maxLocaleList, "locale", "-a")
		if have := pick(list, name, true); have != "" {
			name = have
		}
		// The files are saved whole first: localectl refuses an empty LANG=, so a node that had none is put back by
		// restoring (or removing) the file. A language that was set is also set again by command.
		for _, f := range localeFiles {
			s.snapshot(f)
		}
		var undo []string
		if n.lang != "" {
			undo = []string{localectl, "set-locale", localeLangKey + "=" + n.lang}
		}
		err := s.run(ctx, undo, localectl, "set-locale", localeLangKey+"="+name)
		s.markWritten(localeFiles...)
		return err
	}
	if !keymapByLocalectl(e) {
		return status.Error(codes.FailedPrecondition, "this node's localectl cannot set the keyboard layout")
	}
	s.snapshot("/etc/vconsole.conf")
	var undo []string
	if n.keymap != "" {
		undo = []string{localectl, "--no-convert", "set-keymap", n.keymap}
	}
	// --no-convert: without it localectl also writes an X11 layout file that is not saved here, so a rollback would leave it changed.
	err = s.run(ctx, undo, localectl, "--no-convert", "set-keymap", name)
	s.markWritten("/etc/vconsole.conf")
	return err
}

func (localeChange) verify(ctx context.Context, e sysEnv, c *pb.SystemChange) error {
	action, name, err := cleanLocale(c)
	if err != nil {
		return err
	}
	n := readLocale(ctx, e)
	if !n.ok {
		return fmt.Errorf("the node's language and keyboard could not be read")
	}
	if action == "set_locale" {
		if localeKey(n.lang) != localeKey(name) {
			return fmt.Errorf("the node reports the language %q", n.lang)
		}
		return nil
	}
	if n.keymap != name {
		return fmt.Errorf("the node reports the keyboard layout %q", n.keymap)
	}
	return nil
}
