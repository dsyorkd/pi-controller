package agent

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func watchdogReq(secs int32) *pb.SystemChange {
	return &pb.SystemChange{Kind: "watchdog", WatchdogAction: "set", WatchdogSeconds: secs, AckRisk: true}
}

// watchdogNode is a systemd node with a hardware watchdog that takes 1 to 15 seconds. The fake follows daemon-reexec:
// the hardware runs while a drop-in of ours sets it.
func watchdogNode(t *testing.T, nowayout bool) *changeEnv {
	t.Helper()
	ce := newChangeEnv(t)
	root := ce.fs.root
	writeFile(t, root, "sys/class/watchdog/watchdog0/identity", "Broadcom BCM2835 Watchdog timer\n")
	writeFile(t, root, "sys/class/watchdog/watchdog0/min_timeout", "1\n")
	writeFile(t, root, "sys/class/watchdog/watchdog0/max_timeout", "15\n")
	writeFile(t, root, "sys/class/watchdog/watchdog0/timeout", "15\n")
	writeFile(t, root, "sys/class/watchdog/watchdog0/state", "inactive\n")
	writeFile(t, root, "sys/class/watchdog/watchdog0/nowayout", map[bool]string{true: "1\n", false: "0\n"}[nowayout])
	writeFile(t, root, "dev/watchdog", "")
	writeFile(t, root, "proc/self/mounts", "/dev/mmcblk0p2 / ext4 rw 0 0\n")
	inner := ce.run
	ce.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		key := strings.Join(append([]string{name}, args...), " ")
		if key == "systemctl daemon-reexec" {
			if secs, ok := watchdogOurs(ce.sysEnv); ok {
				writeFile(t, root, "sys/class/watchdog/watchdog0/state", "active\n")
				writeFile(t, root, "sys/class/watchdog/watchdog0/timeout", strconv.Itoa(int(secs))+"\n")
			} else if !nowayout {
				writeFile(t, root, "sys/class/watchdog/watchdog0/state", "inactive\n")
			}
		}
		return inner(ctx, name, args...)
	}
	return ce
}

func reexecs(ce *changeEnv) int {
	n := 0
	for _, c := range ce.commands() {
		if c == "systemctl daemon-reexec" {
			n++
		}
	}
	return n
}

func TestWatchdogRequestsAreChecked(t *testing.T) {
	ce := watchdogNode(t, false)
	for _, c := range []*pb.SystemChange{
		{Kind: "watchdog", WatchdogAction: "other"},
		watchdogReq(0), watchdogReq(9), watchdogReq(-5), watchdogReq(3601),
	} {
		_, err := watchdogChange{}.plan(context.Background(), ce.sysEnv, c)
		assert.Error(t, err, c.String())
	}
	assert.Zero(t, reexecs(ce), "nothing is run")
}

func TestWatchdogPlanWarnsAboutRestartLoopsAndNeedsTheTick(t *testing.T) {
	ce := watchdogNode(t, false)
	req := watchdogReq(15)
	req.AckRisk = false
	p, err := watchdogChange{}.plan(context.Background(), ce.sysEnv, req)
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.True(t, p.NeedsAck)
	w := strings.Join(p.Warnings, " ")
	assert.Contains(t, w, "again and again")
	assert.Contains(t, w, "shortest timeout offered is 10")
	assert.Contains(t, p.Before, "not running")
	assert.Zero(t, reexecs(ce), "a plan changes nothing")
	_, err = newChanges(t).apply(context.Background(), ce.sysEnv, req, 60)
	assert.Error(t, err, "applying without the tick is refused")
}

func TestWatchdogIsSetInOurOwnFileAndReadBack(t *testing.T) {
	ce := watchdogNode(t, false)
	c := newChanges(t)
	st, err := c.apply(context.Background(), ce.sysEnv, watchdogReq(12), 60)
	require.NoError(t, err)
	b, err := os.ReadFile(ce.fs.path(watchdogDropin))
	require.NoError(t, err)
	assert.Equal(t, "# Written by Pi Controller. Remove the watchdog from the node page to delete this file.\n[Manager]\nRuntimeWatchdogSec=12\n", string(b))
	assert.Equal(t, 1, reexecs(ce))
	require.NoError(t, watchdogChange{}.verify(context.Background(), ce.sysEnv, watchdogReq(12)))
	_, err = c.confirm(ce.sysEnv, st.ChangeId)
	require.NoError(t, err)
	info := collectWatchdog(ce.sysEnv)
	assert.True(t, info.Present && info.CanChange && info.Ours && info.Active)
	assert.EqualValues(t, 12, info.SetSeconds)
	assert.EqualValues(t, 12, info.TimeoutSeconds)
	assert.EqualValues(t, 15, info.MaxSeconds)
	p, _ := watchdogChange{}.plan(context.Background(), ce.sysEnv, watchdogReq(12))
	assert.Contains(t, p.Refused, "already set")

	// removing it takes the file away and lets the hardware stop
	_, err = c.apply(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "watchdog", WatchdogAction: "remove"}, 60)
	require.NoError(t, err)
	_, statErr := os.Stat(ce.fs.path(watchdogDropin))
	assert.True(t, os.IsNotExist(statErr))
	assert.False(t, collectWatchdog(ce.sysEnv).Active)
}

func TestAnUnconfirmedWatchdogIsPutBackAndReadAgain(t *testing.T) {
	ce := watchdogNode(t, false)
	c := newChanges(t)
	ch, err := c.apply(context.Background(), ce.sysEnv, watchdogReq(15), 1)
	require.NoError(t, err)
	assert.True(t, collectWatchdog(ce.sysEnv).Active)
	require.Eventually(t, func() bool { g, _ := c.get(ce.sysEnv, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	_, statErr := os.Stat(ce.fs.path(watchdogDropin))
	assert.True(t, os.IsNotExist(statErr), "the file is gone again")
	assert.Equal(t, 2, reexecs(ce), "systemd reads the old setting again")
	assert.False(t, collectWatchdog(ce.sysEnv).Active)
}

func TestWatchdogIsRefusedWhereItWouldBeUnsafeOrCannotWork(t *testing.T) {
	// no hardware watchdog
	bare := newChangeEnv(t)
	p, _ := watchdogChange{}.plan(context.Background(), bare.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "no hardware watchdog")
	// a node that boots from the network
	net := watchdogNode(t, false)
	writeFile(t, net.fs.root, "proc/cmdline", "root=/dev/nfs nfsroot=10.0.0.1:/x\n")
	p, _ = watchdogChange{}.plan(context.Background(), net.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "boots from the network")
	_, err := newChanges(t).apply(context.Background(), net.sysEnv, watchdogReq(15), 60)
	assert.Error(t, err)
	assert.Zero(t, reexecs(net))
	// longer than the hardware allows
	hw := watchdogNode(t, false)
	p, _ = watchdogChange{}.plan(context.Background(), hw.sysEnv, watchdogReq(60))
	assert.Contains(t, p.Refused, "at most 15 seconds")
	// another program feeds the device
	other := watchdogNode(t, false)
	inner := other.run
	other.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if strings.Join(append([]string{name}, args...), " ") == "systemctl is-active watchdog" {
			return []byte("active\n"), nil
		}
		return inner(ctx, name, args...)
	}
	p, _ = watchdogChange{}.plan(context.Background(), other.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "already feeds the watchdog")
	// a later file that sets it wins over ours
	later := watchdogNode(t, false)
	writeFile(t, later.fs.root, "etc/systemd/system.conf.d/90-site.conf", "[Manager]\nRuntimeWatchdogSec=30\n")
	p, _ = watchdogChange{}.plan(context.Background(), later.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "90-site.conf")
}

func TestAWatchdogThatCannotBeStoppedIsNotRemovedFromHere(t *testing.T) {
	ce := watchdogNode(t, true)
	_, err := newChanges(t).apply(context.Background(), ce.sysEnv, watchdogReq(15), 60)
	require.NoError(t, err)
	p, _ := watchdogChange{}.plan(context.Background(), ce.sysEnv, &pb.SystemChange{Kind: "watchdog", WatchdogAction: "remove"})
	assert.Contains(t, p.Refused, "nowayout")
	q, _ := watchdogChange{}.plan(context.Background(), ce.sysEnv, watchdogReq(14))
	assert.Contains(t, strings.Join(q.Warnings, " "), "cannot be removed from here")
}

func TestWatchdogIsRefusedWhenTheRootCannotBeFoundOrAServiceCannotBeChecked(t *testing.T) {
	// no mount list at all
	lost := watchdogNode(t, false)
	require.NoError(t, os.Remove(lost.fs.path("/proc/self/mounts")))
	p, _ := watchdogChange{}.plan(context.Background(), lost.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "could not tell where this node's root filesystem is")
	// a mount list with no root entry
	noroot := watchdogNode(t, false)
	writeFile(t, noroot.fs.root, "proc/self/mounts", "tmpfs /run tmpfs rw 0 0\n")
	p, _ = watchdogChange{}.plan(context.Background(), noroot.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "could not tell where this node's root filesystem is")
	_, err := newChanges(t).apply(context.Background(), noroot.sysEnv, watchdogReq(15), 60)
	assert.Error(t, err)
	assert.Zero(t, reexecs(noroot))
	// systemctl itself fails
	broken := watchdogNode(t, false)
	inner := broken.run
	broken.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if strings.Join(append([]string{name}, args...), " ") == "systemctl is-active watchdog" {
			return nil, fmt.Errorf("Failed to connect to bus")
		}
		return inner(ctx, name, args...)
	}
	p, _ = watchdogChange{}.plan(context.Background(), broken.sysEnv, watchdogReq(15))
	assert.Contains(t, p.Refused, "could not check whether the watchdog service is running")
}

func TestAPlanSaysWhatAnUnconfirmedChangeDoesOnAWatchdogThatCannotBeStopped(t *testing.T) {
	ce := watchdogNode(t, true)
	p, _ := watchdogChange{}.plan(context.Background(), ce.sysEnv, watchdogReq(15))
	assert.Contains(t, strings.Join(p.Warnings, " "), "restarts once after the timeout")
	normal := watchdogNode(t, false)
	p, _ = watchdogChange{}.plan(context.Background(), normal.sysEnv, watchdogReq(15))
	assert.NotContains(t, strings.Join(p.Warnings, " "), "restarts once")
}
