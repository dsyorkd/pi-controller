package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	pb "github.com/dsyorkd/pi-controller/proto"
)

// EtcdPaths says where this server's etcd and its client credentials are. K3s
// writes them under its data directory when it runs with embedded etcd.
type EtcdPaths struct {
	URL        string // client URL of this member
	CA         string
	ClientCert string
	ClientKey  string
}

// DefaultEtcdPaths is where K3s puts the embedded etcd's client credentials.
func DefaultEtcdPaths() EtcdPaths {
	dir := "/var/lib/rancher/k3s/server/tls/etcd/"
	return EtcdPaths{URL: "https://127.0.0.1:2382", CA: dir + "server-ca.crt", ClientCert: dir + "server-client.crt", ClientKey: dir + "server-client.key"}
}

// etcdChecker asks this node's own etcd member how it is. Nothing here changes etcd.
type etcdChecker struct {
	paths  EtcdPaths
	client func(EtcdPaths) (*http.Client, error) // tests replace it
	// isServer says whether K3s runs as a server here.
	isServer func() bool
}

func (c *etcdChecker) httpClient() (*http.Client, error) {
	if c.client != nil {
		return c.client(c.paths)
	}
	ca, err := os.ReadFile(c.paths.CA)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("the etcd CA file holds no certificate")
	}
	cert, err := tls.LoadX509KeyPair(c.paths.ClientCert, c.paths.ClientKey)
	if err != nil {
		return nil, err
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}}, nil
}

// Check answers; it never returns an error: what cannot be read is reported in
// the answer, and the caller counts that as not healthy.
func (c *etcdChecker) Check(ctx context.Context) *pb.EtcdHealth {
	if c.isServer != nil && !c.isServer() {
		return &pb.EtcdHealth{Reason: "this node is not a K3s server"}
	}
	if _, err := os.Stat(c.paths.CA); err != nil && c.client == nil {
		return &pb.EtcdHealth{Reason: "no embedded etcd here (a single-server SQLite cluster has no etcd members)"}
	}
	out := &pb.EtcdHealth{Applicable: true}
	hc, err := c.httpClient()
	if err != nil {
		out.Error = "cannot set up the connection to etcd: " + err.Error()
		return out
	}
	var health struct {
		Health string `json:"health"`
		Reason string `json:"reason"`
	}
	if err := etcdJSON(ctx, hc, http.MethodGet, c.paths.URL+"/health", nil, &health); err != nil {
		out.Error = "etcd health: " + err.Error()
		return out
	}
	out.Healthy = health.Health == "true"
	if !out.Healthy {
		out.Error = "etcd reports it is not healthy: " + health.Reason
		return out
	}
	var status struct {
		Header struct {
			MemberID string `json:"member_id"`
		} `json:"header"`
		Leader string `json:"leader"`
	}
	if err := etcdJSON(ctx, hc, http.MethodPost, c.paths.URL+"/v3/maintenance/status", []byte("{}"), &status); err != nil {
		out.Healthy, out.Error = false, "etcd status: "+err.Error()
		return out
	}
	out.MemberId = status.Header.MemberID
	var list struct {
		Members []struct {
			ID   string `json:"ID"`
			Name string `json:"name"`
		} `json:"members"`
	}
	if err := etcdJSON(ctx, hc, http.MethodPost, c.paths.URL+"/v3/cluster/member/list", []byte("{}"), &list); err != nil {
		out.Healthy, out.Error = false, "etcd member list: "+err.Error()
		return out
	}
	for _, m := range list.Members {
		out.Members = append(out.Members, &pb.EtcdMember{Id: m.ID, Name: m.Name, IsLeader: m.ID == status.Leader})
	}
	if len(out.Members) == 0 {
		out.Healthy, out.Error = false, "etcd lists no members"
	}
	return out
}

func etcdJSON(ctx context.Context, hc *http.Client, method, url string, body []byte, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %d: %.200s", resp.StatusCode, raw)
	}
	return json.Unmarshal(raw, into)
}

// CheckEtcdHealth asks the etcd member whose credentials are at paths how it is,
// as GetEtcdHealth does on a K3s server. It is exported for tools that run beside a
// K3s server without an agent (the three-server proof in CI).
func CheckEtcdHealth(ctx context.Context, paths EtcdPaths) *pb.EtcdHealth {
	return (&etcdChecker{paths: paths}).Check(ctx)
}
