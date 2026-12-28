package agent

import (
	"context"
	"time"
)

// viewDeadline is how long one read-only view may take in all. The views run several commands one after another,
// each allowed its own time, and a dead network disk or a hung tool can hold a command far past that; the inventory
// has its own 30 seconds, and the views that shell out to many tools share this one. A variable so a test can shorten it.
var viewDeadline = 30 * time.Second

// withViewDeadline gives a view its one overall deadline.
func withViewDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, viewDeadline)
}

// timeRanOut says the view's deadline (or the caller's) has passed, so the rest of the work is skipped and reported.
func timeRanOut(ctx context.Context) bool { return ctx.Err() != nil }
