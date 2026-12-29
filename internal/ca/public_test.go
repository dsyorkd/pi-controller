package ca

import (
	"errors"
	"testing"
)

// A node that is not a holder shows and hands out the root certificate; nothing it does can sign.
func TestAPublicRootShowsTheCertificateAndRefusesEverythingThatNeedsTheKey(t *testing.T) {
	full, err := New(t.TempDir(), "test root")
	if err != nil {
		t.Fatal(err)
	}
	pub, err := PublicRoot(full.CACertPEM())
	if err != nil {
		t.Fatal(err)
	}
	if pub.Fingerprint() != full.Fingerprint() || pub.Subject() != full.Subject() {
		t.Fatal("the public root shows the same certificate")
	}

	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := NewCSR(k, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.Sign(csr, SignOptions{Names: []string{"x.home.arpa"}}); !errors.Is(err, ErrPublicOnly) {
		t.Fatalf("Sign: %v", err)
	}
	if _, _, err := pub.IssueIntermediate("i", IntermediateOptions{Domains: []string{"a.home.arpa"}}); !errors.Is(err, ErrPublicOnly) {
		t.Fatalf("IssueIntermediate: %v", err)
	}
	if _, err := pub.Attest([]byte("m")); !errors.Is(err, ErrPublicOnly) {
		t.Fatalf("Attest: %v", err)
	}
	if err := pub.Save(t.TempDir()); !errors.Is(err, ErrPublicOnly) {
		t.Fatalf("Save: %v", err)
	}
	if _, err := PublicRoot([]byte("not pem")); err == nil {
		t.Fatal("garbage is refused")
	}
}
