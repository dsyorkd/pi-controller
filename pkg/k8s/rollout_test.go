package k8s

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func node(name string, unschedulable bool) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{Unschedulable: unschedulable}}
}

func state(t *testing.T, c *Client, name string) (bool, string) {
	t.Helper()
	n, err := c.clientset.CoreV1().Nodes().Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return n.Spec.Unschedulable, n.Annotations[RolloutCordonAnnotation]
}

func TestRolloutCordonOnlyUncordonsWhatItCordoned(t *testing.T) {
	c := &Client{clientset: fake.NewSimpleClientset(node("free", false), node("held", true))}
	ctx := context.Background()

	require.NoError(t, c.CordonForRollout(ctx, "free", "r1"))
	un, mark := state(t, c, "free")
	require.True(t, un)
	require.Equal(t, "r1", mark)
	require.NoError(t, c.CordonForRollout(ctx, "free", "r1")) // again: still ours
	require.NoError(t, c.UncordonForRollout(ctx, "free", "r1"))
	un, mark = state(t, c, "free")
	require.False(t, un)
	require.Empty(t, mark)

	// a node cordoned by someone else stays cordoned, and gets no mark
	require.NoError(t, c.CordonForRollout(ctx, "held", "r1"))
	un, mark = state(t, c, "held")
	require.True(t, un)
	require.Empty(t, mark)
	require.NoError(t, c.UncordonForRollout(ctx, "held", "r1"))
	un, _ = state(t, c, "held")
	require.True(t, un, "the rollout uncordoned a node it did not cordon")
}

func TestRolloutUncordonIgnoresAnotherRolloutsMark(t *testing.T) {
	c := &Client{clientset: fake.NewSimpleClientset(node("n", false))}
	ctx := context.Background()
	require.NoError(t, c.CordonForRollout(ctx, "n", "r1"))
	require.NoError(t, c.UncordonForRollout(ctx, "n", "r2"))
	un, mark := state(t, c, "n")
	require.True(t, un)
	require.Equal(t, "r1", mark)
	require.Error(t, c.CordonForRollout(ctx, "n", ""))
	require.NoError(t, c.UncordonForRollout(ctx, "n", ""))
	un, _ = state(t, c, "n")
	require.True(t, un)
}

func TestEtcdHealthy(t *testing.T) {
	answer, code := "ok", http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz/etcd" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(answer))
	}))
	defer srv.Close()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	c := &Client{clientset: cs}
	require.NoError(t, c.EtcdHealthy(context.Background()))
	answer, code = "[-]etcd failed", http.StatusInternalServerError
	require.Error(t, c.EtcdHealthy(context.Background()))
	answer, code = "maybe", http.StatusOK
	require.Error(t, c.EtcdHealthy(context.Background()))
	// no way to ask (a fake clientset has no REST client): unknown counts as not healthy
	require.Error(t, (&Client{clientset: fake.NewSimpleClientset()}).EtcdHealthy(context.Background()))
}
