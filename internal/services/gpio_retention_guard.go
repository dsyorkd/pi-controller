package services

import "time"

// retentionWatchEvery is how often the guard compares the wall clock with the steady one.
const retentionWatchEvery = time.Minute

// retentionStepSlack is how far the two clocks may drift apart between two looks before it counts as a step.
const retentionStepSlack = time.Minute

// retentionStartQuiet is how long after start nothing is trimmed: long enough for a normal time sync, so a clock
// that is wrong at start (and steps a few minutes later) never decides what is old.
const retentionStartQuiet = 15 * time.Minute

// retentionQuietKey is the setting that keeps a pause across a restart (the wall time it ends, RFC 3339).
const retentionQuietKey = "gpio.retention.quiet_until"

// steadyClock returns the time since now on the process's monotonic clock.
func steadyClock() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// retentionGuard keeps readings from being deleted because of a clock step. A Pi without a battery clock can stamp
// readings with a date weeks old and then step to the right one: those readings then look older than the retention
// period though they were taken minutes ago, and a trim would delete them for good. Nothing is trimmed for a short
// quiet period after start, and once a step is seen (the wall clock moved by a different amount than the steady one)
// nothing is trimmed for one retention period, by which time every reading stamped before the step really is that
// old. That pause is saved, so a restart keeps it. A late trim does no harm.
type retentionGuard struct {
	retention time.Duration
	wall      func() time.Time
	mono      func() time.Duration
	save      func(until time.Time) // called with the wall time a new pause ends; may be nil

	lastWall  time.Time
	lastMono  time.Duration
	quietTill time.Duration // steady-clock reading before which nothing is trimmed
}

// newRetentionGuard starts the guard with a quiet period of startQuiet, extended to the end of a pause saved by an
// earlier run (saved, zero when there is none). A saved time further ahead than one retention period came from a
// wrong clock and is cut back to one period from now, so trimming cannot stop for years.
func newRetentionGuard(retention time.Duration, wall func() time.Time, mono func() time.Duration, startQuiet time.Duration, saved time.Time) *retentionGuard {
	g := &retentionGuard{retention: retention, wall: wall, mono: mono, lastWall: wall(), lastMono: mono()}
	g.quietTill = g.lastMono + startQuiet
	if saved.IsZero() {
		return g
	}
	left := min(saved.Sub(g.lastWall), retention)
	if left > 0 && g.lastMono+left > g.quietTill {
		g.quietTill = g.lastMono + left
	}
	return g
}

// observe compares how far the wall clock and the steady clock moved since the last look.
func (g *retentionGuard) observe() {
	wall, mono := g.wall(), g.mono()
	moved, steady := wall.Sub(g.lastWall), mono-g.lastMono
	if moved-steady > retentionStepSlack || steady-moved > retentionStepSlack {
		g.quietTill = mono + g.retention
		if g.save != nil {
			g.save(wall.Add(g.retention))
		}
	}
	g.lastWall, g.lastMono = wall, mono
}

// safe says whether a trim may run now.
func (g *retentionGuard) safe() bool { return g.mono() >= g.quietTill }

// wait says how long trimming is held back from now.
func (g *retentionGuard) wait() time.Duration { return max(g.quietTill-g.mono(), 0) }
