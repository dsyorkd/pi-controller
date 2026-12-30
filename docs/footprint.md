# What Pi Controller costs a node

Measured 2026-12-30 on an x86-64 Linux machine with 4 cores, a fresh database and one enrolled agent, idle for several minutes. A Raspberry Pi will be slower, not different in shape.

| What | Result |
| --- | --- |
| Binary (`pi`, stripped, one file for every node) | about 80 MB, about 25 MB compressed (73 MB with `make build-node-binaries`) |
| Node serving the API and UI, idle | 16 MB of heap, about 63 MB resident including pages of the binary the kernel can drop |
| Node running only the agent, idle | 13 MB of heap, about 53 MB resident including binary pages |
| CPU | about 0.03% of one core idle; about 1 ms per API call |
| Disk writes, idle | about 4 KB a minute (the database in WAL mode) |
| Network, idle | the serving node checks each agent every 30 seconds; nothing else polls |

## What changed, before and after

| What | Before | After |
| --- | --- | --- |
| Binary size (`pi`, stripped) | 79.9 MB, about 25 MB compressed | 74.0 MB, about 23.6 MB compressed (the unused msgpack encoder is no longer built in) |
| Opening a node's page: the system inventory | 2.0 s of work on the node every minute, measured with a 55 MB package cache | first read 2.1 s, repeat reads 13 to 18 ms; the answer is kept until the package lists change (or 10 minutes), and the controller shares one 20 s read between viewers |
| Apps started by the agent | no memory or process cap | capped at 60% of the node's memory (128 MiB at least) and 2048 processes; changeable per app, `none` turns it off; running apps are not changed |
| Agent when the node runs short of memory | could be chosen by the kernel before the apps | asked to be chosen last (`OOMScoreAdjust=-500`) and to collect garbage early (`GOMEMLIMIT=256MiB`) |
| Secret files (keys, certificates, tokens) | some written in place, some without fsync | all written to a temporary file, synced and renamed; leftovers from a crash are removed |

The UI download is unchanged: 246 KB compressed in total, with the main chunk 167 KB compressed and the other pages loaded only when opened. A page that is open polls every 60 seconds while its live connection is up, every 10 seconds without it, and not at all while its tab is hidden.

Most of the binary is Kubernetes client code (the `k8s.io/api` types alone are about 8 MB of code) and the SQLite engine. Moving the Kubernetes client to the dynamic client would cut it most, but touches the cluster pages, so it is left until they settle.

Re-measure with: build with `make build-pi`, start `pi --serve`, then read `VmRSS`, `RssAnon` and `RssFile` from `/proc/<pid>/status` and `write_bytes` from `/proc/<pid>/io` before and after a minute.
