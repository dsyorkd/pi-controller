package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveRole(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	clientCfg := write("client.yaml", "role: client\n")
	emptyCfg := write("empty.yaml", "app:\n  name: x\n")

	cases := []struct {
		name      string
		flag, env string
		cfg       string
		want      string
		wantErr   bool
	}{
		{"flag wins", "control-plane", "client", clientCfg, "control-plane", false},
		{"env beats config", "", "control-plane", clientCfg, "control-plane", false},
		{"config used last", "", "", clientCfg, "client", false},
		{"nothing set is an error", "", "", emptyCfg, "", true},
		{"unknown role", "worker", "", emptyCfg, "", true},
	}
	for _, c := range cases {
		got, err := resolveRole(c.flag, c.env, c.cfg)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("%s: resolveRole = %q, %v; want %q, err=%v", c.name, got, err, c.want, c.wantErr)
		}
	}
}
