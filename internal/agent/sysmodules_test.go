package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/dsyorkd/pi-controller/proto"
)

func moduleReq(action, name string) *pb.SystemChange {
	return &pb.SystemChange{Kind: "module", ModuleAction: action, ModuleName: name}
}

// moduleNode fakes modprobe and modinfo over a /proc/modules file, so loading and unloading show up when read again.
func moduleNode(t *testing.T, loaded string) (sysEnv, *[]string) {
	t.Helper()
	e := fakeEnv(t, []string{"modprobe", "modinfo"}, nil)
	writeFile(t, e.fs.root, "proc/modules", loaded)
	var calls []string
	known := map[string]bool{"dummy": true, "nf_tables": true, "snd_bcm2835": true, "builtinmod": true}
	e.run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		p := filepath.Join(e.fs.root, "proc/modules")
		cur, _ := os.ReadFile(p)
		switch {
		case name == "modinfo" && len(args) == 3:
			k := strings.ReplaceAll(args[2], "-", "_")
			if k == "builtinmod" {
				return []byte("(builtin)\n"), nil
			}
			if known[k] {
				return []byte("/lib/modules/x/" + k + ".ko\n"), nil
			}
			return nil, errors.New("not found")
		case name == "modprobe" && len(args) == 1:
			return nil, os.WriteFile(p, append(cur, []byte(args[0]+" 16384 0 - Live 0x0\n")...), 0o644)
		case name == "modprobe" && len(args) == 2 && args[0] == "-r":
			var keep []string
			for _, l := range strings.Split(strings.TrimRight(string(cur), "\n"), "\n") {
				if !strings.HasPrefix(l, args[1]+" ") {
					keep = append(keep, l)
				}
			}
			return nil, os.WriteFile(p, []byte(strings.Join(keep, "\n")+"\n"), 0o644)
		}
		return nil, errors.New("not faked: " + name + " " + strings.Join(args, " "))
	}
	return e, &calls
}

const baseModules = "nf_tables 262144 12 nft_chain_nat,nf_nat, Live 0x0\ndummy 16384 0 - Live 0x0\nsnd_bcm2835 24576 1 snd_pcm, Live 0x0\n"

func TestTheViewListsLoadedAndKeptModulesAndWhoListedThem(t *testing.T) {
	e, _ := moduleNode(t, baseModules)
	writeFile(t, e.fs.root, "etc/modules", "# a comment\ni2c-dev\n")
	writeFile(t, e.fs.root, "etc/modules-load.d/other.conf", "bridge\n")
	writeFile(t, e.fs.root, "etc/modules-load.d/pi-controller.conf", modulesMarker+"\ndummy\n")
	r := collectModules(context.Background(), e)
	require.True(t, r.Known)
	assert.True(t, r.CanChange)
	require.Len(t, r.Loaded, 3)
	assert.Equal(t, "dummy", r.Loaded[0].Name)
	assert.EqualValues(t, 12, r.Loaded[1].UsedCount)
	assert.Equal(t, []string{"nft_chain_nat", "nf_nat"}, r.Loaded[1].UsedBy)
	by := map[string]*pb.ModulePersisted{}
	for _, p := range r.Persisted {
		by[p.Name] = p
	}
	require.Len(t, by, 3)
	assert.False(t, by["i2c-dev"].Ours)
	assert.True(t, by["dummy"].Ours)
}

func TestWithoutModprobeModulesAreOnlyListed(t *testing.T) {
	e := fakeEnv(t, nil, nil)
	writeFile(t, e.fs.root, "proc/modules", baseModules)
	r := collectModules(context.Background(), e)
	assert.False(t, r.CanChange)
	assert.NotEmpty(t, r.Warnings)
	p, err := moduleChange{}.plan(context.Background(), e, moduleReq("load", "dummy"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "modprobe")
}

func TestRefusedModuleChanges(t *testing.T) {
	e, _ := moduleNode(t, baseModules)
	for name, c := range map[string]*pb.SystemChange{
		"load one that is loaded":     moduleReq("load", "dummy"),
		"load one the node lacks":     moduleReq("load", "nosuch"),
		"load one built in":           moduleReq("load", "builtinmod"),
		"unload one that is not":      moduleReq("unload", "bridge"),
		"unload one that is in use":   moduleReq("unload", "nf_tables"),
		"unload one used by another":  moduleReq("unload", "snd-bcm2835"),
		"unpersist one not kept here": moduleReq("unpersist", "dummy"),
		"persist one the node lacks":  moduleReq("persist", "nosuch"),
	} {
		p, err := moduleChange{}.plan(context.Background(), e, c)
		require.NoError(t, err, name)
		assert.NotEmpty(t, p.Refused, name)
	}
	for _, c := range []*pb.SystemChange{moduleReq("load", "x; reboot"), moduleReq("load", ""), moduleReq("other", "dummy"), moduleReq("load", "../x")} {
		_, err := moduleChange{}.plan(context.Background(), e, c)
		assert.Error(t, err, c.ModuleName)
	}
}

func TestAModuleIsLoadedAndTakenOutAgainUnlessConfirmed(t *testing.T) {
	e, calls := moduleNode(t, "nf_tables 262144 0 - Live 0x0\n")
	p, err := moduleChange{}.plan(context.Background(), e, moduleReq("load", "nf-tables"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "already loaded", "dash and underscore are the same name")
	req := moduleReq("load", "dummy")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, moduleChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.Nil(t, findLoaded(e, "dummy"), "taken out again")
	assert.Contains(t, *calls, "modprobe -r dummy")
}

func TestAnUnusedModuleIsUnloadedAndLoadedAgainUnlessConfirmed(t *testing.T) {
	e, _ := moduleNode(t, baseModules)
	req := moduleReq("unload", "dummy")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	require.NoError(t, moduleChange{}.verify(context.Background(), e, req))
	require.Eventually(t, func() bool { g, _ := c.get(e, ch.ChangeId); return g != nil && g.State == changeReverted }, 10*time.Second, 20*time.Millisecond)
	assert.NotNil(t, findLoaded(e, "dummy"), "loaded again")
}

func TestKeepingAModuleWritesOnlyOurFileAndLeavesOthersAlone(t *testing.T) {
	e, _ := moduleNode(t, baseModules)
	writeFile(t, e.fs.root, "etc/modules", "i2c-dev\n")
	req := moduleReq("persist", "dummy")
	c := newChanges(t)
	ch, err := c.apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, modulesMarker+"\ndummy\n", mustRead(t, e, "etc/modules-load.d/pi-controller.conf"))
	assert.Equal(t, "i2c-dev\n", mustRead(t, e, "etc/modules"))
	require.NoError(t, moduleChange{}.verify(context.Background(), e, req))
	_, err = c.confirm(e, ch.ChangeId)
	require.NoError(t, err)

	_, err = c.apply(context.Background(), e, moduleReq("persist", "nf-tables"), 1)
	require.NoError(t, err)
	assert.Equal(t, modulesMarker+"\ndummy\nnf-tables\n", mustRead(t, e, "etc/modules-load.d/pi-controller.conf"))

	req = moduleReq("unpersist", "DUMMY")
	_, err = newChanges(t).apply(context.Background(), e, req, 1)
	require.NoError(t, err)
	assert.Equal(t, modulesMarker+"\nnf-tables\n", mustRead(t, e, "etc/modules-load.d/pi-controller.conf"))
	require.NoError(t, moduleChange{}.verify(context.Background(), e, req))
}

func TestAFileOfOurNameThatIsNotOursIsNeverRewritten(t *testing.T) {
	e, _ := moduleNode(t, baseModules)
	writeFile(t, e.fs.root, "etc/modules-load.d/pi-controller.conf", "# mine\nbridge\n")
	p, err := moduleChange{}.plan(context.Background(), e, moduleReq("persist", "dummy"))
	require.NoError(t, err)
	assert.Contains(t, p.Refused, "not written by Pi Controller")
}

func TestTheUndoOfALoadThatNeverHappenedIsSkippedNotFailed(t *testing.T) {
	e, _ := moduleNode(t, baseModules)
	assert.True(t, moduleUndoSkippable(e, []string{"modprobe", "-r", "nosuch"}))
	assert.False(t, moduleUndoSkippable(e, []string{"modprobe", "-r", "dummy"}), "loaded: the undo has work to do")
	assert.False(t, moduleUndoSkippable(e, []string{"modprobe", "dummy"}))
}
