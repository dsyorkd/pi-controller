# The database

Each node keeps its state (accounts, nodes, clusters, join requests, GPIO readings) in one SQLite file, `pi-controller.db` in the data directory.

## Who can read it

The file holds agent tokens and cluster credentials, so it is private to the account that runs the controller.

- The data directory is created with mode `0700`, and the database with mode `0600`.
- On every start the controller sets `0600` on the database and on the `-wal`, `-shm` and `-journal` files beside it, so a database created by an older version is tightened too.
- Backups are written with mode `0600`.

If you copy the database somewhere (to move or inspect it), keep that mode.

## Journal mode and foreign keys

- The database runs in WAL mode with `synchronous=NORMAL`. Readers and writers no longer block each other, and a commit costs fewer SD-card syncs. A crash can lose the last few commits but cannot corrupt the file. WAL adds `pi-controller.db-wal` and `pi-controller.db-shm` beside the database: copy all three (or stop the controller first) if you copy files by hand, or use `VACUUM INTO` for a consistent copy.
- The first time a database that was still in the old journal mode is opened, it is copied once to `pi-controller.db.before-wal` (mode `0600`) before it is switched. The copy is written to `pi-controller.db.before-wal.tmp`, checked with SQLite's integrity check, and renamed only if it passes; if the copy or the check fails, the temporary file is removed and the controller does not start (the database is left as it was), so a half-written copy is never mistaken for the backup. That copy is never overwritten and can be deleted once you are happy with the new mode.
- Foreign keys are enforced, so a cluster or node cannot be left pointing at rows that were deleted. If an older database already contains rows that point at nothing, the controller logs how many and leaves enforcement off until they are cleaned up, rather than failing every write on those tables.

## Logging

Queries are logged only at the `debug` level. A lookup that finds nothing (an unknown user name at sign-in, for example) is not logged as an error, because the statement would repeat what was typed.

## GPIO readings

GPIO history is trimmed, and it holds changes only.

- A read of a pin stores a row only when the value differs from the last stored one (over REST and gRPC). Writes always store a row.
- `gpio.retention_period` (default `24h`) says how long readings are kept. The controller deletes older ones when it starts and then every hour, in batches of 1000 so the database is never held for long, and it logs how many the first pass removed and the cutoff it used.
- Each device always keeps its newest reading, however old, so a pin that has held its value for a week still has a last value in its history.
- Set `gpio.retention_period: "0"` to keep everything. A value that is not a duration (such as `24h` or `168h`) stops the controller at start.
