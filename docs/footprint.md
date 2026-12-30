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

Most of the binary is Kubernetes client code (the `k8s.io/api` types alone are about 8 MB of code) and the SQLite engine. Moving the Kubernetes client to the dynamic client would cut it most, but touches the cluster pages, so it is left until they settle.

Re-measure with: build with `make build-pi`, start `pi --serve`, then read `VmRSS`, `RssAnon` and `RssFile` from `/proc/<pid>/status` and `write_bytes` from `/proc/<pid>/io` before and after a minute.
