package services

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUICertSwapsAfterApproval(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)

	_, err := ui.Request()
	assert.True(t, IsNotFound(err), "needs a CA first")
	root, err := caSvc.Init("")
	require.NoError(t, err)

	st, err := ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "none", st.State)

	fallback := &tls.Certificate{Certificate: [][]byte{{1}}}
	get := ui.GetCertificate(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return fallback, nil })
	got, err := get(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	assert.Same(t, fallback, got, "configured certificate until approval")

	r, err := ui.Request()
	require.NoError(t, err)
	st, err = ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "pending", st.State)
	got, _ = get(&tls.ClientHelloInfo{})
	assert.Same(t, fallback, got, "still the old one while pending")

	_, err = caSvc.Approve(r.ID, "1", 24*time.Hour)
	require.NoError(t, err)
	st, err = ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "installed", st.State)
	assert.Contains(t, st.Names, "localhost")

	got, err = ui.load()
	require.NoError(t, err)
	require.NotNil(t, got)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(root.CACertPEM())
	_, err = got.Leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "localhost"})
	assert.NoError(t, err, "signed by the fleet CA")
}

func TestUICertDenied(t *testing.T) {
	_, db := newUnifiFixture(t)
	dir := t.TempDir()
	caSvc := NewCAService(db, dir)
	ui := NewUICertService(caSvc, nil, dir)
	_, err := caSvc.Init("")
	require.NoError(t, err)
	r, err := ui.Request()
	require.NoError(t, err)
	_, err = caSvc.Deny(r.ID, "1", "no")
	require.NoError(t, err)
	st, err := ui.Sync()
	require.NoError(t, err)
	assert.Equal(t, "denied", st.State)
	st, _ = ui.Sync()
	assert.Equal(t, "none", st.State, "denial is cleaned up")
}
