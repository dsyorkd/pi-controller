package ca

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func issue(t *testing.T, c *CA, opts SignOptions) []byte {
	t.Helper()
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := NewCSR(k, "n")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := c.Sign(csr, opts)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func verify(t *testing.T, c *CA, certPEM []byte, host string, usage x509.ExtKeyUsage) error {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(c.CACertPEM())
	b, _ := pem.Decode(certPEM)
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: host, KeyUsages: []x509.ExtKeyUsage{usage}})
	return err
}

func TestSignAndVerify(t *testing.T) {
	c, err := New(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	cert := issue(t, c, SignOptions{Names: []string{"pi-03.fleet.lan"}, IPs: []net.IP{net.ParseIP("192.168.4.12")}, Usage: UsageServer})
	if err := verify(t, c, cert, "pi-03.fleet.lan", x509.ExtKeyUsageServerAuth); err != nil {
		t.Fatal(err)
	}
	if err := verify(t, c, cert, "other.lan", x509.ExtKeyUsageServerAuth); err == nil {
		t.Fatal("wrong name should fail")
	}
	if err := verify(t, c, cert, "pi-03.fleet.lan", x509.ExtKeyUsageClientAuth); err == nil {
		t.Fatal("server-only cert must not verify for client auth")
	}
}

func TestSignRejects(t *testing.T) {
	c, _ := New(t.TempDir(), "")
	k, _ := NewKey()
	csr, _ := NewCSR(k, "n")
	if _, err := c.Sign(csr, SignOptions{}); err == nil {
		t.Fatal("no names should fail")
	}
	if _, err := c.Sign(csr, SignOptions{Names: []string{"a"}, TTL: MaxLeafTTL + time.Hour}); err == nil {
		t.Fatal("long ttl should fail")
	}
	if _, err := c.Sign([]byte("junk"), SignOptions{Names: []string{"a"}}); err == nil {
		t.Fatal("bad csr should fail")
	}
}

func TestPersistAndExport(t *testing.T) {
	dir := t.TempDir()
	c, _ := New(dir, "")
	if _, err := New(dir, ""); err == nil {
		t.Fatal("must not overwrite")
	}
	l, err := Load(dir)
	if err != nil || l.Fingerprint() != c.Fingerprint() {
		t.Fatalf("load: %v", err)
	}
	secret := []byte("0123456789abcdef0123")
	blob, err := c.Export(secret)
	if err != nil {
		t.Fatal(err)
	}
	im, err := Import(blob, secret)
	if err != nil || im.Fingerprint() != c.Fingerprint() {
		t.Fatalf("import: %v", err)
	}
	if _, err := Import(blob, []byte("wrong-secret-wrong-secret")); err == nil {
		t.Fatal("wrong secret must fail")
	}
	// An imported CA signs certs that the original root verifies.
	if err := verify(t, c, issue(t, im, SignOptions{Names: []string{"x"}}), "x", x509.ExtKeyUsageServerAuth); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalFlow(t *testing.T) {
	c, _ := New(t.TempDir(), "")
	a := &Approvals{CA: c, Store: NewMemStore()}
	k, _ := NewKey()
	csr, _ := NewCSR(k, "pi-04")
	r, err := a.Submit(csr, "pi-04", []string{"pi-04.fleet.lan"}, []string{"10.0.0.4"}, UsageBoth)
	if err != nil || r.State != StatePending || r.Cert != "" {
		t.Fatalf("submit: %v %+v", err, r)
	}
	got, err := a.Approve(r.ID, "spencer", time.Hour)
	if err != nil || got.State != StateApproved {
		t.Fatalf("approve: %v", err)
	}
	if err := verify(t, c, []byte(got.Cert), "pi-04.fleet.lan", x509.ExtKeyUsageServerAuth); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Approve(r.ID, "x", 0); err == nil {
		t.Fatal("double approve must fail")
	}
	r2, _ := a.Submit(csr, "b", []string{"b.lan"}, nil, UsageServer)
	d, err := a.Deny(r2.ID, "spencer", "unknown device")
	if err != nil || d.State != StateDenied || d.Cert != "" {
		t.Fatal("deny")
	}
	if _, err := a.Approve(r2.ID, "x", 0); err == nil {
		t.Fatal("approve after deny must fail")
	}
	if _, err := a.Submit(csr, "c", nil, []string{"bad"}, UsageBoth); err == nil {
		t.Fatal("bad ip")
	}
}

func TestTLSHandshake(t *testing.T) {
	c, _ := New(t.TempDir(), "")
	k, _ := NewKey()
	csr, _ := NewCSR(k, "s")
	certPEM, _ := c.Sign(csr, SignOptions{Names: []string{"localhost"}, Usage: UsageServer})
	keyPEM, _ := KeyPEM(k)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(c.CACertPEM())
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.(*tls.Conn).Handshake()
			conn.Close()
		}
	}()
	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func intermediate(t *testing.T, root *CA, opts IntermediateOptions) (*CA, *x509.Certificate) {
	t.Helper()
	interPEM, interKey, err := root.IssueIntermediate("lab cluster", opts)
	if err != nil {
		t.Fatal(err)
	}
	ib, _ := pem.Decode(interPEM)
	inter, err := x509.ParseCertificate(ib.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := pem.Decode(interKey)
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return &CA{cert: inter, key: key, pem: interPEM}, inter
}

func chainErr(t *testing.T, root *CA, inter *x509.Certificate, leafPEM []byte, host string, usage x509.ExtKeyUsage) error {
	t.Helper()
	lb, _ := pem.Decode(leafPEM)
	lc, err := x509.ParseCertificate(lb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(root.CACertPEM())
	inters := x509.NewCertPool()
	inters.AddCert(inter)
	_, err = lc.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inters, DNSName: host, KeyUsages: []x509.ExtKeyUsage{usage}})
	return err
}

func TestIntermediateIsConfined(t *testing.T) {
	root, _ := New(t.TempDir(), "")
	sub, inter := intermediate(t, root, IntermediateOptions{Domains: []string{"lab.fleet.home.arpa"}})
	sub.noCheck = true
	if !inter.IsCA || inter.MaxPathLen != 0 || !inter.PermittedDNSDomainsCritical {
		t.Fatalf("intermediate not confined: %+v", inter)
	}

	// A server name under the permitted domain verifies through the intermediate.
	ok := issue(t, sub, SignOptions{Names: []string{"app.lab.fleet.home.arpa"}, Usage: UsageServer})
	if err := chainErr(t, root, inter, ok, "app.lab.fleet.home.arpa", x509.ExtKeyUsageServerAuth); err != nil {
		t.Fatal(err)
	}
	// A node's own UI name, or any host outside the domain, does not.
	for _, host := range []string{"pi-03.fleet.home.arpa", "example.com", "lab.fleet.home.arpa.evil.com"} {
		bad := issue(t, sub, SignOptions{Names: []string{host}, Usage: UsageServer})
		if chainErr(t, root, inter, bad, host, x509.ExtKeyUsageServerAuth) == nil {
			t.Fatalf("%s must not verify", host)
		}
	}
	// No IP address certificates.
	ipCert := issue(t, sub, SignOptions{Names: []string{"app.lab.fleet.home.arpa"}, IPs: []net.IP{net.ParseIP("192.168.4.12")}, Usage: UsageServer})
	if chainErr(t, root, inter, ipCert, "app.lab.fleet.home.arpa", x509.ExtKeyUsageServerAuth) == nil {
		t.Fatal("an IP certificate must not verify")
	}
	// Client authentication (a node identity) is refused even for a permitted name.
	client := issue(t, sub, SignOptions{Names: []string{"app.lab.fleet.home.arpa"}, Usage: UsageClient})
	if chainErr(t, root, inter, client, "", x509.ExtKeyUsageClientAuth) == nil {
		t.Fatal("a cluster CA must not mint client certificates")
	}
	// Without the intermediate in the pool, nothing it signed verifies: a verifier
	// that only trusts leaves signed directly by the root rejects them all.
	lb, _ := pem.Decode(ok)
	lc, _ := x509.ParseCertificate(lb.Bytes)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(root.CACertPEM())
	if _, err := lc.Verify(x509.VerifyOptions{Roots: roots, DNSName: "app.lab.fleet.home.arpa"}); err == nil {
		t.Fatal("a root-only verifier must reject leaves from an intermediate")
	}
	// It cannot mint further CAs, and a domain is required.
	if _, _, err := sub.IssueIntermediate("x", IntermediateOptions{Domains: []string{"a.b"}}); err == nil {
		t.Fatal("an intermediate must not issue intermediates")
	}
	if _, _, err := root.IssueIntermediate("x", IntermediateOptions{}); err == nil {
		t.Fatal("a domain is required")
	}
}

func TestIntermediateMayBeGivenIPRanges(t *testing.T) {
	root, _ := New(t.TempDir(), "")
	_, nw, _ := net.ParseCIDR("10.1.0.0/16")
	sub, inter := intermediate(t, root, IntermediateOptions{Domains: []string{"lab.lan"}, IPRanges: []*net.IPNet{nw}})
	sub.noCheck = true
	in := issue(t, sub, SignOptions{Names: []string{"a.lab.lan"}, IPs: []net.IP{net.ParseIP("10.1.2.3")}, Usage: UsageServer})
	if err := chainErr(t, root, inter, in, "a.lab.lan", x509.ExtKeyUsageServerAuth); err != nil {
		t.Fatal(err)
	}
	out := issue(t, sub, SignOptions{Names: []string{"a.lab.lan"}, IPs: []net.IP{net.ParseIP("192.168.4.12")}, Usage: UsageServer})
	if chainErr(t, root, inter, out, "a.lab.lan", x509.ExtKeyUsageServerAuth) == nil {
		t.Fatal("an address outside the range must not verify")
	}
}

func TestNodeIdentityCannotComeFromAnIntermediate(t *testing.T) {
	root, _ := New(t.TempDir(), "")
	k, _ := NewKey()
	csr, _ := NewCSR(k, "n")
	nodePEM, err := root.Sign(csr, SignOptions{Names: []string{"pi-04"}, URIs: []*url.URL{NodeURI("abc123")}, Usage: UsageBoth})
	if err != nil {
		t.Fatal(err)
	}
	nb, _ := pem.Decode(nodePEM)
	nodeCert, _ := x509.ParseCertificate(nb.Bytes)
	if id, ok := NodeID(nodeCert); !ok || id != "abc123" {
		t.Fatalf("node id = %q, %v", id, ok)
	}

	// A cluster intermediate that tries to mint the same identity fails verification.
	sub, inter := intermediate(t, root, IntermediateOptions{Domains: []string{"lab.fleet.home.arpa"}})
	forged, err := sub.Sign(csr, SignOptions{Names: []string{"app.lab.fleet.home.arpa"}, URIs: []*url.URL{NodeURI("abc123")}, Usage: UsageServer})
	if err != nil {
		t.Fatal(err)
	}
	if chainErr(t, root, inter, forged, "app.lab.fleet.home.arpa", x509.ExtKeyUsageServerAuth) == nil {
		t.Fatal("a cluster CA must not be able to mint a node identity")
	}
}

// A crash between writing the two files must leave "no CA", never a key that
// cannot be loaded. The certificate goes first and the key last, so a lone
// certificate does not stop a new CA being made, and a saved key tightens an
// older loose mode.
func TestSaveIsInOrderAndLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, certFile), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if Exists(dir) {
		t.Fatal("a certificate alone is not a CA")
	}
	c, err := New(dir, "")
	if err != nil {
		t.Fatalf("a lone certificate must not stop a new CA: %v", err)
	}
	if _, err := Load(dir); err != nil {
		t.Fatalf("load: %v", err)
	}
	// An older, looser key file is tightened by the next save.
	if err := os.Chmod(filepath.Join(dir, keyFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Save(dir); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, keyFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %v, %v", st.Mode(), err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

// Two admins deciding one request at once: exactly one decision stands.
func TestOnlyOneDecisionOnARequestStands(t *testing.T) {
	c, _ := New(t.TempDir(), "")
	a := &Approvals{CA: c, Store: NewMemStore()}
	k, _ := NewKey()
	csr, _ := NewCSR(k, "pi-04")
	for i := 0; i < 20; i++ {
		r, err := a.Submit(csr, "pi-04", []string{"pi-04.fleet.lan"}, nil, UsageServer)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var ok int32
		for j := 0; j < 4; j++ {
			wg.Add(1)
			go func(j int) {
				defer wg.Done()
				var err error
				if j%2 == 0 {
					_, err = a.Approve(r.ID, "a", time.Hour)
				} else {
					_, err = a.Deny(r.ID, "b", "no")
				}
				if err == nil {
					atomic.AddInt32(&ok, 1)
				}
			}(j)
		}
		wg.Wait()
		if ok != 1 {
			t.Fatalf("round %d: %d decisions succeeded", i, ok)
		}
		got, _ := a.Store.Get(r.ID)
		if (got.State == StateApproved) != (got.Cert != "") {
			t.Fatalf("state %s with cert %q", got.State, got.Cert)
		}
	}
}

func TestNewConstrainedRootRefusesNamesOutsideItsConstraints(t *testing.T) {
	root, err := NewConstrained(t.TempDir(), "", DefaultConstraints())
	if err != nil {
		t.Fatal(err)
	}
	k := root.Constraints()
	if !root.cert.PermittedDNSDomainsCritical || len(k.DNS) == 0 || len(k.IPs) == 0 {
		t.Fatalf("constraints not in the certificate: %+v", root.cert)
	}
	key, _ := NewKey()
	csr, _ := NewCSR(key, "x")

	ok, err := root.Sign(csr, SignOptions{Names: []string{"pi-03.local"}, IPs: []net.IP{net.ParseIP("192.168.4.12"), net.ParseIP("fd7a:115c:a1e0::1")}, URIs: []*url.URL{NodeURI("pi-03")}})
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root.cert)
	blk, _ := pem.Decode(ok)
	leaf, _ := x509.ParseCertificate(blk.Bytes)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "pi-03.local", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Fatalf("a name inside the constraints must verify: %v", err)
	}

	for _, o := range []SignOptions{
		{Names: []string{"example.com"}},
		{Names: []string{"local.evil.com"}},
		{Names: []string{"pi-03"}},
		{IPs: []net.IP{net.ParseIP("8.8.8.8")}},
		{IPs: []net.IP{net.ParseIP("2606:4700::1111")}},
	} {
		if _, err := root.Sign(csr, o); err == nil || !strings.Contains(err.Error(), "outside what this fleet's root may sign") {
			t.Fatalf("%+v must be refused with a clear error, got %v", o, err)
		}
	}
	// A node identity is a URI and is not limited by the name constraints.
	if _, err := root.Sign(csr, SignOptions{URIs: []*url.URL{NodeURI("pi-04")}}); err != nil {
		t.Fatal(err)
	}
	// An intermediate cannot be wider than the root.
	if _, _, err := root.IssueIntermediate("c", IntermediateOptions{Domains: []string{"example.com"}}); err == nil {
		t.Fatal("an intermediate outside the root's domains must be refused")
	}
	if _, _, err := root.IssueIntermediate("c", IntermediateOptions{Domains: []string{"lab.lan"}}); err != nil {
		t.Fatal(err)
	}
	// The verifier refuses too, even if a stolen key signs without Sign's check.
	root.noCheck = true
	bad, err := root.Sign(csr, SignOptions{Names: []string{"example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	blk, _ = pem.Decode(bad)
	leaf, _ = x509.ParseCertificate(blk.Bytes)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "example.com", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err == nil {
		t.Fatal("a certificate outside the root's constraints must not verify")
	}
}

func TestUnconstrainedRootsAreLeftAlone(t *testing.T) {
	root, _ := New(t.TempDir(), "")
	if !root.Constraints().empty() {
		t.Fatal("ca.New stays unconstrained")
	}
	key, _ := NewKey()
	csr, _ := NewCSR(key, "x")
	if _, err := root.Sign(csr, SignOptions{Names: []string{"example.com"}}); err != nil {
		t.Fatal(err)
	}
}

func TestExtendAddsToTheLimitsAndRefusesToLiftThem(t *testing.T) {
	k, err := DefaultConstraints().Extend([]string{"Home.Example.com.", "lab.example.org"}, []string{"203.0.113.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	root, err := NewConstrained(t.TempDir(), "", k)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := NewKey()
	csr, _ := NewCSR(key, "x")
	if _, err := root.Sign(csr, SignOptions{Names: []string{"pi-03.home.example.com"}, IPs: []net.IP{net.ParseIP("203.0.113.9")}}); err != nil {
		t.Fatalf("added limits must be allowed: %v", err)
	}
	if _, err := root.Sign(csr, SignOptions{Names: []string{"example.com"}}); err == nil {
		t.Fatal("the parent of an added domain is still outside")
	}
	for _, bad := range [][2][]string{{{""}, nil}, {{"*.example.com"}, nil}, {nil, {"0.0.0.0/0"}}, {nil, {"::/0"}}, {nil, {"nonsense"}}} {
		if _, err := DefaultConstraints().Extend(bad[0], bad[1]); err == nil {
			t.Fatalf("%v must be refused", bad)
		}
	}
}

// Go and OpenSSL must agree: the same certificate verifies for a name inside the
// root's limits and fails for one outside, because the constraints are in the
// certificate and not just in this program.
func TestOpenSSLAgreesWithGoAboutTheConstraints(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl is not installed")
	}
	root, err := NewConstrained(t.TempDir(), "", DefaultConstraints())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rootFile := write("root.pem", root.CACertPEM())
	key, _ := NewKey()
	csr, _ := NewCSR(key, "x")
	pool := x509.NewCertPool()
	pool.AddCert(root.cert)

	check := func(name string, ips []net.IP, names []string, host string, wantOK bool) {
		t.Helper()
		root.noCheck = true // sign even outside the limits, so the verifiers are what refuse
		pemBytes, err := root.Sign(csr, SignOptions{Names: names, IPs: ips, Usage: UsageServer})
		root.noCheck = false
		if err != nil {
			t.Fatal(err)
		}
		leafFile := write(name+".pem", pemBytes)
		blk, _ := pem.Decode(pemBytes)
		leaf, _ := x509.ParseCertificate(blk.Bytes)
		opts := x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		if host != "" {
			opts.DNSName = host
		}
		_, goErr := leaf.Verify(opts)
		args := []string{"verify", "-CAfile", rootFile, "-purpose", "sslserver"}
		if host != "" {
			args = append(args, "-verify_hostname", host)
		}
		out, sslErr := exec.Command(openssl, append(args, leafFile)...).CombinedOutput() //nolint:gosec // fixed binary, test-made files
		if (goErr == nil) != wantOK || (sslErr == nil) != wantOK {
			t.Fatalf("%s: want ok=%v, go=%v openssl=%v (%s)", name, wantOK, goErr, sslErr, out)
		}
	}
	check("inside", []net.IP{net.ParseIP("192.168.4.12")}, []string{"pi-03.local"}, "pi-03.local", true)
	check("outside-name", nil, []string{"example.com"}, "example.com", false)
	check("outside-ip", []net.IP{net.ParseIP("8.8.8.8")}, []string{"pi-03.local"}, "", false)
}

func TestAnIntermediateRangeWithAMismatchedMaskIsRefusedNotAPanic(t *testing.T) {
	root, _ := NewConstrained(t.TempDir(), "", DefaultConstraints())
	bad := &net.IPNet{IP: net.ParseIP("10.1.0.0"), Mask: net.CIDRMask(16, 32)} // 16-byte address, 4-byte mask
	_, _, err := root.IssueIntermediate("c", IntermediateOptions{Domains: []string{"lab.lan"}, IPRanges: []*net.IPNet{bad}})
	if err == nil {
		t.Fatal("a range with an address and mask of different lengths must be refused")
	}
}

func TestDefaultRangesAreWhatTheyShouldBe(t *testing.T) {
	k := DefaultConstraints()
	for _, in := range []string{"10.1.2.3", "172.31.0.1", "192.168.4.12", "127.0.0.1", "169.254.1.1", "100.100.1.1", "::1", "fd7a:115c:a1e0::1", "fe80::1"} {
		if !k.permitsIP(net.ParseIP(in)) {
			t.Fatalf("%s should be allowed", in)
		}
	}
	for _, out := range []string{"8.8.8.8", "172.32.0.1", "192.169.0.1", "100.128.0.1", "2606:4700::1111", "::2"} {
		if k.permitsIP(net.ParseIP(out)) {
			t.Fatalf("%s should not be allowed", out)
		}
	}
}

func TestFingerprintsAreUpperCaseHexPairs(t *testing.T) {
	var sum [sha256.Size]byte
	for i := range sum {
		sum[i] = byte(i * 9)
	}
	got := hexPairs(sum)
	if want := "00:09:12:1B:24:2D:36:3F:48:51:5A:63:6C:75:7E:87:90:99:A2:AB:B4:BD:C6:CF:D8:E1:EA:F3:FC:05:0E:17"; got != want {
		t.Fatalf("hexPairs = %q, want %q", got, want)
	}
	c, err := New(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.Fingerprint(), hexPairs(sha256.Sum256(c.cert.Raw)); got != want {
		t.Fatalf("CA fingerprint = %q, want %q", got, want)
	}
	if got, want := HolderFingerprint([]byte("key")), hexPairs(sha256.Sum256([]byte("key"))); got != want {
		t.Fatalf("holder fingerprint = %q, want %q", got, want)
	}
}

func TestDownloadFormats(t *testing.T) {
	c, _ := New(t.TempDir(), "")
	for _, d := range Downloads {
		b, ok := c.Bytes(d.Format)
		if !ok || len(b) == 0 {
			t.Fatalf("%s: no bytes", d.Format)
		}
	}
	if _, ok := c.Bytes("zip"); ok {
		t.Fatal("unknown format")
	}
	// DER parses to the same certificate as the PEM.
	der, _ := c.Bytes("der")
	cert, err := x509.ParseCertificate(der)
	if err != nil || !cert.IsCA {
		t.Fatalf("der: %v", err)
	}
	// The profile embeds that same DER and has stable identifiers.
	mc, _ := c.Bytes("mobileconfig")
	s := string(mc)
	if !strings.Contains(s, base64.StdEncoding.EncodeToString(der)) || !strings.Contains(s, "com.apple.security.root") {
		t.Fatal("profile does not carry the certificate")
	}
	again, _ := c.Bytes("mobileconfig")
	if string(again) != s {
		t.Fatal("profile identifiers must be stable")
	}
	other, _ := New(t.TempDir(), "")
	om, _ := other.Bytes("mobileconfig")
	if string(om) == s {
		t.Fatal("another CA must get another profile")
	}
	if strings.Contains(s, "PRIVATE KEY") {
		t.Fatal("no key material")
	}
}
