#!/bin/sh
# Runs inside a throw-away ubuntu:24.04 (or, for the -debian scenarios, debian:12) container (see run.sh): installs the tool a scenario needs, makes the
# fixture the real-tool tests expect, and runs those tests. Nothing here touches the machine that started it.
set -eu
scenario=$1
export DEBIAN_FRONTEND=noninteractive
# the rocky scenario uses dnf, not apt
[ "$scenario" = packages-rocky ] || apt-get update -qq >/dev/null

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
  accounts|accounts-debian)
    apt-get install -y -qq --no-install-recommends sudo passwd login adduser >/dev/null
    PI_ACCT_REAL=1 /agent.test -test.run 'TestAccountsWithTheRealTools' -test.v
    ;;
  packages|packages-debian)
    # two versions of two small packages in a repository on local disk; the real apt and dpkg install, upgrade and go back
    apt-get install -y -qq --no-install-recommends dpkg-dev apt-utils ca-certificates dosfstools mtools >/dev/null
    PI_PKG_REAL=apt /agent.test -test.run 'TestRealPackageRestoreWithApt|TestRealUpgradeOnlyWithApt|TestRealUpdateKindsWithApt|TestRealFatTopNamesAgainstMkfsVfat' -test.v
    ;;
  packages-rocky)
    dnf -y -q install rpm-build createrepo_c dnf-plugins-core >/dev/null
    # only the test's own repository: no mirrors needed once the tools are in
    sed -i 's/^enabled=1/enabled=0/' /etc/yum.repos.d/rocky*.repo
    PI_PKG_REAL=dnf /agent.test -test.run 'TestRealPackageRestoreWithDnf|TestRealUpgradeOnlyWithDnf|TestRealUpdateKindsWithDnf' -test.v
    ;;
  certs|certs-debian)
    apt-get install -y -qq --no-install-recommends ca-certificates openssl >/dev/null
    PI_CERT_REAL=1 /agent.test -test.run 'TestRealCertificatesWithTheNodesOwnTool' -test.v
    ;;
  security)
    apt-get install -y -qq --no-install-recommends sudo unattended-upgrades apt-utils passwd >/dev/null
    # accounts and rules the security view must find: a sudoer, a rsync-only rule, an empty password, failed logins
    useradd -m -s /bin/bash alice; useradd -m -s /bin/bash bkp; useradd -m -s /bin/bash nopass
    passwd -d nopass >/dev/null; echo alice:Str0ngPass99 | chpasswd
    mkdir -p /etc/sudoers.d
    echo 'alice ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/alice
    echo 'bkp ALL=(root) NOPASSWD: /usr/bin/rsync' > /etc/sudoers.d/bkp
    chmod 440 /etc/sudoers.d/alice /etc/sudoers.d/bkp
    for i in 1 2 3; do echo "Dec 26 10:0$i:00 node sshd[100$i]: Failed password for invalid user mallory from 203.0.113.9 port 4$i ssh2" >> /var/log/auth.log; done
    echo "Dec 26 10:05:00 node sshd[1100]: Accepted publickey for alice from 198.51.100.4 port 5000 ssh2: ED25519 SHA256:abc" >> /var/log/auth.log
    # no systemd here: a stand-in systemctl remembers which timers are on; apt-config and the files are real
    cat > /usr/local/bin/systemctl <<'SC'
#!/bin/bash
echo "systemctl $*" >> /tmp/timers.log
d=/tmp/timerstate; mkdir -p $d
case "$1" in
 is-enabled) [ -f $d/$2 ] && { echo enabled; exit 0; } || { echo disabled; exit 1; };;
 enable) for a in "${@:2}"; do case $a in --*) ;; *) touch $d/$a;; esac; done;;
 disable) for a in "${@:2}"; do case $a in --*) ;; *) rm -f $d/$a;; esac; done;;
esac
exit 0
SC
    chmod +x /usr/local/bin/systemctl
    mkdir -p /tmp/timerstate; touch /tmp/timerstate/apt-daily.timer /tmp/timerstate/apt-daily-upgrade.timer
    PI_SEC_REAL=1 /agent.test -test.run 'TestRealSecurityView|TestRealAutomaticUpdates' -test.v
    ;;
  storage)
    apt-get install -y -qq --no-install-recommends fdisk util-linux e2fsprogs lvm2 psmisc >/dev/null
    PI_STORAGE_REAL=1 /agent.test -test.run 'TestRealStorageLayoutOfALoopDisk' -test.v
    ;;
  format)
    apt-get install -y -qq --no-install-recommends fdisk util-linux e2fsprogs psmisc >/dev/null
    PI_FORMAT_REAL=1 /agent.test -test.run 'TestRealFormatOnALoopDevice' -test.v
    ;;
  netplan)
    apt-get install -y -qq --no-install-recommends netplan.io iproute2 >/dev/null
    PI_NETPLAN_REAL=1 /agent.test -test.run 'TestRealNetplanChange' -test.v
    ;;
  ifupdown)
    apt-get install -y -qq --no-install-recommends ifupdown iproute2 >/dev/null
    PI_IFUPDOWN_REAL=1 /agent.test -test.run 'TestRealIfupdownChange' -test.v
    ;;
  dhcpcd)
    apt-get install -y -qq --no-install-recommends dhcpcd-base iproute2 >/dev/null
    PI_DHCPCD_REAL=1 /agent.test -test.run 'TestRealDhcpcdChange' -test.v
    ;;
  route)
    apt-get install -y -qq --no-install-recommends iproute2 >/dev/null
    # A dummy interface the test makes in the container's own network namespace; PI_ROUTE_REQUIRE makes a kernel without them a failure
    PI_ROUTE_REAL=1 PI_ROUTE_REQUIRE=1 /agent.test -test.run 'TestRealMTUAndRouteChanges' -test.v
    ;;
  *) echo "unknown scenario $scenario" >&2; exit 2 ;;
esac
