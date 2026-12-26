# What is tested where

Pi Controller is built mostly by working in CI, not on a bench of boards. This page
says plainly what has been proven on what, so you know what to try carefully.
It is a snapshot from 2026-12-26; if you run one of the "not yet" items on real
hardware, tell us how it went.

## Proven in CI, on a real tool (not on your hardware)

These run on every pull request, on GitHub's x86-64 machines (and Arm where
noted), against the real program, in a throw-away container or runner.

| What | How |
| --- | --- |
| The Go code builds, vets and passes its tests; builds for arm64 and armv7 | `Build, vet and test`, `Cross-build` |
| The web UI is embedded and the Docker image builds | `Build with the bundled web UI`, `Build the controller Docker image` |
| Cluster explorer, Helm charts and a fleet of three processes, on a real K3s | `End-to-end on a real K3s` |
| The agent installs and removes a real K3s | `The agent installs and removes a real K3s` |
| Firewall changes (ufw, nftables) and SSH changes with rollback | `Node changes on the real firewall and SSH tools` |
| Partitions, LVM volumes, RAID arrays, disk layout, disk formatting and AppArmor mode, on loop devices | same job; no real disk is touched |
| User accounts and sudo rules, trusted certificates (on Ubuntu 24.04 and Debian 12), the security view and automatic updates | same job |
| Network changes with netplan, ifupdown and dhcpcd | same job |
| Scheduled jobs and logs, locale, the system journal's size and age limits, swap files, and NetworkManager address changes (confirm, roll back, agent restart), on real systemd, on Ubuntu 24.04 and Debian 12 | `Jobs, logs, locale and journal limits on real systemd` |
| Network changes on systemd-networkd | `Network changes on real systemd-networkd` |
| Installers keep running when the agent stops | `Installers survive the agent on real systemd` |
| Fleet DNS (DNS-SD) against a real BIND server | `DNS-SD against a real DNS server` |
| The node page in a real browser | `Node page in a real browser` |
| Build jobs on a real Git server (Gitea) and the build runner's isolation | `Runner isolation`, on x86-64 and Arm |
| The desktop app's tests (not a signed build run by a person) | `Desktop app tests` |

## Real-tool tests that exist but are not run by CI

These tests drive the real tool when asked (`PI_*_REAL=1`) and were run by hand in
an Ubuntu container while the feature was written. CI does not run them, so a later
change could break them unnoticed: Wi-Fi and the Samba file server. They need a
Wi-Fi radio stand-in or Docker with a Samba client, which the CI jobs above do not
provide yet.

Everything the CI jobs cover was run on Ubuntu 24.04, and the account,
certificate, systemd, NetworkManager and swap tests on Debian 12 too. Fedora and
other systems are untested.

## Run on real boards before 22 December

Early versions were tried on Raspberry Pis and one x86 machine:

- Installing the agent and the server on nodes (`pi install-server`), including
  the server running as a node itself.
- A K3s cluster with three servers (embedded etcd) and a worker.
- The cluster explorer: pods, logs, applying YAML and Helm charts.
- Removing a cluster, which stops K3s on every node.
- The home dashboard project (exporters on the nodes).

Nothing built after that has been run on real boards yet.

## Not yet tried on real hardware

Treat each of these as proven in CI at most.

- **Everything added after 21 December**, including the whole node page: disks,
  partitions, LVM, RAID, firewall and SSH changes, services, packages, accounts,
  swap, certificates, and the build runner.
- **Joining from an SD card** (`pi boot-config`). Needs Raspberry Pi OS Trixie.
- **Raspberry Pi specific changes**: the boot line and `config.txt` options, and
  formatting a disk.
- **Real GPIO pins.** CI uses a simulated backend; no automated test drives a pin.
- **Sharing state between nodes (replication).** Tested with several processes on
  one machine in CI, never on separate machines. Keep it off.
- **The certificate authority on a cluster** (issuing certificates with
  cert-manager) and **fleet DNS behind a real router** (UniFi or similar).
- **Project templates that never ran on a real cluster or node**: Istio, web
  server with database and load balancer, replicated database, Pi-hole on a
  cluster, and the Observe page's live charts (checked with sample data only).
- **The desktop app on a Mac**, signing, and the Electron update. The phone layout
  was checked at phone width with sample data, not on a phone.

## What this means for you

Start on a spare node. Try changes that can lock you out (SSH, firewall, network)
with a second way into the machine. Disk changes ask you to confirm; read the plan
before you do.
