package services

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/metricshistory"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

type fakeMetricsReader struct {
	answers map[uint]*pb.GetSystemMetricsResponse
	errs    map[uint]error
}

func (f *fakeMetricsReader) SystemMetrics(_ context.Context, n *models.Node) (*pb.GetSystemMetricsResponse, error) {
	if err := f.errs[n.ID]; err != nil {
		return nil, err
	}
	return f.answers[n.ID], nil
}

func sample(cpu float64) *pb.GetSystemMetricsResponse {
	return &pb.GetSystemMetricsResponse{Metrics: &pb.SystemMetrics{
		Cpu:     &pb.CPUMetrics{UsagePercent: cpu},
		Memory:  &pb.MemoryMetrics{UsagePercent: 40},
		Disks:   []*pb.DiskMetrics{{Mountpoint: "/boot", UsagePercent: 5}, {Mountpoint: "/", UsagePercent: 61}},
		Thermal: &pb.ThermalMetrics{Zones: []*pb.ThermalZone{{TemperatureCelsius: 48}, {TemperatureCelsius: 55.5}}},
		Load:    &pb.LoadMetrics{Load1: 0.7},
		Network: []*pb.NetworkMetrics{{Interface: "lo", BytesRecv: 999, BytesSent: 999}, {Interface: "eth0", BytesRecv: 100, BytesSent: 50}},
	}}
}

func TestReadingFromPicksTheRightNumbers(t *testing.T) {
	r := readingFrom(time.Unix(1000, 0), sample(12).Metrics)
	assert.Equal(t, 12.0, r.Values[0])
	assert.Equal(t, 61.0, r.Values[2], "the root disk, not /boot")
	assert.Equal(t, 55.5, r.Values[3], "the hottest zone")
	assert.True(t, r.HasNet)
	assert.Equal(t, uint64(100), r.NetRecv, "loopback traffic is not network traffic")
	assert.False(t, readingFrom(time.Unix(1000, 0), nil).HasValue[0], "an empty answer leaves gaps")
}

func TestSampleMetricsTakesOnePointPerAnsweringNodeAndForgetsGoneNodes(t *testing.T) {
	t0 := time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)
	store := metricshistory.New(t0)
	store.Add(99, metricshistory.NewReading(t0)) // a node that was removed
	reader := &fakeMetricsReader{
		answers: map[uint]*pb.GetSystemMetricsResponse{1: sample(10), 3: sample(30)},
		errs:    map[uint]error{2: errors.New("agent down")},
	}
	now := t0
	w := &AgentWatcher{metrics: reader, history: store, now: func() time.Time { return now }}
	results := []probeResult{
		{node: &models.Node{ID: 1}, st: probeStatus{ok: true}},
		{node: &models.Node{ID: 2}, st: probeStatus{ok: true}},
		{node: &models.Node{ID: 3}, st: probeStatus{rejected: true}}, // answered a refusal: not sampled
	}
	for i := 0; i < 2; i++ { // two minutes, so the first minute closes into the ring
		w.sampleMetrics(context.Background(), results)
		now = now.Add(time.Minute)
	}
	h1 := store.Query(1, 3600, t0.Add(time.Hour))
	require.Len(t, h1.Series["cpu"], 1)
	assert.Equal(t, 10.0, h1.Series["cpu"][0].V)
	assert.Empty(t, store.Query(2, 3600, t0.Add(time.Hour)).Series, "an agent that cannot answer leaves a gap")
	assert.Empty(t, store.Query(3, 3600, t0.Add(time.Hour)).Series)
	assert.Empty(t, store.Query(99, 3600, t0.Add(time.Hour)).Series, "history of a removed node is dropped")
}

func TestSampleMetricsIsOffWithoutAReader(t *testing.T) {
	w := &AgentWatcher{now: time.Now}
	w.sampleMetrics(context.Background(), []probeResult{{node: &models.Node{ID: 1}, st: probeStatus{ok: true}}}) // must not panic
}

// hangingReader never answers until its context ends.
type hangingReader struct{}

func (hangingReader) SystemMetrics(ctx context.Context, _ *models.Node) (*pb.GetSystemMetricsResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestSampleMetricsHasOneOverallDeadline(t *testing.T) {
	var results []probeResult
	for id := uint(1); id <= 40; id++ { // five batches of eight: per-batch timeouts would add up
		results = append(results, probeResult{node: &models.Node{ID: id}, st: probeStatus{ok: true}})
	}
	w := &AgentWatcher{metrics: hangingReader{}, history: metricshistory.New(time.Now()), now: time.Now, sampleBudget: 100 * time.Millisecond}
	start := time.Now()
	w.sampleMetrics(context.Background(), results)
	assert.Less(t, time.Since(start), time.Second, "all the reads together stop at the one deadline")
}
