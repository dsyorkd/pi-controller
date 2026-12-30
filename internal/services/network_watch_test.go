package services

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeEvents struct {
	mu   sync.Mutex
	subs bool
	got  []string
}

func (f *fakeEvents) HasSubscribers(string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.subs }
func (f *fakeEvents) set(v bool)                 { f.mu.Lock(); f.subs = v; f.mu.Unlock() }
func (f *fakeEvents) Publish(topic, event string, _ interface{}) {
	f.mu.Lock()
	f.got = append(f.got, topic+"/"+event)
	f.mu.Unlock()
}
func (f *fakeEvents) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.got...)
}

type netCountAgent struct {
	mu    sync.Mutex
	calls int
	addr  string
}

func (a *netCountAgent) NetworkInfo(context.Context, *models.Node) (*pb.GetNetworkInfoResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	return &pb.GetNetworkInfoResponse{Interfaces: []*pb.NetworkInterfaceInfo{{Name: "eth0", Up: true, Kind: "physical", Addresses: []string{a.addr}}}}, nil
}
func (a *netCountAgent) count() int       { a.mu.Lock(); defer a.mu.Unlock(); return a.calls }
func (a *netCountAgent) move(addr string) { a.mu.Lock(); a.addr = addr; a.mu.Unlock() }

func TestNetworkWatcher_WorksOnlyWhileSomeoneWatchesAndPublishesOnChange(t *testing.T) {
	_, db := newUnifiFixture(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-03", IPAddress: "192.168.4.12", MACAddress: "aa:bb:cc:00:00:03"}).Error)
	agent := &netCountAgent{addr: "192.168.4.12/24"}
	svc := NewNetworkService(db, agent)
	ev := &fakeEvents{}
	w := NewNetworkWatcher(svc, ev, time.Hour)
	ctx := context.Background()

	w.Check(ctx)
	assert.Zero(t, agent.count(), "nobody watching: no agent calls at all")

	ev.set(true)
	w.Check(ctx)
	assert.Equal(t, 1, agent.count())
	assert.Empty(t, ev.events(), "first look is only a baseline")

	svc.mapAt = time.Time{} // let the cached map expire
	w.Check(ctx)
	assert.Empty(t, ev.events(), "nothing changed, nothing sent")

	agent.move("192.168.9.12/24")
	svc.mapAt = time.Time{}
	w.Check(ctx)
	assert.Equal(t, []string{"network/network.changed"}, ev.events())

	ev.set(false)
	w.Check(ctx)
	ev.set(true)
	agent.move("192.168.4.12/24")
	svc.mapAt = time.Time{}
	w.Check(ctx)
	assert.Len(t, ev.events(), 1, "after a quiet spell the next look is a baseline again")
}

func TestNetworkService_MapIsReusedForAMoment(t *testing.T) {
	_, db := newUnifiFixture(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-03", IPAddress: "192.168.4.12", MACAddress: "aa:bb:cc:00:00:03"}).Error)
	agent := &netCountAgent{addr: "192.168.4.12/24"}
	svc := NewNetworkService(db, agent)
	for i := 0; i < 5; i++ {
		_, err := svc.Map(context.Background())
		require.NoError(t, err)
	}
	assert.Equal(t, 1, agent.count(), "five viewers cost the node one call")
}
