package services

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

type stubExplorer struct {
	KubeExplorerClient
	err error
}

func (s stubExplorer) ListNamespaces(context.Context) ([]k8s.NamespaceInfo, error) {
	return []k8s.NamespaceInfo{{Name: "default"}}, s.err
}

func newExplorer(t *testing.T, ha bool, factory KubeExplorerFactory) (*ClusterExplorer, uint) {
	t.Helper()
	log := logger.Default()
	db, err := storage.New(&storage.Config{Path: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: "5m", LogLevel: "error"}, log)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	c := &models.Cluster{Name: "lab", Status: models.ClusterStatusActive, HA: ha, MasterEndpoint: "https://10.0.0.1:6443",
		KubeConfig: base64.StdEncoding.EncodeToString([]byte("server: https://10.0.0.1:6443"))}
	require.NoError(t, db.DB().Create(c).Error)
	for i, ip := range []string{"10.0.0.1", "10.0.0.2"} {
		n := &models.Node{Name: ip, IPAddress: ip, MACAddress: "02:00:00:00:00:0" + string(rune('1'+i)), ClusterID: &c.ID, Role: models.NodeRoleMaster}
		require.NoError(t, db.DB().Create(n).Error)
	}
	return NewClusterExplorer(db, log, factory), c.ID
}

func TestExplorer_HAFailsOverToAnotherServer(t *testing.T) {
	var tried []string
	factory := func(kc []byte) (KubeExplorerClient, error) {
		tried = append(tried, string(kc))
		if string(kc) == "server: https://10.0.0.1:6443" {
			return stubExplorer{err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, nil
		}
		return stubExplorer{}, nil
	}
	s, id := newExplorer(t, true, factory)
	out, err := s.Namespaces(context.Background(), id)
	require.NoError(t, err)
	assert.Len(t, out, 1)
	assert.Equal(t, []string{"server: https://10.0.0.1:6443", "server: https://10.0.0.2:6443"}, tried)
}

func TestExplorer_UnreachableAndAPIErrors(t *testing.T) {
	down := func([]byte) (KubeExplorerClient, error) {
		return stubExplorer{err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, nil
	}
	s, id := newExplorer(t, false, down)
	_, err := s.Namespaces(context.Background(), id)
	assert.ErrorIs(t, err, ErrClusterUnreachable)

	denied := func([]byte) (KubeExplorerClient, error) {
		return stubExplorer{err: apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "", errors.New("no"))}, nil
	}
	s, id = newExplorer(t, false, denied)
	_, err = s.Namespaces(context.Background(), id)
	var apiErr *KubeAPIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 403, apiErr.Status)
}

func TestExplorer_NoKubeconfigYet(t *testing.T) {
	s, id := newExplorer(t, false, nil)
	require.NoError(t, s.db.DB().Model(&models.Cluster{}).Where("id = ?", id).Update("kube_config", "").Error)
	_, err := s.Kubeconfig(id)
	assert.ErrorIs(t, err, ErrConflict)
}

func TestClassifyKubeError_WrongTypeIsTheManifestsFault(t *testing.T) {
	err := apierrors.NewInternalError(errors.New(`failed to create typed patch object (/v1, Kind=Deployment): .spec.replicas: expected numeric (int or float), got string`))
	var apiErr *KubeAPIError
	require.ErrorAs(t, classifyKubeError(&k8s.ApplyError{Object: `Deployment "web"`, Err: err,
		Applied: []k8s.AppliedObject{{Kind: "Namespace", Name: "demo"}}}), &apiErr)
	assert.Equal(t, 422, apiErr.Status)
	assert.Contains(t, apiErr.Message, "already applied and left in place: namespace/demo")
}
