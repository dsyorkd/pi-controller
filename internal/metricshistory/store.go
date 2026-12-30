// Package metricshistory keeps a day of node CPU, memory, disk, temperature,
// load and network samples in memory. Nothing is written to disk, so a
// restart starts the history again and the API says since when it is held.
package metricshistory

import (
	"math"
	"sort"
	"sync"
	"time"
)

const (
	// Interval is the time between kept samples.
	Interval = time.Minute
	// Capacity is how many samples each node keeps: 24 hours at one a minute.
	Capacity = 24 * 60
	// MaxNodes bounds the memory: 64 nodes of 46 KB each is about 3 MB.
	MaxNodes = 64
	// MaxPoints is the most points a query returns.
	MaxPoints = 120
)

// Series names, as the API returns them.
const (
	// Nodes is only in a fleet query: how many nodes reported in each minute, so a
	// step in an average can be told apart from a change in the load.
	Nodes = "nodes"

	CPU     = "cpu"     // percent busy
	Memory  = "memory"  // percent used
	Disk    = "disk"    // root filesystem, percent used
	Temp    = "temp"    // hottest zone, degrees Celsius
	Load1   = "load1"   // one-minute load average
	NetIn   = "net_in"  // bytes per second received
	NetOut  = "net_out" // bytes per second sent
	numVals = 7
)

// Names lists the series in the order samples hold them.
var Names = [numVals]string{CPU, Memory, Disk, Temp, Load1, NetIn, NetOut}

// Reading is one raw observation from an agent. A value that could not be read
// is NaN; the network totals are the agent's running counters, never rates.
type Reading struct {
	At       time.Time
	Values   [numVals]float64 // indexed like Names; the two network slots are filled from NetRecv and NetSent
	NetRecv  uint64
	NetSent  uint64
	HasNet   bool
	HasValue [numVals]bool
}

// sample is what the ring holds: 4 + 7*4 = 32 bytes.
type sample struct {
	t uint32 // Unix seconds; unsigned so it lasts past 2038
	v [numVals]float32
}

type ring struct {
	buf    [Capacity]sample
	next   int
	count  int
	prev   *counterBase // last network counters, to turn them into rates
	bucket bucket       // the minute being filled
}

type counterBase struct {
	at         time.Time
	recv, sent uint64
}

// bucket averages the readings that fall inside one minute.
type bucket struct {
	start int64
	sum   [numVals]float64
	n     [numVals]int
}

// Store holds one ring per node. It is safe for concurrent use.
type Store struct {
	mu    sync.Mutex
	rings map[uint]*ring
	since time.Time
}

// New returns an empty store whose history starts at start.
func New(start time.Time) *Store {
	return &Store{rings: map[uint]*ring{}, since: start}
}

// NewReading returns a reading with every value marked unreadable.
func NewReading(at time.Time) Reading { return Reading{At: at} }

// Set records a value for series index i (0..4 for cpu to load1).
func (r *Reading) Set(i int, v float64) {
	if i < 0 || i >= numVals || !finite(v) {
		return
	}
	r.Values[i], r.HasValue[i] = v, true
}

// SetNet records an agent's running network totals.
func (r *Reading) SetNet(recv, sent uint64) { r.NetRecv, r.NetSent, r.HasNet = recv, sent, true }

// Add records a reading for a node. Readings in the same minute are averaged;
// the minute is closed into the ring when a later minute's reading arrives.
func (s *Store) Add(node uint, r Reading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rg := s.rings[node]
	if rg == nil {
		if len(s.rings) >= MaxNodes {
			return
		}
		rg = &ring{}
		s.rings[node] = rg
	}
	if r.HasNet {
		if p := rg.prev; p != nil && r.At.After(p.at) && r.NetRecv >= p.recv && r.NetSent >= p.sent {
			secs := r.At.Sub(p.at).Seconds()
			r.Set(5, float64(r.NetRecv-p.recv)/secs)
			r.Set(6, float64(r.NetSent-p.sent)/secs)
		} // a counter that went back (agent restart) gives no point instead of a spike
		rg.prev = &counterBase{at: r.At, recv: r.NetRecv, sent: r.NetSent}
	}
	minute := r.At.Unix() / 60 * 60
	if rg.bucket.start != 0 && minute != rg.bucket.start {
		rg.close()
	}
	rg.bucket.start = minute
	for i := range numVals {
		if r.HasValue[i] {
			rg.bucket.sum[i] += r.Values[i]
			rg.bucket.n[i]++
		}
	}
}

// close writes the finished minute into the ring and starts an empty one.
func (rg *ring) close() {
	sm := sample{t: uint32(rg.bucket.start)}
	has := false
	for i := range numVals {
		if rg.bucket.n[i] == 0 {
			sm.v[i] = float32(math.NaN())
			continue
		}
		v := float32(rg.bucket.sum[i] / float64(rg.bucket.n[i]))
		if !finite(float64(v)) { // a huge value overflows float32; a gap is better than a value JSON cannot carry
			sm.v[i] = float32(math.NaN())
			continue
		}
		sm.v[i] = v
		has = true
	}
	rg.bucket = bucket{}
	if !has {
		return
	}
	rg.buf[rg.next] = sm
	rg.next = (rg.next + 1) % Capacity
	if rg.count < Capacity {
		rg.count++
	}
}

// Retain drops the history of every node not in keep.
func (s *Store) Retain(keep map[uint]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.rings {
		if !keep[id] {
			delete(s.rings, id)
		}
	}
}

// Point is one value at a Unix time.
type Point struct {
	T int64   `json:"t"`
	V float64 `json:"v"`
}

// History is what a query returns.
type History struct {
	// Since is when this process began collecting; nothing older exists.
	Since time.Time `json:"since"`
	// IntervalSeconds is the spacing of kept samples before any downsampling.
	IntervalSeconds int `json:"interval_seconds"`
	// Series maps a series name to its points, oldest first.
	Series map[string][]Point `json:"series"`
}

// Query returns the last `seconds` of a node's history, with at most MaxPoints
// points per series (neighbouring samples are averaged).
func (s *Store) Query(node uint, seconds int, now time.Time) History {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := History{Since: s.since, IntervalSeconds: int(Interval / time.Second), Series: map[string][]Point{}}
	rg := s.rings[node]
	if rg == nil {
		return h
	}
	if seconds <= 0 || seconds > Capacity*60 {
		seconds = Capacity * 60
	}
	from, to := now.Unix()-int64(seconds), now.Unix() // samples stamped after now (the clock stepped back) are not shown
	var rows []sample
	for i := range rg.count {
		sm := rg.buf[(rg.next-rg.count+i+Capacity)%Capacity]
		if int64(sm.t) >= from && int64(sm.t) <= to {
			rows = append(rows, sm)
		}
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].t < rows[b].t })
	h.Series = seriesOf(rows)
	return h
}

// QueryFleet returns the fleet's average CPU, memory, disk and temperature for
// the last `seconds`: each minute is the mean of the nodes that reported in it.
func (s *Store) QueryFleet(seconds int, now time.Time) History {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := History{Since: s.since, IntervalSeconds: int(Interval / time.Second), Series: map[string][]Point{}}
	if seconds <= 0 || seconds > Capacity*60 {
		seconds = Capacity * 60
	}
	from, to := now.Unix()-int64(seconds), now.Unix()
	type acc struct {
		sum   [numVals]float64
		n     [numVals]int
		nodes int
	}
	byMinute := map[uint32]*acc{}
	for _, rg := range s.rings {
		for i := range rg.count {
			sm := rg.buf[(rg.next-rg.count+i+Capacity)%Capacity]
			if int64(sm.t) < from || int64(sm.t) > to {
				continue
			}
			a := byMinute[sm.t/60]
			if a == nil {
				a = &acc{}
				byMinute[sm.t/60] = a
			}
			a.nodes++
			for k := 0; k < numVals; k++ {
				if v := float64(sm.v[k]); finite(v) {
					a.sum[k], a.n[k] = a.sum[k]+v, a.n[k]+1
				}
			}
		}
	}
	rows := make([]sample, 0, len(byMinute))
	counts := make([]sample, 0, len(byMinute))
	for m, a := range byMinute {
		counts = append(counts, sample{t: m*60 + 59, v: [numVals]float32{float32(a.nodes)}})
		sm := sample{t: m*60 + 59}
		for k := 0; k < numVals; k++ {
			sm.v[k] = float32(math.NaN())
			if a.n[k] > 0 && (k == 0 || k == 1 || k == 2 || k == 3) {
				sm.v[k] = float32(a.sum[k] / float64(a.n[k]))
			}
		}
		rows = append(rows, sm)
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].t < rows[b].t })
	sort.Slice(counts, func(a, b int) bool { return counts[a].t < counts[b].t })
	h.Series = seriesOf(rows)
	if n := seriesOf(counts)[CPU]; len(n) > 0 { // slot 0 of a count row holds the count
		h.Series[Nodes] = n
	}
	return h
}

// seriesOf averages neighbouring rows down to at most MaxPoints per series.
func seriesOf(rows []sample) map[string][]Point {
	out := map[string][]Point{}
	group := (len(rows) + MaxPoints - 1) / MaxPoints
	if group < 1 {
		group = 1
	}
	for i, name := range Names {
		var pts []Point
		for start := 0; start < len(rows); start += group {
			end := min(start+group, len(rows))
			var sum float64
			var n int
			for _, sm := range rows[start:end] {
				if v := float64(sm.v[i]); finite(v) {
					sum, n = sum+v, n+1
				}
			}
			if avg := sum / float64(max(n, 1)); n > 0 && finite(avg) {
				pts = append(pts, Point{T: int64(rows[end-1].t), V: avg})
			}
		}
		if len(pts) > 0 {
			out[name] = pts
		}
	}
	return out
}

// finite reports whether v is a number JSON can carry: not NaN and not infinite.
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
