package agentcmd

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/catrust"
)

// trustStore is where a CA certificate is put: the system trust store in real use.
type trustStore interface {
	Add(certPEM []byte, run func(...string) error) error
}

// joinTrust is what a new node needs to trust the fleet CA once it has joined.
type joinTrust struct {
	out        io.Writer
	client     *http.Client // verified by --pin or --ca-file, the same one the join used
	base       string       // the controller's /api/v1 address
	controller string
	root       bool
	store      func() (trustStore, error)
}

// maxCAFile caps what the node reads for a CA certificate.
const maxCAFile = 64 << 10

// trustAfterJoin puts the fleet CA in this node's trust store right after a join, so tools on the node accept
// certificates the fleet signed. It only ever acts over the verified connection the join used (never plain http, never
// an unverified one) and never fails the join: whatever stops it, the node says what to run instead.
//
// It stands aside while a root replacement is under way, because then "the CA" is two roots and which to trust is the
// administrator's call; it says so without saying why.
func (j joinTrust) trustAfterJoin() {
	switch status, _ := j.get("?which=next"); {
	case status == http.StatusOK:
		fmt.Fprintf(j.out, "The certificate authority is being replaced, so this node did not trust it yet. Your administrator will tell you when to run: sudo pi ca trust --controller %s --fingerprint <fingerprint>\n", j.controller)
		return
	case status != http.StatusNotFound:
		fmt.Fprintf(j.out, "Could not check the certificate authority (HTTP %d), so this node did not trust it. To do it later: sudo pi ca trust --controller %s --fingerprint <fingerprint>\n", status, j.controller)
		return
	}
	status, body := j.get("")
	if status != http.StatusOK {
		return // no CA yet, or not offered: nothing to trust
	}
	fp, err := catrust.Fingerprint(body)
	if err != nil {
		fmt.Fprintf(j.out, "The controller's CA certificate could not be read, so this node did not trust it: %v\n", err)
		return
	}
	limited, err := nameLimited(body)
	if err != nil || !limited {
		fmt.Fprintf(j.out, "This node did not trust the fleet CA by itself: it can sign for any name, or its limits could not be read. To trust it on purpose, run: sudo pi ca trust --controller %s --fingerprint %s\n", j.controller, fp)
		return
	}
	if !j.root {
		fmt.Fprintf(j.out, "To trust the fleet CA on this node, run: sudo pi ca trust --controller %s --fingerprint %s\n", j.controller, fp)
		return
	}
	store, err := j.store()
	if err == nil {
		err = store.Add(body, nil)
	}
	if err != nil {
		fmt.Fprintf(j.out, "Could not trust the fleet CA on this node (%v). To try again: sudo pi ca trust --controller %s --fingerprint %s\n", err, j.controller, fp)
		return
	}
	fmt.Fprintf(j.out, "Trusted the fleet CA (%s) on this node. Turn this off with --no-trust-ca; take it out with: sudo pi ca untrust\n", fp)
}

// nameLimited reports whether the certificate is a CA whose critical name constraints limit it to some names. Only
// such a root is trusted without a person checking its fingerprint, because a root without limits, if its key were
// stolen, could sign for any site. An unreadable certificate counts as not limited.
func nameLimited(certPEM []byte) (bool, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return false, errors.New("no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false, err
	}
	permitted := len(cert.PermittedDNSDomains) + len(cert.PermittedIPRanges)
	return cert.IsCA && cert.PermittedDNSDomainsCritical && permitted > 0, nil
}

// get fetches the public CA certificate; query is "" or "?which=next". It returns the status (0 on a network error)
// and the body.
func (j joinTrust) get(query string) (int, []byte) {
	resp, err := j.client.Get(j.base + "/ca/certificate" + query)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCAFile))
	if err != nil {
		return 0, nil
	}
	return resp.StatusCode, body
}

// maybeTrustCA runs trustAfterJoin unless the node was told not to, or the join did not go over a verified https
// connection.
func maybeTrustCA(out io.Writer, c *http.Client, controller string, insecure, off bool) {
	if off {
		return
	}
	if insecure || !strings.HasPrefix(controller, "https://") {
		fmt.Fprintln(out, "The join used plain http, so this node did not trust the fleet CA: it could not be checked.")
		return
	}
	joinTrust{
		out: out, client: c, controller: strings.TrimRight(controller, "/"), base: strings.TrimRight(controller, "/") + "/api/v1",
		root:  os.Geteuid() == 0,
		store: func() (trustStore, error) { return catrust.Detect() },
	}.trustAfterJoin()
}
