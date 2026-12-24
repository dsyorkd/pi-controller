package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

func newMetricsFixture(t *testing.T) (*MetricsService, *storage.Database) {
	t.Helper()
	cfg := storage.DefaultConfig()
	cfg.Path = filepath.Join(t.TempDir(), "test.db")
	db, err := storage.New(cfg, logger.Default())
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return NewMetricsService(db), db
}

// fakeNetdata answers like a parent with one child.
func fakeNetdata(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hostname":"k3s-01","mirrored_hosts":["k3s-01","pi-04.lan"]}`))
	})
	data := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("chart") {
		case "system.cpu":
			_, _ = w.Write([]byte(`{"labels":["time","user","system","idle"],"data":[[200,30,10,60],[100,20,5,75]]}`))
		case "system.ram":
			_, _ = w.Write([]byte(`{"labels":["time","free","used","cached","buffers"],"data":[[200,100,300,500,100],[100,100,200,600,100]]}`))
		case "system.net":
			_, _ = w.Write([]byte(`{"labels":["time","received","sent"],"data":[[200,12.5,3.5],[100,10,2]]}`))
		default:
			http.NotFound(w, r)
		}
	}
	mux.HandleFunc("/api/v1/data", data)
	mux.HandleFunc("/host/", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/api/v1/data"
		data(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestCleanSourceURL(t *testing.T) {
	got, err := CleanSourceURL(" 192.168.4.171:31999/ ")
	require.NoError(t, err)
	assert.Equal(t, "http://192.168.4.171:31999", got)

	got, err = CleanSourceURL("")
	require.NoError(t, err)
	assert.Empty(t, got)

	for _, bad := range []string{"ftp://x", "http://user:pw@x:1", "file:///etc/passwd", "http://"} {
		_, err := CleanSourceURL(bad)
		assert.True(t, IsInvalidInput(err), bad)
	}
}

func TestFleetWithoutSourceIsEmpty(t *testing.T) {
	s, _ := newMetricsFixture(t)
	got, err := s.Fleet(context.Background(), 0)
	require.NoError(t, err)
	assert.Empty(t, got.Source)
	assert.Empty(t, got.Hosts)
}

func TestFleetReadsNetdataAndMatchesNodes(t *testing.T) {
	s, db := newMetricsFixture(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "192.0.2.4", MACAddress: "aa:bb:cc:00:00:04"}).Error)
	srv := fakeNetdata(t)

	saved, err := s.SetSources(MetricsSources{NetdataURL: srv.URL + "/"})
	require.NoError(t, err)
	assert.Equal(t, srv.URL, saved.NetdataURL)

	got, err := s.Fleet(context.Background(), 600)
	require.NoError(t, err)
	require.Len(t, got.Hosts, 2)
	assert.Equal(t, "netdata", got.Source)

	k3s, pi := got.Hosts[0], got.Hosts[1]
	assert.Equal(t, "k3s-01", k3s.Host)
	assert.Nil(t, k3s.NodeID)
	assert.Equal(t, "pi-04.lan", pi.Host)
	require.NotNil(t, pi.NodeID)
	assert.Equal(t, "pi-04", pi.NodeName)

	// Rows arrive newest first; the series is oldest first. CPU excludes idle.
	require.NotNil(t, pi.CPU)
	assert.Equal(t, []MetricPoint{{T: 100, V: 25}, {T: 200, V: 40}}, pi.CPU.Points)
	assert.Equal(t, 40.0, pi.CPU.Latest)
	// Memory is used / (free+used+cached+buffers).
	assert.Equal(t, 30.0, pi.Memory.Latest)
	assert.Equal(t, 12.5, pi.NetIn.Latest)
	assert.Equal(t, 3.5, pi.NetOut.Latest)
}

func TestFleetReportsAnUnreachableSource(t *testing.T) {
	s, _ := newMetricsFixture(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := s.SetSources(MetricsSources{NetdataURL: url})
	require.NoError(t, err)
	_, err = s.Fleet(context.Background(), 0)
	require.ErrorIs(t, err, ErrMetricsUnavailable)
}

func TestForgettingTheSourceClearsIt(t *testing.T) {
	s, _ := newMetricsFixture(t)
	_, err := s.SetSources(MetricsSources{NetdataURL: "http://x:1"})
	require.NoError(t, err)
	_, err = s.SetSources(MetricsSources{})
	require.NoError(t, err)
	got, err := s.Sources()
	require.NoError(t, err)
	assert.Empty(t, got.NetdataURL)
}

func TestFleetHidesUnregisteredHostsWithNoData(t *testing.T) {
	s, db := newMetricsFixture(t)
	require.NoError(t, db.DB().Create(&models.Node{Name: "pi-04", IPAddress: "192.0.2.4", MACAddress: "aa:bb:cc:00:00:04"}).Error)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hostname":"netdata-parent","mirrored_hosts":["netdata-parent","pi-04"]}`))
	})
	mux.HandleFunc("/host/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/host/pi-04/api/v1/data" {
			http.NotFound(w, r) // the parent has no system charts of its own
			return
		}
		_, _ = w.Write([]byte(`{"labels":["time","user","system","idle"],"data":[[100,20,5,75]]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, err := s.SetSources(MetricsSources{NetdataURL: srv.URL})
	require.NoError(t, err)

	got, err := s.Fleet(context.Background(), 600)
	require.NoError(t, err)
	require.Len(t, got.Hosts, 1)
	assert.Equal(t, "pi-04", got.Hosts[0].Host)
}

// A reply with no labels at all must be an error, not a panic that ends the
// whole controller.
func TestFleetSurvivesAMalformedNetdataReply(t *testing.T) {
	s, _ := newMetricsFixture(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hostname":"k3s-01","mirrored_hosts":["k3s-01"]}`))
	})
	mux.HandleFunc("/api/v1/data", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"labels":[],"data":[[1,2]]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, err := s.SetSources(MetricsSources{NetdataURL: srv.URL})
	require.NoError(t, err)
	assert.NotPanics(t, func() { _, _ = s.Fleet(context.Background(), 0) })
}

func TestSnapRangeKeepsTheCacheSmall(t *testing.T) {
	assert.Equal(t, 300, snapRange(1))
	assert.Equal(t, 600, snapRange(301))
	assert.Equal(t, 3600, snapRange(3601-1))
	assert.Equal(t, maxRangeSecs, snapRange(1<<30))
}
