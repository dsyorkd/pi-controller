package agentcmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dsyorkd/pi-controller/internal/config"
)

// linkFileName sits next to the agent token and records which control plane
// this node belongs to.
const linkFileName = "controller.json"

// controllerLink is what a node remembers about its control plane after it has
// joined, enough to speak to it again as that node.
type controllerLink struct {
	URL      string `json:"url"`
	Pin      string `json:"pin,omitempty"`
	CAFile   string `json:"ca_file,omitempty"`
	Insecure bool   `json:"insecure,omitempty"`
	Node     string `json:"node"`
}

func absPath(p string) string {
	if p == "" {
		return ""
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

func saveControllerLink(tokenFile string, l controllerLink) error {
	raw, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(tokenFile), linkFileName)
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("remember the control plane: %w", err)
	}
	return nil
}

// agentFiles locates this node's token and link, from --config or the default
// installer location.
type agentFiles struct {
	dir       string
	tokenFile string
}

const installedConfig = "/etc/pi/pi.yaml"

func locateAgentFiles(configFile, dataDir string) (agentFiles, error) {
	if dataDir != "" {
		return agentFiles{dir: dataDir, tokenFile: filepath.Join(dataDir, "agent.token")}, nil
	}
	if configFile == "" {
		if root := os.Getenv("PI_INSTALL_ROOT"); root != "" {
			configFile = filepath.Join(root, installedConfig)
		} else if _, err := os.Stat(installedConfig); err == nil {
			configFile = installedConfig
		}
	}
	cfg, err := config.Load(configFile)
	if err != nil {
		return agentFiles{}, fmt.Errorf("load config: %w", err)
	}
	tf := cfg.AgentServer.AuthTokenFile
	if tf == "" {
		return agentFiles{}, fmt.Errorf("no agent token file: pass --config or --data-dir")
	}
	return agentFiles{dir: filepath.Dir(tf), tokenFile: tf}, nil
}

// controllerAPI calls the control plane as this node.
type controllerAPI struct {
	base  string
	node  string
	token string
	http  *http.Client
}

func newControllerAPI(f agentFiles, timeout time.Duration) (*controllerAPI, error) {
	raw, err := os.ReadFile(filepath.Join(f.dir, linkFileName))
	if err != nil {
		return nil, fmt.Errorf("this node does not know its control plane (%s is missing); join it first", filepath.Join(f.dir, linkFileName))
	}
	var l controllerLink
	if err := json.Unmarshal(raw, &l); err != nil || l.URL == "" || l.Node == "" {
		return nil, fmt.Errorf("%s is not valid", filepath.Join(f.dir, linkFileName))
	}
	tok, err := os.ReadFile(f.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read agent token: %w", err)
	}
	if err := checkControllerURL(l.URL, l.Insecure); err != nil {
		return nil, err
	}
	c, err := joinHTTPClient(l.CAFile, l.Pin)
	if err != nil {
		return nil, err
	}
	c.Timeout = timeout
	return &controllerAPI{base: strings.TrimRight(l.URL, "/"), node: l.Node, token: strings.TrimSpace(string(tok)), http: c}, nil
}

// call sends a request to /api/v1/agent/<path> and returns the status and body.
func (a *controllerAPI) call(method, path string, body interface{}) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, a.base+"/api/v1/agent/"+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("X-Pi-Node", a.node)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("contact control plane: %w", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

// expect turns an unexpected status into an error that quotes the control plane.
func expect(status int, body []byte, err error, what string) error {
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		msg := strings.TrimSpace(string(body))
		if json.Unmarshal(body, &e) == nil && e.Message != "" {
			msg = e.Message
		}
		return fmt.Errorf("%s refused by the control plane (HTTP %d): %s", what, status, msg)
	}
	return nil
}

func (a *controllerAPI) startMaintenance(d time.Duration) error {
	st, body, err := a.call(http.MethodPost, "maintenance", map[string]string{"duration": d.String()})
	return expect(st, body, err, "upgrade mode")
}

func (a *controllerAPI) endMaintenance() error {
	st, body, err := a.call(http.MethodDelete, "maintenance", nil)
	return expect(st, body, err, "ending upgrade mode")
}

func (a *controllerAPI) uninstall() error {
	st, body, err := a.call(http.MethodPost, "uninstall", nil)
	return expect(st, body, err, "uninstall")
}
