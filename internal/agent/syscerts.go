package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// Trusted certificate authorities. A CA added to the system's list is trusted by every program on the node that
// uses that list, to vouch for any site, so adding one is shown with its fingerprint and needs a tick. Only
// certificates added from here (file names that start with pictl-) are removed from here.

const (
	certOursPrefix = "pictl-"
	maxCertFile    = 64 << 10
	maxCertPEM     = 16 << 10
	maxCertAnchors = 200
	maxBundleBytes = 8 << 20
)

var certFingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

type certStore struct {
	tool   string
	dir    string
	bundle string
	update []string
}

// certStoreFor finds how this node keeps its trusted authorities: Debian and Ubuntu use update-ca-certificates,
// Fedora, RHEL and relatives use update-ca-trust.
func certStoreFor(e sysEnv) (certStore, bool) {
	switch {
	case e.has("update-ca-certificates"):
		return certStore{"update-ca-certificates", "/usr/local/share/ca-certificates", "/etc/ssl/certs/ca-certificates.crt", []string{"update-ca-certificates", "--fresh"}}, true
	case e.has("update-ca-trust"):
		return certStore{"update-ca-trust", "/etc/pki/ca-trust/source/anchors", "/etc/pki/tls/certs/ca-bundle.crt", []string{"update-ca-trust", "extract"}}, true
	}
	return certStore{}, false
}

func certPrint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.Raw)
	return hex.EncodeToString(sum[:])
}

// firstCert reads the first certificate in a PEM file.
func firstCert(b []byte) (*x509.Certificate, error) {
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return nil, fmt.Errorf("no certificate found")
		}
		if blk.Type == "CERTIFICATE" {
			return x509.ParseCertificate(blk.Bytes)
		}
	}
}

// bundlePrints reads the system's combined list and returns the fingerprints in it.
func bundlePrints(e sysEnv, st certStore) (map[string]bool, int64) {
	prints := map[string]bool{}
	f, err := os.Open(e.fs.path(st.bundle))
	if err != nil {
		return prints, 0
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBundleBytes))
	if err != nil {
		return prints, 0
	}
	var n int64
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		sum := sha256.Sum256(blk.Bytes)
		prints[hex.EncodeToString(sum[:])] = true
		n++
	}
	return prints, n
}

func isOursFile(name string) bool {
	return strings.HasPrefix(name, certOursPrefix) && strings.HasSuffix(name, ".crt")
}

func readAnchor(e sysEnv, st certStore, name string) *pb.CertAnchor {
	a := &pb.CertAnchor{File: cleanShown(name, 0), Ours: isOursFile(name)}
	p := e.fs.path(filepath.Join(st.dir, name))
	fi, err := os.Lstat(p)
	switch {
	case err != nil:
		a.Problem = "could not be read"
		return a
	case fi.Mode()&os.ModeSymlink != 0:
		a.Problem = "a link, not read"
		a.Ours = false
		return a
	case !fi.Mode().IsRegular() || fi.Size() > maxCertFile:
		a.Problem = "not a certificate file"
		return a
	}
	b, err := os.ReadFile(p)
	if err != nil {
		a.Problem = "could not be read"
		return a
	}
	c, err := firstCert(b)
	if err != nil {
		a.Problem = "not a readable certificate"
		return a
	}
	a.Subject, a.Issuer = cleanShown(c.Subject.String(), 0), cleanShown(c.Issuer.String(), 0)
	a.Fingerprint = certPrint(c)
	a.NotBefore, a.NotAfter = c.NotBefore.UTC().Format(time.RFC3339), c.NotAfter.UTC().Format(time.RFC3339)
	a.IsCa = c.BasicConstraintsValid && c.IsCA
	a.Expired = time.Now().After(c.NotAfter)
	return a
}

func collectCertificates(_ context.Context, e sysEnv) *pb.GetCertificatesResponse {
	r := &pb.GetCertificatesResponse{}
	st, ok := certStoreFor(e)
	if !ok {
		r.Warnings = append(r.Warnings, "this node has neither update-ca-certificates nor update-ca-trust, so its trusted authorities are not shown")
		return r
	}
	r.Known, r.Tool, r.AnchorDir, r.CanChange = true, st.tool, st.dir, true
	_, r.BundleCount = bundlePrints(e, st)
	ents, err := os.ReadDir(e.fs.path(st.dir))
	if err != nil {
		if !os.IsNotExist(err) {
			r.Warnings = append(r.Warnings, st.dir+" could not be read")
		}
		return r
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
	for _, en := range ents {
		if en.IsDir() {
			continue
		}
		if len(r.Anchors) >= maxCertAnchors {
			r.Truncated = true
			break
		}
		r.Anchors = append(r.Anchors, readAnchor(e, st, en.Name()))
	}
	return r
}

func (s *AgentService) GetCertificates(ctx context.Context, _ *pb.GetCertificatesRequest) (*pb.GetCertificatesResponse, error) {
	return collectCertificates(ctx, realSysEnv()), nil
}

type certChange struct{}

type certReq struct {
	remove bool
	cert   *x509.Certificate
	print  string
}

// parseCertRequest checks the request and, for an add, reads the one certificate it carries. Nothing the person
// pasted is written as it is: the file is made again from the parsed certificate.
func parseCertRequest(c *pb.SystemChange) (certReq, error) {
	bad := func(m string) (certReq, error) { return certReq{}, status.Error(codes.InvalidArgument, m) }
	switch c.GetCertAction() {
	case "remove":
		fp := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c.GetCertFingerprint()), ":", ""))
		if !certFingerprintRe.MatchString(fp) {
			return bad("give the SHA-256 fingerprint of the certificate to remove")
		}
		return certReq{remove: true, print: fp}, nil
	case "add":
		in := strings.TrimSpace(c.GetCertPem())
		if in == "" || len(in) > maxCertPEM {
			return bad("give one certificate in PEM form, up to 16 KB")
		}
		blk, rest := pem.Decode([]byte(in))
		if blk == nil || blk.Type != "CERTIFICATE" {
			return bad("the text is not a PEM certificate")
		}
		if strings.TrimSpace(string(rest)) != "" {
			return bad("give exactly one certificate and nothing else")
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return bad("the certificate could not be read")
		}
		return certReq{cert: cert, print: certPrint(cert)}, nil
	}
	return bad(`the action must be "add" or "remove"`)
}

func anchorFileName(fp string) string { return certOursPrefix + fp[:16] + ".crt" }

func colonPrint(fp string) string {
	var parts []string
	for i := 0; i+2 <= len(fp); i += 2 {
		parts = append(parts, fp[i:i+2])
	}
	return strings.ToUpper(strings.Join(parts, ":"))
}

func weakSignature(a x509.SignatureAlgorithm) bool {
	switch a {
	case x509.MD2WithRSA, x509.MD5WithRSA, x509.SHA1WithRSA, x509.ECDSAWithSHA1, x509.DSAWithSHA1:
		return true
	}
	return false
}

// weakKey says why a certificate's own key is too weak to trust, or "".
func weakKey(c *x509.Certificate) string {
	switch k := c.PublicKey.(type) {
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return fmt.Sprintf("this certificate has a %d-bit RSA key; 2048 bits is the least that is trusted", k.N.BitLen())
		}
	case *ecdsa.PublicKey:
		if k.Curve.Params().BitSize < 256 {
			return fmt.Sprintf("this certificate has a %d-bit elliptic curve key; 256 bits is the least that is trusted", k.Curve.Params().BitSize)
		}
	}
	return ""
}

// refuseAdd says why a certificate must not be added, or "".
func refuseAdd(c *x509.Certificate, prints map[string]bool, anchors []*pb.CertAnchor) string {
	now := time.Now()
	switch {
	case !c.BasicConstraintsValid || !c.IsCA:
		return "this is not a certificate authority (it is not marked as one), so trusting it would not do what is meant; add the CA that signed it"
	case now.After(c.NotAfter):
		return "this certificate expired on " + c.NotAfter.UTC().Format("2006-01-02")
	case now.Before(c.NotBefore):
		return "this certificate is not valid until " + c.NotBefore.UTC().Format("2006-01-02")
	case weakSignature(c.SignatureAlgorithm):
		return "this certificate is signed with a weak method (" + c.SignatureAlgorithm.String() + ")"
	case weakKey(c) != "":
		return weakKey(c)
	case prints[certPrint(c)]:
		return "this authority is already trusted by the node"
	}
	for _, a := range anchors {
		if a.GetFingerprint() == certPrint(c) {
			return "this certificate is already in " + a.GetFile()
		}
	}
	return ""
}

func (certChange) plan(_ context.Context, e sysEnv, c *pb.SystemChange) (*pb.SystemChangePlan, error) {
	w, err := parseCertRequest(c)
	if err != nil {
		return nil, err
	}
	st, ok := certStoreFor(e)
	p := &pb.SystemChangePlan{}
	if !ok {
		p.Summary = "Change the trusted certificate authorities"
		p.Refused = "this node has neither update-ca-certificates nor update-ca-trust"
		return p, nil
	}
	prints, _ := bundlePrints(e, st)
	anchors := collectCertificates(context.Background(), e).GetAnchors()
	if w.remove {
		p.Summary, p.Before, p.After = "Stop trusting the authority "+colonPrint(w.print)[:23]+"…", "trusted", "not trusted"
		var found *pb.CertAnchor
		for _, a := range anchors {
			if a.GetFingerprint() == w.print {
				found = a
			}
		}
		switch {
		case found == nil:
			p.Refused = "no certificate with this fingerprint is in " + st.dir
		case !found.GetOurs():
			p.Refused = found.GetFile() + " was not added from here, so it is left to whoever added it"
		default:
			p.Summary = "Stop trusting " + found.GetSubject()
			p.Steps = []string{"delete " + filepath.Join(st.dir, found.GetFile()), "run " + strings.Join(st.update, " ")}
			p.Warnings = []string{"Sites and programs that rely on this authority will stop being trusted on this node."}
		}
		return p, nil
	}
	name := anchorFileName(w.print)
	p.Summary = "Trust the certificate authority " + cleanShown(w.cert.Subject.String(), 0)
	p.Before, p.After = "not trusted", "trusted by programs on this node that use the system list"
	p.Refused = refuseAdd(w.cert, prints, anchors)
	p.Steps = []string{"write " + filepath.Join(st.dir, name), "run " + strings.Join(st.update, " ")}
	p.Warnings = []string{
		"Issuer: " + cleanShown(w.cert.Issuer.String(), 0) + ". Valid until " + w.cert.NotAfter.UTC().Format("2006-01-02") + ".",
		"SHA-256 fingerprint: " + colonPrint(w.print) + ". Check it against the place you got the certificate from.",
		"Anyone who holds this authority's key can make a certificate for any site that every program using the system list on this node will accept. Add only an authority you control or have verified.",
	}
	if len(w.cert.PermittedDNSDomains) == 0 && len(w.cert.PermittedIPRanges) == 0 {
		p.Warnings = append(p.Warnings, "It has no name limits, so it can vouch for any site.")
	}
	if time.Until(w.cert.NotAfter) < 30*24*time.Hour {
		p.Warnings = append(p.Warnings, "It expires within 30 days.")
	}
	p.NeedsAck = p.Refused == ""
	if p.Refused == "" && !c.GetAckRisk() {
		p.Warnings = append(p.Warnings, "Read the warnings above and tick the box to go on.")
	}
	return p, nil
}

func (certChange) apply(_ context.Context, e sysEnv, c *pb.SystemChange, s *stepper) error {
	w, err := parseCertRequest(c)
	if err != nil {
		return err
	}
	st, ok := certStoreFor(e)
	if !ok {
		return fmt.Errorf("this node has no tool for its trusted authorities")
	}
	prints, _ := bundlePrints(e, st)
	anchors := collectCertificates(context.Background(), e).GetAnchors()
	ctx := context.Background()
	if w.remove {
		var name string
		for _, a := range anchors {
			if a.GetFingerprint() == w.print && a.GetOurs() {
				name = a.GetFile()
			}
		}
		if name == "" {
			return fmt.Errorf("no certificate added from here has this fingerprint")
		}
		path := filepath.Join(st.dir, name)
		s.record(st.update) // the list is rebuilt last when rolling back, after the file is put back
		s.snapshot(path)
		if err := os.Remove(e.fs.path(path)); err != nil {
			return err
		}
		return s.run(ctx, nil, st.update...)
	}
	if why := refuseAdd(w.cert, prints, anchors); why != "" {
		return fmt.Errorf("%s", why)
	}
	if !c.GetAckRisk() {
		return status.Error(codes.FailedPrecondition, "adding an authority has a warning; confirm that you have read it")
	}
	body := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: w.cert.Raw})
	s.record(st.update)
	if err := s.writeFile(filepath.Join(st.dir, anchorFileName(w.print)), body, 0o644); err != nil {
		return err
	}
	return s.run(ctx, nil, st.update...)
}

func (certChange) verify(_ context.Context, e sysEnv, c *pb.SystemChange) error {
	w, err := parseCertRequest(c)
	if err != nil {
		return err
	}
	st, ok := certStoreFor(e)
	if !ok {
		return fmt.Errorf("this node has no tool for its trusted authorities")
	}
	prints, _ := bundlePrints(e, st)
	if w.remove && prints[w.print] {
		return fmt.Errorf("the authority is still in the system list")
	}
	if !w.remove && !prints[w.print] {
		return fmt.Errorf("the authority is not in the system list after the update")
	}
	return nil
}
