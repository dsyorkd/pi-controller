package agentcmd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/internal/catrust"
)

const defaultFleetTLSDir = serverDataDir + "/raft-tls"

// NewFleetCommand builds `fleet`, for taking part in the fleet's shared state.
func NewFleetCommand() *cobra.Command {
	root := &cobra.Command{Use: "fleet", Short: "Take part in the fleet's shared state"}

	var controller, fingerprint, token, id, dir string
	enrol := &cobra.Command{
		Use:   "enrol",
		Short: "Get this node's fleet identity with a token an admin made for it",
		Long: `Makes a key on this node, sends only its public half to a serving node, and
saves the signed certificate and the fleet CA, so this node can join the fleet's
encrypted traffic. The private key never leaves this node.

An admin makes the token (POST /api/v1/fleet/enrol-tokens) for this node's id and
address, and gives you the token and the CA fingerprint. The fingerprint is
checked before anything is trusted, and the token is never sent: only a MAC made
with it is.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if controller == "" || fingerprint == "" || token == "" || id == "" {
				return errors.New("--controller, --fingerprint, --token and --id are required")
			}
			if err := enrolNode(controller, fingerprint, token, id, dir); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved this node's fleet identity in %s. Start the controller with replication enabled.\n", dir)
			return nil
		},
	}
	enrol.Flags().StringVar(&controller, "controller", "", "a serving node, e.g. https://pi-03:8080")
	enrol.Flags().StringVar(&fingerprint, "fingerprint", "", "SHA-256 fingerprint of the fleet CA")
	enrol.Flags().StringVar(&token, "token", "", "the single-use enrolment token")
	enrol.Flags().StringVar(&id, "id", "", "this node's id, as the token was made for")
	enrol.Flags().StringVar(&dir, "dir", defaultFleetTLSDir, "where to save the identity (the controller's fleet.replication.tls_dir)")

	root.AddCommand(enrol)
	return root
}

func enrolNode(controller, fingerprint, token, id, dir string) error {
	caPEM, err := catrust.Fetch(controller, fingerprint)
	if err != nil {
		return err
	}
	key, err := ca.NewKey()
	if err != nil {
		return err
	}
	csr, err := ca.NewCSR(key, id)
	if err != nil {
		return err
	}
	tokenID, mac, err := ca.TokenMAC(token, csr)
	if err != nil {
		return err
	}
	certPEM, err := postEnrol(controller, tokenID, csr, mac)
	if err != nil {
		return err
	}
	if err := checkIssued(certPEM, caPEM, id, key); err != nil {
		return err
	}
	keyPEM, err := ca.KeyPEM(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// node.pem holds the certificate and its key together, so renewing it is one rename.
	nodePEM := append(append([]byte(nil), certPEM...), '\n')
	nodePEM = append(nodePEM, keyPEM...)
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), caPEM, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "node.pem"), nodePEM, 0o600)
}

// postEnrol sends the CSR. The connection is not verified: the answer is, by
// the pinned CA and by this node's own key, and the token is only ever used
// as a MAC key.
func postEnrol(controller, tokenID string, csr []byte, mac string) ([]byte, error) {
	body, err := json.Marshal(map[string]string{"token_id": tokenID, "csr": string(csr), "mac": mac})
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}, //nolint:gosec // the reply is checked against the pinned CA
	}
	resp, err := client.Post(strings.TrimRight(controller, "/")+"/api/v1/fleet/enrol", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the node refused the enrolment (%s): the token may be used up, expired or made for another id", resp.Status)
	}
	var out struct {
		Cert string `json:"cert"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return []byte(out.Cert), nil
}

// checkIssued makes sure the certificate we were given is ours: signed by the
// CA we pinned, for this node id, over the key we made.
func checkIssued(certPEM, caPEM []byte, id string, key *ecdsa.PrivateKey) error {
	blk, _ := pem.Decode(certPEM)
	if blk == nil {
		return errors.New("the node answered without a certificate")
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return errors.New("the CA certificate is not valid")
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Errorf("the certificate was not signed by the CA you pinned: %w", err)
	}
	if got, ok := ca.NodeID(cert); !ok || got != id {
		return fmt.Errorf("the certificate is not for node %q", id)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return errors.New("the certificate is not for this node's key")
	}
	return nil
}
