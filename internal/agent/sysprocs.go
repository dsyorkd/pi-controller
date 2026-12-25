package agent

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Processes: what is running, who runs it, and what it uses. Read only, from /proc. Names and command lines belong
// to the processes, so they are cleaned and clipped like any text a device or process chooses (cleanShown), and a
// secret given on a command line (--password x, token=x) is hidden. The list is the busiest processes by memory.

const (
	procDir       = "/proc"
	maxProcsRead  = 4000
	maxProcsShown = 200
	maxCmdlineRaw = 4096
	maxCmdShown   = 256
)

var (
	secretKey  = regexp.MustCompile(`(?i)(pass(word|wd)?|secret|token|api[-_]?key|credential|auth)`)
	secretFlag = regexp.MustCompile(`(?i)^--?[a-z0-9_-]*(pass(word|wd)?|secret|token|api[-_]?key|credential)[a-z0-9_-]*$`)
)

var (
	urlPassword = regexp.MustCompile(`(://[^/\s:@]*:)[^@\s/]+@`)
	authHeader  = regexp.MustCompile(`(?i)(authorization:\s*(?:\S+\s+)?)\S+`)
	bearerValue = regexp.MustCompile(`(?i)(\bbearer\s+)\S+`)
)

// hideSecrets hides the secrets it knows the shape of: key=value where the key says so, the word after a flag such
// as --password, a password inside a URL, an Authorization or Bearer value, the part after the colon in -u user:pass,
// and a value stuck to -p with no space. Anything in another shape is NOT hidden, so a command line can still hold
// private data; that is why this view is for admins only.
func hideSecrets(args []string) []string {
	out := make([]string, len(args))
	hideNext, userNext := false, false
	for i, a := range args {
		switch {
		case userNext:
			if k := strings.Index(a, ":"); k >= 0 {
				out[i] = a[:k+1] + "***"
			} else {
				out[i] = a
			}
			userNext = false
		case hideNext:
			out[i], hideNext = "***", false
		case strings.HasPrefix(a, "-p") && !strings.HasPrefix(a, "--") && len(a) > 2:
			out[i] = "-p***"
		case (a == "-u" || a == "--user" || a == "-U" || a == "--proxy-user") && i+1 < len(args) && strings.Contains(args[i+1], ":"):
			out[i], userNext = a, true
		case strings.Contains(a, "=") && secretKey.MatchString(a[:strings.Index(a, "=")]):
			out[i] = a[:strings.Index(a, "=")+1] + "***"
		case secretFlag.MatchString(a):
			out[i], hideNext = a, true
		default:
			out[i] = a
		}
	}
	return out
}

type procStat struct {
	name       string
	state      string
	ppid       int64
	ticks      int64
	start      int64
	rssPages   int64
	numThreads int64
}

// parseProcStat reads /proc/<pid>/stat. The name is in parentheses and may hold spaces and parentheses itself, so
// the fields after it are found from the last closing one.
func parseProcStat(b string) (procStat, bool) {
	l, r := strings.IndexByte(b, '('), strings.LastIndexByte(b, ')')
	if l < 0 || r < l {
		return procStat{}, false
	}
	f := strings.Fields(b[r+1:])
	if len(f) < 22 {
		return procStat{}, false
	}
	n := func(i int) int64 { v, _ := strconv.ParseInt(f[i], 10, 64); return v }
	// f[0] is field 3 (state); field N is f[N-3].
	return procStat{name: b[l+1 : r], state: f[0], ppid: n(1), ticks: n(11) + n(12), numThreads: n(17), start: n(19), rssPages: n(21)}, true
}

func uidNames(e sysEnv) map[uint32]string {
	m := map[uint32]string{}
	for _, u := range readPasswd(e) {
		if _, ok := m[u.uid]; !ok {
			m[u.uid] = u.name
		}
	}
	return m
}

// procUID reads the real owner of a process; false when it could not be read (the process ended, or no access).
func procUID(e sysEnv, pid string) (uint32, bool) {
	b, err := os.ReadFile(e.fs.path(filepath.Join(procDir, pid, "status")))
	if err != nil {
		return 0, false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, "Uid:"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				v, err := strconv.ParseUint(f[0], 10, 32)
				return uint32(v), err == nil
			}
		}
	}
	return 0, false
}

func readCmdline(e sysEnv, pid string) string {
	f, err := os.Open(e.fs.path(filepath.Join(procDir, pid, "cmdline")))
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, maxCmdlineRaw)
	n, _ := f.Read(buf)
	args := strings.Split(strings.TrimRight(string(buf[:n]), "\x00"), "\x00")
	return cleanShown(hideInLine(strings.Join(hideSecrets(args), " ")), maxCmdShown)
}

// hideInLine hides the secrets that are found by their shape in the whole line.
func hideInLine(joined string) string {
	joined = urlPassword.ReplaceAllString(joined, "${1}***@")
	joined = authHeader.ReplaceAllString(joined, "${1}***")
	joined = bearerValue.ReplaceAllString(joined, "${1}***")
	return joined
}

// procNumbers lists the numeric entries of /proc in number order. The directory lists them as text (1, 10, 100, 2...),
// so when the node has more than the limit, the ones read are the lowest pids, and the page says so.
func procNumbers(ents []os.DirEntry) []int64 {
	var pids []int64
	for _, en := range ents {
		if pid, err := strconv.ParseInt(en.Name(), 10, 64); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
	return pids
}

// readProcess reads one process; false when it ended while we looked.
func readProcess(e sysEnv, pid int64, names map[uint32]string) (*pb.ProcessInfo, bool) {
	id := strconv.FormatInt(pid, 10)
	b, err := os.ReadFile(e.fs.path(filepath.Join(procDir, id, "stat")))
	if err != nil {
		return nil, false
	}
	st, ok := parseProcStat(string(b))
	if !ok {
		return nil, false
	}
	user := "unknown"
	if uid, known := procUID(e, id); known {
		if user = names[uid]; user == "" {
			user = strconv.FormatUint(uint64(uid), 10)
		}
	}
	return &pb.ProcessInfo{
		Pid: pid, Ppid: st.ppid, User: cleanShown(user, 0), State: cleanShown(st.state, 0), Name: cleanShown(st.name, 0),
		Cmdline: readCmdline(e, id), RssKb: st.rssPages * int64(os.Getpagesize()) / 1024, CpuTicks: st.ticks, Threads: st.numThreads,
	}, true
}

func collectProcesses(ctx context.Context, e sysEnv) *pb.GetProcessesResponse {
	r := &pb.GetProcessesResponse{}
	ents, err := os.ReadDir(e.fs.path(procDir))
	if err != nil {
		r.Warnings = append(r.Warnings, procDir+" could not be read, so processes are not shown")
		return r
	}
	r.Known = true
	pids := procNumbers(ents)
	r.Total = int64(len(pids))
	names := uidNames(e)
	var all []*pb.ProcessInfo
	for _, pid := range pids {
		if why := scanStopped(ctx, r); why != "" {
			r.Incomplete = true
			r.Warnings = append(r.Warnings, why)
			break
		}
		if p, ok := readProcess(e, pid, names); ok {
			r.Read++
			all = append(all, p)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].RssKb != all[j].RssKb {
			return all[i].RssKb > all[j].RssKb
		}
		return all[i].Pid < all[j].Pid
	})
	if len(all) > maxProcsShown {
		all, r.Truncated = all[:maxProcsShown], true
	}
	r.Processes = all
	return r
}

// scanStopped says why the scan must stop now, or "" to go on.
func scanStopped(ctx context.Context, r *pb.GetProcessesResponse) string {
	if ctx.Err() != nil {
		return "the request ended before every process was read"
	}
	if r.Read >= maxProcsRead {
		return "the first " + strconv.Itoa(maxProcsRead) + " of " + strconv.FormatInt(r.Total, 10) + " processes were read (lowest pids first), so the busiest may not be listed"
	}
	return ""
}

func (s *AgentService) GetProcesses(ctx context.Context, _ *pb.GetProcessesRequest) (*pb.GetProcessesResponse, error) {
	return collectProcesses(ctx, realSysEnv()), nil
}

// cleanedCmd is what readCmdline makes of a list of arguments.
func cleanedCmd(args []string) string {
	return cleanShown(hideInLine(strings.Join(hideSecrets(args), " ")), maxCmdShown)
}
