#!/bin/sh
# Runs the gated real-tool tests of the node agent (PI_FW_REAL, PI_SSH_REAL) against the real ufw, nftables and
# sshd, of the partition changes against real sfdisk on loop devices, of the LVM changes against real lvm2 on a loop device, of the RAID changes against real mdadm on loop devices, of the AppArmor mode changes against a real kernel, and of the MTU and route changes against a real dummy interface, in throw-away ubuntu:24.04 containers.
# Usage: test/real/run.sh [ufw|nftables|ssh|partition|lvm|raid|apparmor|accounts|accounts-debian|certs|certs-debian|security|storage|format|netplan|ifupdown|dhcpcd|route|packages|packages-debian|packages-rocky ...]; no argument runs all.
# The -debian scenarios run in debian:12 (Raspberry Pi OS is Debian), -rocky in rockylinux:9 (dnf); the others in ubuntu:24.04.
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d)
CGO_ENABLED=0 go test -c -o "$out/agent.test" ./internal/agent
[ $# -gt 0 ] || set -- ufw nftables ssh partition lvm raid apparmor accounts accounts-debian certs certs-debian security storage format netplan ifupdown dhcpcd route packages packages-debian packages-rocky
status=0
for s in "$@"; do
  echo "=== $s"
  # Partition changes need loop devices with partition nodes, which only a privileged container with the runner's
  # /dev gives; the test makes its own loop device and only ever writes to that one.
  flags="--cap-add NET_ADMIN --cap-add NET_RAW"
  [ "$s" != partition ] || flags="--privileged -v /dev:/dev"
  if [ "$s" = raid ]; then
    # Arrays need the kernel's md driver: load it on the host (the runner has sudo)
    sudo -n modprobe raid1 2>/dev/null || modprobe raid1 2>/dev/null || true
    flags="--privileged -v /dev:/dev"
  fi
  if [ "$s" = apparmor ]; then
    # Loading a profile from a container needs the host's securityfs
    flags="--privileged"
  fi
  if [ "$s" = route ]; then
    # A dummy interface needs the kernel's dummy driver: load it on the host (the runner has sudo)
    sudo -n modprobe dummy 2>/dev/null || modprobe dummy 2>/dev/null || true
  fi
  if [ "$s" = lvm ]; then
    # Volumes need the kernel's device-mapper, which a container cannot load: load it on the host (the runner has sudo)
    sudo -n modprobe dm_mod 2>/dev/null || modprobe dm_mod 2>/dev/null || true
    flags="--privileged -v /dev:/dev"
  fi
  case "$s" in
    storage|format) flags="--privileged -v /dev:/dev" ;;
    # dhcpcd sets interface options through /proc/sys, which a container only lets a privileged one write
    dhcpcd) flags="--privileged" ;;
  esac
  image=ubuntu:24.04
  case "$s" in *-debian) image=debian:12 ;; *-rocky) image=rockylinux:9 ;; esac
  # shellcheck disable=SC2086
  docker run --rm $flags \
    -v "$out/agent.test:/agent.test:ro" -v "$PWD/test/real/inside.sh:/inside.sh:ro" \
    "$image" sh /inside.sh "$s" >"$out/$s.log" 2>&1 || status=1
  cat "$out/$s.log"
  # A test that skipped, or a name that no longer matches anything, did not test the tool: that is a failure
  if grep -E -- '^\s*--- SKIP|no tests to run' "$out/$s.log"; then
    echo "FAIL: $s skipped a test or ran none" >&2
    status=1
  fi
  # The partition scenario must have run the test with a mounted partition and passed it: a runner that cannot make
  # loop devices with partition nodes would otherwise pass with nothing tested
  if [ "$s" = raid ] && ! grep -q -- "--- PASS: TestRealRaidOnLoopDevices" "$out/$s.log"; then
    echo "FAIL: TestRealRaidOnLoopDevices did not pass in $s" >&2
    status=1
  fi
  if [ "$s" = apparmor ] && ! grep -q -- "--- PASS: TestRealAppArmorModeChange" "$out/$s.log"; then
    echo "FAIL: TestRealAppArmorModeChange did not pass in $s" >&2
    status=1
  fi
  if [ "$s" = route ] && ! grep -q -- "--- PASS: TestRealMTUAndRouteChanges" "$out/$s.log"; then
    echo "FAIL: TestRealMTUAndRouteChanges did not pass in $s" >&2
    status=1
  fi
  # Putting a package back to its old version was proven with the node's own package manager, or it was not tested at all
  case "$s" in
    packages|packages-debian) tt="TestRealPackageRestoreWithApt TestRealUpgradeOnlyWithApt TestRealUpdateKindsWithApt TestRealFatTopNamesAgainstMkfsVfat" ;;
    packages-rocky) tt="TestRealPackageRestoreWithDnf TestRealUpgradeOnlyWithDnf TestRealUpdateKindsWithDnf" ;;
    *) tt= ;;
  esac
  for t in $tt; do
    if ! grep -q -- "--- PASS: $t" "$out/$s.log"; then
      echo "FAIL: $t did not pass in $s" >&2
      status=1
    fi
  done
  if [ "$s" = lvm ] && ! grep -q -- "--- PASS: TestRealLvmOnALoopDevice" "$out/$s.log"; then
    echo "FAIL: TestRealLvmOnALoopDevice did not pass in $s" >&2
    status=1
  fi
  if [ "$s" = partition ]; then
    for t in TestRealPartitionChangesOnADiskWithAMountedPartition TestRealPartitionGrowTheLastPartitionAndItsFileSystem TestRealPartitionMoveTheBackupTableAfterTheDiskGrew TestRealPartitionRemoveAPartitionKeepsTheOthersAndTheIds; do
      if ! grep -q -- "--- PASS: $t" "$out/$s.log"; then
        echo "FAIL: $t did not pass in $s" >&2
        status=1
      fi
    done
  fi
done
rm -rf "$out"
exit $status
