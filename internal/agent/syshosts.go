package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The hosts file: names the node resolves without asking DNS. A line added from here ends with a marker, and only
// such lines are taken away from here; everything else in the file is shown and left exactly as it is, byte for
// byte, including its line endings. localhost and the node's own name are never changed.

const (
	hostsMarker  = "# pi-controller"
	maxHostsRead = 256 << 10
	maxHostsList = 500
	maxHostNames = 8
)

var hostsNameLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// validHostName says whether a name is a plain host name (letters, digits, hyphens and dots).
func validHostName(s string) bool {
	if s == "" || len(s) > 253 || strings.HasSuffix(s, ".") {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if !hostsNameLabel.MatchString(l) {
			return false
		}
	}
	return true
}

type hostsRow struct {
	raw     string // the line without its ending
	ending  string
	ip      string
	names   []string
	comment string
	ours    bool
}

// readHosts reads the file and splits it into lines that remember their own endings. ok is false when it cannot be
// read as a plain file.
func readHosts(e sysEnv) (lines []hostsRow, ok bool, problem string) {
	p := e.fs.path(etcHosts)
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, false, etcHosts + " could not be read: " + err.Error()
	}
	if !fi.Mode().IsRegular() {
		return nil, false, etcHosts + " is a link or not a plain file, so it is shown but not changed from here"
	}
	if fi.Size() > maxHostsRead {
		return nil, false, etcHosts + " is larger than 256 KB"
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false, etcHosts + " could not be read: " + err.Error()
	}
	rest := string(b)
	for rest != "" {
		i := strings.IndexByte(rest, '\n')
		var raw, end string
		if i < 0 {
			raw, rest = rest, ""
		} else {
			raw, end, rest = rest[:i], "\n", rest[i+1:]
			if strings.HasSuffix(raw, "\r") {
				raw, end = raw[:len(raw)-1], "\r\n"
			}
		}
		l := hostsRow{raw: raw, ending: end}
		body, comment, _ := strings.Cut(raw, "#")
		if fields := strings.Fields(body); len(fields) >= 2 {
			l.ip, l.names = fields[0], fields[1:]
		}
		if c := strings.TrimSpace(comment); c != "" {
			l.comment = "# " + c
			l.ours = l.ip != "" && c == strings.TrimPrefix(hostsMarker, "# ")
		}
		lines = append(lines, l)
	}
	return lines, true, ""
}

func hostsLocked(ip string, names []string, own string) bool {
	if p := net.ParseIP(ip); p != nil && p.IsLoopback() {
		return true
	}
	for _, n := range names {
		if n == "localhost" || (own != "" && strings.EqualFold(n, own)) {
			return true
		}
	}
	return false
}

func collectHosts(_ context.Context, e sysEnv) *pb.GetHostsResponse {
	r := &pb.GetHostsResponse{}
	if h, err := e.hostname(); err == nil {
		r.Hostname = h
	}
	lines, ok, problem := readHosts(e)
	if problem != "" {
		r.Warnings = append(r.Warnings, problem)
	}
	if !ok {
		return r
	}
	r.Known, r.CanChange = true, true
	for i, l := range lines {
		if l.ip == "" {
			continue
		}
		if len(r.Entries) >= maxHostsList {
			r.Truncated = true
			break
		}
		r.Entries = append(r.Entries, &pb.HostsEntry{Ip: clip(l.ip, 64), Names: clipAll(l.names, 255), Comment: clip(l.comment, 200), Line: int32(i + 1), Ours: l.ours, Locked: hostsLocked(l.ip, l.names, r.Hostname)})
	}
	return r
}

func clipAll(in []string, n int) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, clip(s, n))
	}
	return out
}

func (s *AgentService) GetHosts(ctx context.Context, _ *pb.GetHostsRequest) (*pb.GetHostsResponse, error) {
	return collectHosts(ctx, realSysEnv()), nil
}

type hostsChange struct{}

type hostsWanted struct {
	remove bool
	ip     string
	names  []string
}

func cleanHosts(c *pb.SystemChange) (hostsWanted, error) {
	var w hostsWanted
	switch c.GetHostsAction() {
	case "add":
	case "remove":
		w.remove = true
	default:
		return w, status.Error(codes.InvalidArgument, `the action must be "add" or "remove"`)
	}
	p := net.ParseIP(strings.TrimSpace(c.GetHostsIp()))
	if p == nil {
		return w, status.Error(codes.InvalidArgument, "that is not an IP address")
	}
	w.ip = p.String()
	names := c.GetHostsNames()
	if len(names) == 0 || len(names) > maxHostNames {
		return w, status.Errorf(codes.InvalidArgument, "give between one and %d names", maxHostNames)
	}
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if !validHostName(n) {
			return w, status.Errorf(codes.InvalidArgument, "%q is not a host name (letters, digits, hyphens and dots)", n)
		}
		if !seen[n] {
			seen[n] = true
			w.names = append(w.names, n)
		}
	}
	return w, nil
}

func sameNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]bool{}
	for _, x := range a {
		m[strings.ToLower(x)] = true
	}
	for _, x := range b {
		if !m[strings.ToLower(x)] {
			return false
		}
	}
	return true
}

// hostsCheck says why the change is refused, with the line it would act on (the index of the line to remove).
func hostsCheck(e sysEnv, w hostsWanted) (refused string, at int, warnings []string) {
	lines, ok, problem := readHosts(e)
	if !ok {
		return problem, -1, nil
	}
	own, _ := e.hostname()
	if hostsLocked(w.ip, w.names, own) {
		return "localhost and this node's own name are not changed from here", -1, nil
	}
	if w.remove {
		for i, l := range lines {
			if l.ip == "" || !sameNames(l.names, w.names) || net.ParseIP(l.ip) == nil || net.ParseIP(l.ip).String() != w.ip {
				continue
			}
			if !l.ours {
				return "that line was not added from here (it has no Pi Controller marker), so it is not removed from here. Edit " + etcHosts + " by hand", -1, nil
			}
			return "", i, nil
		}
		return "there is no such line in " + etcHosts, -1, nil
	}
	for _, l := range lines {
		if l.ip == "" {
			continue
		}
		lp := net.ParseIP(l.ip)
		for _, n := range l.names {
			for _, want := range w.names {
				if !strings.EqualFold(n, want) {
					continue
				}
				if lp != nil && lp.String() == w.ip {
					if sameNames(l.names, w.names) {
						return want + " is already in " + etcHosts + " for " + w.ip, -1, nil
					}
					continue
				}
				return want + " is already in " + etcHosts + " for " + l.ip + ", and the first line wins, so this one would never be used. Change that line by hand", -1, nil
			}
		}
	}
	warnings = append(warnings, "The node will use this address for "+strings.Join(w.names, ", ")+" before it asks DNS. If the address is wrong, the node cannot reach that name until the line is removed.")
	return "", -1, warnings
}

func (hostsChange) plan(_ context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := cleanHosts(c)
	if err != nil {
		return nil, err
	}
	line := w.ip + " " + strings.Join(w.names, " ")
	p := &pb.SystemChangePlan{Before: etcHosts}
	if w.remove {
		p.Summary, p.After = "Remove "+line+" from "+etcHosts, line+" is gone from "+etcHosts
		p.Steps = []string{"remove that line from " + etcHosts}
	} else {
		p.Summary, p.After = "Add "+line+" to "+etcHosts, etcHosts+" has the line "+line
		p.Steps = []string{"add the line to the end of " + etcHosts}
	}
	p.Refused, _, p.Warnings = hostsCheck(e, w)
	return p, nil
}

func (hostsChange) apply(_ context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := cleanHosts(c)
	if err != nil {
		return err
	}
	refused, at, _ := hostsCheck(e, w)
	if refused != "" {
		return fmt.Errorf("%s", refused)
	}
	lines, _, _ := readHosts(e)
	var b strings.Builder
	for i, l := range lines {
		if w.remove && i == at {
			continue
		}
		b.WriteString(l.raw + l.ending)
	}
	if !w.remove {
		eol := "\n"
		if n := len(lines); n > 0 {
			if lines[n-1].ending == "" {
				// The last line had no ending: give it the file's own kind, then add ours.
				if hasCRLF(lines) {
					eol = "\r\n"
				}
				b.WriteString(eol)
			} else if lines[n-1].ending == "\r\n" {
				eol = "\r\n"
			}
		}
		b.WriteString(w.ip + " " + strings.Join(w.names, " ") + " " + hostsMarker + eol)
	}
	fi, err := os.Stat(e.fs.path(etcHosts))
	mode := os.FileMode(0o644)
	if err == nil {
		mode = fi.Mode().Perm()
	}
	return s.writeFile(etcHosts, []byte(b.String()), mode)
}

func hasCRLF(lines []hostsRow) bool {
	for _, l := range lines {
		if l.ending == "\r\n" {
			return true
		}
	}
	return false
}

func (hostsChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := cleanHosts(c)
	if err != nil {
		return err
	}
	lines, ok, problem := readHosts(e)
	if !ok {
		return fmt.Errorf("%s", problem)
	}
	for _, l := range lines {
		if l.ours && net.ParseIP(l.ip) != nil && net.ParseIP(l.ip).String() == w.ip && sameNames(l.names, w.names) {
			if w.remove {
				return fmt.Errorf("the line is still in %s", etcHosts)
			}
			return nil
		}
	}
	if w.remove {
		return nil
	}
	return fmt.Errorf("%s does not hold the new line", etcHosts)
}
