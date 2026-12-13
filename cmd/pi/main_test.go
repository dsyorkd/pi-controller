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

// pi migrate must honour the root --config flag, not fall back to a default
// config search path (and so possibly the wrong database).
func TestMigrateHonoursConfigFlag(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "custom.db")
	cfg := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(cfg, []byte("role: control-plane\ndatabase:\n  path: "+db+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := newRootCommand()
	root.SetArgs([]string{"migrate", "up", "--config", cfg})
	if err := root.Execute(); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatalf("expected the database at the configured path: %v", err)
	}
}
