package agent

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The journal, filtered by the node's own journalctl. Read only. Log text can hold anything a program printed,
// so the view is for administrators, every message is clipped, and what is returned is plain text.

const (
	maxLogLines   = 1000
	logScanLimit  = 5000
	maxLogMessage = 2000
	maxLogText    = 100
)

var logUnit = regexp.MustCompile(`^[A-Za-z0-9:_.\\@-]{1,120}$`)

var logSince = map[string]string{"15m": "-15min", "1h": "-1h", "6h": "-6h", "1d": "-1d", "7d": "-7d"}

type journalEntry struct {
	Realtime string          `json:"__REALTIME_TIMESTAMP"`
	Priority string          `json:"PRIORITY"`
	Unit     string          `json:"_SYSTEMD_UNIT"`
	Ident    string          `json:"SYSLOG_IDENTIFIER"`
	Message  json.RawMessage `json:"MESSAGE"`
}

// journalSource names what wrote an entry. A service is named by its unit, which is more telling than the program's
// name (ssh.service, not sshd). A scope is not: it is where a process happened to run (init.scope, session-3.scope, or
// whatever scope a container's shell was started in), and journald fills it in from the sender's cgroup at the moment it
// receives the entry, so the same program can show up under one name or none. For a scope the program's own
// identifier is shown, and the scope only when there is none.
func journalSource(j journalEntry) string {
	if j.Unit != "" && !strings.HasSuffix(j.Unit, ".scope") {
		return j.Unit
	}
	return firstNonEmpty(j.Ident, j.Unit)
}

func cleanLogsRequest(req *pb.GetLogsRequest) (since string, lines, prio int, boot string, err error) {
	since, ok := logSince[req.GetSince()]
	if req.GetSince() == "" {
		since, ok = logSince["1h"], true
	}
	if !ok {
		return "", 0, 0, "", status.Error(codes.InvalidArgument, "since is 15m, 1h, 6h, 1d or 7d")
	}
	lines = int(req.GetLines())
	if lines <= 0 {
		lines = 200
	}
	if lines > maxLogLines {
		return "", 0, 0, "", status.Errorf(codes.InvalidArgument, "lines is 1 to %d", maxLogLines)
	}
	prio = int(req.GetPriority())
	if prio < -1 || prio > 7 {
		return "", 0, 0, "", status.Error(codes.InvalidArgument, "priority is 0 (emergency) to 7 (debug)")
	}
	if u := req.GetUnit(); u != "" && !logUnit.MatchString(u) {
		return "", 0, 0, "", status.Error(codes.InvalidArgument, "that is not a valid unit name")
	}
	if t := req.GetText(); len(t) > maxLogText || strings.ContainsAny(t, "\r\n\x00") {
		return "", 0, 0, "", status.Errorf(codes.InvalidArgument, "the text to look for is at most %d characters on one line", maxLogText)
	}
	boot = req.GetBoot()
	switch boot {
	case "", "all", "current", "previous":
	default:
		return "", 0, 0, "", status.Error(codes.InvalidArgument, "boot is current, previous or all")
	}
	return since, lines, prio, boot, nil
}

func collectLogs(ctx context.Context, e sysEnv, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error) {
	since, lines, prio, boot, err := cleanLogsRequest(req)
	if err != nil {
		return nil, err
	}
	if !e.has("journalctl") {
		return nil, status.Error(codes.FailedPrecondition, "journalctl is not installed on this node")
	}
	args := []string{"--no-pager", "--output", "json", "--utc", "-n", strconv.Itoa(logScanLimit), "--since", since}
	if req.GetKernel() {
		args = append(args, "--dmesg")
	}
	if req.GetUnit() != "" {
		args = append(args, "--unit", req.GetUnit())
	}
	if prio >= 0 && prio < 7 {
		args = append(args, "--priority", strconv.Itoa(prio))
	}
	switch boot {
	case "current":
		args = append(args, "--boot", "0")
	case "previous":
		args = append(args, "--boot", "-1")
	}
	out, runErr := e.run(ctx, "journalctl", args...)
	res := &pb.GetLogsResponse{}
	if runErr != nil {
		if errors.Is(runErr, errOutputTruncated) {
			res.Truncated = true
		} else if len(out) == 0 {
			return nil, status.Errorf(codes.Internal, "journalctl could not read the journal (%v). Is the log kept on disk, and is the agent allowed to read it?", runErr)
		}
	}
	want := strings.ToLower(req.GetText())
	var matched []*pb.LogEntry
	for _, l := range lines2(out) {
		var j journalEntry
		if json.Unmarshal([]byte(l), &j) != nil {
			continue // a cut-off last line, or something that is not an entry
		}
		res.Scanned++
		msg := journalText(j.Message)
		if want != "" && !strings.Contains(strings.ToLower(msg), want) {
			continue
		}
		us, _ := strconv.ParseInt(j.Realtime, 10, 64)
		p64, perr := strconv.ParseInt(j.Priority, 10, 32)
		p := int32(6)
		if perr == nil && p64 >= 0 && p64 <= 7 {
			p = int32(p64)
		}
		matched = append(matched, &pb.LogEntry{TimeMs: us / 1000, Priority: p, Source: clip(journalSource(j), 80), Message: clip(msg, maxLogMessage)})
	}
	if len(matched) > lines {
		matched, res.Truncated = matched[len(matched)-lines:], true
	}
	res.Entries = matched
	return res, nil
}

// lines2 splits output into its non-empty lines.
func lines2(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// journalText is a message as text: journald gives a list of bytes for text with unprintable characters.
func journalText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.Map(func(r rune) rune {
			if r < 0x20 && r != '\t' || r == 0x7f {
				return -1
			}
			return r
		}, s)
	}
	return "(binary data)"
}

// GetLogs returns journal entries that match the filters, newest last.
func (s *AgentService) GetLogs(ctx context.Context, req *pb.GetLogsRequest) (*pb.GetLogsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return collectLogs(ctx, realSysEnv(), req)
}
