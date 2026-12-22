package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const (
	certManagerName    = "cert-manager"
	certManagerNS      = certManagerName
	certManagerRelease = certManagerName
	clusterIssuerName  = "pi-controller"
	clusterCASecret    = "pi-controller-ca"
)

// CertManagerVersion pins the cert-manager chart. Empty installs the latest.
var CertManagerVersion = ""

// ClusterWorker is the part of the cluster explorer that cluster certificates need.
type ClusterWorker interface {
	Apply(ctx context.Context, id uint, manifest, namespace string) ([]k8s.AppliedObject, error)
	InstallChart(ctx context.Context, id uint, spec k8s.HelmChartSpec) error
	Charts(ctx context.Context, id uint) ([]k8s.HelmRelease, error)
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
}

// NewClusterCAService creates the service.
func NewClusterCAService(ca *CAService, cluster ClusterWorker) *ClusterCAService {
	return &ClusterCAService{ca: ca, cluster: cluster}
}

// Enable issues the cluster an intermediate CA, stores it as a secret, and
// installs cert-manager. The issuer is created by Status once cert-manager's
// CRDs exist.
func (s *ClusterCAService) Enable(ctx context.Context, clusterID uint, clusterName string) (ClusterCAStatus, error) {
	root, err := s.ca.Get()
	if err != nil {
		return ClusterCAStatus{}, err
	}
	name := strings.TrimSpace(clusterName)
	if name == "" {
		name = fmt.Sprintf("cluster-%d", clusterID)
	}
	certPEM, keyPEM, err := root.IssueIntermediate("Pi Controller " + name + " CA")
	if err != nil {
		return ClusterCAStatus{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if _, err := s.cluster.Apply(ctx, clusterID, intermediateSecretManifest(certPEM, keyPEM), ""); err != nil {
		return ClusterCAStatus{}, err
	}
	err = s.cluster.InstallChart(ctx, clusterID, k8s.HelmChartSpec{
		Name: certManagerRelease, Chart: certManagerName, Repo: "https://charts.jetstack.io",
		Version: CertManagerVersion, Namespace: certManagerNS, CreateNamespace: true,
		Values: "crds:\n  enabled: true\n",
	})
	if err != nil {
		return ClusterCAStatus{}, err
	}
	return s.Status(ctx, clusterID)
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
