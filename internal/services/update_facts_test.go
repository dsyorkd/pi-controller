package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/updateplan"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type joinFact struct {
	init, known bool
	err         error
}

type fakeSources struct {
	nodes    []models.Node
	inv      map[string]*pb.GetSystemInventoryResponse
	invErr   map[string]error
	versions map[string]*pb.PackageVersionsResponse
	kube     map[string]KubeNodeFact
	kubeErr  error
	etcd     map[string]bool
	etcdErr  map[string]error
	api      string
	join     map[string]joinFact
	// preview answers what upgrading the named packages would also change, per node; a node with no entry changes nothing else.
	preview    map[string]func(names []string) *pb.PackagePreview
	previewErr map[string]error
	previews   map[string][][]string
	queries    map[string][][]string
	mu         sync.Mutex
}

func (f *fakeSources) ClusterNodes(string) ([]models.Node, error) { return f.nodes, nil }
func (f *fakeSources) Inventory(_ context.Context, n *models.Node) (*pb.GetSystemInventoryResponse, error) {
	if err := f.invErr[n.Name]; err != nil {
		return nil, err
	}
	return f.inv[n.Name], nil
}
func (f *fakeSources) PackageVersions(_ context.Context, n *models.Node, names []string) (*pb.PackageVersionsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queries == nil {
		f.queries = map[string][][]string{}
	}
	f.queries[n.Name] = append(f.queries[n.Name], names)
	return f.versions[n.Name], nil
}
func (f *fakeSources) PreviewUpgrade(_ context.Context, n *models.Node, names []string) (*pb.PackagePreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.previews == nil {
		f.previews = map[string][][]string{}
	}
	f.previews[n.Name] = append(f.previews[n.Name], append([]string(nil), names...))
	if err := f.previewErr[n.Name]; err != nil {
		return nil, err
	}
	if fn := f.preview[n.Name]; fn != nil {
		return fn(names), nil
	}
	return &pb.PackagePreview{Simulated: true}, nil
}
func (f *fakeSources) KubeNodes(context.Context, string) (map[string]KubeNodeFact, error) {
	return f.kube, f.kubeErr
}
func (f *fakeSources) EtcdHealthy(_ context.Context, n *models.Node) (bool, error) {
	return f.etcd[n.Name], f.etcdErr[n.Name]
}
func (f *fakeSources) ServerJoin(_ context.Context, n *models.Node) (bool, bool, error) {
	j := f.join[n.Name]
	return j.init, j.known, j.err
}
func (f *fakeSources) ServesAPI(n *models.Node) bool { return n.Name == f.api }

func upd(names ...string) []*pb.PackageUpdateInfo {
	var out []*pb.PackageUpdateInfo
	for _, n := range names {
		out = append(out, &pb.PackageUpdateInfo{Name: n, CurrentVersion: "1", NewVersion: "2"})
	}
	return out
}

func TestGatherUpdateFacts(t *testing.T) {
	src := &fakeSources{
		nodes: []models.Node{
			{Name: "s1", Role: models.NodeRoleMaster, Architecture: "arm64"},
			{Name: "w1", Role: models.NodeRoleWorker},
			{Name: "w2", Role: models.NodeRoleWorker},
		},
		inv: map[string]*pb.GetSystemInventoryResponse{
			"s1": {PackageManager: "apt", Restart: &pb.RestartInfo{State: "yes"}, Updates: []*pb.PackageUpdateInfo{{Name: "linux-image-6", Security: "security"}, {Name: "curl", Security: "other"}}},
			"w1": {PackageManager: "apt", Architecture: "amd64", Netboot: true, Updates: upd("postgresql-16")},
			"w2": {PackageManager: "apt", Updates: nil},
		},
		versions: map[string]*pb.PackageVersionsResponse{
			"s1": {RestoreSupported: true, Packages: []*pb.PackageVersionInfo{
				{Name: "linux-image-6", InstalledVersion: "1", CandidateVersion: "2", KernelOrFirmware: true},
				{Name: "curl", InstalledVersion: "1", CandidateVersion: "2"},
				{Name: "linux-firmware", InstalledVersion: "5", CandidateVersion: "5", KernelOrFirmware: true}, // nothing waits
			}},
			"w1": {RestoreSupported: false, UnsupportedReason: "no cache", Packages: []*pb.PackageVersionInfo{
				{Name: "postgresql-16", InstalledVersion: "1", CandidateVersion: "2", MigratesData: true},
			}},
			"w2": {RestoreSupported: true},
		},
		kube: map[string]KubeNodeFact{
			"s1": {Ready: true, KubeletVersion: "v1.34.12+k3s1"},
			"w1": {Ready: true, KubeletVersion: "v1.34.12+k3s1"},
			"w2": {Ready: false, KubeletVersion: "v1.34.12+k3s1"},
		},
		etcd: map[string]bool{"s1": true},
		join: map[string]joinFact{"s1": {init: true, known: true}},
		api:  "s1",
	}
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.True(t, got[0].ClusterInit && got[0].JoinKnown, "how a server joined is read from its agent")
	assert.False(t, got[1].ClusterInit || got[1].JoinKnown, "a worker has nothing to say")

	s1, w1, w2 := got[0], got[1], got[2]
	assert.Equal(t, updateplan.RoleServer, s1.Role)
	assert.True(t, s1.Ready && s1.EtcdHealthy && s1.ServesAPI && s1.RestorePointOK)
	assert.True(t, s1.KernelUpdate, "a kernel update waits")
	assert.Equal(t, 1, s1.SecurityUpdates)
	assert.Equal(t, 1, s1.OtherUpdates)
	assert.Equal(t, []string{"linux-image-6"}, s1.SecurityPackages)
	assert.True(t, s1.SecurityKernel, "the kernel package is a security update")
	assert.True(t, s1.RebootRequired)
	assert.False(t, s1.RestartUnknown)
	assert.Equal(t, "v1.34.12+k3s1", s1.K3sVersion)
	assert.Equal(t, "arm64", s1.Arch)
	assert.Equal(t, "home", s1.Cluster)

	assert.Equal(t, updateplan.RoleWorker, w1.Role)
	assert.True(t, w1.Netboot)
	assert.False(t, w1.RestorePointOK)
	assert.Equal(t, []string{"postgresql-16"}, w1.DataMigrating)
	assert.Equal(t, 1, w1.UnknownUpdates, "an update the node does not class is unknown, never other")
	assert.Zero(t, w1.OtherUpdates+w1.SecurityUpdates)
	assert.Empty(t, w1.SecurityDataMigrating, "an unclassed package is not part of a security-only step")
	assert.True(t, w1.RestartUnknown, "a node that does not report its restart need cannot say")
	assert.Equal(t, "amd64", w1.Arch, "the agent's architecture fills a gap")

	assert.False(t, w2.Ready, "Kubernetes says not ready")
	assert.True(t, w2.RestorePointOK)
	assert.Empty(t, src.queries["w2"][0], "with nothing waiting the question is still asked once, for the restore support")

	joined := ""
	for _, w := range warns {
		joined += w + "\n"
	}
	assert.Contains(t, joined, "no restore point is possible (no cache)")
	assert.Contains(t, joined, "security updates is not reported")
}

func TestGatherHoldsNodesItCannotRead(t *testing.T) {
	src := &fakeSources{
		nodes: []models.Node{{Name: "s1", Role: models.NodeRoleMaster}, {Name: "w1"}, {Name: "w2"}},
		inv: map[string]*pb.GetSystemInventoryResponse{
			"s1": {PackageManager: "apt"}, "w2": {PackageManager: "apt"},
		},
		invErr:   map[string]error{"w1": errors.New("connection refused")},
		versions: map[string]*pb.PackageVersionsResponse{"s1": {RestoreSupported: true}, "w2": {RestoreSupported: true}},
		kube:     map[string]KubeNodeFact{"s1": {Ready: true}, "w1": {Ready: true}},
		etcdErr:  map[string]error{"s1": errors.New("timeout")},
	}
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.False(t, got[0].Ready, "etcd unreadable")
	assert.False(t, got[1].Ready, "agent did not answer, though Kubernetes says Ready")
	assert.False(t, got[2].Ready, "Kubernetes does not list it")
	assert.GreaterOrEqual(t, len(warns), 3)

	// nothing counts as ready when Kubernetes cannot be read
	src2 := &fakeSources{nodes: []models.Node{{Name: "w1"}}, kubeErr: errors.New("no route"),
		inv: map[string]*pb.GetSystemInventoryResponse{"w1": {}}}
	got, warns, err = GatherUpdateFacts(context.Background(), src2, "home")
	require.NoError(t, err)
	assert.False(t, got[0].Ready)
	assert.Contains(t, warns[0], "Kubernetes could not be read")
}

func TestGatherAsksAboutPackagesInChunks(t *testing.T) {
	var names []string
	for i := 0; i < 120; i++ {
		names = append(names, "pkg"+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	src := &fakeSources{
		nodes:    []models.Node{{Name: "w1"}},
		inv:      map[string]*pb.GetSystemInventoryResponse{"w1": {PackageManager: "apt", Updates: upd(names...)}},
		versions: map[string]*pb.PackageVersionsResponse{"w1": {RestoreSupported: true}},
		kube:     map[string]KubeNodeFact{"w1": {Ready: true}},
	}
	got, _, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.Equal(t, 120, got[0].UnknownUpdates)
	q := src.queries["w1"]
	require.Len(t, q, 3)
	assert.Len(t, q[0], 50)
	assert.Len(t, q[2], 20)
}

func TestGatherRefusesAnUnknownCluster(t *testing.T) {
	_, _, err := GatherUpdateFacts(context.Background(), &fakeSources{}, "ghost")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNotFound))
}

type slowSources struct {
	*fakeSources
	hang map[string]bool
}

func (s *slowSources) Inventory(ctx context.Context, n *models.Node) (*pb.GetSystemInventoryResponse, error) {
	if s.hang[n.Name] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.fakeSources.Inventory(ctx, n)
}

func TestGatherReadsNodesSideBySideAndBoundsEachRead(t *testing.T) {
	oldTotal, oldNode := factsTotalLimit, perNodeFactsLimit
	factsTotalLimit, perNodeFactsLimit = 2*time.Second, 300*time.Millisecond
	defer func() { factsTotalLimit, perNodeFactsLimit = oldTotal, oldNode }()

	var nodes []models.Node
	inv := map[string]*pb.GetSystemInventoryResponse{}
	vers := map[string]*pb.PackageVersionsResponse{}
	kube := map[string]KubeNodeFact{}
	hang := map[string]bool{}
	for i := 0; i < 6; i++ {
		name := "w" + string(rune('1'+i))
		nodes = append(nodes, models.Node{Name: name})
		inv[name] = &pb.GetSystemInventoryResponse{PackageManager: "apt"}
		vers[name] = &pb.PackageVersionsResponse{RestoreSupported: true}
		kube[name] = KubeNodeFact{Ready: true}
		hang[name] = i < 4 // four nodes never answer
	}
	src := &slowSources{fakeSources: &fakeSources{nodes: nodes, inv: inv, versions: vers, kube: kube}, hang: hang}
	start := time.Now()
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	took := time.Since(start)
	require.NoError(t, err)
	assert.Less(t, took, 900*time.Millisecond, "four silent nodes cost one limit, not four")
	require.Len(t, got, 6)
	for i, n := range got {
		assert.Equal(t, "w"+string(rune('1'+i)), n.Name, "the order of the nodes is kept")
		assert.Equal(t, i >= 4, n.Ready, n.Name)
	}
	assert.GreaterOrEqual(t, len(warns), 4)
}

type slowKube struct{ *fakeSources }

func (s slowKube) KubeNodes(ctx context.Context, _ string) (map[string]KubeNodeFact, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestGatherBoundsTheKubernetesRead(t *testing.T) {
	old := factsKubeLimit
	factsKubeLimit = 200 * time.Millisecond
	defer func() { factsKubeLimit = old }()
	src := slowKube{&fakeSources{nodes: []models.Node{{Name: "w1"}}, inv: map[string]*pb.GetSystemInventoryResponse{"w1": {}}}}
	start := time.Now()
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.False(t, got[0].Ready)
	assert.Contains(t, warns[0], "Kubernetes could not be read")
}

func pullInSources() *fakeSources {
	return &fakeSources{
		nodes: []models.Node{{Name: "n1", Role: models.NodeRoleWorker}},
		inv: map[string]*pb.GetSystemInventoryResponse{
			"n1": {PackageManager: "apt", Restart: &pb.RestartInfo{State: "no"}, Updates: []*pb.PackageUpdateInfo{
				{Name: "openssl", Security: "security"}, {Name: "libssl3", Security: "other"}, {Name: "libdb", Security: "other"},
			}},
		},
		versions: map[string]*pb.PackageVersionsResponse{"n1": {RestoreSupported: true, Packages: []*pb.PackageVersionInfo{
			{Name: "openssl", InstalledVersion: "1", CandidateVersion: "2"},
			{Name: "libssl3", InstalledVersion: "1", CandidateVersion: "2", MigratesData: true},
			{Name: "libdb", InstalledVersion: "1", CandidateVersion: "2"},
		}}},
		kube: map[string]KubeNodeFact{"n1": {Ready: true}},
	}
}

func TestSecurityPackagesPullInWhatTheyNeedAndKeepAskingUntilNothingNewComes(t *testing.T) {
	src := pullInSources()
	src.preview = map[string]func([]string) *pb.PackagePreview{"n1": func(names []string) *pb.PackagePreview {
		has := map[string]bool{}
		for _, n := range names {
			has[n] = true
		}
		p := &pb.PackagePreview{Simulated: true}
		if !has["libssl3"] {
			p.AlsoChanges = append(p.AlsoChanges, "libssl3")
		} else if !has["libdb"] { // libssl3 needs libdb: found only on the second look
			p.AlsoChanges = append(p.AlsoChanges, "libdb")
		}
		return p
	}}
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	for _, w := range warns {
		assert.NotContains(t, w, "n1:", "nothing is wrong with the node")
	}
	n := got[0]
	assert.Equal(t, []string{"openssl", "libssl3", "libdb"}, n.SecurityPackages)
	assert.Equal(t, []string{"libssl3", "libdb"}, n.PulledIn)
	assert.Empty(t, n.PulledInInstalls)
	assert.Equal(t, 1, n.SecurityUpdates, "the count is still what the node called security")
	assert.Equal(t, []string{"libssl3"}, n.SecurityDataMigrating, "a pulled-in package that migrates data counts as part of the security step")
	assert.True(t, n.Ready)
	assert.Len(t, src.previews["n1"], 3, "asked again after each addition, and once more to see nothing new")
}

func TestSecurityPackagesThatWouldInstallNewPackagesAreNoted(t *testing.T) {
	src := pullInSources()
	src.preview = map[string]func([]string) *pb.PackagePreview{"n1": func([]string) *pb.PackagePreview {
		return &pb.PackagePreview{Simulated: true, AlsoInstalls: []string{"libnew1"}}
	}}
	got, _, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.Equal(t, []string{"libnew1"}, got[0].PulledInInstalls)
	assert.Equal(t, []string{"openssl"}, got[0].SecurityPackages)
}

func TestANodeWhoseUpgradeCannotBeReadOrWouldBeRefusedIsHeld(t *testing.T) {
	src := pullInSources()
	src.previewErr = map[string]error{"n1": errors.New("agent too old")}
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.False(t, got[0].Ready)
	assert.Contains(t, strings.Join(warns, "\n"), "n1: what upgrading its security packages would also change could not be read")

	src = pullInSources()
	src.preview = map[string]func([]string) *pb.PackagePreview{"n1": func([]string) *pb.PackagePreview {
		return &pb.PackagePreview{Simulated: true, Refused: "this upgrade would remove libfoo"}
	}}
	got, warns, err = GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.False(t, got[0].Ready)
	assert.Contains(t, strings.Join(warns, "\n"), "would be refused: this upgrade would remove libfoo")
}

func TestAnUpgradeThatKeepsPullingInMoreHoldsTheNode(t *testing.T) {
	src := pullInSources()
	i := 0
	src.preview = map[string]func([]string) *pb.PackagePreview{"n1": func([]string) *pb.PackagePreview {
		i++
		return &pb.PackagePreview{Simulated: true, AlsoChanges: []string{fmt.Sprintf("dep%d", i)}}
	}}
	got, warns, err := GatherUpdateFacts(context.Background(), src, "home")
	require.NoError(t, err)
	assert.False(t, got[0].Ready)
	assert.Contains(t, strings.Join(warns, "\n"), "keeps pulling in more packages")
}
