package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

type fakeWorker struct {
	applied   []string
	charts    []k8s.HelmRelease
	installed []k8s.HelmChartSpec
	failApply bool
}

func (f *fakeWorker) Apply(_ context.Context, _ uint, m, _ string) ([]k8s.AppliedObject, error) {
	if f.failApply && strings.Contains(m, "ClusterIssuer") {
		return nil, errors.New("no matches for kind ClusterIssuer")
	}
	f.applied = append(f.applied, m)
	return nil, nil
}
func (f *fakeWorker) InstallChart(_ context.Context, _ uint, s k8s.HelmChartSpec) error {
	f.installed = append(f.installed, s)
	return nil
}
func (f *fakeWorker) Charts(context.Context, uint) ([]k8s.HelmRelease, error) { return f.charts, nil }

func TestClusterCAEnableKeepsRootKeyOut(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	root, err := caSvc.Init("")
	require.NoError(t, err)
	w := &fakeWorker{}
	svc := NewClusterCAService(caSvc, w)

	st, err := svc.Enable(context.Background(), 1, "lab")
	require.NoError(t, err)
	assert.Equal(t, "none", st.CertManager, "chart not reported yet")
	require.Len(t, w.installed, 1)
	assert.Equal(t, "cert-manager", w.installed[0].Chart)

	// The secret holds an intermediate and its key, never the root's.
	var docs []map[string]any
	parts := strings.Split(w.applied[0], "\n---\napiVersion")
	parts[1] = "apiVersion" + parts[1]
	for _, d := range parts {
		var m map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(d), &m))
		docs = append(docs, m)
	}
	secret := docs[1]["stringData"].(map[string]any)
	assert.Contains(t, secret["tls.crt"], "BEGIN CERTIFICATE")
	assert.Contains(t, secret["tls.key"], "EC PRIVATE KEY")
	assert.NotEqual(t, strings.TrimSpace(string(root.CACertPEM())), strings.TrimSpace(secret["tls.crt"].(string)))
}

func TestClusterCAStatusCreatesIssuerWhenReady(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	_, err := caSvc.Init("")
	require.NoError(t, err)
	w := &fakeWorker{charts: []k8s.HelmRelease{{Name: "cert-manager", Namespace: "cert-manager", Status: "installing"}}}
	svc := NewClusterCAService(caSvc, w)

	st, err := svc.Status(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, ClusterCAStatus{Enabled: true, CertManager: "installing", Issuer: "none"}, st)
	assert.Empty(t, w.applied)

	w.charts[0].Status = "deployed"
	w.failApply = true
	st, _ = svc.Status(context.Background(), 1)
	assert.Equal(t, "waiting", st.Issuer)

	w.failApply = false
	st, err = svc.Status(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, "ready", st.Issuer)
	assert.Equal(t, "pi-controller", st.IssuerName)
	assert.Contains(t, w.applied[0], "secretName: pi-controller-ca")
}

func TestClusterCAEnableNeedsCA(t *testing.T) {
	_, db := newUnifiFixture(t)
	svc := NewClusterCAService(NewCAService(db, t.TempDir()), &fakeWorker{})
	_, err := svc.Enable(context.Background(), 1, "lab")
	assert.True(t, IsNotFound(err))
}
