package storage

import (
	"context"

	"gorm.io/gorm"
)

// Durability: every connection syncs the disk on every commit (synchronous=FULL),
// so a power cut cannot undo an approval, a revocation, a password change, a used
// one-time token or a certificate change that was already reported as done.
//
// WAL with synchronous=NORMAL does not do that: a commit is only in the file's
// write-ahead log, and a power cut can lose the most recent ones.
//
// On a slow disk every synced commit costs the disk's full sync time (about 2.3 s
// on the lab controller), so writes that are cheap to lose, because the controller
// rewrites them within seconds, opt out with Relaxed. A write that is not marked
// stays durable, so a call site that is missed is slow, never unsafe.

const (
	pragmaFull   = "PRAGMA synchronous=FULL"
	pragmaNormal = "PRAGMA synchronous=NORMAL"
)

type relaxedKey struct{}

// Relaxed returns db with its writes allowed to skip the disk sync. Use it only
// for data that is re-derived or re-sent soon after a crash: last-seen times,
// agent and cluster status, a sign-in record. Never for approvals, tokens,
// revocations, credentials or anything about certificates.
func Relaxed(db *gorm.DB) *gorm.DB {
	ctx := db.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return db.WithContext(context.WithValue(ctx, relaxedKey{}, true))
}

func isRelaxed(ctx context.Context) bool {
	v, _ := ctx.Value(relaxedKey{}).(bool)
	return v
}
