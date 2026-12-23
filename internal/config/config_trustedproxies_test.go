package config

import (
	"strings"
	"testing"
)

func TestInvalidTrustedProxiesAreRejected(t *testing.T) {
	c := &Config{}
	c.API.TrustedProxies = []string{"10.0.0.0/8", "not-an-address"}
	err := c.validate()
	if err == nil || !strings.Contains(err.Error(), "api.trusted_proxies") {
		t.Fatalf("an invalid api.trusted_proxies entry was not rejected: %v", err)
	}
	c.API.TrustedProxies = []string{"10.0.0.0/8", "127.0.0.1", "::1"}
	if err := c.validate(); err != nil && strings.Contains(err.Error(), "api.trusted_proxies") {
		t.Fatalf("valid entries refused: %v", err)
	}
}
