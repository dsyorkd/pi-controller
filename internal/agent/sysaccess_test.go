package agent

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type accessExit int

func (e accessExit) Error() string { return "exit status " + strconv.Itoa(int(e)) }

func selinuxEnv(t *testing.T, mode, config string, cmds map[string]string) sysEnv {
	e := fakeEnv(t, []string{"getsebool", "ausearch", "semanage"}, cmds)
	writeFile(t, e.fs.root, "var/log/audit/audit.log", "")
	writeFile(t, e.fs.root, "proc/stat", "cpu 1 2 3\nbtime "+strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)+"\n")
	writeFile(t, e.fs.root, "sys/fs/selinux/enforce", mode+"\n")
	writeFile(t, e.fs.root, "sys/kernel/security/lsm", "lockdown,capability,selinux\n")
	writeFile(t, e.fs.root, "etc/selinux/config", "# comment\nSELINUX="+config+"\nSELINUXTYPE=targeted\n")
	return e
}

const denialLine = `type=AVC msg=audit(1735100000.123:456): avc:  denied  { name_bind } for  pid=812 comm="sshd" src=2222 scontext=system_u:system_r:sshd_t:s0 tcontext=system_u:object_r:unreserved_port_t:s0 tclass=tcp_socket permissive=0`

func TestSelinuxShowsModeConfigBooleansDenialsAndLocalPorts(t *testing.T) {
	e := selinuxEnv(t, "1", "permissive", map[string]string{
		"getsebool -a": "httpd_can_network_connect --> off\nssh_sysadm_login --> on\nnot a boolean line\n",
		"ausearch -m AVC,USER_AVC -ts boot --raw": denialLine + "\nother noise\n" + denialLine + "\n",
		"semanage port -l -C":                     "SELinux Port Type              Proto    Port Number\n\nssh_port_t                     tcp      2222\n",
	})
	r := collectAccessControl(context.Background(), e)
	assert.Equal(t, "selinux", r.Active)
	assert.Equal(t, []string{"lockdown", "capability", "selinux"}, r.Lsms)
	s := r.Selinux
	assert.True(t, s.Present)
	assert.Equal(t, "enforcing", s.Mode)
	assert.Equal(t, "permissive", s.ConfigMode)
	assert.Equal(t, "targeted", s.PolicyType)
	require.True(t, s.BooleansKnown)
	require.Len(t, s.Booleans, 2)
	assert.Equal(t, "httpd_can_network_connect", s.Booleans[0].Name)
	assert.False(t, s.Booleans[0].On)
	assert.True(t, s.Booleans[1].On)
	require.True(t, s.DenialsKnown)
	assert.EqualValues(t, 2, s.DenialCount)
	assert.Contains(t, s.RecentDenials[0], "name_bind")
	require.True(t, s.PortsKnown)
	require.Len(t, s.LocalPorts, 1)
	assert.Equal(t, "ssh_port_t", s.LocalPorts[0].Label)
	assert.Equal(t, "2222", s.LocalPorts[0].Ports)
	assert.Contains(t, strings.Join(r.Warnings, " "), "sets permissive for the next boot")
}

func TestOnlyTheLastTenDenialsAreKeptButAllAreCounted(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 25; i++ {
		b.WriteString(strings.Replace(denialLine, "pid=812", "pid="+strconv.Itoa(1000+i), 1) + "\n")
	}
	e := selinuxEnv(t, "0", "permissive", map[string]string{"ausearch -m AVC,USER_AVC -ts boot --raw": b.String()})
	s := collectSelinux(context.Background(), e)
	assert.EqualValues(t, 25, s.DenialCount)
	require.Len(t, s.RecentDenials, 10)
	assert.Contains(t, s.RecentDenials[9], "pid=1024")
}

func TestNoDenialsIsAnAnswerAndAnAuditToolThatFailsIsNot(t *testing.T) {
	e := selinuxEnv(t, "1", "enforcing", nil)
	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "ausearch" {
			return []byte("<no matches>\n"), accessExit(1)
		}
		return nil, os.ErrNotExist
	}
	s := collectSelinux(context.Background(), e)
	assert.True(t, s.DenialsKnown)
	assert.EqualValues(t, 0, s.DenialCount)

	e.run = func(_ context.Context, name string, _ ...string) ([]byte, error) { return nil, accessExit(10) }
	s = collectSelinux(context.Background(), e)
	assert.False(t, s.DenialsKnown, "a failure is not 'no denials'")
	assert.False(t, s.BooleansKnown)
	assert.False(t, s.PortsKnown)
}

func TestWithoutAnAuditLogAnEmptyAnswerIsNotNoDenials(t *testing.T) {
	e := selinuxEnv(t, "1", "enforcing", map[string]string{"ausearch -m AVC,USER_AVC -ts boot --raw": ""})
	require.NoError(t, os.Remove(e.fs.root+"/var/log/audit/audit.log"))
	assert.False(t, collectSelinux(context.Background(), e).DenialsKnown)
}

func TestALogNobodyIsWritingToIsNotNoDenials(t *testing.T) {
	cmds := map[string]string{"ausearch -m AVC,USER_AVC -ts boot --raw": ""}
	// auditd stopped: the log was last written before this boot, and no live process is named.
	e := selinuxEnv(t, "1", "enforcing", cmds)
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(e.fs.root+"/var/log/audit/audit.log", old, old))
	r := collectAccessControl(context.Background(), e)
	assert.False(t, r.Selinux.DenialsKnown)
	assert.Contains(t, strings.Join(r.Warnings, " "), "audit log is not being written")

	// A pid file naming a live process is enough, even for a log that is quiet.
	writeFile(t, e.fs.root, "run/auditd.pid", "812\n")
	require.NoError(t, os.MkdirAll(e.fs.root+"/proc/812", 0o755))
	assert.True(t, collectSelinux(context.Background(), e).DenialsKnown)

	// A pid file for a process that is gone is not.
	require.NoError(t, os.Remove(e.fs.root+"/proc/812"))
	assert.False(t, collectSelinux(context.Background(), e).DenialsKnown)

	// A log written since boot counts even without a pid file.
	require.NoError(t, os.Chtimes(e.fs.root+"/var/log/audit/audit.log", time.Now(), time.Now()))
	assert.True(t, collectSelinux(context.Background(), e).DenialsKnown)

	// A pid file that tries to point elsewhere is not followed.
	writeFile(t, e.fs.root, "run/auditd.pid", "../etc\n")
	require.NoError(t, os.Chtimes(e.fs.root+"/var/log/audit/audit.log", old, old))
	assert.False(t, collectSelinux(context.Background(), e).DenialsKnown)
}

func TestWhenTheTimeRunsOutNothingMoreIsStartedAndTheViewSaysSo(t *testing.T) {
	old := viewDeadline
	viewDeadline = 50 * time.Millisecond
	defer func() { viewDeadline = old }()
	e := selinuxEnv(t, "1", "enforcing", nil)
	calls := 0
	e.run = func(ctx context.Context, name string, _ ...string) ([]byte, error) {
		calls++
		<-ctx.Done() // a tool that hangs
		return nil, ctx.Err()
	}
	start := time.Now()
	r := collectAccessControl(context.Background(), e)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, 1, calls, "only the first command was started")
	assert.Contains(t, strings.Join(r.Warnings, " "), "ran out")
	assert.False(t, r.Selinux.BooleansKnown)
}

func TestHostileDenialTextIsCleaned(t *testing.T) {
	bad := strings.Replace(denialLine, `comm="sshd"`, "comm=\"ev\u202eil\nx\"", 1)
	e := selinuxEnv(t, "1", "enforcing", map[string]string{"ausearch -m AVC,USER_AVC -ts boot --raw": bad + "\n"})
	s := collectSelinux(context.Background(), e)
	require.Len(t, s.RecentDenials, 1)
	assert.NotContains(t, s.RecentDenials[0], "\u202e")
	assert.NotContains(t, s.RecentDenials[0], "\n")
}

func TestAMachineWithoutSelinuxIsDisabledAndNothingIsRunOnIt(t *testing.T) {
	e := fakeEnv(t, []string{"getsebool", "ausearch", "semanage"}, nil)
	r := collectAccessControl(context.Background(), e)
	assert.Equal(t, "none", r.Active)
	assert.False(t, r.Selinux.Present)
	assert.Equal(t, "disabled", r.Selinux.Mode)
	assert.False(t, r.LsmKnown)
}

func apparmorEnv(t *testing.T, profiles string) sysEnv {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "sys/module/apparmor/parameters/enabled", "Y\n")
	writeFile(t, e.fs.root, "sys/kernel/security/lsm", "lockdown,capability,landlock,yama,apparmor\n")
	if profiles != "" {
		writeFile(t, e.fs.root, "sys/kernel/security/apparmor/profiles", profiles)
	}
	return e
}

func TestApparmorCountsProfilesByModeFromTheKernelsOwnList(t *testing.T) {
	e := apparmorEnv(t, "/usr/bin/man (enforce)\n/usr/sbin/cupsd (complain)\nlsb_release (enforce)\n/usr/lib/foo (kill)\n")
	r := collectAccessControl(context.Background(), e)
	assert.Equal(t, "apparmor", r.Active)
	a := r.Apparmor
	require.True(t, a.Known)
	assert.EqualValues(t, 2, a.EnforceCount)
	assert.EqualValues(t, 1, a.ComplainCount)
	assert.EqualValues(t, 1, a.OtherCount)
	require.Len(t, a.Profiles, 4)
	assert.Equal(t, "/usr/bin/man", a.Profiles[0].Name)
}

func TestApparmorWithAnUnreadableListSaysSoInsteadOfShowingNothing(t *testing.T) {
	r := collectAccessControl(context.Background(), apparmorEnv(t, ""))
	assert.True(t, r.Apparmor.Present)
	assert.False(t, r.Apparmor.Known)
	assert.Contains(t, strings.Join(r.Warnings, " "), "could not be read")
}

func TestAMassiveProfileListIsCappedAndStillCounted(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 450; i++ {
		b.WriteString("p" + strconv.Itoa(i) + " (enforce)\n")
	}
	a := collectAppArmor(apparmorEnv(t, b.String()))
	assert.Len(t, a.Profiles, maxProfiles)
	assert.EqualValues(t, 450, a.EnforceCount)
	assert.True(t, a.Truncated)
}
