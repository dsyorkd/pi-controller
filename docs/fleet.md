# Fleet membership

Nodes can find each other and show who is online using gossip
(hashicorp/memberlist). This is membership only: it tells a node which other
nodes exist, whether they serve the API and UI, and their version. Shared
records (join tokens, users, clusters) are a later step.

It is off by default. Turn it on in `/etc/pi/pi.yaml` on each node that serves
the UI:

    fleet:
      enabled: true
      port: 7946                 # TCP and UDP
      secret_file: /etc/pi/fleet.key
      seeds: ["pi-04.local"]     # optional; known nodes in the database are tried too

Put the same text in `secret_file` on every node: gossip is encrypted and
authenticated with a key derived from it, and a node with a different key is
refused. Without a `secret_file` anyone on the network can join the list, and
the server logs a warning. Such a list is not trusted: its members are never
published to DNS-SD as controllers (only this node is).

A node tries its seeds when it starts and then again, for as long as one of them is not an online member: a node
that started before its seeds, and two groups that a network split left apart, find each other again without a restart.
The tries start 10 seconds apart and get further apart (up to 5 minutes) while a seed stays missing, and they write
nothing to the log. After a long split, list at least one member of each side as a seed on every node; a seed that was
removed for good is retried now and then, so take it out of `seeds` to stop that.

`GET /api/v1/fleet/members` (viewer role) returns
`{"enabled": true, "members": [{"name", "address", "port", "online", "self", "serves", "api_port", "version"}]}`.

A node that only runs the agent joins the list too, when `fleet.enabled` is set in
its `/etc/pi/pi.yaml` with the same `secret_file`. It shows up with `serves: false`,
so the nodes that serve the UI see it is online; it is never published as a
controller. It finds the fleet through `fleet.seeds` and the control plane address
its agent reports to, and leaves the list when the agent stops.

## Shared state (replication)

Gossip only tells nodes who is up. Replication is what makes every serving node
hold the same nodes, clusters, join tokens, logins, settings and network canvas.
It is **off by default**; a single node runs exactly as before.

> **Not ready to enable yet.** Leave replication off on real nodes until the
> follow-up change to node admission and enrolment has been merged.

Records are written through a Raft group: a change goes to the leader, is
applied in the same order on every node, and each node keeps its own SQLite
database. What only a machine can know (a node's status, last seen, maintenance
state) stays local.

```yaml
fleet:
  advertise_addr: 192.168.4.12   # how other nodes reach this one
  replication:
    enabled: true
    bootstrap: true              # only on the first node
    port: 7947                   # Raft traffic
  secret_file: /etc/pi/fleet.secret   # required: protects the secrets below
```

Every node uses the same `secret_file`. The first node shares its login signing
key and its stored-secrets key (used for saved router API keys) with the fleet,
sealed under a key derived from that file, and every other node adopts them. So a
login, or a saved UniFi key, works on any serving node. Sessions on a joining node
end once it adopts the fleet's key. (If `PI_CONTROLLER_JWT_SECRET` is set, the
signing key is yours to set the same on every node and is not shared.)

- **First node** (`bootstrap: true`): starts a new fleet and shares everything it
  already holds, so nothing is lost.
- **Other nodes**: set `enabled: true` and leave `bootstrap` off. They should start
  with an **empty database**; a node that already has nodes, clusters or users
  refuses to start rather than have them silently replaced. To let the fleet's
  records replace them (for example a machine that used to be a control plane
  itself), set `fleet.replication.discard_local: true`. A certificate authority
  the node made for itself is moved aside next to the original
  (`ca.pre-fleet-<time>`), so the fleet keeps one root. Accounts take the fleet's
  version, so every session the old local account had ends and everyone signs in
  once more. It acts only on the node's first join: that is recorded in
  `<data_dir>/discard-local.used`, so a restart, `pi fleet recover` or a lost Raft
  folder with the option still set will not wipe local data a second time.
- **Backup.** The first time replication starts on a node, before anything is
  changed, the database is copied to `<data_dir>/backups/pre-fleet-<time>.db`
  (SQLite's `VACUUM INTO`, mode 0600; an earlier backup is never overwritten, and its path is logged) and the copy is checked with
  `PRAGMA integrity_check`. If either step fails, replication does not start and
  nothing is changed. To go back: stop the service, put the backup in place of
  the database, delete `<data_dir>/raft` and `raft-tls`, and set
  `fleet.replication.enabled: false`.
- **Trying `discard_local` again.** If the first join failed (a wrong address, for
  example) the option is already spent, and the next start says so and names the
  file. Fix the cause, delete `<data_dir>/discard-local.used`, and start again; the
  database is backed up once more first.
- **Enrol a node first.** Raft and forwarded writes run over mutual TLS, and a
  node is only accepted if its certificate was issued directly by the fleet's CA
  and carries a node identity, and the node is a member of the group. (A
  certificate from a cluster's own CA, or a service certificate you approved,
  does not count.) The first node makes the CA and its own certificate in
  `<data_dir>/raft-tls`. Any other node enrols like this:

  ```sh
  # An admin, against a serving node (use https and --cacert, not -k): a
  # single-use token for that node's id and address
  curl --cacert fleet-ca.pem -X POST https://leader:8080/api/v1/fleet/enrol-tokens \
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d '{"id": "pi-04", "address": "192.168.4.13"}'
  # -> {"token": "...", "expires": "...", "fingerprint": "..."}

  # On the new node (keep the token out of the process list and shell history):
  echo '<token>' | sudo pi fleet enrol --controller https://leader:8080 \
    --fingerprint <fingerprint> --token-file - --id pi-04
  ```

  Then set `fleet.replication.join_via` on the new node to the id of the node
  that will admit it. Until it is admitted, the new node talks Raft to that node only.

  The node makes its own key, so the private key never leaves it, and it proves
  it holds the token with a MAC instead of sending it. It checks the CA
  fingerprint first, and checks that the certificate it gets back is for its own
  key, its own id and the CA it pinned. Compare the fingerprint with the one on the
  Certificates page. Tokens last an hour by default, work once, and are for one
  node id and address. The node's certificate and key are saved together in
  `<data_dir>/raft-tls/node.pem`.
  Certificates last a year and renew themselves through the leader 90 days before
  they expire; a node that stays off past that is enrolled again.
  `GET /api/v1/fleet/identity` shows when this node's certificate runs out and
  whether the last renewal failed, so a failing renewal is seen well before then.
- **Admit a node** from the leader (admin login). Add `"voter": false` for a small
  node that should follow without taking part in elections:

  ```sh
  curl --cacert fleet-ca.pem -X POST https://leader:8080/api/v1/fleet/voters \
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
    -d '{"id": "pi-04", "addr": "192.168.4.13:7947"}'
  ```

  A node must be admitted before it can reach the group, and its id must be the
  same as in its certificate. To retire a node, remove it (the certificate alone
  is no longer enough for the group): `DELETE /api/v1/fleet/voters/pi-04`. The
  certificate still chains to the fleet CA, so anything else that trusts the fleet
  CA must check membership too, not only the certificate.

### Losing most of the fleet (`pi fleet recover`)

Raft needs a majority of voters. If most of them are gone for good (two of three
destroyed, say), no leader can be elected and nothing can be written. On the
surviving node, with the controller **stopped**:

```sh
sudo pi fleet recover --yes
```

The database is backed up first (see Backup above), then the node's Raft
membership is rewritten so it is the only voter. Everything the fleet had agreed
is kept. Start the controller again. It elects itself within a second or two, and
the readiness check does not hold the user out of a group of one.

Every other node still remembers the old group. For each one you want back:
delete its Raft folder (and `discard-local.used` if it exists), set
`fleet.replication.discard_local: true`, enrol it again and admit it from the
survivor. Its own records are backed up and replaced by the fleet's. If the
controller is still running the command refuses, and with no Raft state it
changes nothing.

### When replication cannot start

If replication is on and cannot start (a weak or missing secret, a certificate that
cannot work, a node that cannot reach its Raft folder), the controller logs the
reason and stops. It does not carry on with replication off: a node that is a
fleet member and accepts local writes would drift from the fleet, and one that
checks logins without the fleet's records could accept sessions that were ended on
another node. To get the UI back, fix the problem or set
`fleet.replication.enabled: false` (the node then runs on its own records).

### Removing a node, and replacing one

`DELETE /api/v1/fleet/voters/<id>` (admin) takes a node out of the group and
revokes every certificate issued for that id. From then on the node's connections
are refused: a revoked certificate is rejected on new connections, on connections
already open (they are checked every few seconds) and on each forwarded write,
even though the fleet CA signed it and the node is not told.

If the revoked list cannot be read (a database error), the answer is unknown and
it is treated carefully: a new connection, a forwarded write and a renewal are
refused, but connections that are already open are kept. Dropping every link
because of one failed read could cost the fleet its majority, and a revoked node
is still refused on its next connection and write. Dialling a peer whose
certificate is revoked is refused too, and so is dialling an address where a
different member's identity answers than the one the group says lives there. Removing a node revokes first and removes
second, so a failure part way leaves it locked out, and doing it again finishes
the job.

Every certificate the fleet issues is recorded (serial, node id, address, who
asked for it, when it runs out). An enrolment token for an id that already has a
live certificate is refused, and the refusal says who holds it. If the node is
lost or is being set up again, ask for the token with `"replace": true`: enrolling
with it revokes the old certificates, so a stolen copy stops working. The check is made again when a token is redeemed, one enrolment at a time on a
node, so two tokens made before either is used cannot both give the id a live
certificate (two serving nodes enrolling the same id at the same moment are not
covered; see the master plan). Renewals
are recorded too, and a revoked certificate cannot be renewed. The first node's
own certificate is made at first start and is not in these records; removing that
node from the group still stops it.

### Pinned keys: a certificate for a node must carry the key that was admitted

When a node is enrolled the fleet records the public key of its certificate (`fleet.nodekey.<id>`, a hash of the key, not the certificate). From then on a certificate for that node id is accepted only if it carries a listed key, **whichever certificate authority root signed it**. Someone who holds a copy of the root key can sign a certificate that names any node, but cannot make it carry the key that node was admitted with, so such a certificate is refused on new connections, on open ones (checked every few seconds), on forwarded writes and when dialling. A renewal needs no action: the node connects with its pinned key, asks for a new certificate, and the new key is pinned; the key it had stays accepted until its own certificate runs out, so a renewal that never reached the node (a timeout, a stop at the wrong moment) does not shut it out: it asks again with the old key. Re-issuing a node's certificate with the same key (as a replacement of the root does) changes nothing. Removing a node, or enrolling its id again with `replace`, forgets the pin. The first node pins its own key about a minute after it starts. If the pins cannot be read, new connections are refused and open ones are kept, as for the revoked list.

Every member pins its own key about a minute after it starts on a build that knows pins, so a fleet that was running before is pinned by updating its members. `pi fleet pins status` shows who has a pin, with a short fingerprint of its key and how the pin was made (`enrol`, `renewal` or `self`); compare each fingerprint with the member's own key before requiring pins, because a member that has no pin yet could be given a false one by someone who holds a stolen root key and connects as it first (the command's help shows the `openssl` line); `pi fleet pins require` (admin sign-in, run against the node that leads) turns on the rule that a member without one is refused, and refuses to do it, naming them, while any member has none (`/api/v1/fleet/pins`, `/api/v1/fleet/pins/require`). Until then a node with no pin is accepted.

Who may write a pin: in a fleet that keeps its root key on holder nodes, only a holder (the node that made or renewed the certificate) or the node itself; a member that is neither is refused by the leader. In a fleet whose root is still sealed with the fleet secret every member can open the root already, so there is no such rule. Limits, said plainly: pins protect against a root key that leaked from somewhere else (a backup, a disk), not against a compromised holder or a thief who holds a node's own private key; that is the lost-node case, `fleet remove <id> --compromised`. The first pin of a member is made by the member itself, so a thief with a forged certificate could pin first if they connect before the real member has; the real member does it within a minute of starting, and the window closes when `require` is turned on.

### When a write's outcome is unknown

If the leader changes while a write is being committed, the write may or may not
have been applied. The node says so ("the fleet could not confirm whether the
change was made") instead of sending it to the new leader, because applying a
join or a token use twice would be wrong. Look at the current state (is the node
there, is the token used) before trying again.

### Sessions are not replicated yet

Sign-ins on a node are sessions kept in that node's own database: refresh tokens rotate, and an old one used again
ends its session. With replication on, a token could arrive at a node that never saw its session, so a fleet keeps
the earlier behaviour instead: refresh tokens are not rotated or tracked, a sign-out ends every session of the
account, and only a password change, disabling the account or "sign out everywhere" ends a stolen token before it
expires. Replicating sessions is on the list of things to finish before replication is turned on for real nodes.

### Upgrade every node before turning replication on

Replicated commands can change between versions. Upgrade every node to the same
version before replication is turned on.

Every command in the fleet's log carries the command format version of the node
that proposed it. A node that finds a command from a newer format than it
understands stops applying the log, logs which entry it was and that it must be
upgraded, reports itself not caught up (so it accepts no logins) and exits. It
applies none of that command and takes no snapshot, so after you upgrade it and
start it again it carries on from where it stopped. Builds from before this
check cannot do this, so the first upgrade to a build with it must still reach
every node before replication is turned on.

A snapshot is stamped the same way: a node that is sent a snapshot from a newer
version stops before it restores anything, instead of keeping the parts it knows.

systemd keeps restarting a node that stopped like this, and each start stops
again on the same entry, until the node is upgraded. The reason is in the log
each time.

The format is raised in steps, never by one node alone. Each node reports the
newest command format it understands through gossip. The leader stamps every
command with the newest format that *all* members of the Raft group are known to
understand, so a newer build cannot hand an older node a command it would stop on.
A member that is down, or has not reported (a build from before this existed), counts
as format 1 and holds the fleet back. A change that cannot be written in an older
format is refused with "not every node in the fleet is known to understand it yet"
and works once every member has been upgraded and has reported in.

If a member is down for good (a dead board, a node you took away), it holds the
fleet at format 1 for as long as it stays in the group. Remove it, as described
under "Removing a node, and replacing one" above. The format rises on its own once the remaining members have all reported it.

A node is not admitted to the group (as voter or non-voter) if it reports a format
older than one already written to the log, or has not reported one, once the fleet
is past format 1: it could not read the log. Upgrade it, wait for it to show in the
fleet, and admit it again. Snapshots are stamped with the newest format actually
written, not the newest this build could write, so an older node can still restore
a snapshot that holds only older data.

CommandVersion stays at 1 in this release. Raising it is a later, separate change.

### Removing the old-key fallback (F-024)

The sealed CA root and the other shared keys are still opened with the earlier key
derivation as a fallback, and sealed again under the current one when that worked
(`SetSealingSecret`'s `legacy` secrets). That fallback exists only so a fleet
upgrading across the change keeps working. It can be removed in the **first release
after** the one that introduced the current derivation (`pi-fleet/ca-seal/v2`),
and only once every node has run that earlier release long enough to have opened
and sealed the root again; a node that skipped it would then no longer open the
root. Until then it stays. Nothing in this release removes it.

### The fleet secret

`fleet.secret_file` protects gossip and the secrets the fleet shares (login
signing key, stored-secrets key, the sealed root of the certificate authority).
Make one with `pi fleet secret <path>` (32 random bytes, mode 0600) and copy the
same file to every node. Surrounding whitespace is ignored, so a trailing newline
no longer matters. Replication refuses a secret shorter than 16 bytes or readable
by other users; gossip alone only warns. The shared-secrets and CA keys are each
derived from it with their own label, so one key says nothing about another.

Upgrading is safe for data already sealed. The sealed root CA and the shared
login and stored-secrets keys are opened with the new key first and then with the
earlier one, and sealed again under the new key (by the leader for the shared
keys). Gossip keeps its earlier key derivation, so during a rolling upgrade
upgraded and not-yet-upgraded nodes still see each other. A not-yet-upgraded node
cannot open values sealed under the new key, so finish upgrading every node before
relying on a newly sealed value.

### Certificate problems are said out loud

When replication starts, the node checks its fleet certificate and logs an error
if it has expired, is not valid yet (a clock that is wrong), was issued for another
node id, or does not name the address in `fleet.advertise_addr` any more. The first
node holds the fleet's root and makes itself a new certificate. Any other node is
told to enrol again. From 30 days before expiry the log also warns every few
hours if the certificate has not renewed, and what Raft itself reports at warning
level (refused certificates, lost leaders) is written to the log instead of thrown
away. A node whose address changes must be enrolled again with the new address.

### Known limits (this release)

- A node's certificate is not renewed automatically: enrol it again before the
  year is up.
- The Raft port and the port above it (forwarded writes) must both be open between nodes.
- Renaming a cluster is refused while state is shared.

## Work that happens on one node only

Some background work must not run on every serving node at once: resuming a K3s
install after a restart, starting a cluster's planned nodes, removing a node
whose agent has been silent, and polling cluster health. With replication on,
these run only on the Raft leader, and only once it has applied the log it
inherited. If a node cannot say whether it leads, it does none of them. The
leader looks again about every 30 seconds, so an install started from a follower
that then restarted is picked up.

Calls to agents are not replicated, so the leader checks that it still leads
before each node it starts and before each removal, and stops when it does not.
Three leases, taken through the log and judged without anyone's wall clock, keep two nodes from doing the same thing
when the lead changes: one per install watcher (renewed while it runs, lost if
another node takes it), one per planned node being started, and a record that a
node was started, which later leaders read. Starting from a follower is still
allowed: that follower holds the watcher's lease while it runs, and the leader
leaves that install alone until the lease runs out. Two serving nodes enrolling
the same node id at the same moment are told apart the same way, by a lease on
the id.

A lease is judged by the leader, on its own monotonic clock: it counts how long
it has seen the stored claim without a renewal, and only a claim it has seen
unrenewed for a full lease can be replaced. No time is sent by the caller, so a
board whose clock is hours off (before NTP syncs) cannot steal a live lease or
lose its own, and a new leader waits one lease before it believes any has run
out. A holder that cannot renew for a lease less one renewal interval (a network
split, an unknown outcome) stops its work, so it is not still running when
another node takes over.

What each node records about agents (when it last answered, upgrade-mode end,
whether K3s cleanup is pending) stays on that node, so a new leader starts
without it. It therefore waits one full grace period after taking over before it
removes any node, and upgrade mode is also written to a shared setting so a node
being upgraded is kept whichever node the person asked. A removal that still
needs K3s cleaned off the machine is remembered only on the leader that made it;
if the lead changes before the node comes back, the cleanup is not retried.

## What is shared about a node's upkeep

Two more records follow a node across the serving nodes. When a node is taken
out of its cluster while its agent is away, the note that K3s is still to be
removed from it is a shared setting, so a new leader finishes the cleanup when
the node returns. The note carries the time it was written and counts for 30
days; it is dropped when the node is removed from the fleet, and ignored if the
machine has been enrolled again since, so it can never remove a K3s that its
owner installed later. The audit record of a change made to a node (a service
restarted, a package installed, a setting changed) is written first on the node
that served the request, as before, and is not held up by the fleet. Once it has
finished it is also shared, keyed by the node's MAC address, kept for 90 days,
and the node page lists the local and shared records together. The leader
removes expired records, scanning once an hour. A change that
never finished is only on the node that made it.

## Who holds the fleet's root key

By default the fleet's root key is sealed with the fleet secret, so every node
that has the secret can open it. With `fleet.replication.ca_holder_keys: true`
the root is instead sealed to the key of each node that is meant to hold it.
Every node makes its own holder key (`<data>/ca-holder`, mode 0600) and
publishes only the public half. The first node always holds the root. A node
that sets `fleet.replication.ca_holder: true` asks to hold it too, and an
existing holder grants it by sealing the root to that node's key. A node that is
not a holder can read the fleet's public root certificate, and so trust other
nodes, but cannot sign. Holders can be added and removed in the service; the
last holder cannot be removed.

Things to know before turning this on:

- Deleting the old fleet-secret copy of the root does not take the root away
  from a node that already had it. Copies stay in the Raft log, in snapshots and
  in backups, and the fleet secret opens them. A fleet that ran with the old
  record and has nodes that are no longer trusted needs a new root.
- Replacing the root is a manual procedure for now.
- With a single holder, losing that node loses the ability to sign. Keep at
  least two holders.
- Every node must run a build that knows about holder keys before this is on.
- Turn holder keys on with a rolling restart, one node at a time, while the fleet has a leader. A node that
  restarts waits up to 30 seconds to learn the leader before it records its holder key.
  An older build cannot be made to stop: it would take the fleet-secret path,
  and a node without a root could make a new one. A current build that has the
  setting off in a fleet that uses holder keys refuses to start the CA and says
  so, without changing anything.
- Only a holder may change who holds the root. The leader refuses a forwarded
  write to `ca.cert`, `ca.root.node.*` or the old `ca.root` unless the sender's
  certificate names a holder, and a write to `ca.holder.<id>` unless it names
  node `<id>` or a holder. This covers every command that writes or deletes a
  setting.
- Adding a holder asks for the fingerprint of the key that node published. Read
  it on that node (`LocalHolderFingerprint`) and compare before confirming, so a
  key written in a node's place is not sealed to.
- A sealed copy is bound to the root certificate and to the node it is for. After
  the root is replaced, old copies no longer open.

A node counts as a holder only if the root itself vouches for it: each holder
has a record signed with the root key that names the node and the key the root
was sealed to, and anyone with the root certificate can check it. A record a
member wrote for itself does not count. While a fleet still uses the fleet-secret
root, every member can open the root and so could sign such a record for itself,
which is why a fleet should be moved to holder keys only while every member is
trusted.

Nodes that are not holders still work:

- A node whose certificate is due asks the leader to renew it, and if the leader
  is not a holder, asks the holders in turn. The holder takes the identity from
  the certificate the request came in on, so a node can only renew itself.
- A new node can redeem an enrolment token at any serving node. That node
  forwards the redemption to a holder; the token's own secret is what authorises
  it, and the forwarding node never sees the root key. Making a token is done on
  a holder, because a holder cannot tell from a forwarded request whether an admin
  asked for it. If a holder has just been removed, or cannot be reached, the next
  one is tried, within one minute in all. If a request was sent to a holder and
  its answer never came back, no other holder is asked: the token may already be
  used. The node then gets an error saying it may have been enrolled. Check the
  fleet's node list, and make a new token if the node is not there. A renewal
  does not have this problem and goes on to the next holder.
- A member can make about ten requests a minute of a holder, in bursts of five,
  renewals included. More are refused with "too many requests".
- The UI certificate and a cluster's intermediate CA still need the root key and
  say which node to use when the node is not a holder.

### A holder in the house

The lab can be switched off. If every holder lives in the lab, nothing outside it can get a new or renewed certificate
until the lab is back (certificates already issued keep working). So make one trusted node on the house network a
holder as well: set `fleet.replication.ca_holder_keys: true` on every node, start the house node, read its
fingerprint with `pi fleet holders` on that node, and on the first holder run
`pi fleet holders add <house node> --fingerprint <what it showed>`. Then check `pi fleet holders` again: two holders,
no warning.

What a node that is not a holder does and does not do:

- It serves the UI and the API, shows the public root certificate (the `/trust` page works on every node), takes part
  in the fleet and redeems enrolment tokens by asking a holder.
- Anything that needs the root key itself (issuing a certificate for a service, deciding a request, making an
  enrolment token, a node's UI certificate, a cluster's CA) answers 409 and names the holders, for example
  `holders: pi-a, pi-house`. Open the UI on one of those nodes for these.

Limits, said plainly:

- Signing also writes shared records (the request, the audit line), and shared records need a majority of the
  fleet's voting members. A holder that is alone cannot sign while most of the fleet is off. The test below stops one
  holder of three and the other still signs; a fleet whose majority lives in the lab will not sign from the house
  while the lab is off. Put enough voting members in the house, or accept that signing waits for the lab.
- A holder's key (`<data>/ca-holder`) is as good as the root. Keep it out of backups that are shared, and treat the
  house holder like the most trusted machine you have: anyone who gets into it can issue certificates for any name the
  CA allows (its name limits are shown by `GET /api/v1/ca`). Pins protect against a root key that leaked, not against
  a compromised holder. If a holder is lost, `pi fleet remove <id> --compromised` lists what to renew; replacing the
  root of a fleet that shares it is not built yet.
- Tested on three real processes on one machine (`test/e2e/fleet_holder_test.go`): the first node holds alone and the
  fleet says that is a risk, a second node cannot sign and names the holder, an admin adds it, the first holder is
  stopped, and the second signs. Not tried on real nodes.

### Managing holders

`pi fleet holders` on any node reads that node's copy of the records and shows
who holds the root, which nodes have published a key and could be added (with
the fingerprint of each key), this node's own key fingerprint, and a warning
when the fleet has one holder or none. It only reads, so the controller can be
running or stopped.

To add a holder, read the fingerprint on that node with `pi fleet holders`, then,
as an admin on a node that holds the root:

    POST /api/v1/fleet/ca/holders   {"id": "<node>", "fingerprint": "<what that node showed>"}

The fingerprint must match the key the fleet has for that node. On a node that is
not a holder the call fails and names the holders. `GET /api/v1/fleet/ca/holders`
gives the same report as the command, and `DELETE /api/v1/fleet/ca/holders/<node>`
takes a node's copy away. Removing a holder deletes only its sealed copy of the
root and the vouch for it. The node keeps the key it already opened, so if a
holder was stolen or can no longer be trusted, removing it is not enough: make a
new root. A removal is refused if it would leave no holder with an intact sealed
copy, and only one holder change runs at a time across the fleet. Every add and
remove is recorded (who asked, which node, the key's fingerprint, and how it
ended) and shown in the report. The report also warns about a holder that is not
a current member of the fleet or has not been seen recently, and does not count
it as working. If holder keys are off on the node, the call answers 409 and
changes nothing; a node that is not a holder answers 404.

### If the only holder is lost

Keep a second holder. With one, back up that node's CA directory (`<data>/ca`,
which holds the root key) and its holder key (`<data>/ca-holder`) somewhere
offline. The CA directory gives a node the root key itself, so it can sign and
add holders. The holder key opens that same node's own sealed copy from the
fleet's records, which still exist for that node ID. A restored holder must keep
the same node ID. Copy what you have to a node, set
`fleet.replication.ca_holder_keys` and start it.

If the only holder is gone and there is no backup, the fleet can no longer sign:
nothing can renew or enrol. The nodes keep working until their certificates run
out. The way out is a new root: make a new fleet CA on one node, and enrol every
node again under it. Making that automatic is planned, not built. `pi fleet
recover` prints this advice when the node it recovered is not a holder.

### What the fleet's root may sign

A root made from now on carries critical name constraints. It may only vouch for
addresses in private, loopback, link-local and Tailscale ranges, and for names
under `local`, `lan`, `home.arpa`, `internal`, `localdomain`, `localhost` and
`ts.net`. Node identities (`pi-controller://node/<id>`) are not limited. A client
that checks the chain refuses anything else even if the root key is stolen, and
signing refuses first with an error that says what is allowed. A bare host name
such as `pi-03` is outside the constraints, so a node's web certificate asks for
`pi-03.local` instead, and a bare name in a node's address is left out of its
certificate (its identity does not depend on it). A cluster's intermediate must
stay inside the same limits. Roots made earlier are not changed.

The limits are written into the root when it is made and cannot be changed
afterwards: widening them means making a new root and enrolling every node
again. If you use your own domain at home (`home.example.com`) or a node on a
public address, add them before the first node starts:

    fleet:
      ca_extra_domains: [home.example.com]
      ca_extra_ranges: ["203.0.113.0/24"]

The fleet's DNS domain (Settings, fleet DNS) is added automatically when one is
set at that moment. A range that would allow every address is refused.

**Browsers.** Because bare host names are not covered, `https://pi-03:8080` shows
a certificate warning on a new install. Use `https://pi-03.local:8080`, a fleet
DNS name, or the node's IP address: the certificate lists what it covers on the
node's certificate page.

## Clocks

A Pi has no battery clock by default. After a power cut it boots with the date it last saved, which can be weeks
old, and steps to the right one a few minutes later when time sync reaches it. Put a node's time in sync before it
joins the fleet (check with `timedatectl`).

What a wrong or stepped clock does:

- **Agent watching.** The controller measures how long an agent has been silent with the process's steady clock, not
  with saved or wall-clock times. After a restart, a change of leader, a pass that comes much later than it should
  (more than three intervals) or a clock step (the wall clock and the steady clock disagree by more than a minute)
  every grace period starts again, so a node is never taken out of its cluster because the clock moved. A pass that
  itself runs long (a removal waits for the cluster) is not a gap: the gap is measured from the end of one pass to the
  start of the next. A node is removed only when the same pass's own probe of it failed. A clock that steps by more
  than a minute more often than every 10 minutes keeps resetting the grace, which is the safe direction: nothing is
  removed. The "last seen" time on a node is for display only.
- **GPIO history.** Old readings are trimmed by their saved time, so a node that boots with a wrong date would
  delete good readings. Nothing is trimmed in the first 15 minutes after start (time for a normal sync). The trimmer
  also watches the wall clock against the steady clock every minute; after a step of more than a minute in either
  direction it trims nothing for one retention period. That pause is saved, so a restart keeps it, and a saved pause
  further ahead than one retention period is cut back to one period from now. The log says how long trimming waits.
- **Certificates.** A certificate is valid from five minutes (CA) or an hour (agent) before it was made. A node whose
  clock is behind sees a newer peer's certificate as not yet valid and its fleet connections fail until the clock is
  right; they recover by themselves.
- **Sign-in tokens and sessions.** A token is valid from the moment it was made, and sessions and refresh tokens end
  at a saved time. A node whose clock is behind refuses a token made on a node that is ahead, and a step forward
  ends sessions at once: sign in again.
- **Leases** (who may run an install, change holders or decide a CA request) are ordered through the fleet's log and
  expire by how long each node has itself watched the same claim without a renewal, not by what a clock says, so a
  wrong clock cannot give two controllers the same lease. A node that restarts waits a full lease before it acts.
- **Join tokens and join requests** expire by the clock of the node that issued them: a clock far off makes them
  expire early or late. Their lifetimes are short.
