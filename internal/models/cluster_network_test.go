package models

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestClusterNetworkValidate(t *testing.T) {
	ok := []ClusterNetwork{
		{},
		{PodCIDR: "10.244.0.0/16", ServiceCIDR: "10.96.0.0/12"},
		{ServiceCIDR: "10.43.0.0/16", ClusterDNS: "10.43.0.10"},
		{CNI: "none"},
		{CNI: "flannel", FlannelBackend: "wireguard-native", TLSSANs: []string{"k8s.home.lan", "192.168.1.50"}},
	}
	for _, n := range ok {
		assert.NoError(t, n.Validate(), "%+v", n)
	}

	bad := map[string]ClusterNetwork{
		"not a cidr":      {PodCIDR: "banana"},
		"host bits":       {PodCIDR: "10.42.0.5/16"},
		"ipv6":            {PodCIDR: "fd00::/48"},
		"too small":       {PodCIDR: "10.42.0.0/30"},
		"overlap":         {PodCIDR: "10.42.0.0/16", ServiceCIDR: "10.42.128.0/17"},
		"dns outside":     {ServiceCIDR: "10.43.0.0/16", ClusterDNS: "10.44.0.10"},
		"dns outside def": {ClusterDNS: "192.168.1.1"},
		"dns not ip":      {ClusterDNS: "dns"},
		"unknown cni":     {CNI: "weave"},
		"backend w/ none": {CNI: "none", FlannelBackend: "vxlan"},
		"unknown backend": {FlannelBackend: "ipsec"},
		"bad san":         {TLSSANs: []string{"bad name; rm -rf"}},
	}
	for name, n := range bad {
		assert.Error(t, n.Validate(), name)
	}
}

func TestClusterNetworkOverlapsHost(t *testing.T) {
	cidr, hit := ClusterNetwork{}.OverlapsHost("10.42.3.4")
	assert.True(t, hit)
	assert.Equal(t, DefaultPodCIDR, cidr)
	_, hit = ClusterNetwork{}.OverlapsHost("192.168.1.10")
	assert.False(t, hit)
	_, hit = ClusterNetwork{PodCIDR: "172.20.0.0/16"}.OverlapsHost("10.42.3.4")
	assert.False(t, hit, "a custom pod network replaces the default")
}

func TestClusterNetworkNormalize(t *testing.T) {
	n := ClusterNetwork{PodCIDR: " 10.1.0.0/16 ", TLSSANs: []string{"a", " a ", "", "b"}}.Normalize()
	assert.Equal(t, "10.1.0.0/16", n.PodCIDR)
	assert.Equal(t, []string{"a", "b"}, n.TLSSANs)
}
