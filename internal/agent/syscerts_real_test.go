package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRealCertificatesWithTheNodesOwnTool runs the change against the real trust tool (update-ca-certificates on
// Debian and Ubuntu, update-ca-trust on Fedora and RHEL), in a throwaway container (PI_CERT_REAL=1). It adds an
// authority, checks the real combined list holds it, and rolls the change back.
func TestRealCertificatesWithTheNodesOwnTool(t *testing.T) {
	if os.Getenv("PI_CERT_REAL") != "1" {
		t.Skip("set PI_CERT_REAL=1 in a throwaway container with ca-certificates installed")
	}
	e := realSysEnv()
	st, ok := certStoreFor(e)
	require.True(t, ok, "neither update-ca-certificates nor update-ca-trust is installed")
	t.Log("tool:", st.tool)
	c1, pemText := makeCert(t, certOpts{cn: "Pi Controller real test CA", ca: true})
	req := certReqAdd(string(pemText), true)
	p, err := certChange{}.plan(context.Background(), e, req)
	require.NoError(t, err)
	require.Empty(t, p.Refused)

	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, certChange{}.verify(context.Background(), e, req), "the real list holds the new authority")
	link := filepath.Join("/etc/ssl/certs", certOursPrefix+certPrint(c1)[:16]+".pem")
	if st.tool == "update-ca-certificates" {
		_, err = os.Lstat(link)
		assert.NoError(t, err, "the tool linked it into /etc/ssl/certs")
	}

	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 60*time.Second, 200*time.Millisecond)
	prints, _ := bundlePrints(e, mustStore(t, e))
	assert.False(t, prints[certPrint(c1)], "rolled back out of the real list")
	if st.tool == "update-ca-certificates" {
		_, err = os.Lstat(link)
		assert.True(t, os.IsNotExist(err), "and out of /etc/ssl/certs")
	}
}
