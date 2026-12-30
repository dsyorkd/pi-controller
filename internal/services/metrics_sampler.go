package services

import (
	"context"
	"sync"
	"time"

	"github.com/dsyorkd/pi-controller/internal/metricshistory"
	"github.com/dsyorkd/pi-controller/internal/models"
	pb "github.com/dsyorkd/pi-controller/proto"
)

// MetricsReader reads one node's current system metrics from its agent.
type MetricsReader interface {
	SystemMetrics(ctx context.Context, node *models.Node) (*pb.GetSystemMetricsResponse, error)
}

const (
	sampleConcurrent = 8
	// sampleBudget is the longest all of one pass's metric reads may take together. A node that answers the probe but
	// hangs on metrics costs this much once, not once per batch of eight.
	sampleBudget = 10 * time.Second
)

// readingFrom turns an agent's answer into one history reading. Anything the
// agent did not report is left out, so it shows as a gap.
func readingFrom(at time.Time, m *pb.SystemMetrics) metricshistory.Reading {
	r := metricshistory.NewReading(at)
	if m == nil {
		return r
	}
	if m.Cpu != nil {
		r.Set(0, m.Cpu.UsagePercent)
	}
	if m.Memory != nil {
		r.Set(1, m.Memory.UsagePercent)
	}
	for _, d := range m.Disks {
		if d.Mountpoint == "/" {
			r.Set(2, d.UsagePercent)
			break
		}
	}
	if m.Thermal != nil {
		hottest, found := 0.0, false
		for _, z := range m.Thermal.Zones {
			if !found || z.TemperatureCelsius > hottest {
				hottest, found = z.TemperatureCelsius, true
			}
		}
		if found {
			r.Set(3, hottest)
		}
	}
	if m.Load != nil {
		r.Set(4, m.Load.Load1)
	}
	var recv, sent uint64
	for _, n := range m.Network {
		if n.Interface == "lo" {
			continue
		}
		recv, sent = recv+n.BytesRecv, sent+n.BytesSent
	}
	if len(m.Network) > 0 {
		r.SetNet(recv, sent)
	}
	return r
}

// SetMetricsHistory makes every watcher pass read the metrics of the nodes
// whose agents answered and keep them in store. Without it nothing is sampled.
func (w *AgentWatcher) SetMetricsHistory(reader MetricsReader, store *metricshistory.Store) {
	w.metrics, w.history = reader, store
}

// sampleMetrics records one reading for each answering node and forgets the
// history of nodes that are gone. It runs inside the existing pass, so it adds
// no timer. The store holds at most metricshistory.MaxNodes nodes, so dropping
// removed nodes on every pass keeps a new node from being left out at the cap.
func (w *AgentWatcher) sampleMetrics(ctx context.Context, results []probeResult) {
	if w.metrics == nil || w.history == nil {
		return
	}
	keep := make(map[uint]bool, len(results))
	for _, r := range results {
		keep[r.node.ID] = true
	}
	w.history.Retain(keep)
	budget := w.sampleBudget
	if budget <= 0 {
		budget = sampleBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var wg sync.WaitGroup
	sem := make(chan struct{}, sampleConcurrent)
	for _, r := range results {
		if !r.st.ok || ctx.Err() != nil {
			continue
		}
		wg.Add(1)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Done()
			continue
		}
		go func(n *models.Node) {
			defer wg.Done()
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, watchProbeTimeout)
			defer cancel()
			resp, err := w.metrics.SystemMetrics(cctx, n)
			if err != nil || resp == nil {
				return // an agent that cannot answer leaves a gap
			}
			w.history.Add(n.ID, readingFrom(w.now(), resp.Metrics))
		}(r.node)
	}
	wg.Wait()
}
