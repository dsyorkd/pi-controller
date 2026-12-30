package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// The list of upgradable packages is the slowest part of the system inventory:
// apt loads its whole package cache to work it out (about a second on a fast
// machine, many on a Pi Zero), and the node page asks again every minute. The
// answer only changes when dpkg's database, apt's package lists or apt's
// settings change, so it is kept until one of their timestamps moves. Nothing
// is served stale: the update planner and rollouts read the same way and
// still see every change at once.

// aptStampMax is the longest an answer is kept even when no timestamp moved.
const aptStampMax = 10 * time.Minute

// aptStampFiles are what the answer depends on. A folder's timestamp moves when
// a file is added, removed or replaced in it, which is how apt and dpkg write.
var aptStampFiles = []string{
	"/var/lib/dpkg/status", "/var/lib/apt/lists",
	"/etc/apt/sources.list", "/etc/apt/sources.list.d",
	"/etc/apt/preferences", "/etc/apt/preferences.d", "/etc/apt/apt.conf.d",
}

// aptStamp describes the state of those files; ok is false when dpkg's database
// cannot be read, and then nothing is kept.
func aptStamp(e sysEnv) (stamp string, ok bool) {
	var b strings.Builder
	for _, f := range aptStampFiles {
		st, err := os.Stat(e.fs.path(f))
		switch {
		case err == nil:
			fmt.Fprintf(&b, "%s=%d/%d;", f, st.ModTime().UnixNano(), st.Size())
		case f == "/var/lib/dpkg/status":
			return "", false
		default:
			fmt.Fprintf(&b, "%s=absent;", f)
		}
	}
	return b.String(), true
}

type aptAnswer struct {
	stamp string
	at    time.Time
	ups   []*pb.PackageUpdateInfo
}

type noticeAnswer struct {
	stamp     string
	at        time.Time
	installed bool
}

var (
	aptMu         sync.Mutex
	aptAnswers    = map[string]*aptAnswer{}    // by the node's file system root
	noticeAnswers = map[string]*noticeAnswer{} // same key
	aptNow        = time.Now
)

// cachedAptUpdates returns the kept answer when nothing it depends on has changed.
func cachedAptUpdates(e sysEnv) ([]*pb.PackageUpdateInfo, bool) {
	stamp, ok := aptStamp(e)
	if !ok {
		return nil, false
	}
	aptMu.Lock()
	defer aptMu.Unlock()
	a := aptAnswers[e.fs.root]
	if a == nil || a.stamp != stamp || aptNow().Sub(a.at) > aptStampMax {
		return nil, false
	}
	return cloneUpdates(a.ups), true
}

// keepAptUpdates stores a fresh answer under the stamp it was worked out for.
// The stamp is read before the work, so a change made meanwhile is seen next time.
func keepAptUpdates(e sysEnv, stamp string, ups []*pb.PackageUpdateInfo) {
	aptMu.Lock()
	defer aptMu.Unlock()
	aptAnswers[e.fs.root] = &aptAnswer{stamp: stamp, at: aptNow(), ups: cloneUpdates(ups)}
}

func cloneUpdates(in []*pb.PackageUpdateInfo) []*pb.PackageUpdateInfo {
	out := make([]*pb.PackageUpdateInfo, len(in))
	for i, u := range in {
		out[i] = proto.Clone(u).(*pb.PackageUpdateInfo)
	}
	return out
}

// aptUpdates lists upgradable packages the slow way unless a kept answer is still good.
func aptUpdates(ctx context.Context, e sysEnv) ([]*pb.PackageUpdateInfo, error) {
	if ups, ok := cachedAptUpdates(e); ok {
		return ups, nil
	}
	stamp, stampOK := aptStamp(e)
	out, err := e.run(ctx, "apt", "list", "--upgradable")
	ups := parseAptUpgradable(out)
	markSecurity(ctx, e, "apt", ups, aptPockets(out))
	if cerr := cmdErr("apt list", out, err); cerr != nil {
		return ups, cerr
	}
	if stampOK {
		keepAptUpdates(e, stamp, ups)
	}
	return ups, nil
}

// noticeInstalled says whether update-notifier-common is installed (the package
// that records "restart needed"). It asks dpkg only when dpkg's database changed.
func noticeInstalled(ctx context.Context, e sysEnv) (installed bool, err error) {
	stamp, ok := aptStamp(e)
	aptMu.Lock()
	if n := noticeAnswers[e.fs.root]; ok && n != nil && n.stamp == stamp && aptNow().Sub(n.at) <= aptStampMax {
		aptMu.Unlock()
		return n.installed, nil
	}
	aptMu.Unlock()
	out, err := e.run(ctx, "dpkg-query", "-W", "-f=${db:Status-Abbrev}", "update-notifier-common")
	if err != nil {
		return false, err
	}
	installed = strings.HasPrefix(strings.TrimSpace(string(out)), "ii")
	if ok {
		aptMu.Lock()
		noticeAnswers[e.fs.root] = &noticeAnswer{stamp: stamp, at: aptNow(), installed: installed}
		aptMu.Unlock()
	}
	return installed, nil
}
