# The database

Each node keeps its state (accounts, nodes, clusters, join requests, GPIO readings) in one SQLite file, `pi-controller.db` in the data directory.

## Who can read it

The file holds agent tokens and cluster credentials, so it is private to the account that runs the controller.

- The data directory is created with mode `0700`, and the database with mode `0600`.
- On every start the controller sets `0600` on the database and on the `-wal`, `-shm` and `-journal` files beside it, so a database created by an older version is tightened too.
- Backups are written with mode `0600`.

If you copy the database somewhere (to move or inspect it), keep that mode.

## Sealed secrets

Agent tokens, K3s join tokens, kubeconfigs and the agent token a join request holds are stored sealed in the database, with the key in `secrets.key` beside it (mode `0600`). A copy of the database file alone does not reveal them. A copy of the whole data folder does, and so does a compromised node: this protects database copies and backups, not a machine that is already taken over.

- **Back up `secrets.key` separately**, with the same care as the fleet secret. The database copies the controller makes never include it.
- **The first start after upgrading** takes a checked copy of the database, `backups/pre-seal-<time>.db`, then seals what was stored in plain text. If the copy cannot be made, nothing is sealed that time. That copy holds the secrets in plain text: it is removed after 14 days (checked at start and once a day), or at once with `pi secrets delete-copies`. Older backups of the database also still hold plain text; delete them, or enrol the nodes again to get new tokens.
- **A key that is missing or does not match** stops the controller at start, with the file named and the ways out: put the right file back, or run `pi secrets reset --i-understand`. It never makes a new key when sealed values exist. `reset` keeps every row, blanks the sealed secrets and moves the old key aside; enrol each node again (Replace) afterwards.
- **One value that cannot be opened** (a damaged row) does not stop the controller. The node or cluster is listed with `secret_unreadable`, nothing is sent to that node's agent, and the log names the row.
- **Going back to an older build** needs `pi secrets unseal --yes` first, with the controller stopped, because older builds cannot read sealed values.
- **With shared fleet data (replication) on**, each node still seals its own rows with its own `secrets.key`, which is the same file on every serving node. The secrets inside the shared records (the log and its snapshots in the `raft` folder) are sealed too, with a key derived from the fleet secret file, so a copy of the log without that file does not reveal them. A node that joins starts without a key of its own and seals locally only once it has taken over the fleet's; secrets that arrive meanwhile are kept as the fleet's sealed text and are sealed locally right after. A turned-on fleet needs a fleet secret of at least 16 characters on every node (`pi fleet secret` makes one). `pi secrets unseal` also opens values sealed for the fleet.
- Anyone who holds both the fleet secret file and a copy of the log can read it, and so can every node. There is no way yet to change the fleet secret on a running fleet, so a node removed from the fleet still holds a working copy of it: treat that as a reason not to turn shared fleet data on until it is built.
- The fleet secret can now be kept as several generations (a `.keys` file beside the secret file): the current one seals, the older ones only open what was sealed before, in gossip, the replicated records, the shared secrets and the certificate authority's key. This is the groundwork for changing the secret on a running fleet. The steps for it run inside the controller (revoke, prepare, switch, snapshot, retire, one acknowledgement per member), but no command starts one yet, so nothing makes a second generation today. `pi fleet secret show` and `status` say which generations a node holds and never print them; `export` prints the current one and writes a line to `fleet-secret-audit.log`. A damaged `.keys` file stops the node from starting shared fleet data and is never replaced by the secret file. With shared fleet data on, each member also makes a key of its own for receiving secrets sealed to it (the `member-key` folder in the data folder) and publishes the public half as the setting `fleet.member.key.<node id>`. The leader refuses that record, and the ones a change of secret will use, from any member but the one they are about. A `.keys` file that other users can read is refused for shared fleet data, as the secret file is.
- Rotating the key is not built yet.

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
