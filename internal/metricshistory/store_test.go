package metricshistory

import (
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"
	"unsafe"
)

var t0 = time.Date(2026, 12, 30, 7, 0, 0, 0, time.UTC)

func rd(at time.Time, cpu float64) Reading {
	r := NewReading(at)
	r.Set(0, cpu)
	return r
}

func TestMinuteIsAveragedAndClosedByTheNextMinute(t *testing.T) {
	s := New(t0)
	s.Add(1, rd(t0, 10))
	s.Add(1, rd(t0.Add(30*time.Second), 30))
	if got := s.Query(1, 3600, t0.Add(time.Hour)).Series[CPU]; len(got) != 0 {
		t.Fatalf("an open minute must not show yet: %v", got)
	}
	s.Add(1, rd(t0.Add(time.Minute), 50))
	got := s.Query(1, 3600, t0.Add(time.Hour)).Series[CPU]
	if len(got) != 1 || got[0].V != 20 {
		t.Fatalf("want one point of 20, got %v", got)
	}
}

func TestRingWrapsAtADay(t *testing.T) {
	s := New(t0)
	for i := 0; i < Capacity+10; i++ {
		s.Add(1, rd(t0.Add(time.Duration(i)*time.Minute), float64(i)))
	}
	h := s.Query(1, 0, t0.Add(time.Duration(Capacity+10)*time.Minute))
	pts := h.Series[CPU]
	if len(pts) == 0 || len(pts) > MaxPoints {
		t.Fatalf("points out of range: %d", len(pts))
	}
	if first := pts[0].V; first < 10 { // the ten oldest minutes were overwritten
		t.Fatalf("oldest minutes should be gone, first is %v", first)
	}
}

func TestNetworkRateAndCounterReset(t *testing.T) {
	s := New(t0)
	a := NewReading(t0)
	a.SetNet(1000, 0)
	s.Add(1, a)
	b := NewReading(t0.Add(10 * time.Second))
	b.SetNet(2000, 500)
	s.Add(1, b)
	c := NewReading(t0.Add(20 * time.Second))
	c.SetNet(10, 5) // the agent restarted: counters went back
	s.Add(1, c)
	s.Add(1, rd(t0.Add(time.Minute), 1))
	h := s.Query(1, 3600, t0.Add(time.Hour))
	if got := h.Series[NetIn]; len(got) != 1 || got[0].V != 100 {
		t.Fatalf("net in should be 100 B/s from the only valid pair, got %v", got)
	}
	if got := h.Series[NetOut]; len(got) != 1 || got[0].V != 50 {
		t.Fatalf("net out should be 50 B/s, got %v", got)
	}
}

func TestUnreadableValuesAndBadNumbersLeaveGaps(t *testing.T) {
	s := New(t0)
	r := NewReading(t0)
	r.Set(0, math.NaN())
	r.Set(1, math.Inf(1))
	s.Add(1, r)
	s.Add(1, rd(t0.Add(time.Minute), 5))
	h := s.Query(1, 3600, t0.Add(time.Hour))
	if len(h.Series[CPU]) != 0 || len(h.Series[Memory]) != 0 {
		t.Fatalf("NaN and Inf must not be stored: %v", h.Series)
	}
}

func TestRetainDropsRemovedNodesAndNodeCapHolds(t *testing.T) {
	s := New(t0)
	for id := uint(1); id <= MaxNodes+5; id++ {
		s.Add(id, rd(t0, 1))
	}
	if len(s.rings) != MaxNodes {
		t.Fatalf("node cap: %d", len(s.rings))
	}
	s.Retain(map[uint]bool{1: true})
	if len(s.rings) != 1 {
		t.Fatalf("retain: %d", len(s.rings))
	}
}

func TestSampleIsThirtyTwoBytes(t *testing.T) {
	var sm sample
	if got := int(sizeofSample(sm)); got != 32 {
		t.Fatalf("a sample must stay 32 bytes (the memory figure in the design), got %d", got)
	}
}

func TestConcurrentAddAndQuery(t *testing.T) {
	s := New(t0)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				s.Add(uint(g), rd(t0.Add(time.Duration(i)*20*time.Second), float64(i)))
				s.Query(uint(g), 3600, t0.Add(time.Hour))
			}
		}()
	}
	wg.Wait()
}

func sizeofSample(s sample) uintptr { return unsafe.Sizeof(s) }

func TestNothingNonFiniteIsStoredOrReturned(t *testing.T) {
	s := New(t0)
	// Direct NaN and Inf are refused when set.
	r := NewReading(t0)
	r.Set(0, math.Inf(-1))
	r.Set(3, math.NaN())
	// A huge but finite value overflows float32 once stored; it must become a gap, not +Inf.
	r.Set(1, math.MaxFloat64)
	// Network counters far apart over a tiny interval give a huge finite rate.
	r.SetNet(0, 0)
	s.Add(1, r)
	b := NewReading(t0.Add(time.Nanosecond))
	b.SetNet(math.MaxUint64, math.MaxUint64)
	s.Add(1, b)
	s.Add(1, rd(t0.Add(time.Minute), 7))
	h := s.Query(1, 3600, t0.Add(time.Hour))
	if _, err := json.Marshal(h); err != nil {
		t.Fatalf("the history must always encode as JSON: %v", err)
	}
	for name, pts := range h.Series {
		for _, p := range pts {
			if math.IsNaN(p.V) || math.IsInf(p.V, 0) {
				t.Fatalf("%s holds a non-finite value %v", name, p.V)
			}
		}
	}
}

func TestSamplesStampedInTheFutureAreNotReturned(t *testing.T) {
	s := New(t0)
	s.Add(1, rd(t0.Add(2*time.Hour), 1)) // the clock was ahead, then stepped back
	s.Add(1, rd(t0.Add(2*time.Hour+time.Minute), 2))
	if got := s.Query(1, 3600, t0).Series[CPU]; len(got) != 0 {
		t.Fatalf("future samples must not show: %v", got)
	}
}

func TestTimeLastsPastTheYear2038(t *testing.T) {
	s := New(t0)
	late := time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC)
	s.Add(1, rd(late, 3))
	s.Add(1, rd(late.Add(time.Minute), 4))
	got := s.Query(1, 3600, late.Add(time.Hour)).Series[CPU]
	if len(got) != 1 || got[0].T != late.Unix() {
		t.Fatalf("a 2040 sample must keep its time, got %v", got)
	}
}

func TestFleetAveragesNodesPerMinuteAndSkipsGaps(t *testing.T) {
	s := New(t0)
	for i := range 3 {
		at := t0.Add(time.Duration(i) * time.Minute)
		s.Add(1, rd(at, 20))
		s.Add(2, rd(at, 60))
	}
	r := NewReading(t0)
	r.Set(1, 40) // node 3 reports memory only, so it must not drag CPU down
	s.Add(3, r)
	s.Add(3, rd(t0.Add(time.Minute), 100))
	got := s.QueryFleet(3600, t0.Add(time.Hour))
	cpu := got.Series[CPU]
	if len(cpu) == 0 || cpu[0].V != 40 {
		t.Fatalf("first minute: nodes 1 and 2 average to 40, got %v", cpu)
	}
	if len(got.Series[Memory]) != 1 || got.Series[Memory][0].V != 40 {
		t.Fatalf("memory comes from the one node that reported it: %v", got.Series[Memory])
	}
	if n := got.Series[Nodes]; len(n) != 2 || n[0].V != 3 || n[1].V != 2 {
		t.Fatalf("closed minutes: three nodes reported in the first, two in the second: %v", n)
	}
	if _, ok := got.Series[NetIn]; ok {
		t.Fatalf("the fleet series cover cpu, memory, disk and temp only: %v", got.Series)
	}
	if empty := New(t0).QueryFleet(3600, t0.Add(time.Hour)); len(empty.Series) != 0 {
		t.Fatalf("no nodes, no series: %v", empty.Series)
	}
	if _, err := json.Marshal(got); err != nil {
		t.Fatal(err)
	}
}
