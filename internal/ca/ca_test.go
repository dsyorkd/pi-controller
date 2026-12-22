package ca

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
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

func TestIntermediateSignsChainThatVerifies(t *testing.T) {
	root, _ := New(t.TempDir(), "")
	interPEM, interKey, err := root.IssueIntermediate("lab cluster")
	if err != nil {
		t.Fatal(err)
	}
	ib, _ := pem.Decode(interPEM)
	inter, err := x509.ParseCertificate(ib.Bytes)
	if err != nil || !inter.IsCA || inter.MaxPathLen != 0 {
		t.Fatalf("intermediate: %v %+v", err, inter)
	}
	// A leaf signed by the intermediate verifies against the root through it.
	kb, _ := pem.Decode(interKey)
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	sub := &CA{cert: inter, key: key, pem: interPEM}
	leaf := issue(t, sub, SignOptions{Names: []string{"app.cluster.lan"}, Usage: UsageServer})
	lb, _ := pem.Decode(leaf)
	lc, _ := x509.ParseCertificate(lb.Bytes)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(root.CACertPEM())
	inters := x509.NewCertPool()
	inters.AddCert(inter)
	if _, err := lc.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inters, DNSName: "app.cluster.lan"}); err != nil {
		t.Fatal(err)
	}
	// The intermediate cannot mint further CAs.
	if _, _, err := sub.IssueIntermediate("x"); err == nil {
		t.Fatal("an intermediate must not issue intermediates")
	}
}
