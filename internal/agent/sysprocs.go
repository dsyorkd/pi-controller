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

// hideSecrets replaces the value of an argument that looks like a secret: key=value where the key says so, or the
// word after a flag such as --password.
func hideSecrets(args []string) []string {
	out := make([]string, len(args))
	hideNext := false
	for i, a := range args {
		switch {
		case hideNext:
			out[i], hideNext = "***", false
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
	return cleanShown(strings.Join(hideSecrets(args), " "), maxCmdShown)
}

func collectProcesses(_ context.Context, e sysEnv) *pb.GetProcessesResponse {
	r := &pb.GetProcessesResponse{}
	ents, err := os.ReadDir(e.fs.path(procDir))
	if err != nil {
		r.Warnings = append(r.Warnings, procDir+" could not be read, so processes are not shown")
		return r
	}
	r.Known = true
	names := uidNames(e)
	var all []*pb.ProcessInfo
	for _, en := range ents {
		pid, err := strconv.ParseInt(en.Name(), 10, 64)
		if err != nil || pid <= 0 {
			continue
		}
		if r.Total >= maxProcsRead {
			r.Truncated = true
			break
		}
		b, err := os.ReadFile(e.fs.path(filepath.Join(procDir, en.Name(), "stat")))
		if err != nil {
			continue // it ended while we looked
		}
		st, ok := parseProcStat(string(b))
		if !ok {
			continue
		}
		r.Total++
		uid, _ := procUID(e, en.Name())
		user := names[uid]
		if user == "" {
			user = strconv.FormatUint(uint64(uid), 10)
		}
		all = append(all, &pb.ProcessInfo{
			Pid: pid, Ppid: st.ppid, User: cleanShown(user, 0), State: cleanShown(st.state, 0), Name: cleanShown(st.name, 0),
			Cmdline: readCmdline(e, en.Name()), RssKb: st.rssPages * int64(os.Getpagesize()) / 1024, CpuTicks: st.ticks, Threads: st.numThreads,
		})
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

func (s *AgentService) GetProcesses(ctx context.Context, _ *pb.GetProcessesRequest) (*pb.GetProcessesResponse, error) {
	return collectProcesses(ctx, realSysEnv()), nil
}
