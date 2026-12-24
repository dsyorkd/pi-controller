package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

const (
	settingNetdataURL = "observe.netdata_url"
	plainScheme       = "http"

	metricsCacheTTL   = 4 * time.Second
	metricsTimeout    = 6 * time.Second
	maxMetricsBody    = 4 << 20
	maxMetricsHosts   = 64
	defaultRangeSecs  = 600
	maxRangeSecs      = 6 * 3600
	targetPoints      = 60
	metricsConcurrent = 8
)

// MetricsSources is where Observe reads live metrics from.
type MetricsSources struct {
	NetdataURL string `json:"netdata_url"`
}

// MetricPoint is one sample: a Unix time in seconds and a value.
type MetricPoint struct {
	T int64   `json:"t"`
	V float64 `json:"v"`
}

// MetricSeries is a chart's samples and its newest value.
type MetricSeries struct {
	Latest float64       `json:"latest"`
	Points []MetricPoint `json:"points"`
}

// HostMetrics is what one machine reported. NodeID is set when the machine's
// host name matches a registered node.
type HostMetrics struct {
	Host     string        `json:"host"`
	NodeID   *uint         `json:"node_id,omitempty"`
	NodeName string        `json:"node_name,omitempty"`
	CPU      *MetricSeries `json:"cpu,omitempty"`     // percent busy
	Memory   *MetricSeries `json:"memory,omitempty"`  // percent used
	NetIn    *MetricSeries `json:"net_in,omitempty"`  // kilobits per second
	NetOut   *MetricSeries `json:"net_out,omitempty"` // kilobits per second
	Error    string        `json:"error,omitempty"`
}

// FleetMetrics is the answer to a metrics query.
type FleetMetrics struct {
	Source       string        `json:"source"` // "netdata", or "" when none is set up
	RangeSeconds int           `json:"range_seconds"`
	Hosts        []HostMetrics `json:"hosts"`
}

// MetricsService reads live metrics for the fleet from a Netdata server, so the
// UI can draw them itself instead of embedding another tool. Going through the
// controller also avoids the browser's mixed-content and frame-embedding limits.
type MetricsService struct {
	replication
	db     *storage.Database
	client *http.Client

	mu     sync.Mutex
	cached map[string]cachedMetrics
}

type cachedMetrics struct {
	at   time.Time
	data *FleetMetrics
}

// NewMetricsService creates a metrics service.
func NewMetricsService(db *storage.Database) *MetricsService {
	return &MetricsService{
		db: db,
		client: &http.Client{
			Timeout: metricsTimeout,
			// A metrics server has no business redirecting us elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cached: map[string]cachedMetrics{},
	}
}

// CleanSourceURL returns the origin and path of an http(s) address, or an error
// when it is not one or carries credentials.
func CleanSourceURL(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", nil
	}
	if !strings.Contains(text, "://") {
		// Metrics servers on a home network are usually plain http; the user can type https://.
		text = plainScheme + "://" + text
	}
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%w: address must be an http or https URL", ErrInvalidInput)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: address must not contain a username or password", ErrInvalidInput)
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

// Sources returns the saved metric sources.
func (s *MetricsService) Sources() (MetricsSources, error) {
	var row models.Setting
	err := s.db.DB().Where("key = ?", settingNetdataURL).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return MetricsSources{}, nil
	}
	if err != nil {
		return MetricsSources{}, err
	}
	return MetricsSources{NetdataURL: row.Value}, nil
}

// SetSources saves the metric sources. An empty address forgets the source.
func (s *MetricsService) SetSources(in MetricsSources) (MetricsSources, error) {
	clean, err := CleanSourceURL(in.NetdataURL)
	if err != nil {
		return MetricsSources{}, err
	}
	if clean == "" {
		err = deleteSettings(s.db.DB(), s.repl, settingNetdataURL)
	} else {
		err = putSetting(s.db.DB(), s.repl, settingNetdataURL, clean)
	}
	if err != nil {
		return MetricsSources{}, err
	}
	s.mu.Lock()
	s.cached = map[string]cachedMetrics{}
	s.mu.Unlock()
	return MetricsSources{NetdataURL: clean}, nil
}

// metricsRanges are the windows a viewer can ask for. Any other value is moved
// up to the next one, so the cache holds a handful of entries however the
// request is written.
var metricsRanges = []int{300, defaultRangeSecs, 3600, 6 * 3600}

func snapRange(secs int) int {
	for _, r := range metricsRanges {
		if secs <= r {
			return r
		}
	}
	return maxRangeSecs
}

// Fleet returns CPU, memory and network series for every machine the metrics
// server knows, newest last. rangeSecs is clamped to a sensible window.
func (s *MetricsService) Fleet(ctx context.Context, rangeSecs int) (*FleetMetrics, error) {
	if rangeSecs <= 0 {
		rangeSecs = defaultRangeSecs
	}
	rangeSecs = snapRange(rangeSecs)
	src, err := s.Sources()
	if err != nil {
		return nil, err
	}
	if src.NetdataURL == "" {
		return &FleetMetrics{RangeSeconds: rangeSecs, Hosts: []HostMetrics{}}, nil
	}

	key := fmt.Sprintf("%s|%d", src.NetdataURL, rangeSecs)
	s.mu.Lock()
	if c, ok := s.cached[key]; ok && time.Since(c.at) < metricsCacheTTL {
		s.mu.Unlock()
		return c.data, nil
	}
	s.mu.Unlock()

	hosts, err := s.netdataHosts(ctx, src.NetdataURL)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read Netdata at %s: %v", ErrMetricsUnavailable, src.NetdataURL, err)
	}
	var nodes []models.Node
	if err := s.db.DB().Find(&nodes).Error; err != nil {
		return nil, err
	}

	out := &FleetMetrics{Source: "netdata", RangeSeconds: rangeSecs, Hosts: make([]HostMetrics, len(hosts))}
	sem := make(chan struct{}, metricsConcurrent)
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Add(1)
		go func(i int, host string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out.Hosts[i] = s.hostMetrics(ctx, src.NetdataURL, host, rangeSecs, nodes)
		}(i, host)
	}
	wg.Wait()
	out.Hosts = dropEmptyStrangers(out.Hosts)
	sort.SliceStable(out.Hosts, func(a, b int) bool { return out.Hosts[a].Host < out.Hosts[b].Host })

	s.mu.Lock()
	for k, c := range s.cached { // drop what has expired, so old keys do not pile up
		if time.Since(c.at) >= metricsCacheTTL {
			delete(s.cached, k)
		}
	}
	s.cached[key] = cachedMetrics{at: time.Now(), data: out}
	s.mu.Unlock()
	return out, nil
}

func (s *MetricsService) hostMetrics(ctx context.Context, base, host string, rangeSecs int, nodes []models.Node) HostMetrics {
	hm := HostMetrics{Host: host}
	if n := matchNode(host, nodes); n != nil {
		id := n.ID
		hm.NodeID, hm.NodeName = &id, n.Name
	}
	path := "/host/" + url.PathEscape(host)
	var errs []string
	fetch := func(chart string, reduce func(labels []string, row []float64) float64) *MetricSeries {
		series, err := s.chartSeries(ctx, base+path, chart, rangeSecs, reduce)
		if err != nil {
			errs = append(errs, chart+": "+err.Error())
		}
		return series
	}
	hm.CPU = fetch("system.cpu", sumExcept("idle"))
	hm.Memory = fetch("system.ram", usedPercent)
	hm.NetIn = fetch("system.net", dimension("received", false))
	hm.NetOut = fetch("system.net", dimension("sent", true))
	if hm.CPU == nil && hm.Memory == nil && len(errs) > 0 {
		hm.Error = errs[0]
	}
	return hm
}

// matchNode finds the registered node a Netdata host name belongs to.
func matchNode(host string, nodes []models.Node) *models.Node {
	short := host
	if i := strings.Index(host, "."); i > 0 {
		short = host[:i]
	}
	for i := range nodes {
		if strings.EqualFold(nodes[i].Name, host) || strings.EqualFold(nodes[i].Name, short) {
			return &nodes[i]
		}
	}
	return nil
}

func (s *MetricsService) get(ctx context.Context, target string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, metricsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxMetricsBody)).Decode(into)
}

// netdataHosts lists the machines a Netdata server can answer for: itself and
// every child streaming to it.
func (s *MetricsService) netdataHosts(ctx context.Context, base string) ([]string, error) {
	var info struct {
		Hostname      string   `json:"hostname"`
		MirroredHosts []string `json:"mirrored_hosts"`
	}
	if err := s.get(ctx, base+"/api/v1/info", &info); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var hosts []string
	for _, h := range append([]string{info.Hostname}, info.MirroredHosts...) {
		if h == "" || seen[h] || len(hosts) >= maxMetricsHosts {
			continue
		}
		seen[h] = true
		hosts = append(hosts, h)
	}
	if len(hosts) == 0 {
		return nil, errors.New("no hosts reported")
	}
	return hosts, nil
}

type netdataData struct {
	Labels []string    `json:"labels"`
	Data   [][]float64 `json:"data"`
}

// chartSeries fetches one chart and reduces each row to a single value.
func (s *MetricsService) chartSeries(ctx context.Context, hostBase, chart string, rangeSecs int, reduce func([]string, []float64) float64) (*MetricSeries, error) {
	q := url.Values{}
	q.Set("chart", chart)
	q.Set("after", fmt.Sprint(-rangeSecs))
	q.Set("points", fmt.Sprint(targetPoints))
	q.Set("group", "average")
	q.Set("format", "json")
	q.Set("options", "absolute")
	var d netdataData
	if err := s.get(ctx, hostBase+"/api/v1/data?"+q.Encode(), &d); err != nil {
		return nil, err
	}
	if len(d.Labels) < 1 {
		return nil, errors.New("metrics reply has no labels") // a malformed reply must not panic below
	}
	// Rows come newest first, with the time in column 0.
	points := make([]MetricPoint, 0, len(d.Data))
	for i := len(d.Data) - 1; i >= 0; i-- {
		row := d.Data[i]
		if len(row) < 2 {
			continue
		}
		v := reduce(d.Labels[1:], row[1:])
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		points = append(points, MetricPoint{T: int64(row[0]), V: math.Round(v*100) / 100})
	}
	if len(points) == 0 {
		return nil, errors.New("no data")
	}
	return &MetricSeries{Latest: points[len(points)-1].V, Points: points}, nil
}

func sumExcept(skip string) func([]string, []float64) float64 {
	return func(labels []string, row []float64) float64 {
		total := 0.0
		for i, v := range row {
			if i < len(labels) && labels[i] == skip {
				continue
			}
			total += v
		}
		return total
	}
}

// usedPercent turns system.ram's free/used/cached/buffers into percent used.
func usedPercent(labels []string, row []float64) float64 {
	var used, total float64
	for i, v := range row {
		if i < len(labels) && labels[i] == "used" {
			used = v
		}
		total += v
	}
	if total <= 0 {
		return math.NaN()
	}
	return used / total * 100
}

func dimension(name string, negate bool) func([]string, []float64) float64 {
	return func(labels []string, row []float64) float64 {
		for i, v := range row {
			if i < len(labels) && labels[i] == name {
				if negate {
					return math.Abs(v)
				}
				return v
			}
		}
		return math.NaN()
	}
}

// dropEmptyStrangers removes hosts that are neither registered nodes nor
// answering with data. Netdata's own parent and Kubernetes-state collectors
// show up as hosts like that, and as cards they are only noise. If nothing
// else is left they stay, so a failing source still explains itself.
func dropEmptyStrangers(hosts []HostMetrics) []HostMetrics {
	kept := make([]HostMetrics, 0, len(hosts))
	for _, h := range hosts {
		if h.NodeID == nil && h.Error != "" {
			continue
		}
		kept = append(kept, h)
	}
	if len(kept) == 0 {
		return hosts
	}
	return kept
}
