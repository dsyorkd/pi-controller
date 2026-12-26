#!/bin/sh
# Runs inside a throw-away ubuntu:24.04 container (see run.sh): installs the tool a scenario needs, makes the
# fixture the real-tool tests expect, and runs those tests. Nothing here touches the machine that started it.
set -eu
scenario=$1
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq >/dev/null

# The agent port the firewall tests expect to find listening, and must never lock out.
listen_agent() { (python3 -m http.server 9091 --bind 0.0.0.0 >/dev/null 2>&1 &); sleep 1; }

ssh_fixture() {
  mkdir -p /run/sshd /etc/ssh/sshd_config.d
  useradd -m -s /bin/bash -G sudo alice
  useradd -m -s /bin/bash bob
  mkdir -p /home/alice/.ssh
  ssh-keygen -q -t ed25519 -N '' -C alice@test -f /tmp/alice_key
  cp /tmp/alice_key.pub /home/alice/.ssh/authorized_keys
  chown -R alice:alice /home/alice/.ssh; chmod 700 /home/alice/.ssh; chmod 600 /home/alice/.ssh/authorized_keys
  echo 'alice ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/alice; chmod 440 /etc/sudoers.d/alice
  printf 'PasswordAuthentication no\nAllowUsers alice root\n' > /etc/ssh/sshd_config.d/10-pi.conf
  ssh-keygen -A >/dev/null
  /usr/sbin/sshd
  sleep 1
}

case "$scenario" in
  ufw)
    apt-get install -y -qq --no-install-recommends ufw iptables iproute2 openssh-server procps python3-minimal >/dev/null
    mkdir -p /run/sshd; ssh-keygen -A >/dev/null; /usr/sbin/sshd; listen_agent
    PI_FW_REAL=1 PI_FW_TOOL=ufw /agent.test -test.run 'TestRealFirewallChangeUFW' -test.v
    ;;
  nftables)
    apt-get install -y -qq --no-install-recommends nftables iproute2 openssh-server procps python3-minimal >/dev/null
    mkdir -p /run/sshd; ssh-keygen -A >/dev/null; /usr/sbin/sshd; listen_agent
    PI_FW_REAL=1 PI_FW_TOOL=nftables /agent.test -test.run 'TestRealFirewallChangeNftables' -test.v
    ;;
  ssh)
    apt-get install -y -qq --no-install-recommends openssh-server sudo ufw iptables iproute2 procps python3-minimal >/dev/null
    ssh_fixture
    PI_SSH_REAL=1 /agent.test -test.run 'TestRealSSHView|TestRealSSHChangeAndRollBack|TestRealSSHKeys' -test.v
    PI_SSH_REAL=1 PI_SSH_UFW=1 /agent.test -test.run 'TestRealSSHPortAndFirewall' -test.v
    ;;
  partition)
    apt-get install -y -qq --no-install-recommends fdisk util-linux e2fsprogs psmisc >/dev/null
    # Real sfdisk on loop devices; one partition is mounted, which sfdisk only accepts with --no-reread
    PI_PARTITION_REAL=1 /agent.test -test.run 'TestRealPartition' -test.v
    ;;
  lvm)
    apt-get install -y -qq --no-install-recommends lvm2 e2fsprogs util-linux psmisc >/dev/null
    # No udev in a container: LVM must make the device nodes itself and not wait for udev to answer
    printf 'activation {\n  udev_sync = 0\n  udev_rules = 0\n}\n' >> /etc/lvm/lvm.conf
    # Real lvm2 on a loop device the test makes; PI_LVM_REQUIRE_DM makes a kernel without device-mapper a failure
    PI_LVM_REAL=1 PI_LVM_REQUIRE_DM=1 /agent.test -test.run 'TestRealLvm' -test.v
    ;;
  raid)
    apt-get install -y -qq --no-install-recommends mdadm util-linux psmisc >/dev/null
    # Real mdadm on loop devices the test makes; PI_RAID_REQUIRE_MD makes a kernel without md a failure
    PI_RAID_REAL=1 PI_RAID_REQUIRE_MD=1 /agent.test -test.run 'TestRealRaid' -test.v
    ;;
  apparmor)
    apt-get install -y -qq --no-install-recommends apparmor apparmor-utils util-linux >/dev/null
    # sysfs does not carry securityfs, where the kernel lists its profiles: mount it (the container is privileged)
    mountpoint -q /sys/kernel/security || mount -t securityfs securityfs /sys/kernel/security
    # A real profile the test writes and loads itself; PI_APPARMOR_REQUIRE makes a kernel without AppArmor a failure
    PI_APPARMOR_REAL=1 PI_APPARMOR_REQUIRE=1 /agent.test -test.run 'TestRealAppArmor' -test.v
    ;;
  route)
    apt-get install -y -qq --no-install-recommends iproute2 >/dev/null
    # A dummy interface the test makes in the container's own network namespace; PI_ROUTE_REQUIRE makes a kernel without them a failure
    PI_ROUTE_REAL=1 PI_ROUTE_REQUIRE=1 /agent.test -test.run 'TestRealMTUAndRouteChanges' -test.v
    ;;
  *) echo "unknown scenario $scenario" >&2; exit 2 ;;
esac
