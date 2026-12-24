package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

const timerShow = `Id=backup.timer
Description=Nightly backup
Unit=backup.service
UnitFileState=enabled
ActiveState=active
NextElapseUSecRealtime=@1798000000
LastTriggerUSec=@1797900000

Id=apt-daily.timer
Description=Daily apt
Unit=apt-daily.service
UnitFileState=static
ActiveState=active
NextElapseUSecRealtime=@1797950000
LastTriggerUSec=

Id=old.timer
Description=Never again
Unit=old.service
UnitFileState=disabled
ActiveState=inactive
NextElapseUSecRealtime=
LastTriggerUSec=
`

func jobsNode(t *testing.T) sysEnv {
	t.Helper()
	show := "systemctl show --timestamp=unix --property=" + timerShowProp + " apt-daily.timer backup.timer old.timer"
	e := fakeEnv(t, []string{"systemctl"}, map[string]string{
		"systemctl list-units --type=timer --all --no-legend --plain --no-pager": "backup.timer loaded active waiting Nightly backup\napt-daily.timer loaded active waiting Daily apt\n",
		"systemctl list-unit-files --type=timer --no-legend --plain --no-pager":  "backup.timer enabled enabled\napt-daily.timer static -\nold.timer disabled enabled\nweird name.timer enabled\n",
		show: timerShow,
	})
	root := e.fs.root
	writeFile(t, root, "etc/crontab", "SHELL=/bin/sh\nPATH=/usr/bin\n# m h dom mon dow user command\n17 *\t* * *\troot    cd / && run-parts --report /etc/cron.hourly\n@reboot root /usr/local/bin/on-boot\nbad line\n")
	writeFile(t, root, "etc/cron.d/backup", "MAILTO=me\n0 3 * * 1 pi /home/pi/backup.sh --password=hunter2\n")
	writeFile(t, root, "etc/cron.d/.hidden", "* * * * * root /bin/true\n")
	writeFile(t, root, "etc/cron.d/backup.dpkg-old", "* * * * * root /bin/true\n")
	writeFile(t, root, "var/spool/cron/crontabs/pi", "*/5 * * * * /home/pi/tick\n")
	writeFile(t, root, "etc/cron.daily/logrotate", "")
	writeFile(t, root, "etc/cron.daily/.placeholder", "")
	writeFile(t, root, "etc/cron.weekly/man-db", "")
	require.NoError(t, os.Symlink("/etc/shadow", filepath.Join(root, "etc/cron.d/linked")))
	return e
}

func TestTheJobsViewListsTimersAndCronWithoutFollowingLinks(t *testing.T) {
	e := jobsNode(t)
	r := collectJobs(context.Background(), e)
	require.True(t, r.TimersKnown)
	require.True(t, r.CronKnown)
	require.Len(t, r.Timers, 3, "a name that is not a timer unit is ignored")
	assert.Equal(t, "apt-daily.timer", r.Timers[0].Unit, "the soonest first")
	assert.Equal(t, "backup.timer", r.Timers[1].Unit)
	assert.EqualValues(t, 1798000000, r.Timers[1].NextUnix)
	assert.EqualValues(t, 1797900000, r.Timers[1].LastUnix)
	assert.Equal(t, "backup.service", r.Timers[1].Activates)
	assert.Equal(t, "old.timer", r.Timers[2].Unit, "one that will not run again last")
	assert.Zero(t, r.Timers[2].NextUnix)
	assert.Equal(t, "disabled", r.Timers[2].Enabled)

	var cmds []string
	for _, c := range r.Cron {
		cmds = append(cmds, c.File+"|"+c.Schedule+"|"+c.User+"|"+c.Command)
	}
	all := strings.Join(cmds, "\n")
	assert.Contains(t, all, "/etc/crontab|17 * * * *|root|cd / && run-parts --report /etc/cron.hourly")
	assert.Contains(t, all, "/etc/crontab|@reboot|root|/usr/local/bin/on-boot")
	assert.Contains(t, all, "/etc/cron.d/backup|0 3 * * 1|pi|/home/pi/backup.sh")
	assert.Contains(t, all, "|*/5 * * * *|pi|/home/pi/tick")
	assert.NotContains(t, all, "SHELL", "variables are not jobs")
	assert.NotContains(t, all, "bad line")
	assert.NotContains(t, all, ".hidden")
	assert.NotContains(t, all, "dpkg-old")
	assert.NotContains(t, all, "linked", "a link is never followed")
	for _, c := range r.Cron {
		if c.File == "/etc/cron.d/backup" {
			assert.EqualValues(t, 2, c.Line)
		}
		if strings.Contains(c.File, "spool") {
			assert.True(t, c.UserCrontab)
		}
	}
	require.Len(t, r.Periodic, 2)
	assert.Equal(t, "daily", r.Periodic[0].Folder)
	assert.Equal(t, []string{"logrotate"}, r.Periodic[0].Scripts)
}

func TestJobsSaySoWhenThereIsNoSystemdOrNoCron(t *testing.T) {
	e := fakeEnv(t, nil, map[string]string{})
	r := collectJobs(context.Background(), e)
	assert.False(t, r.TimersKnown)
	assert.False(t, r.CronKnown)
	assert.Contains(t, strings.Join(r.Warnings, "|"), "systemd is not on this node")
	assert.Contains(t, strings.Join(r.Warnings, "|"), "no cron files")
}

func TestAnOlderSystemdWithoutTimestampsStillListsTheTimersWithoutTimes(t *testing.T) {
	e := jobsNode(t)
	run := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		for _, a := range args {
			if a == "--timestamp=unix" {
				return nil, os.ErrInvalid
			}
		}
		if len(args) > 0 && args[0] == "show" {
			return []byte(strings.ReplaceAll(strings.ReplaceAll(timerShow, "@1798000000", "Fri 2026-12-25 00:00:00 UTC"), "@1797900000", "Thu 2026-12-24 00:00:00 UTC")), nil
		}
		return run(ctx, name, args...)
	}
	r := collectJobs(context.Background(), e)
	require.True(t, r.TimersKnown)
	for _, tm := range r.Timers {
		if tm.Unit == "backup.timer" {
			assert.Zero(t, tm.NextUnix, "a date in words is not guessed at")
		}
	}
	assert.Contains(t, strings.Join(r.Warnings, "|"), "too old")
}

func TestOnlyRealCrontabLinesAreJobs(t *testing.T) {
	var got []*pb.JobCron
	cronLines([]byte("# x\n\n* * * * *\nMAILTO=a\n* * * * * root\n1 2 3 4 5 root cmd\n@daily root c2\n"), "f", true, false, func(j *pb.JobCron) bool { got = append(got, j); return true })
	require.Len(t, got, 2)
	assert.Equal(t, "cmd", got[0].Command)
	assert.Equal(t, "@daily", got[1].Schedule)
}
