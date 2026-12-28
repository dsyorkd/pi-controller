package services

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/dsyorkd/pi-controller/internal/ca"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const (
	certManagerName    = "cert-manager"
	certManagerNS      = certManagerName
	certManagerRelease = certManagerName
	clusterIssuerName  = "pi-controller"
	clusterCASecret    = "pi-controller-ca"
)

// CertManagerVersion is the cert-manager chart a cluster gets when it has none,
// so enabling a cluster CA does not take whatever the chart repository publishes
// next. v1.22 supports Kubernetes 1.34 to 1.38 (cert-manager.io/docs/releases);
// the chart's `crds.enabled` value, used below, needs v1.15 or later. A cluster
// that already has cert-manager through this controller keeps the version it
// has: enabling never upgrades or downgrades it. Keep certManagerOlder and the
// range constants in step with it.
var CertManagerVersion = "v1.22.0"

// A cluster on Kubernetes 1.33 is below v1.22's range, so it gets the last
// release that supports it. Anything older than that is refused.
const (
	certManagerOlder    = "v1.21.4" // supports Kubernetes 1.33 to 1.36
	certManagerOlderMin = 33
	certManagerMinMinor = 34 // CertManagerVersion's range
	certManagerMaxMinor = 38
)

// ClusterWorker is the part of the cluster explorer that cluster certificates need.
type ClusterWorker interface {
	Apply(ctx context.Context, id uint, manifest, namespace string) ([]k8s.AppliedObject, error)
	InstallChart(ctx context.Context, id uint, spec k8s.HelmChartSpec) error
	Charts(ctx context.Context, id uint) ([]k8s.HelmRelease, error)
	ServerVersion(ctx context.Context, id uint) (string, error)
}

// ClusterCAStatus says how far a cluster is toward getting certificates from the fleet CA.
type ClusterCAStatus struct {
	Enabled     bool   `json:"enabled"`      // cert-manager is installed through this controller
	CertManager string `json:"cert_manager"` // none, installing, deployed or failed
	Issuer      string `json:"issuer"`       // none, ready or waiting
	IssuerName  string `json:"issuer_name,omitempty"`
	Message     string `json:"message,omitempty"`
}

// ClusterCAService gives a cluster certificates from the fleet CA without ever
// putting the CA's root key in it: the cluster gets its own intermediate CA,
// cert-manager signs with that, and the root's key stays on the controller.
type ClusterCAService struct {
	ca      *CAService
	cluster ClusterWorker
	// FleetDomain gives the fleet's DNS-SD domain, used to pick a default
	// domain for a cluster's certificates. It may be nil.
	FleetDomain func() string
	// NodeNames lists the fleet's node names. A cluster's certificates may never
	// be for a node's own name. It may be nil.
	NodeNames func() []string
}

// NewClusterCAService creates the service.
func NewClusterCAService(ca *CAService, cluster ClusterWorker) *ClusterCAService {
	return &ClusterCAService{ca: ca, cluster: cluster}
}

// Enable issues the cluster an intermediate CA, stores it as a secret, and
// installs cert-manager. The issuer is created by Status once cert-manager's
// CRDs exist.
//
// The intermediate is confined: TLS server certificates only, only for names
// under domains, and no IP addresses, so a stolen cluster key or a user of the
// cluster's issuer cannot impersonate a node or any other host. With no
// domains given, it gets "<cluster name>.<fleet domain>".
func (s *ClusterCAService) Enable(ctx context.Context, clusterID uint, clusterName string, domains []string) (ClusterCAStatus, error) {
	root, err := s.ca.Get()
	if err != nil {
		return ClusterCAStatus{}, err
	}
	name := strings.TrimSpace(clusterName)
	if name == "" {
		name = fmt.Sprintf("cluster-%d", clusterID)
	}
	domains, err = s.permittedDomains(name, domains, root.Constraints())
	if err != nil {
		return ClusterCAStatus{}, err
	}
	certPEM, keyPEM, err := root.IssueIntermediate("Pi Controller "+name+" CA", ca.IntermediateOptions{Domains: domains})
	if err != nil {
		return ClusterCAStatus{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	chartVersion, warning, err := s.planCertManager(ctx, clusterID)
	if err != nil {
		return ClusterCAStatus{}, err
	}
	if _, err := s.cluster.Apply(ctx, clusterID, intermediateSecretManifest(certPEM, keyPEM), ""); err != nil {
		return ClusterCAStatus{}, err
	}
	err = s.cluster.InstallChart(ctx, clusterID, k8s.HelmChartSpec{
		Name: certManagerRelease, Chart: certManagerName, Repo: "https://charts.jetstack.io",
		Version: chartVersion, Namespace: certManagerNS, CreateNamespace: true,
		Values: "crds:\n  enabled: true\n",
	})
	if err != nil {
		return ClusterCAStatus{}, err
	}
	st, err := s.Status(ctx, clusterID)
	if err == nil && warning != "" && st.Message == "" {
		st.Message = warning
	}
	return st, err
}

var kubeVersionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)`)

// planCertManager picks the chart version to install and any warning to show.
//
//   - A cluster that already has cert-manager through this controller keeps
//     its version, even an unpinned one (applying it again must not move it).
//     If the list of releases cannot be read, enabling stops.
//   - Kubernetes 1.33 gets certManagerOlder; 1.34 to 1.38 gets CertManagerVersion.
//   - Older than 1.33 is refused with the K3s version needed, rather than
//     installing something unsupported.
//   - Newer than the range is allowed with a warning, so a new K3s release does
//     not break the feature.
func (s *ClusterCAService) planCertManager(ctx context.Context, clusterID uint) (version, warning string, err error) {
	charts, cerr := s.cluster.Charts(ctx, clusterID)
	if cerr != nil {
		return "", "", fmt.Errorf("could not tell whether cert-manager is installed: %w", cerr)
	}
	for _, c := range charts {
		if c.Name == certManagerRelease && c.Namespace == certManagerNS {
			// Whatever it has, even no pinned version at all (how clusters
			// from before the pin got it): enabling again must not move it.
			return c.Version, "", nil
		}
	}
	v, err := s.cluster.ServerVersion(ctx, clusterID)
	if err != nil {
		return "", "", fmt.Errorf("could not check the cluster's Kubernetes version before installing cert-manager: %w", err)
	}
	m := kubeVersionPattern.FindStringSubmatch(v)
	if m == nil {
		return "", "", fmt.Errorf("%w: the cluster reports an unrecognised Kubernetes version %q", ErrInvalidInput, v)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	switch {
	case major != 1 || minor < certManagerOlderMin:
		return "", "", fmt.Errorf("%w: cert-manager supports Kubernetes 1.%d and newer (K3s v1.%d or later), but this cluster runs %s; upgrade or reinstall the cluster with a newer K3s",
			ErrInvalidInput, certManagerOlderMin, certManagerOlderMin, v)
	case minor < certManagerMinMinor:
		return certManagerOlder, "", nil
	case minor > certManagerMaxMinor:
		return CertManagerVersion, fmt.Sprintf("cert-manager %s is tested on Kubernetes up to 1.%d and this cluster runs %s; it is installed anyway and may need a newer cert-manager", CertManagerVersion, certManagerMaxMinor, v), nil
	}
	return CertManagerVersion, "", nil
}

func (s *ClusterCAService) permittedDomains(clusterName string, given []string, limits ca.Constraints) ([]string, error) {
	var out []string
	for _, d := range given {
		d = strings.ToLower(strings.Trim(strings.TrimSpace(d), "."))
		if !usableDomain(d) {
			return nil, fmt.Errorf("%w: %q is not a usable domain (use something like apps.lab.home.arpa)", ErrInvalidInput, d)
		}
		if why := s.reservedDomain(d); why != "" {
			return nil, fmt.Errorf("%w: %q %s", ErrInvalidInput, d, why)
		}
		if err := limits.CheckDomain(d); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		out = append(out, d)
	}
	if len(out) > 0 {
		return out, nil
	}
	if d := s.defaultDomain(clusterName); d != "" {
		// A fleet domain set after the root was made may be outside the root's
		// limits. Fall back to a name the root does allow instead of failing.
		if limits.CheckDomain(d) != nil {
			if fb := limits.FallbackDomain(clusterName); fb != "" && s.reservedDomain(fb) == "" {
				return []string{fb}, nil
			}
			return nil, fmt.Errorf("%w: the default domain %q is outside what this fleet's root may sign; choose a domain under %s, or set fleet.ca_extra_domains before the first node starts (limits are fixed when the root is made, so a root that exists needs a new one)", ErrInvalidInput, d, strings.Join(limits.DNS, ", "))
		}
		if why := s.reservedDomain(d); why != "" {
			return nil, fmt.Errorf("%w: the default domain %q %s; name the cluster differently or choose a domain", ErrInvalidInput, d, why)
		}
		return []string{d}, nil
	}
	return nil, fmt.Errorf("%w: choose the domain this cluster's certificates are for, for example apps.lab.home.arpa", ErrInvalidInput)
}

// reservedDomain says why a cluster may not be given d, or "" when it may. A
// cluster's certificates must never cover the fleet's own names: the fleet
// domain, a parent of it (which would include it), or a node's name.
func (s *ClusterCAService) reservedDomain(d string) string {
	if s.FleetDomain == nil {
		return ""
	}
	fd := strings.ToLower(strings.Trim(s.FleetDomain(), "."))
	if fd == "" {
		return ""
	}
	switch {
	case d == fd:
		return "is the fleet's own domain; give the cluster a subdomain of its own"
	case strings.HasSuffix(fd, "."+d):
		return "contains the fleet's domain, so it would cover the nodes' names"
	}
	if s.NodeNames != nil {
		for _, n := range s.NodeNames() {
			label, _, _ := strings.Cut(strings.ToLower(n), ".")
			if label != "" && (d == label || d == label+"."+fd || strings.HasSuffix(d, "."+label+"."+fd)) {
				return "is a node's own name"
			}
		}
	}
	return ""
}

func usableDomain(d string) bool {
	return d != "" && len(d) <= 120 && !strings.ContainsAny(d, " /*_") && strings.Contains(d, ".")
}

// defaultDomain is "<cluster name>.<fleet domain>", or "" without a fleet
// domain. It is never the fleet domain itself, which would let the cluster name a node.
func (s *ClusterCAService) defaultDomain(clusterName string) string {
	if s.FleetDomain == nil || s.FleetDomain() == "" {
		return ""
	}
	label := strings.Trim(strings.Map(dnsLabelRune, clusterName), "-")
	if label == "" {
		return ""
	}
	return label + "." + s.FleetDomain()
}

func dnsLabelRune(r rune) rune {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		return r
	case r >= 'A' && r <= 'Z':
		return r + 'a' - 'A'
	}
	return '-'
}

// UsesCertManager says whether cert-manager is installed through this controller on the cluster, which is where an
// intermediate signed by the fleet root lives. It only reads: nothing is applied.
func (s *ClusterCAService) UsesCertManager(ctx context.Context, clusterID uint) (bool, error) {
	charts, err := s.cluster.Charts(ctx, clusterID)
	if err != nil {
		return false, err
	}
	for _, c := range charts {
		if c.Name == certManagerRelease && c.Namespace == certManagerNS {
			return true, nil
		}
	}
	return false, nil
}

// Status reports progress and, once cert-manager is running, creates the
// issuer. It is safe to call repeatedly.
func (s *ClusterCAService) Status(ctx context.Context, clusterID uint) (ClusterCAStatus, error) {
	charts, err := s.cluster.Charts(ctx, clusterID)
	if err != nil {
		return ClusterCAStatus{}, err
	}
	st := ClusterCAStatus{CertManager: "none", Issuer: "none"}
	for _, c := range charts {
		if c.Name != certManagerRelease || c.Namespace != certManagerNS {
			continue
		}
		st.Enabled, st.CertManager, st.Message = true, c.Status, c.Message
	}
	if st.CertManager != "deployed" {
		return st, nil
	}
	if _, err := s.cluster.Apply(ctx, clusterID, clusterIssuerManifest(), ""); err != nil {
		// cert-manager's webhook and CRDs can take a moment after the chart reports deployed.
		st.Issuer, st.Message = "waiting", err.Error()
		return st, nil
	}
	st.Issuer, st.IssuerName, st.Message = "ready", clusterIssuerName, ""
	return st, nil
}

func yamlBlock(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("    " + line + "\n")
	}
	return b.String()
}

func intermediateSecretManifest(certPEM, keyPEM []byte) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: Secret
metadata:
  name: %[2]s
  namespace: %[1]s
type: kubernetes.io/tls
stringData:
  tls.crt: |
%[3]s  tls.key: |
%[4]s`, certManagerNS, clusterCASecret, yamlBlock(string(certPEM)), yamlBlock(string(keyPEM)))
}

func clusterIssuerManifest() string {
	return fmt.Sprintf(`apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: %s
spec:
  ca:
    secretName: %s
`, clusterIssuerName, clusterCASecret)
}
