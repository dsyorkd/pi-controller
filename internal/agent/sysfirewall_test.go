package agent

import (
	"context"
	"errors"
	pb "github.com/dsyorkd/pi-controller/proto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ufwActive = `Status: active
Logging: on (low)
Default: deny (incoming), allow (outgoing), disabled (routed)
New profiles: skip

To                         Action      From
--                         ------      ----
22/tcp                     ALLOW IN    Anywhere
80,443/tcp                 ALLOW IN    Anywhere
8000:8100/tcp              ALLOW IN    192.168.4.0/24
5353/udp                   DENY IN     Anywhere
22/tcp (v6)                ALLOW IN    Anywhere (v6)
`

const iptDrop = `-P INPUT DROP
-P FORWARD DROP
-P OUTPUT ACCEPT
-N DOCKER
-A INPUT -i lo -j ACCEPT
-A INPUT -p tcp -m tcp --dport 22 -j ACCEPT
-A INPUT -s 192.168.4.0/24 -p tcp -m multiport --dports 80,443 -j ACCEPT
-A INPUT -p udp -m udp --dport 5353 -j DROP
-A FORWARD -j DOCKER-USER
-A DOCKER -j RETURN
`

const iptOpen = "-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-P OUTPUT ACCEPT\n"

const nftRuleset = `table inet filter {
	chain input {
		type filter hook input priority filter; policy drop;
		iif "lo" accept
		tcp dport 22 accept
		ip saddr 192.168.4.0/24 tcp dport { 80, 443 } accept
		udp dport 5353 drop
	}
}
table ip nat {
	chain DOCKER {
		iifname "docker0" return
	}
	chain KUBE-SERVICES {
		tcp dport 6443 accept
	}
}
`

const ssOut = `tcp   LISTEN 0      128          0.0.0.0:22         0.0.0.0:*    users:(("sshd",pid=812,fd=3))
tcp   LISTEN 0      4096       127.0.0.53%lo:53     0.0.0.0:*    users:(("systemd-resolve",pid=500,fd=14))
tcp   LISTEN 0      4096            [::]:8080            [::]:*    users:(("pi-controller",pid=900,fd=7))
udp   UNCONN 0      0            0.0.0.0:68         0.0.0.0:*
`

func fwEnv(t *testing.T, bins []string, cmds map[string]string) sysEnv {
	if _, ok := cmds["ss -H -tulnp"]; !ok {
		cmds["ss -H -tulnp"] = ssOut
	}
	return fakeEnv(t, append(bins, "ss"), cmds)
}

// kernel makes files appear in the fake node's /proc and /sys.
func kernel(t *testing.T, e sysEnv, files ...string) {
	t.Helper()
	for _, f := range files {
		p := e.fs.path(f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x\n"), 0o644))
	}
}

func ufwConf(t *testing.T, e sysEnv, v6 string) {
	t.Helper()
	kernel(t, e)
	p := e.fs.path("/etc/default/ufw")
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte("IPV6="+v6+"\n"), 0o644))
}

func warnings(r interface{ GetWarnings() []string }) string {
	return strings.Join(r.GetWarnings(), "\n")
}

func fam(r *pb.GetFirewallResponse, f string) *pb.FirewallFamily { return famOf(r, f) }

func TestUFWInControl(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "iptables"}, map[string]string{"ufw status verbose": ufwActive, "iptables -S": iptDrop, "iptables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names")
	ufwConf(t, e, "yes")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "ufw", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "allow", r.DefaultOutgoing)
	require.Len(t, r.Rules, 5)
	assert.Equal(t, "22", r.Rules[0].Port)
	assert.Equal(t, "tcp", r.Rules[0].Protocol)
	assert.Equal(t, "allow", r.Rules[0].Action)
	assert.Equal(t, "", r.Rules[0].Source, "anywhere is no source")
	assert.Equal(t, "80,443", r.Rules[1].Port)
	assert.Equal(t, "8000:8100", r.Rules[2].Port)
	assert.Equal(t, "192.168.4.0/24", r.Rules[2].Source)
	assert.Equal(t, "deny", r.Rules[3].Action)
	assert.Equal(t, "ipv6", r.Rules[4].Family, "the v6 copy is read as IPv6")
	assert.Equal(t, "ipv4", r.Rules[0].Family)
	assert.Equal(t, []string{"ufw", "iptables"}, r.Installed)
	assert.Equal(t, "protected", r.Verdict)
	assert.Equal(t, "deny", r.DefaultIncoming)
}

func TestUFWThatSaysDenyWhileTheKernelAcceptsIsNotProtection(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "iptables"}, map[string]string{"ufw status verbose": ufwActive, "iptables -S": iptOpen, "iptables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names")
	ufwConf(t, e, "yes")
	r := collectFirewall(context.Background(), e)
	assert.NotEqual(t, "protected", r.Verdict)
	assert.Contains(t, fam(r, "ipv4").Detail, "the kernel's rules accept it")
}

func TestARuleThatAcceptsEverythingEndsProtection(t *testing.T) {
	in := "-P INPUT DROP\n-A INPUT -j ACCEPT\n"
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": in, "ip6tables -S": in, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "open", r.Verdict)
	assert.Contains(t, fam(r, "ipv4").Detail, "accepts everything")
}

func TestUFWThatLeavesIPv6AloneIsOnlyPartlyProtected(t *testing.T) {
	e := fwEnv(t, []string{"ufw"}, map[string]string{"ufw status verbose": ufwActive})
	kernel(t, e, "/proc/net/ip_tables_names")
	ufwConf(t, e, "no")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "partly", r.Verdict)
	assert.Equal(t, "protected", fam(r, "ipv4").State)
	assert.Equal(t, "open", fam(r, "ipv6").State)
	assert.Contains(t, fam(r, "ipv6").Detail, "IPV6=no")
	assert.Contains(t, warnings(r), "IPv6 is open")
}

func TestUFWWithIPv6OffIsStillProtectedWhenTheKernelDropsIPv6(t *testing.T) {
	// Real ufw with IPV6=no puts a drop on the IPv6 INPUT chain; the kernel's rules decide.
	e := fwEnv(t, []string{"ufw", "iptables", "ip6tables"}, map[string]string{"ufw status verbose": ufwActive, "iptables -S": iptDrop, "ip6tables -S": iptDrop,
		"iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	ufwConf(t, e, "no")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "protected", r.Verdict)
}

func TestUFWWithoutItsConfigCannotVouchForIPv6(t *testing.T) {
	e := fwEnv(t, []string{"ufw"}, map[string]string{"ufw status verbose": ufwActive})
	kernel(t, e, "/proc/net/ip_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "unknown", fam(r, "ipv6").State)
	assert.NotEqual(t, "protected", r.Verdict)
}

func TestUFWThatAllowsByDefaultIsNotProtection(t *testing.T) {
	out := strings.Replace(ufwActive, "Default: deny (incoming)", "Default: allow (incoming)", 1)
	e := fwEnv(t, []string{"ufw"}, map[string]string{"ufw status verbose": out})
	kernel(t, e, "/proc/net/ip_tables_names")
	ufwConf(t, e, "yes")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "open", r.Verdict)
	assert.Equal(t, "allow", r.DefaultIncoming)
	assert.Contains(t, warnings(r), "allowed by default")
}

func TestUFWInstalledButOffFallsThroughToWhatIsFiltering(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "iptables", "ip6tables"}, map[string]string{"ufw status verbose": "Status: inactive\n", "iptables -S": iptDrop, "ip6tables -S": iptDrop,
		"iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	ufwConf(t, e, "yes")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "iptables", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "protected", r.Verdict, "ufw is off but the kernel's INPUT chain drops by default")
	assert.Equal(t, "allow", r.DefaultOutgoing)
	require.Len(t, r.Rules, 8, "INPUT of both families; the Docker chains are not listed")
	assert.Equal(t, "22", r.Rules[1].Port)
	assert.Equal(t, "192.168.4.0/24", r.Rules[2].Source)
	assert.Equal(t, "deny", r.Rules[3].Action)
	assert.Equal(t, int32(4), r.HiddenRules, "FORWARD and DOCKER rules are counted, not listed")
	assert.Contains(t, warnings(r), "4 rules in other chains are not listed")
}

func TestOneDropRuleUnderAnAcceptingPolicyIsNotProtection(t *testing.T) {
	in := "-P INPUT ACCEPT\n-P FORWARD ACCEPT\n-P OUTPUT ACCEPT\n-A INPUT -p tcp -m tcp --dport 23 -j DROP\n"
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": in, "ip6tables -S": in, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "iptables", r.Backend, "it filters something")
	assert.Equal(t, "open", r.Verdict)
	assert.Equal(t, "allow", r.DefaultIncoming)
	assert.Contains(t, fam(r, "ipv4").Detail, "drop rules only block what they name")
	assert.Contains(t, warnings(r), "allowed by default")
}

func TestAFinalDropEverythingRuleCountsAsDefaultDeny(t *testing.T) {
	in := "-P INPUT ACCEPT\n-A INPUT -i lo -j ACCEPT\n-A INPUT -p tcp -m tcp --dport 22 -j ACCEPT\n-A INPUT -j REJECT --reject-with icmp-host-prohibited\n"
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": in, "ip6tables -S": in, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	assert.Equal(t, "protected", collectFirewall(context.Background(), e).Verdict)
}

func TestIPv6OpenWhileIPv4DropsIsSaid(t *testing.T) {
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": iptDrop, "ip6tables -S": iptOpen, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "partly", r.Verdict)
	assert.Equal(t, "open", fam(r, "ipv6").State)
	assert.Contains(t, warnings(r), "IPv6 is open")
}

func TestOpenIptablesIsSaidToFilterNothing(t *testing.T) {
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": iptOpen, "ip6tables -S": iptOpen, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "none", r.Backend)
	assert.False(t, r.Active)
	assert.Equal(t, "open", r.Verdict)
	assert.Contains(t, warnings(r), "nothing is filtering")
}

func TestNoFirewallToolAtAll(t *testing.T) {
	r := collectFirewall(context.Background(), fwEnv(t, nil, map[string]string{}))
	assert.Equal(t, "none", r.Backend)
	assert.Empty(t, r.Installed)
	assert.Equal(t, "open", r.Verdict)
	assert.Contains(t, warnings(r), "No firewall tool is installed")
}

func TestNftablesInputChainAndSystemChains(t *testing.T) {
	e := fwEnv(t, []string{"nft"}, map[string]string{"nft list ruleset": nftRuleset})
	kernel(t, e, "/sys/module/nf_tables")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "nftables", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "protected", r.Verdict, "an inet table covers both families")
	require.Len(t, r.Rules, 3, "the Docker and Kubernetes chains are left out")
	assert.Equal(t, "22", r.Rules[0].Port)
	assert.Equal(t, "both", r.Rules[0].Family)
	assert.Equal(t, "80,443", r.Rules[1].Port)
	assert.Equal(t, "192.168.4.0/24", r.Rules[1].Source)
	assert.Equal(t, "deny", r.Rules[2].Action)
	assert.Equal(t, int32(3), r.HiddenRules, "the Docker and Kubernetes rules and the loopback rule that is not a port rule")
}

const nftSplit = `table ip filter {
	chain input {
		type filter hook input priority filter; policy drop;
		tcp dport 22 accept
	}
}
table ip6 filter {
	chain input {
		type filter hook input priority filter; policy accept;
		tcp dport 22 accept
	}
}
`

func TestNftablesJudgesEachFamilyAlone(t *testing.T) {
	e := fwEnv(t, []string{"nft"}, map[string]string{"nft list ruleset": nftSplit})
	kernel(t, e, "/sys/module/nf_tables")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "partly", r.Verdict)
	assert.Equal(t, "protected", fam(r, "ipv4").State)
	assert.Equal(t, "open", fam(r, "ipv6").State)
	assert.Contains(t, fam(r, "ipv6").Detail, "ip6 filter input")
}

func TestADropInAnyNftTableWinsOverAnAcceptingOne(t *testing.T) {
	both := nftRuleset + "table ip filter {\n\tchain input {\n\t\ttype filter hook input priority filter; policy accept;\n\t}\n}\n"
	e := fwEnv(t, []string{"nft"}, map[string]string{"nft list ruleset": both})
	kernel(t, e, "/sys/module/nf_tables")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "protected", r.Verdict)
	assert.Contains(t, warnings(r), "ip filter input accepts by default")
}

func TestNftablesBuiltIntoTheKernelIsFoundFromItsConfig(t *testing.T) {
	e := fwEnv(t, []string{"nft"}, map[string]string{"nft list ruleset": nftRuleset})
	kernel(t, e)
	require.NoError(t, os.MkdirAll(e.fs.path("/proc/sys/kernel"), 0o755))
	require.NoError(t, os.WriteFile(e.fs.path("/proc/sys/kernel/osrelease"), []byte("6.1.0-rpi\n"), 0o644))
	require.NoError(t, os.MkdirAll(e.fs.path("/boot"), 0o755))
	require.NoError(t, os.WriteFile(e.fs.path("/boot/config-6.1.0-rpi"), []byte("CONFIG_X=y\nCONFIG_NF_TABLES=y\n"), 0o644))
	assert.Equal(t, "protected", collectFirewall(context.Background(), e).Verdict)
}

// A fake that fails the test if a tool that would load kernel modules is run.
func noModuleEnv(t *testing.T, bins []string) sysEnv {
	e := fwEnv(t, bins, map[string]string{})
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		cmd := name + " " + strings.Join(args, " ")
		if strings.HasSuffix(cmd, "--version") || strings.HasPrefix(cmd, "ss ") {
			if strings.HasPrefix(cmd, "ss ") {
				return []byte(ssOut), nil
			}
			return nil, errors.New("unknown")
		}
		t.Errorf("ran %q although the kernel has no firewall loaded", cmd)
		return nil, errors.New("must not run")
	}
	return e
}

func TestNothingIsRunThatWouldLoadKernelModules(t *testing.T) {
	e := noModuleEnv(t, []string{"ufw", "iptables", "ip6tables", "nft"})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "open", r.Verdict)
	assert.Equal(t, "not_loaded", fam(r, "ipv4").State)
	assert.Equal(t, "not_loaded", fam(r, "ipv6").State)
	assert.Equal(t, "none", r.Backend)
	assert.NotContains(t, warnings(r), "could not be")
}

func TestAnIptablesBuildOnNftablesNeedsNftablesNotTheLegacyTables(t *testing.T) {
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables --version": "iptables v1.8.9 (nf_tables)", "ip6tables --version": "ip6tables v1.8.9 (nf_tables)",
		"iptables -S": iptDrop, "ip6tables -S": iptDrop, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names") // the legacy tables are there, but this tool does not use them
	assert.Equal(t, "open", collectFirewall(context.Background(), e).Verdict)
	kernel(t, e, "/sys/module/nf_tables")
	assert.Equal(t, "protected", collectFirewall(context.Background(), e).Verdict)
}

func TestCutOffOutputIsNeverTakenAsComplete(t *testing.T) {
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": iptDrop, "ip6tables -S": iptDrop, "iptables -t nat -S": "", "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	inner := e.run
	e.run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := inner(ctx, name, args...)
		if name == "iptables" && len(args) == 1 && args[0] == "-S" {
			return out, errOutputTruncated
		}
		return out, err
	}
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "unknown", fam(r, "ipv4").State)
	assert.Equal(t, "protected", fam(r, "ipv6").State)
	assert.Equal(t, "partly", r.Verdict)
	assert.Contains(t, warnings(r), "more than can be read")
	assert.Contains(t, warnings(r), "IPv4 could not be checked")
}

func TestAToolThatCannotBeReadIsSaid(t *testing.T) {
	e := fwEnv(t, []string{"ufw"}, map[string]string{})
	kernel(t, e, "/proc/net/ip_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "none", r.Backend)
	assert.Equal(t, "unknown", r.Verdict)
	assert.Contains(t, warnings(r), "ufw did not answer")
}

func TestNatPortsFromDockerAndKubernetesAreListed(t *testing.T) {
	nat := `-P PREROUTING ACCEPT
-N DOCKER
-N KUBE-NODEPORTS
-A PREROUTING -m addrtype --dst-type LOCAL -j DOCKER
-A DOCKER ! -i docker0 -p tcp -m tcp --dport 8080 -j DNAT --to-destination 172.17.0.2:80
-A DOCKER -d 127.0.0.1/32 ! -i docker0 -p tcp -m tcp --dport 5432 -j DNAT --to-destination 172.17.0.3:5432
-A DOCKER -i docker0 -j RETURN
-A KUBE-NODEPORTS -p tcp -m comment --comment "default/web:http" -m tcp --dport 30080 -j KUBE-EXT-ABC
`
	e := fwEnv(t, []string{"iptables", "ip6tables"}, map[string]string{"iptables -S": iptDrop, "ip6tables -S": iptDrop, "iptables -t nat -S": nat, "ip6tables -t nat -S": ""})
	kernel(t, e, "/proc/net/ip_tables_names", "/proc/net/ip6_tables_names")
	r := collectFirewall(context.Background(), e)
	require.Len(t, r.Exposed, 3)
	assert.Equal(t, "8080", r.Exposed[0].Port)
	assert.Equal(t, "172.17.0.2:80", r.Exposed[0].Target)
	assert.Equal(t, "docker", r.Exposed[0].Via)
	assert.Equal(t, "127.0.0.1/32", r.Exposed[1].Bind)
	assert.Equal(t, "kubernetes", r.Exposed[2].Via)
	assert.Contains(t, r.Exposed[2].Target, "default/web:http")
	assert.Contains(t, warnings(r), "Docker publishes tcp 8080 to 172.17.0.2:80")
	assert.Equal(t, "protected", r.Verdict, "the view still says what the INPUT chain does; the published ports are listed beside it")
}

func TestNftDockerDNATIsListed(t *testing.T) {
	rs := nftRuleset + "table ip docker {\n\tchain DOCKER {\n\t\tiifname != \"docker0\" tcp dport 8080 dnat to 172.17.0.2:80\n\t}\n}\n"
	e := fwEnv(t, []string{"nft"}, map[string]string{"nft list ruleset": rs})
	kernel(t, e, "/sys/module/nf_tables")
	r := collectFirewall(context.Background(), e)
	require.Len(t, r.Exposed, 1)
	assert.Equal(t, "docker", r.Exposed[0].Via)
	assert.Equal(t, "172.17.0.2:80", r.Exposed[0].Target)
}

const zonePublic = `public (active)
  target: default
  interfaces: eth0
  services: ssh cockpit
  ports: 8080/tcp 5000-5010/udp
  rich rules:
	rule family="ipv4" source address="10.0.0.0/8" port port="9000" protocol="tcp" accept
`

func firewalldEnv(t *testing.T, active string, zones map[string]string) sysEnv {
	cmds := map[string]string{"firewall-cmd --state": "running\n", "firewall-cmd --get-active-zones": active}
	for n, z := range zones {
		cmds["firewall-cmd --zone="+n+" --list-all"] = z
	}
	return fwEnv(t, []string{"firewall-cmd"}, cmds)
}

func TestFirewalldReadsEveryActiveZone(t *testing.T) {
	e := firewalldEnv(t, "public\n  interfaces: eth0\ndocker\n  interfaces: docker0\n", map[string]string{
		"public": zonePublic, "docker": "docker (active)\n  target: ACCEPT\n  interfaces: docker0\n"})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "firewalld", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "protected", r.Verdict, "an accepting zone on docker0 only does not open the node to its network")
	require.Len(t, r.Rules, 5)
	assert.Equal(t, "ssh", r.Rules[0].Port)
	assert.Equal(t, "public", r.Rules[0].Zone)
	assert.Equal(t, "8080", r.Rules[2].Port)
	assert.Equal(t, "allow", r.Rules[4].Action)
	assert.Contains(t, warnings(r), "zone docker accepts all incoming traffic")
}

func TestFirewalldTrustedZoneOnARealInterfaceIsOpen(t *testing.T) {
	e := firewalldEnv(t, "public\n  interfaces: eth0\ntrusted\n  interfaces: eth1\n", map[string]string{
		"public": zonePublic, "trusted": "trusted (active)\n  target: ACCEPT\n  interfaces: eth1\n"})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "open", r.Verdict)
	assert.Contains(t, warnings(r), "zone trusted accepts all incoming traffic")
	assert.Contains(t, fam(r, "ipv4").Detail, "trusted accepts everything")
}

func TestFirewalldThatIsNotRunningFiltersNothing(t *testing.T) {
	e := fwEnv(t, []string{"firewall-cmd"}, map[string]string{})
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "firewall-cmd" {
			return nil, exec.Command("sh", "-c", "exit 36").Run()
		}
		return nil, errors.New("not faked")
	}
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "open", r.Verdict)
	assert.Equal(t, "none", r.Backend)
	assert.NotContains(t, warnings(r), "did not answer")
}

func TestFirewalldThatCannotListItsZonesIsUnknown(t *testing.T) {
	e := fwEnv(t, []string{"firewall-cmd"}, map[string]string{"firewall-cmd --state": "running\n"})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "unknown", r.Verdict)
}

func TestTwoActiveManagersAreSaid(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "firewall-cmd"}, map[string]string{"ufw status verbose": ufwActive, "firewall-cmd --state": "running\n",
		"firewall-cmd --get-active-zones": "public\n  interfaces: eth0\n", "firewall-cmd --zone=public --list-all": "public (active)\n  services: ssh\n"})
	kernel(t, e, "/proc/net/ip_tables_names")
	ufwConf(t, e, "yes")
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "ufw", r.Backend)
	assert.Contains(t, warnings(r), "More than one firewall manager")
}

func TestWhatIsListening(t *testing.T) {
	r := collectFirewall(context.Background(), fwEnv(t, nil, map[string]string{}))
	require.Len(t, r.Listening, 4)
	assert.Equal(t, "tcp", r.Listening[0].Protocol)
	assert.Equal(t, int32(22), r.Listening[0].Port)
	assert.Equal(t, "0.0.0.0", r.Listening[0].Address)
	assert.Equal(t, "sshd", r.Listening[0].Process)
	assert.Equal(t, "127.0.0.53%lo", r.Listening[1].Address)
	assert.Equal(t, "::", r.Listening[2].Address)
	assert.Equal(t, int32(8080), r.Listening[2].Port)
	assert.Equal(t, "", r.Listening[3].Process)
}

func TestWithoutSsTheListeningListIsSaidToBeMissing(t *testing.T) {
	e := fakeEnv(t, nil, map[string]string{})
	r := collectFirewall(context.Background(), e)
	assert.Empty(t, r.Listening)
	joined := ""
	for _, w := range r.Warnings {
		joined += w
	}
	assert.Contains(t, joined, "ss (iproute2) is not installed")
}

func TestLongListingsAreCapped(t *testing.T) {
	out := "Status: active\nDefault: deny (incoming), allow (outgoing), disabled (routed)\n\nTo Action From\n-- ------ ----\n"
	for i := 0; i < 400; i++ {
		out += "22/tcp                     ALLOW IN    Anywhere\n"
	}
	e := fwEnv(t, []string{"ufw"}, map[string]string{"ufw status verbose": out})
	kernel(t, e, "/proc/net/ip_tables_names")
	r := collectFirewall(context.Background(), e)
	assert.Len(t, r.Rules, maxFirewallRules)
	assert.Contains(t, warnings(r), "more rules are not shown")
	assert.Len(t, r.Raw, maxFirewallRaw)
	assert.True(t, r.Truncated)
}
