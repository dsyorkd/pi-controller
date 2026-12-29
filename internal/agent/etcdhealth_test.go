package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeEtcd struct {
	health, status, members string
	code                    int
}

func (f *fakeEtcd) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]string{"/health": f.health, "/v3/maintenance/status": f.status, "/v3/cluster/member/list": f.members}[r.URL.Path]
		if body == "" {
			http.NotFound(w, r)
			return
		}
		if f.code != 0 {
			w.WriteHeader(f.code)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func checker(srv *httptest.Server, server bool) *etcdChecker {
	return &etcdChecker{
		paths:    EtcdPaths{URL: srv.URL},
		client:   func(EtcdPaths) (*http.Client, error) { return srv.Client(), nil },
		isServer: func() bool { return server },
	}
}

const (
	okHealth  = `{"health":"true","reason":""}`
	okStatus  = `{"header":{"member_id":"a1"},"leader":"b2"}`
	okMembers = `{"members":[{"ID":"a1","name":"s1-1"},{"ID":"b2","name":"s2-2"},{"ID":"c3","name":"s3-3"}]}`
)

func TestEtcdCheckHealthyMember(t *testing.T) {
	f := &fakeEtcd{health: okHealth, status: okStatus, members: okMembers}
	got := checker(f.server(t), true).Check(context.Background())
	if !got.Applicable || !got.Healthy || got.Error != "" || got.MemberId != "a1" || len(got.Members) != 3 {
		t.Fatalf("%+v", got)
	}
	leaders := 0
	for _, m := range got.Members {
		if m.IsLeader {
			leaders++
			if m.Id != "b2" {
				t.Fatalf("leader %s", m.Id)
			}
		}
	}
	if leaders != 1 {
		t.Fatalf("leaders %d", leaders)
	}
}

// Anything that cannot be read is not healthy, and says why.
func TestEtcdCheckUnknownIsNotHealthy(t *testing.T) {
	cases := map[string]*fakeEtcd{
		"quorum lost":    {health: `{"health":"false","reason":"no leader"}`, status: okStatus, members: okMembers},
		"server error":   {health: okHealth, status: okStatus, members: okMembers, code: 500},
		"bad json":       {health: `not json`, status: okStatus, members: okMembers},
		"no status":      {health: okHealth, members: okMembers},
		"no member list": {health: okHealth, status: okStatus},
		"empty members":  {health: okHealth, status: okStatus, members: `{"members":[]}`},
	}
	for name, f := range cases {
		got := checker(f.server(t), true).Check(context.Background())
		if got.Healthy || got.Error == "" {
			t.Fatalf("%s: %+v", name, got)
		}
	}
}

func TestEtcdCheckNotApplicable(t *testing.T) {
	f := &fakeEtcd{health: okHealth, status: okStatus, members: okMembers}
	got := checker(f.server(t), false).Check(context.Background())
	if got.Applicable || got.Healthy || !strings.Contains(got.Reason, "not a K3s server") {
		t.Fatalf("%+v", got)
	}
	// a server without embedded etcd (no CA file on disk)
	c := &etcdChecker{paths: EtcdPaths{CA: "/nonexistent/ca.crt"}, isServer: func() bool { return true }}
	if got := c.Check(context.Background()); got.Applicable || got.Healthy || !strings.Contains(got.Reason, "no embedded etcd") {
		t.Fatalf("%+v", got)
	}
}

func TestEtcdCheckCannotConnect(t *testing.T) {
	f := &fakeEtcd{health: okHealth}
	srv := f.server(t)
	c := checker(srv, true)
	srv.Close()
	if got := c.Check(context.Background()); got.Healthy || got.Error == "" {
		t.Fatalf("%+v", got)
	}
}
