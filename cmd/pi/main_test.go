package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveServe(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	serveCfg := write("serve.yaml", "serve: true\n")
	noServeCfg := write("noserve.yaml", "serve: false\n")
	clientCfg := write("client.yaml", "role: client\n")
	cpCfg := write("cp.yaml", "role: control-plane\n")
	bothCfg := write("both.yaml", "serve: false\nrole: control-plane\n")
	emptyCfg := write("empty.yaml", "app:\n  name: x\n")
	yes, no := true, false

	cases := []struct {
		name     string
		flag     *bool
		role     string
		envServe string
		envRole  string
		cfg      string
		want     bool
		wantNote bool
		wantErr  bool
	}{
		{"flag wins over everything", &yes, "client", "false", "client", noServeCfg, true, false, false},
		{"flag can turn it off", &no, "", "true", "", serveCfg, false, false, false},
		{"older role flag still works", nil, "control-plane", "", "", emptyCfg, true, true, false},
		{"env serve beats config", nil, "", "true", "", noServeCfg, true, false, false},
		{"env role still works", nil, "", "", "client", serveCfg, false, true, false},
		{"config serve", nil, "", "", "", serveCfg, true, false, false},
		{"config serve false", nil, "", "", "", noServeCfg, false, false, false},
		{"serve beats role in the same file", nil, "", "", "", bothCfg, false, false, false},
		{"older config role client", nil, "", "", "", clientCfg, false, true, false},
		{"older config role control-plane", nil, "", "", "", cpCfg, true, true, false},
		{"nothing set is an error", nil, "", "", "", emptyCfg, false, false, true},
		{"unknown role", nil, "worker", "", "", emptyCfg, false, false, true},
		{"bad PI_SERVE", nil, "", "maybe", "", emptyCfg, false, false, true},
	}
	for _, c := range cases {
		got, note, err := resolveServe(c.flag, c.role, c.envServe, c.envRole, c.cfg)
		if (err != nil) != c.wantErr || got != c.want || (note != "") != c.wantNote {
			t.Errorf("%s: resolveServe = %v, %q, %v; want %v, note=%v, err=%v", c.name, got, note, err, c.want, c.wantNote, c.wantErr)
		}
	}
}

// pi migrate must honour the root --config flag, not fall back to a default
// config search path (and so possibly the wrong database).
func TestMigrateHonoursConfigFlag(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "custom.db")
	cfg := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(cfg, []byte("serve: true\ndatabase:\n  path: "+db+"\n"), 0o600); err != nil {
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
