package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

type fakeWorker struct {
	applied    []string
	charts     []k8s.HelmRelease
	installed  []k8s.HelmChartSpec
	failApply  bool
	version    string
	versionErr error
	chartsErr  error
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
func (f *fakeWorker) ServerVersion(context.Context, uint) (string, error) {
	if f.version == "" {
		return "v1.34.2+k3s1", f.versionErr
	}
	return f.version, f.versionErr
}
func (f *fakeWorker) Charts(context.Context, uint) ([]k8s.HelmRelease, error) {
	return f.charts, f.chartsErr
}

func TestClusterCAEnableKeepsRootKeyOut(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	root, err := caSvc.Init("")
	require.NoError(t, err)
	w := &fakeWorker{}
	svc := NewClusterCAService(caSvc, w)

	st, err := svc.Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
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
	_, err := svc.Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
	assert.True(t, IsNotFound(err))
}

func TestClusterCADomains(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	_, err := caSvc.Init("")
	require.NoError(t, err)
	svc := NewClusterCAService(caSvc, &fakeWorker{})

	_, err = svc.Enable(context.Background(), 1, "Lab HA", nil)
	assert.True(t, IsInvalidInput(err), "a domain is required when there is no fleet domain")
	_, err = svc.Enable(context.Background(), 1, "lab", []string{"*.lab.lan"})
	assert.True(t, IsInvalidInput(err))
	_, err = svc.Enable(context.Background(), 1, "lab", []string{"localhost"})
	assert.True(t, IsInvalidInput(err), "single-label domains are refused")

	svc.FleetDomain = func() string { return "fleet.home.arpa" }
	d, err := svc.permittedDomains("Lab HA", nil, ca.Constraints{})
	require.NoError(t, err)
	assert.Equal(t, []string{"lab-ha.fleet.home.arpa"}, d, "default is a subdomain of the fleet domain, never the domain itself")
}

func TestAClusterCannotGetTheFleetsOrANodesNames(t *testing.T) {
	svc := NewClusterCAService(nil, &fakeWorker{})
	svc.FleetDomain = func() string { return "fleet.home.arpa" }
	svc.NodeNames = func() []string { return []string{"pi-03", "k3s-01.local"} }

	for _, d := range []string{"fleet.home.arpa", "home.arpa", "pi-03.fleet.home.arpa", "k3s-01.fleet.home.arpa", "a.pi-03.fleet.home.arpa"} {
		_, err := svc.permittedDomains("lab", []string{d}, ca.Constraints{})
		assert.True(t, IsInvalidInput(err), "%s must be refused", d)
	}
	for _, d := range []string{"apps.fleet.home.arpa", "lab.fleet.home.arpa", "apps.other.lan"} {
		got, err := svc.permittedDomains("lab", []string{d}, ca.Constraints{})
		require.NoError(t, err, d)
		assert.Equal(t, []string{d}, got)
	}

	// the default domain is checked too: a cluster called like a node is refused
	_, err := svc.permittedDomains("pi-03", nil, ca.Constraints{})
	assert.True(t, IsInvalidInput(err))
	got, err := svc.permittedDomains("Lab HA", nil, ca.Constraints{})
	require.NoError(t, err)
	assert.Equal(t, []string{"lab-ha.fleet.home.arpa"}, got)
}

// A fleet domain set after the root was made may be outside what the root can
// sign. The default falls back to a permitted name, and a name that is given says
// what to do.
func TestClusterDomainsOutsideTheRootsLimitsFallBackOrSayWhatToDo(t *testing.T) {
	svc := NewClusterCAService(nil, &fakeWorker{})
	limits := ca.DefaultConstraints()

	svc.FleetDomain = func() string { return "fleet.example.com" }
	got, err := svc.permittedDomains("Lab HA", nil, limits)
	require.NoError(t, err)
	assert.Equal(t, []string{"lab-ha.home.arpa"}, got, "the default falls back to a name the root allows")

	_, err = svc.permittedDomains("lab", []string{"apps.example.com"}, limits)
	require.Error(t, err)
	assert.True(t, IsInvalidInput(err))
	assert.Contains(t, err.Error(), "fleet.ca_extra_domains")
	assert.Contains(t, err.Error(), "home.arpa")

	svc.FleetDomain = func() string { return "fleet.home.arpa" }
	got, err = svc.permittedDomains("lab", nil, limits)
	require.NoError(t, err)
	assert.Equal(t, []string{"lab.fleet.home.arpa"}, got, "a fleet domain inside the limits is used as before")
}

func TestCertManagerChartIsPinned(t *testing.T) {
	assert.Regexp(t, `^v\d+\.\d+\.\d+$`, CertManagerVersion, "the chart must not float to whatever is newest")
}

func TestEnablingTwiceDoesNotMoveTheInstalledCertManager(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	_, err := caSvc.Init("")
	require.NoError(t, err)

	fresh := &fakeWorker{}
	require.NoError(t, func() error {
		_, err := NewClusterCAService(caSvc, fresh).Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
		return err
	}())
	assert.Equal(t, CertManagerVersion, fresh.installed[0].Version, "a cluster without it gets the pin")

	has := &fakeWorker{charts: []k8s.HelmRelease{{Name: "cert-manager", Namespace: "cert-manager", Version: "v1.14.5", Status: "deployed"}}}
	_, err = NewClusterCAService(caSvc, has).Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
	require.NoError(t, err)
	assert.Equal(t, "v1.14.5", has.installed[0].Version, "one that has it keeps its version, up or down")
}

func TestEnablePicksCertManagerByKubernetesVersion(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	_, err := caSvc.Init("")
	require.NoError(t, err)
	enable := func(w *fakeWorker) (ClusterCAStatus, error) {
		return NewClusterCAService(caSvc, w).Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
	}

	// The pin's own range gets the pin; 1.33 gets the older release.
	for v, want := range map[string]string{
		"v1.34.0+k3s1": CertManagerVersion, "v1.37.4+k3s1": CertManagerVersion, "v1.38.1+k3s2": CertManagerVersion,
		"v1.33.7+k3s1": certManagerOlder,
	} {
		w := &fakeWorker{version: v}
		st, err := enable(w)
		require.NoError(t, err, v)
		require.Len(t, w.installed, 1, v)
		assert.Equal(t, want, w.installed[0].Version, v)
		assert.Empty(t, st.Message, v)
	}

	// Newer than the range: installed, with a warning.
	w := &fakeWorker{version: "v1.39.0+k3s1"}
	st, err := enable(w)
	require.NoError(t, err)
	assert.Len(t, w.installed, 1)
	assert.Contains(t, st.Message, "1.39.0")

	// Older than anything supported: refused before anything reaches the cluster.
	for _, v := range []string{"v1.31.4+k3s1", "v1.32.9+k3s1"} {
		w := &fakeWorker{version: v}
		_, err := enable(w)
		require.ErrorIs(t, err, ErrInvalidInput, v)
		assert.Contains(t, err.Error(), "K3s v1.33")
		assert.Contains(t, err.Error(), v)
		assert.Empty(t, w.installed)
		assert.Empty(t, w.applied, "no secret is put there either")
	}

	// A version that cannot be read stops the install rather than guessing.
	w = &fakeWorker{versionErr: errors.New("unreachable")}
	_, err = enable(w)
	require.Error(t, err)
	assert.Empty(t, w.installed)

	// A cluster that already has cert-manager is left alone, whatever its version.
	w = &fakeWorker{version: "v1.31.4+k3s1", charts: []k8s.HelmRelease{{Name: "cert-manager", Namespace: "cert-manager", Version: "v1.14.5"}}}
	_, err = enable(w)
	require.NoError(t, err)
	assert.Equal(t, "v1.14.5", w.installed[0].Version)
}

func TestAnUnpinnedInstalledCertManagerStaysUnpinned(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	_, err := caSvc.Init("")
	require.NoError(t, err)
	// Installed before there was a pin: no version recorded, and a Kubernetes
	// the pinned chart does not cover. Enabling again must touch neither.
	w := &fakeWorker{version: "v1.31.4+k3s1", charts: []k8s.HelmRelease{{Name: "cert-manager", Namespace: "cert-manager", Status: "deployed"}}}
	_, err = NewClusterCAService(caSvc, w).Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
	require.NoError(t, err)
	require.Len(t, w.installed, 1)
	assert.Empty(t, w.installed[0].Version)
}

func TestEnableStopsWhenTheChartListCannotBeRead(t *testing.T) {
	_, db := newUnifiFixture(t)
	caSvc := NewCAService(db, t.TempDir())
	_, err := caSvc.Init("")
	require.NoError(t, err)
	w := &fakeWorker{chartsErr: errors.New("api timeout")}
	_, err = NewClusterCAService(caSvc, w).Enable(context.Background(), 1, "lab", []string{"apps.lab.lan"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not tell whether cert-manager is installed")
	assert.Empty(t, w.installed)
	assert.Empty(t, w.applied)
}
