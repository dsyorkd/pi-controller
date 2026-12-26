package integration

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/credentials"

	"github.com/dsyorkd/pi-controller/internal/agent"
	"github.com/dsyorkd/pi-controller/internal/agentclient"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/services"
)

// allLegacy treats every node as one that predates its own agent token, so the client's default token is sent to it.
func allLegacy(*models.Node) bool { return true }

func TestAgentRejectsMissingOrWrongToken(t *testing.T) {
	cases := map[string][]agentclient.Option{
		"no token":    nil,
		"wrong token": {agentclient.WithToken("not-the-token")},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			svc, out, _ := gpioFixture(t)
			port := freePort(t)
			startAgent(t, port)

			client := agentclient.New(port, 2*time.Second, opts...)
			t.Cleanup(func() { _ = client.Close() })
			svc.SetAgent(client)

			err := svc.Write(out.ID, 1)
			require.Error(t, err)
			assert.True(t, services.IsAgentUnavailable(err), "got %v", err)
			if name == "no token" {
				assert.Contains(t, err.Error(), "no agent token of its own", "the refusal should say what is missing")
			}

			stored, err := svc.GetByID(out.ID)
			require.NoError(t, err)
			assert.Equal(t, 0, stored.Value, "value must not change when the agent refuses")
		})
	}
}

func TestAgentRefusesToStartWithoutToken(t *testing.T) {
	_, err := agent.NewServer(&agent.Config{Address: "127.0.0.1", Port: freePort(t)}, logger.Default())
	require.Error(t, err)
}

func TestAgentOverTLS(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedCert(t, dir)

	svc, out, _ := gpioFixture(t)
	port := freePort(t)
	startAgentWith(t, &agent.Config{Address: "127.0.0.1", Port: port, Token: testAgentToken,
		TLSCertFile: certFile, TLSKeyFile: keyFile})

	creds, err := credentials.NewClientTLSFromFile(certFile, "")
	require.NoError(t, err)
	client := agentclient.New(port, 3*time.Second, agentclient.WithToken(testAgentToken), agentclient.WithSharedToken(allLegacy), agentclient.WithTLS(creds))
	t.Cleanup(func() { _ = client.Close() })
	svc.SetAgent(client)
	require.NoError(t, svc.Write(out.ID, 1))

	// A client that has a different certificate pinned for the node cannot reach it
	pins := &agentclient.MemPins{}
	require.NoError(t, pins.SetPin(out.NodeID, strings.Repeat("0", 64)))
	wrong := agentclient.New(port, time.Second, agentclient.WithToken(testAgentToken), agentclient.WithPins(pins))
	t.Cleanup(func() { _ = wrong.Close() })
	svc.SetAgent(wrong)
	require.Error(t, svc.Write(out.ID, 0))
}

func writeSelfSignedCert(t *testing.T, dir string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "pi-agent-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certFile = filepath.Join(dir, "agent.crt")
	keyFile = filepath.Join(dir, "agent.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}
