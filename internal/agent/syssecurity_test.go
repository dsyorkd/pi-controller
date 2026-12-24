package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func secNode(t *testing.T, bins []string, cmds map[string]string) sysEnv {
	t.Helper()
	e := fakeEnv(t, bins, cmds)
	root := e.fs.root
	writeFile(t, root, "etc/passwd", "root:x:0:0:root:/root:/bin/bash\npi:x:1000:1000::/home/pi:/bin/bash\ntoor:x:0:0::/root:/bin/sh\nopen:x:1001:1001::/home/open:/bin/bash\nold:x:1002:1002::/home/old:/bin/bash\nwww:x:33:33::/var/www:/usr/sbin/nologin\n")
	writeFile(t, root, "etc/group", "root:x:0:\nsudo:x:27:pi\n")
	writeFile(t, root, "etc/shadow", "root:*:19000:0:99999:7:::\npi:$6$salt$SECRETHASH:19000:0:99999:7:::\ntoor:$6$x$ANOTHERHASH:19000:0:90:7:::\nopen::19000:0:90:7:::\nold:$6$a$b:19000:0:90:7::100:\nwww:*:19000:0:99999:7:::\n")
	writeFile(t, root, "etc/sudoers", "Defaults env_reset\n# comment\nroot ALL=(ALL:ALL) ALL\n%sudo ALL=(ALL:ALL) ALL\n")
	writeFile(t, root, "etc/sudoers.d/90-pi", "pi ALL=(ALL) NOPASSWD: ALL\n")
	writeFile(t, root, "etc/sudoers.d/91-backup", "backup ALL=(root) NOPASSWD: /usr/bin/rsync\n")
	return e
}

func TestTheSecurityViewListsSudoRulesAndWeakAccountsWithoutHashes(t *testing.T) {
	e := secNode(t, nil, nil)
	r := collectSecurity(context.Background(), e)
	assert.True(t, r.SudoKnown)
	var pi, backup bool
	for _, s := range r.SudoRules {
		if s.Who == "pi" {
			pi = true
			assert.True(t, s.Nopasswd)
			assert.True(t, s.AllCommands)
			assert.Equal(t, "/etc/sudoers.d/90-pi", s.File)
			assert.Equal(t, int32(1), s.Line)
		}
		if s.Who == "backup" {
			backup = true
			assert.True(t, s.Nopasswd)
			assert.False(t, s.AllCommands)
			assert.Equal(t, "/usr/bin/rsync", s.Commands)
		}
		assert.NotEqual(t, "Defaults", s.Who)
	}
	assert.True(t, pi && backup)

	require.True(t, r.AccountsKnown)
	states := map[string]string{}
	for _, a := range r.Accounts {
		states[a.Name] = a.State
	}
	assert.Equal(t, "empty_password", states["open"])
	assert.Equal(t, "expired", states["old"])
	assert.Equal(t, "locked", states["root"])
	assert.Equal(t, "ok", states["pi"])
	assert.NotContains(t, states, "www", "a service account with no shell is not listed")
	assert.Equal(t, "open", r.Accounts[0].Name, "the worst accounts come first")

	all := strings.Join(r.Warnings, "\n")
	assert.Contains(t, all, "open has an empty password")
	assert.Contains(t, all, "toor has user id 0")
	assert.Contains(t, all, "pi can run anything as root without a password (90-pi:1)")
	assert.NotContains(t, r.String(), "SECRETHASH", "no hash leaves the node")
	assert.NotContains(t, r.String(), "ANOTHERHASH")
}

func TestTheSecurityViewSaysWhenShadowOrSudoersCannotBeRead(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0::/root:/bin/bash\n")
	r := collectSecurity(context.Background(), e)
	assert.False(t, r.AccountsKnown)
	assert.False(t, r.SudoKnown)
	assert.Empty(t, r.Accounts)
}

func TestTheSecurityViewReadsAutomaticUpdatesPerFamily(t *testing.T) {
	e := fakeEnv(t, []string{"systemctl", "apt-config"}, map[string]string{"systemctl is-enabled apt-daily-upgrade.timer": "enabled\n", "apt-config dump": "APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n"})
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/50unattended-upgrades", "x")
	a := securityAutoUpdates(context.Background(), e)
	assert.Equal(t, "unattended-upgrades", a.Tool)
	assert.True(t, a.Enabled && a.Known)

	e = fakeEnv(t, []string{"systemctl", "apt-config"}, map[string]string{"systemctl is-enabled apt-daily-upgrade.timer": "enabled\n", "apt-config dump": "APT::Periodic::Unattended-Upgrade \"0\";\n"})
	writeFile(t, e.fs.root, "etc/apt/apt.conf.d/50unattended-upgrades", "x")
	a = securityAutoUpdates(context.Background(), e)
	assert.False(t, a.Enabled)
	assert.Contains(t, a.Detail, "does not have")

	d := fakeEnv(t, []string{"systemctl"}, map[string]string{"systemctl is-enabled dnf-automatic.timer": "disabled\n", "systemctl is-enabled dnf-automatic-install.timer": "disabled\n", "systemctl is-enabled dnf-automatic-notifyonly.timer": "disabled\n", "systemctl is-enabled dnf-automatic-download.timer": "disabled\n"})
	writeFile(t, d.fs.root, "etc/dnf/automatic.conf", "[commands]\nupgrade_type = security\n")
	a = securityAutoUpdates(context.Background(), d)
	assert.Equal(t, "dnf-automatic", a.Tool)
	assert.False(t, a.Enabled)
	assert.True(t, a.Known)

	none := securityAutoUpdates(context.Background(), fakeEnv(t, nil, nil))
	assert.Equal(t, "none", none.Tool)
}

func TestTheSecurityViewCountsFailedLoginsFromTheJournalWithoutPasswords(t *testing.T) {
	var lines []string
	for i := 0; i < 3; i++ {
		lines = append(lines, "2026-12-24T10:00:0"+string(rune('0'+i))+"+0000 pi sshd[1]: Failed password for invalid user admin from 203.0.113.9 port 4000 ssh2")
	}
	lines = append(lines, "2026-12-24T10:01:00+0000 pi sshd[2]: Failed publickey for root from 198.51.100.2 port 5 ssh2", "2026-12-24T10:02:00+0000 pi sshd[3]: Invalid user x\x1b[31my from not-an-ip", "unrelated line")
	e := fakeEnv(t, []string{"journalctl"}, map[string]string{"journalctl -t sshd --since -24hours --no-pager -o short-iso -n 5000": strings.Join(lines, "\n")})
	l := securityLogins(context.Background(), e)
	require.True(t, l.Known)
	assert.Equal(t, int32(5), l.Total)
	require.NotEmpty(t, l.Top)
	assert.Equal(t, "admin", l.Top[0].User)
	assert.Equal(t, "203.0.113.9", l.Top[0].Source)
	assert.Equal(t, int32(3), l.Top[0].Count)
	for _, f := range l.Top {
		assert.NotContains(t, f.User, "\x1b", "control characters are dropped")
	}

	none := securityLogins(context.Background(), fakeEnv(t, nil, nil))
	assert.False(t, none.Known)
	assert.NotEmpty(t, none.Detail)
}

func TestTheSecurityViewReadsFail2banAndMAC(t *testing.T) {
	e := fakeEnv(t, []string{"fail2ban-client", "systemctl"}, map[string]string{
		"systemctl is-active fail2ban": "active\n",
		"fail2ban-client status":       "Status\n|- Number of jail:\t1\n`- Jail list:\tsshd\n",
		"fail2ban-client status sshd":  "|- Filter\n|  |- Currently failed:\t2\n`- Actions\n   |- Currently banned:\t1\n   `- Total banned:\t7\n",
	})
	f := securityFail2ban(context.Background(), e)
	require.True(t, f.Active && f.Known)
	require.Len(t, f.Jails, 1)
	assert.Equal(t, int32(1), f.Jails[0].CurrentlyBanned)
	assert.Equal(t, int32(7), f.Jails[0].TotalBanned)
	assert.Equal(t, int32(2), f.Jails[0].CurrentlyFailed)

	m := securityMAC(e)
	assert.Equal(t, "none", m.System)
	writeFile(t, e.fs.root, "sys/fs/selinux/enforce", "0")
	assert.Equal(t, "permissive", securityMAC(e).Mode)
	writeFile(t, e.fs.root, "sys/fs/selinux/enforce", "1")
	assert.Equal(t, "enforcing", securityMAC(e).Mode)

	a := fakeEnv(t, nil, nil)
	writeFile(t, a.fs.root, "sys/module/apparmor/parameters/enabled", "Y\n")
	writeFile(t, a.fs.root, "sys/kernel/security/apparmor/profiles", "/usr/bin/man (enforce)\nlsb_release (complain)\nping (enforce)\n")
	am := securityMAC(a)
	assert.Equal(t, "apparmor", am.System)
	assert.Equal(t, int32(2), am.ProfilesEnforce)
	assert.Equal(t, int32(1), am.ProfilesComplain)
}

func TestAFileLogInSshdsOwnFormatIsReadWhenTheJournalHasNothing(t *testing.T) {
	e := fakeEnv(t, []string{"journalctl"}, map[string]string{"journalctl -t sshd --since -24hours --no-pager -o short-iso -n 5000": "-- No entries --\n"})
	writeFile(t, e.fs.root, "var/log/auth.log", "Server listening on 0.0.0.0 port 22.\nInvalid user mallory from 127.0.0.1 port 40274\nInvalid user mallory from 127.0.0.1 port 40290\nFailed password for root from 203.0.113.7 port 22 ssh2\nMay  1 10:00:00 pi sshd[9]: Failed password for invalid user bob from 198.51.100.4 port 22 ssh2\n")
	l := securityLogins(context.Background(), e)
	require.True(t, l.Known)
	assert.Equal(t, int32(4), l.Total)
	assert.Equal(t, "mallory", l.Top[0].User)
	assert.Equal(t, int32(2), l.Top[0].Count)
}

func TestAnAccountWithOnlyAFewAllowedCommandsIsNotCalledAnAdministrator(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0::/root:/bin/bash\npi:x:1000:1000::/home/pi:/bin/bash\nbackup:x:1001:1001::/home/backup:/bin/bash\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:1:0:99999:7:::\npi:$6$a$b:1:0:99999:7:::\nbackup:$6$a$b:1:0:99999:7:::\n")
	r := collectSecurity(context.Background(), e)
	sudo := map[string]bool{}
	for _, a := range r.Accounts {
		sudo[a.Name] = a.Sudo
	}
	assert.True(t, sudo["pi"])
	assert.False(t, sudo["backup"], "a rsync-only rule is not full sudo")
}

func TestASudoRuleLimitedToAnotherUserIsNotRoot(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0::/root:/bin/bash\ndba:x:1000:1000::/home/dba:/bin/bash\nops:x:1001:1001::/home/ops:/bin/bash\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:1:0:99999:7:::\ndba:$6$a$b:1:0:99999:7:::\nops:$6$a$b:1:0:99999:7:::\n")
	writeFile(t, e.fs.root, "etc/sudoers.d/90-pi", "dba ALL=(postgres) NOPASSWD: ALL\nops ALL=(root) NOPASSWD: ALL\n")
	writeFile(t, e.fs.root, "etc/sudoers.d/91-backup", "")
	r := collectSecurity(context.Background(), e)
	got := map[string]*bool{}
	for _, a := range r.Accounts {
		v := a.Sudo
		got[a.Name] = &v
	}
	assert.False(t, *got["dba"], "(postgres) is not root")
	assert.True(t, *got["ops"])
	all := strings.Join(r.Warnings, "|")
	assert.NotContains(t, all, "dba can run anything")
	assert.Contains(t, all, "ops can run anything")
}

func TestLimitedSudoIsMarkedBecauseSomeToolsGiveARootShell(t *testing.T) {
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/passwd", "root:x:0:0::/root:/bin/bash\nbackup:x:1001:1001::/home/backup:/bin/bash\nplain:x:1002:1002::/home/plain:/bin/bash\n")
	writeFile(t, e.fs.root, "etc/shadow", "root:*:1:0:99999:7:::\nbackup:$6$a$b:1:0:99999:7:::\nplain:$6$a$b:1:0:99999:7:::\n")
	r := collectSecurity(context.Background(), e)
	for _, a := range r.Accounts {
		switch a.Name {
		case "backup":
			assert.False(t, a.Sudo)
			assert.True(t, a.LimitedSudo)
			assert.Contains(t, a.Note, "may still allow full root access")
		case "plain":
			assert.False(t, a.LimitedSudo)
		}
	}
}

func TestSudoersThePageCannotFullyReadIsSaidToBeIncomplete(t *testing.T) {
	for name, body := range map[string]string{
		"alias":      "User_Alias ADMINS = alice\nADMINS ALL=(ALL) ALL\n",
		"cmnd alias": "Cmnd_Alias PKG = /usr/bin/apt\nalice ALL=(ALL) PKG\n",
		"include":    "@include /etc/sudoers.extra\n",
		"hash":       "#include /etc/sudoers.extra\n",
		"other dir":  "@includedir /opt/sudoers.d\n",
	} {
		e := secNode(t, nil, nil)
		writeFile(t, e.fs.root, "etc/sudoers", body)
		r := collectSecurity(context.Background(), e)
		assert.False(t, r.SudoKnown, name)
		assert.NotEmpty(t, r.SudoDetail, name)
	}
	e := secNode(t, nil, nil)
	writeFile(t, e.fs.root, "etc/sudoers", "Defaults env_reset\n@includedir /etc/sudoers.d\n#includedir /etc/sudoers.d\n# User_Alias X = y\n%sudo ALL=(ALL:ALL) ALL\n")
	r := collectSecurity(context.Background(), e)
	assert.True(t, r.SudoKnown, r.SudoDetail)
}

func TestAZoneInASourceAddressAndAForgedUserNameDoNotPassAsRealLogins(t *testing.T) {
	forged := "Invalid user x Failed password for root from 6.6.6.6 port 1 from 7.7.7.7 port 2"
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "var/log/auth.log", "May  1 10:00:00 pi sshd[9]: Failed password for bob from fe80::1%evil-zone-text port 22 ssh2\nMay  1 10:00:01 pi sshd[9]: "+forged+"\nsomething said: Failed password for root from 8.8.8.8 port 22 ssh2\n")
	l := securityLogins(context.Background(), e)
	require.True(t, l.Known)
	assert.Equal(t, int32(1), l.Total, "only the real line counts; the forged name and the text inside another line do not")
	assert.Equal(t, "fe80::1", l.Top[0].Source, "the zone is dropped")
	for _, f := range l.Top {
		assert.NotContains(t, f.Source, "evil")
		assert.NotEqual(t, "6.6.6.6", f.Source)
		assert.NotEqual(t, "8.8.8.8", f.Source)
	}
}
