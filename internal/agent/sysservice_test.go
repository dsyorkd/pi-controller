package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckServiceAction(t *testing.T) {
	assert.NoError(t, checkServiceAction("nginx.service", "restart"))
	assert.NoError(t, checkServiceAction("getty@tty1.service", "stop"))
	assert.NoError(t, checkServiceAction(`dev-disk-by\x2duuid.service`, "start"), "escaped names are valid")

	for _, bad := range []string{"", "nginx", "-rf.service", "a b.service", "a;b.service", "../x.service", "a/b.service", "$(id).service", "x.service\n"} {
		assert.Equal(t, codes.InvalidArgument, status.Code(checkServiceAction(bad, "start")), bad)
	}
	assert.Equal(t, codes.InvalidArgument, status.Code(checkServiceAction("nginx.service", "mask")))
	assert.Equal(t, codes.InvalidArgument, status.Code(checkServiceAction("nginx.service", "--now")))
}

func TestGuardService(t *testing.T) {
	refused := func(names []string, action string, netboot bool) bool {
		return status.Code(guardService(names, action, netboot)) == codes.FailedPrecondition
	}
	// Anything that keeps the node reachable cannot be stopped or disabled, whatever it is called.
	for _, name := range []string{
		"pi-agent.service", "pi-controller.service", "ssh.service", "sshd.service", "NetworkManager.service", "systemd-networkd.service",
		"systemd-networkd-wait-online.service", "wpa_supplicant@wlan0.service", "ifup@eth0.service", "dbus-broker.service", "connman.service",
		"dhcpcd5.service", "dhcpcd@eth0.service", "k3s.service", "k3s-agent.service", "iscsid.service", "open-iscsi.service", "rpcbind.service",
		"systemd-resolved.service", "networking.service",
	} {
		for _, action := range []string{"stop", "disable"} {
			assert.True(t, refused([]string{name}, action, false), name+" "+action)
		}
		assert.False(t, refused([]string{name}, "start", false), name+" start is fine")
	}
	// An alias is caught by the real name behind it.
	assert.True(t, refused([]string{"secure-shell.service", "ssh.service", "secure-shell.service"}, "stop", false))
	// Ordinary units are free.
	for _, name := range []string{"nginx.service", "cups.service", "getty@tty1.service", "mariadb.service"} {
		assert.False(t, refused([]string{name}, "stop", false), name)
		assert.False(t, refused([]string{name}, "disable", false), name)
	}
	// Restarting is allowed, except what carries a network-booted node's root.
	assert.False(t, refused([]string{"ssh.service"}, "restart", false))
	assert.False(t, refused([]string{"ssh.service"}, "restart", true))
	for _, name := range []string{"iscsid.service", "open-iscsi.service", "rpcbind.service", "nfs-client.service", "rpc-statd.service",
		"systemd-networkd.service", "NetworkManager.service", "dhcpcd.service", "wpa_supplicant@wlan0.service", "multipathd.service", "remote-fs.service"} {
		assert.True(t, refused([]string{name}, "restart", true), name+" restart on a netboot node")
		assert.False(t, refused([]string{name}, "restart", false), name+" restart elsewhere")
	}
	assert.False(t, refused([]string{"nginx.service"}, "restart", true))
	err := guardService([]string{"iscsid.service"}, "restart", true)
	assert.Contains(t, err.Error(), "restarted")
}

func systemdEnv(t *testing.T, loaded string, calls *[]string) sysEnv {
	return systemdEnvNames(t, loaded, "nginx.service", "nginx.service", calls)
}

func systemdEnvNames(t *testing.T, loaded, id, names string, calls *[]string) sysEnv {
	e := fakeEnv(t, []string{"systemctl", "journalctl"}, nil)
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		*calls = append(*calls, name+" "+join(args))
		if len(args) > 0 && args[0] == "show" {
			return []byte("Id=" + id + "\nNames=" + names + "\nDescription=Web server\nLoadState=" + loaded + "\nActiveState=active\nSubState=running\nUnitFileState=enabled\n"), nil
		}
		if name == "journalctl" {
			return []byte("2026-12-24T07:00:00+0000 pi nginx[1]: started\n\n2026-12-24T07:00:01+0000 pi nginx[1]: ready\n"), nil
		}
		return nil, nil
	}
	return e
}

func join(a []string) string {
	s := ""
	for i, x := range a {
		if i > 0 {
			s += " "
		}
		s += x
	}
	return s
}

func TestDoServiceAction(t *testing.T) {
	var calls []string
	resp, err := doServiceAction(context.Background(), systemdEnv(t, "loaded", &calls), "nginx.service", "restart")
	require.NoError(t, err)
	assert.Equal(t, "running", resp.Service.SubState)
	assert.Equal(t, "enabled", resp.Service.EnabledState)
	// The unit is passed after "--" so it can never be read as an option.
	assert.Contains(t, calls, "systemctl restart -- nginx.service")

	calls = nil
	_, err = doServiceAction(context.Background(), systemdEnv(t, "not-found", &calls), "ghost.service", "start")
	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.NotContains(t, calls, "systemctl start -- ghost.service")

	calls = nil
	_, err = doServiceAction(context.Background(), systemdEnvNames(t, "loaded", "pi-agent.service", "pi-agent.service", &calls), "pi-agent.service", "stop")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.NotContains(t, strings.Join(calls, "|"), "systemctl stop", "a refused action never runs")

	_, err = doServiceAction(context.Background(), fakeEnv(t, nil, nil), "nginx.service", "start")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "no systemd")
}

func TestServiceLogs(t *testing.T) {
	var calls []string
	resp, err := serviceLogs(context.Background(), systemdEnv(t, "loaded", &calls), "nginx.service", 5000)
	require.NoError(t, err)
	assert.Len(t, resp.Lines, 2, "blank lines are dropped")
	assert.Contains(t, calls, "journalctl --unit nginx.service --lines 1000 --no-pager --output short-iso --utc")
	_, err = serviceLogs(context.Background(), systemdEnv(t, "loaded", &calls), "bad name", 10)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestDoServiceActionChecksEveryNameAndFailsClosed(t *testing.T) {
	var calls []string
	// An alias of ssh: asking for it by its alias must still be refused.
	_, err := doServiceAction(context.Background(), systemdEnvNames(t, "loaded", "ssh.service", "ssh.service sshd.service secure-shell.service", &calls), "secure-shell.service", "stop")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.NotContains(t, strings.Join(calls, "|"), "systemctl stop")

	// A template instance.
	calls = nil
	_, err = doServiceAction(context.Background(), systemdEnvNames(t, "loaded", "wpa_supplicant@wlan0.service", "wpa_supplicant@wlan0.service", &calls), "wpa_supplicant@wlan0.service", "disable")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))

	// On a node that boots from the network, restarting iscsid is refused too.
	calls = nil
	e := systemdEnvNames(t, "loaded", "iscsid.service", "iscsid.service", &calls)
	writeFile(t, e.fs.root, "proc/self/mounts", "10.0.0.9:/pi / nfs rw 0 0\n")
	_, err = doServiceAction(context.Background(), e, "iscsid.service", "restart")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.NotContains(t, strings.Join(calls, "|"), "systemctl restart")

	// If systemd cannot say what the unit is, nothing runs.
	calls = nil
	e = systemdEnv(t, "loaded", &calls)
	raw := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "show" {
			return nil, errors.New("boom")
		}
		return raw(ctx, name, args...)
	}
	_, err = doServiceAction(context.Background(), e, "nginx.service", "restart")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.NotContains(t, strings.Join(calls, "|"), "systemctl restart")
}
