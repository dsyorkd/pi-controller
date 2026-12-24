package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckServiceAction(t *testing.T) {
	assert.NoError(t, checkServiceAction("nginx.service", "restart"))
	assert.NoError(t, checkServiceAction("getty@tty1.service", "stop"))
	assert.NoError(t, checkServiceAction("ssh.service", "restart"), "restarting ssh is allowed")

	for _, bad := range []string{"", "nginx", "-rf.service", "a b.service", "a;b.service", "../x.service", "a/b.service", "$(id).service", "x.service\n"} {
		assert.Equal(t, codes.InvalidArgument, status.Code(checkServiceAction(bad, "start")), bad)
	}
	assert.Equal(t, codes.InvalidArgument, status.Code(checkServiceAction("nginx.service", "mask")))
	assert.Equal(t, codes.InvalidArgument, status.Code(checkServiceAction("nginx.service", "--now")))
	for _, u := range []string{"pi-agent.service", "ssh.service", "NetworkManager.service", "systemd-networkd.service"} {
		for _, a := range []string{"stop", "disable"} {
			assert.Equal(t, codes.FailedPrecondition, status.Code(checkServiceAction(u, a)), u+" "+a)
		}
	}
}

func systemdEnv(t *testing.T, loaded string, calls *[]string) sysEnv {
	e := fakeEnv(t, []string{"systemctl", "journalctl"}, nil)
	writeFile(t, e.fs.root, "run/systemd/system/.keep", "")
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		*calls = append(*calls, name+" "+join(args))
		if len(args) > 0 && args[0] == "show" {
			return []byte("Description=Web server\nLoadState=" + loaded + "\nActiveState=active\nSubState=running\nUnitFileState=enabled\n"), nil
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
	_, err = doServiceAction(context.Background(), systemdEnv(t, "loaded", &calls), "pi-agent.service", "stop")
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Empty(t, calls, "a refused action runs nothing")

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
