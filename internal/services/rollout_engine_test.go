package services

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/dsyorkd/pi-controller/internal/rollout"
	"github.com/dsyorkd/pi-controller/internal/rollout/adapters"
	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

// engineAgent satisfies RolloutAgent; the calls a test does not make are never reached.
type engineAgent struct{ RolloutAgent }

type scriptedKube struct {
	name    string
	err     error
	version string
	calls   *[]string
}

func (s scriptedKube) rec(what string) error {
	*s.calls = append(*s.calls, s.name+":"+what)
	return s.err
}
func (s scriptedKube) CordonForRollout(context.Context, string, string) error { return s.rec("cordon") }
func (s scriptedKube) UncordonForRollout(context.Context, string, string) error {
	return s.rec("uncordon")
}
func (s scriptedKube) EtcdHealthy(context.Context) error       { return s.rec("etcd") }
func (s scriptedKube) DrainNode(context.Context, string) error { return s.rec("drain") }
func (s scriptedKube) NodeNotReady(context.Context, string) (bool, error) {
	return false, s.rec("ready")
}
func (s scriptedKube) ListServerNodes(context.Context) ([]k8s.ServerNode, error) {
	return nil, s.rec("servers")
}
func (s scriptedKube) NodeKubeletVersion(context.Context, string) (string, error) {
	return s.version, s.rec("version")
}

func TestFailoverKubeMovesOnOnlyWhenAServerCannotBeReached(t *testing.T) {
	var calls []string
	down := scriptedKube{name: "a", err: errors.New("connection refused"), calls: &calls}
	up := scriptedKube{name: "b", version: "v1.34.13+k3s1", calls: &calls}
	f := &failoverKube{clients: []adapters.KubeOps{down, up}}

	v, err := f.NodeKubeletVersion(context.Background(), "n1")
	require.NoError(t, err)
	assert.Equal(t, "v1.34.13+k3s1", v)
	assert.Equal(t, []string{"a:version", "b:version"}, calls, "the second server answered when the first was down")

	// an answer from the API itself is final, even an error
	calls = nil
	apiErr := apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, "n1")
	f = &failoverKube{clients: []adapters.KubeOps{scriptedKube{name: "a", err: apiErr, calls: &calls}, up}}
	require.Error(t, f.CordonForRollout(context.Background(), "n1", "ro-1"))
	assert.Equal(t, []string{"a:cordon"}, calls, "a not-found is an answer, not a reason to ask another server")

	// every server down: the last error
	calls = nil
	f = &failoverKube{clients: []adapters.KubeOps{down, down}}
	assert.EqualError(t, f.DrainNode(context.Background(), "n1"), "connection refused")
	assert.Error(t, (&failoverKube{}).EtcdHealthy(context.Background()), "no connection at all is an error")
}

func TestEngineBuilderRefusesWhatIsMissingAndBuildsPerRollout(t *testing.T) {
	fx := newK3sFixture(t)
	st := NewRolloutStore(fx.db)
	fx.cluster.KubeConfig = base64.StdEncoding.EncodeToString([]byte("apiVersion: v1"))
	require.NoError(t, fx.db.DB().Save(fx.cluster).Error)
	var calls []string
	factory := func([]byte) (adapters.KubeOps, error) {
		return scriptedKube{name: "a", version: "v1", calls: &calls}, nil
	}
	ctl := &fakeMaintenance{}
	maint := NewRolloutMaintenance(fx.db, ctl, st)
	r := newRollout(t, "ro-1", "n1")
	r.Cluster = fx.cluster.Name
	r.Settings = rollout.Settings{TargetK3s: "v1.34.13+k3s1", AutoRollbackFailing: true, SoakSeconds: 90, AllowNetboot: []string{"n1"}}

	_, err := NewRolloutEngineBuilder(RolloutEngineDeps{DB: fx.db, Kube: factory, Maint: maint, Store: st})(r)
	require.Error(t, err, "no agent")
	_, err = NewRolloutEngineBuilder(RolloutEngineDeps{DB: fx.db, Agent: engineAgent{}, Kube: factory, Store: st})(r)
	require.Error(t, err, "no way to hold upgrade mode")

	e, err := NewRolloutEngineBuilder(RolloutEngineDeps{DB: fx.db, Agent: engineAgent{}, Kube: factory, Maint: maint, Store: st})(r)
	require.NoError(t, err)
	assert.True(t, e.AutoRollbackFailing)
	assert.Equal(t, 90.0, e.Soak.Seconds())
	kube, ok := e.Cluster.(*adapters.Kube)
	require.True(t, ok)
	assert.Equal(t, "ro-1", kube.Owner, "each rollout marks the nodes it cordons with its own id")
	_, ok = e.Node.(adapters.Machine)
	assert.True(t, ok)

	ghost := newRollout(t, "ro-2", "n1")
	ghost.Cluster = "ghost"
	_, err = NewRolloutEngineBuilder(RolloutEngineDeps{DB: fx.db, Agent: engineAgent{}, Kube: factory, Maint: maint, Store: st})(ghost)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))
}
