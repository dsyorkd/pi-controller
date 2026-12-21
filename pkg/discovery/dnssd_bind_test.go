package discovery

import (
	"context"
	"os"
	"testing"
)

// Runs publish and browse against a real BIND server. CI starts one and sets
// PI_TEST_BIND_SERVER (host:port), PI_TEST_BIND_KEY_SECRET and PI_TEST_BIND_DOMAIN;
// elsewhere the test is skipped. pi-ci is left in the zone for the desktop test.
func TestAgainstRealBIND(t *testing.T) {
	server := os.Getenv("PI_TEST_BIND_SERVER")
	if server == "" {
		t.Skip("PI_TEST_BIND_SERVER not set")
	}
	p := &Publisher{Server: server, Domain: os.Getenv("PI_TEST_BIND_DOMAIN"), TSIGKey: "pi-key", TSIGSecret: os.Getenv("PI_TEST_BIND_KEY_SECRET")}
	ctx := context.Background()
	if err := p.Publish(ctx, inst("pi-ci", "192.168.4.12")); err != nil {
		t.Fatalf("publish to BIND: %v", err)
	}
	if err := p.Publish(ctx, inst("pi-gone", "192.168.4.77")); err != nil {
		t.Fatal(err)
	}
	if err := p.Withdraw(ctx, inst("pi-gone", "192.168.4.77")); err != nil {
		t.Fatalf("withdraw from BIND: %v", err)
	}
	found, err := FindDNS(ctx, p.Domain, server)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Name != "pi-ci" || found[0].URL() != "https://192.168.4.12:8080" {
		t.Fatalf("BIND returned %+v", found)
	}
	// An unsigned update must be refused.
	bad := *p
	bad.TSIGKey, bad.TSIGSecret = "", ""
	if err := bad.Publish(ctx, inst("pi-evil", "10.9.9.9")); err == nil {
		t.Fatal("BIND accepted an unsigned update")
	}
}
