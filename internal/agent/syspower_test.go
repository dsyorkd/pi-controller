package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// powerNode is a node whose units are active or not and whose commands are recorded.
func powerNode(t *testing.T, active ...string) (sysEnv, *[]string, *sync.Mutex) {
	t.Helper()
	e := fakeEnv(t, []string{"systemctl", "loginctl", "systemd-detect-virt"}, nil)
	writeFile(t, e.fs.root, "proc/sys/kernel/random/boot_id", "boot-1\n")
	var mu sync.Mutex
	var log []string
	act := map[string]bool{}
	for _, a := range active {
		act[a] = true
	}
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		key := name + " " + strings.Join(args, " ")
		log = append(log, key)
		switch {
		case name == "systemctl" && args[0] == "is-active":
			if act[args[1]] {
				return []byte("active\n"), nil
			}
			return []byte("inactive\n"), nil
		case name == "loginctl":
			return []byte("2 1000 alice seat0\n"), nil
		case name == "systemd-detect-virt":
			return []byte("none\n"), nil
		case name == "systemctl":
			return nil, nil
		}
		return nil, nil
	}
	changeInFlightOld := changeInFlight
	changeInFlight = func() string { return "" }
	t.Cleanup(func() { changeInFlight = changeInFlightOld })
	powerDelay = 0
	t.Cleanup(func() { powerDelay = 3 * time.Second; clearPowerPending() })
	return e, &log, &mu
}

// dg is the digest of the plan the person read.
func dg(t *testing.T, e sysEnv, action string) string {
	t.Helper()
	p, err := planPower(context.Background(), e, action)
	require.NoError(t, err)
	return p.Digest
}

func TestAPlanNamesWhatTheNodeIsRunning(t *testing.T) {
	e, _, _ := powerNode(t, "k3s", "pi-controller", "docker", "nfs-server")
	p, err := planPower(context.Background(), e, "reboot")
	require.NoError(t, err)
	assert.Empty(t, p.Refused)
	assert.Equal(t, "boot-1", p.BootId)
	all := strings.Join(p.Warnings, "|")
	for _, want := range []string{"K3s server", "only server", "Pi Controller itself", "docker", "nfs-server", "1 login session"} {
		assert.Contains(t, all, want)
	}
	assert.Equal(t, "yes", p.ComesBack)
	assert.False(t, p.NeedsHostname)
}

func TestAShutdownNeedsTheNodesNameAndSaysItMayNotComeBack(t *testing.T) {
	e, log, mu := powerNode(t)
	writeFile(t, e.fs.root, "proc/device-tree/model", "Raspberry Pi 4 Model B")
	p, err := planPower(context.Background(), e, "shutdown")
	require.NoError(t, err)
	assert.True(t, p.NeedsHostname)
	assert.Equal(t, "pi-04", p.Hostname)
	assert.Equal(t, "no", p.ComesBack)
	assert.Contains(t, p.ComesBackDetail, "Raspberry Pi")

	for _, typed := range []string{"", "pi-05", "PI-04"} {
		_, err := applyPower(context.Background(), e, &pb.PowerRequest{Action: "shutdown", ConfirmHostname: typed, Acknowledge: true, PlanDigest: dg(t, e, "shutdown")})
		require.Error(t, err, typed)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	assert.NotContains(t, strings.Join(*log, "\n"), "poweroff")
	mu.Unlock()

	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "shutdown", ConfirmHostname: "pi-04", Acknowledge: true, PlanDigest: dg(t, e, "shutdown")})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(strings.Join(*log, "\n"), "systemctl poweroff")
	}, time.Second, 5*time.Millisecond)
}

func TestARebootNeedsTheWarningsAcknowledgedAndRunsOnce(t *testing.T) {
	e, log, mu := powerNode(t, "k3s-agent")
	_, err := applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot"})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))

	st, err := applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.NoError(t, err)
	assert.Equal(t, "boot-1", st.BootId)
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.Error(t, err, "a second request while one is scheduled is refused")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(strings.Join(*log, "\n"), "systemctl reboot")
	}, time.Second, 5*time.Millisecond)
	mu.Lock()
	assert.Equal(t, 1, strings.Count(strings.Join(*log, "\n"), "systemctl reboot"))
	mu.Unlock()
}

func TestARestartIsRefusedWhileAnInstallOrAChangeIsRunning(t *testing.T) {
	e, log, _ := powerNode(t)
	changeInFlight = func() string {
		return "a settings change (Change the network) is still waiting to be confirmed or rolled back"
	}
	p, err := planPower(context.Background(), e, "reboot")
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "waiting to be confirmed")
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.Error(t, err)

	changeInFlight = func() string { return "" }
	writeFile(t, e.fs.root, "var/lib/pacman/db.lck", "")
	e.has = func(b string) bool { return b == "systemctl" || b == "pacman" }
	p, err = planPower(context.Background(), e, "reboot")
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "another package manager is running")
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.Error(t, err)
	time.Sleep(20 * time.Millisecond)
	assert.NotContains(t, strings.Join(*log, "\n"), "systemctl reboot")
}

func TestAnUnknownActionAndAMissingSystemctlAreRefused(t *testing.T) {
	e, _, _ := powerNode(t)
	_, err := planPower(context.Background(), e, "hibernate")
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	e.has = func(string) bool { return false }
	p, err := planPower(context.Background(), e, "reboot")
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "systemctl is not available")
}

func TestAFailedRestartCommandAllowsANewRequest(t *testing.T) {
	e, _, _ := powerNode(t)
	base := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && args[0] == "reboot" {
			return []byte("Failed to reboot system via logind"), assert.AnError
		}
		return base(ctx, name, args...)
	}
	_, err := applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.NoError(t, err)
	require.Eventually(t, func() bool { powerMu.Lock(); defer powerMu.Unlock(); return powerPending == "" }, time.Second, 5*time.Millisecond)
}

func TestARestartIsRefusedWhileAnInstallerRunsAndAnInstallerWhileARestartIsPending(t *testing.T) {
	e, log, _ := powerNode(t)
	done, err := beginInstaller()
	require.NoError(t, err)
	p, err := planPower(context.Background(), e, "reboot")
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "install is running")
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: p.Digest})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	time.Sleep(20 * time.Millisecond)
	assert.NotContains(t, strings.Join(*log, "\n"), "systemctl reboot")
	assert.False(t, powerFlag.Load(), "a refused request leaves nothing pending")
	done()

	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.NoError(t, err)
	_, err = beginInstaller()
	require.ErrorIs(t, err, errPowerPending, "an installer cannot start once a restart is scheduled")
	assert.Zero(t, installersRunning())

	// systemctl said yes but the node never went down: the block lifts by itself.
	old := powerPendingTTL
	powerPendingTTL = 10 * time.Millisecond
	defer func() { powerPendingTTL = old }()
	clearPowerPending()
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		d, err := beginInstaller()
		if err == nil {
			d()
		}
		return err == nil
	}, time.Second, 10*time.Millisecond)
}

func TestAnAcknowledgementOnlyCoversThePlanThePersonRead(t *testing.T) {
	e, log, _ := powerNode(t)
	seen := dg(t, e, "reboot")
	// K3s starts on the node after the plan was shown.
	base := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && len(args) == 2 && args[0] == "is-active" && args[1] == "k3s" {
			return []byte("active\n"), nil
		}
		return base(ctx, name, args...)
	}
	_, err := applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: seen})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "read the plan again")
	// An acknowledgement with no digest never counts when there are warnings.
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true})
	require.Error(t, err)
	time.Sleep(20 * time.Millisecond)
	assert.NotContains(t, strings.Join(*log, "\n"), "systemctl reboot")
	// Reading the new plan and acknowledging it goes through.
	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.NoError(t, err)
}

func TestARestartIsRefusedWhileADiskIsBeingFormattedAndAFormatWhileARestartIsPending(t *testing.T) {
	e, log, _ := powerNode(t)
	formatMu.Lock()
	formatting = "/dev/sdb"
	formatMu.Unlock()
	p, err := planPower(context.Background(), e, "reboot")
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "is being formatted")
	formatMu.Lock()
	formatting = ""
	formatMu.Unlock()

	_, err = applyPower(context.Background(), e, &pb.PowerRequest{Action: "reboot", Acknowledge: true, PlanDigest: dg(t, e, "reboot")})
	require.NoError(t, err)
	assert.Equal(t, "reboot", restartPending(), "a disk plan sees the restart that is about to start")
	_ = log
}
