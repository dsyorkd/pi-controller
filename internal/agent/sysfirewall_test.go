package agent

import (
	"context"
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

func TestUFWInControl(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "iptables"}, map[string]string{"ufw status verbose": ufwActive, "iptables -S": iptOpen})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "ufw", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "deny", r.DefaultIncoming)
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
	assert.Equal(t, "udp", r.Rules[3].Protocol)
	assert.Equal(t, "22", r.Rules[4].Port, "the v6 copy is read the same way")
	assert.Equal(t, []string{"ufw", "iptables"}, r.Installed)
	assert.Empty(t, r.Warnings)
}

func TestUFWInstalledButOffFallsThroughToWhatIsFiltering(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "iptables"}, map[string]string{"ufw status verbose": "Status: inactive\n", "iptables -S": iptDrop})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "iptables", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "deny", r.DefaultIncoming)
	assert.Equal(t, "allow", r.DefaultOutgoing)
	require.Len(t, r.Rules, 4, "INPUT only; the Docker chains are not mine")
	assert.Equal(t, "22", r.Rules[1].Port)
	assert.Equal(t, "192.168.4.0/24", r.Rules[2].Source)
	assert.Equal(t, "deny", r.Rules[3].Action)
	assert.Contains(t, r.Warnings[0], "Docker, Kubernetes")
}

func TestOpenIptablesIsSaidToFilterNothing(t *testing.T) {
	e := fwEnv(t, []string{"iptables"}, map[string]string{"iptables -S": iptOpen})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "none", r.Backend)
	assert.False(t, r.Active)
	assert.Contains(t, r.Warnings[0], "nothing is filtering")
}

func TestNoFirewallToolAtAll(t *testing.T) {
	r := collectFirewall(context.Background(), fwEnv(t, nil, map[string]string{}))
	assert.Equal(t, "none", r.Backend)
	assert.Empty(t, r.Installed)
	assert.Contains(t, r.Warnings[0], "No firewall tool is installed")
}

func TestNftablesInputChainAndSystemChains(t *testing.T) {
	e := fwEnv(t, []string{"nft"}, map[string]string{"nft list ruleset": nftRuleset})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "nftables", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "deny", r.DefaultIncoming)
	require.Len(t, r.Rules, 3, "the Docker and Kubernetes chains are left out")
	assert.Equal(t, "22", r.Rules[0].Port)
	assert.Equal(t, "80,443", r.Rules[1].Port)
	assert.Equal(t, "192.168.4.0/24", r.Rules[1].Source)
	assert.Equal(t, "deny", r.Rules[2].Action)
	assert.Contains(t, r.Warnings[0], "Docker, Kubernetes")
}

func TestFirewalldRunning(t *testing.T) {
	list := `public (active)
  target: default
  icmp-block-inversion: no
  interfaces: eth0
  services: ssh cockpit
  ports: 8080/tcp 5000-5010/udp
  rich rules:
	rule family="ipv4" source address="10.0.0.0/8" port port="9000" protocol="tcp" accept
`
	e := fwEnv(t, []string{"firewall-cmd"}, map[string]string{"firewall-cmd --state": "running\n", "firewall-cmd --list-all": list})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "firewalld", r.Backend)
	assert.True(t, r.Active)
	assert.Equal(t, "deny", r.DefaultIncoming)
	require.Len(t, r.Rules, 5)
	assert.Equal(t, "ssh", r.Rules[0].Port)
	assert.Equal(t, "8080", r.Rules[2].Port)
	assert.Equal(t, "tcp", r.Rules[2].Protocol)
	assert.Equal(t, "allow", r.Rules[4].Action)
}

func TestTwoActiveManagersAreSaid(t *testing.T) {
	e := fwEnv(t, []string{"ufw", "firewall-cmd"}, map[string]string{"ufw status verbose": ufwActive, "firewall-cmd --state": "running\n", "firewall-cmd --list-all": "public (active)\n  services: ssh\n"})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "ufw", r.Backend)
	assert.Contains(t, r.Warnings[0], "More than one firewall manager")
}

func TestAToolThatCannotBeReadIsSaid(t *testing.T) {
	e := fwEnv(t, []string{"ufw"}, map[string]string{})
	r := collectFirewall(context.Background(), e)
	assert.Equal(t, "none", r.Backend)
	joined := ""
	for _, w := range r.Warnings {
		joined += w + "\n"
	}
	assert.Contains(t, joined, "ufw is installed but did not answer")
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
	r := collectFirewall(context.Background(), fwEnv(t, []string{"ufw"}, map[string]string{"ufw status verbose": out}))
	assert.Len(t, r.Rules, maxFirewallRules)
	assert.Len(t, r.Raw, maxFirewallRaw)
	assert.True(t, r.Truncated)
}
