package main

import (
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/littlebugger/bifrost/internal/balance"
	"github.com/littlebugger/bifrost/internal/config"
	"github.com/littlebugger/bifrost/internal/metrics"
)

func TestSlogLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
		"":      slog.LevelInfo, // omitted
	}
	for in, want := range cases {
		if got := slogLevel(in); got != want {
			t.Errorf("slogLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestApplyReloadRetunesLogLevel proves log_level is reload-live in both
// directions: the handler's LevelVar follows the file through applyReload
// without a restart.
func TestApplyReloadRetunesLogLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bifrost.hcl")
	write := func(logLevel string) {
		t.Helper()
		head := ""
		if logLevel != "" {
			head = fmt.Sprintf("log_level = %q\n", logLevel)
		}
		cfg := head + `
listener {
  bind     = "127.0.0.1:0"
  hostname = "bifrost.test"
}

pool "p" {
  balance = "roundrobin"
  server "s1" { address = "192.0.2.1:25" }
}

routing { default_pool = "p" }
`
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("")
	cfg, diags := config.Load(path)
	if diags.HasErrors() {
		t.Fatalf("Load = %v", diags)
	}
	holder := &config.Holder{}
	holder.Swap(cfg)
	lvl := new(slog.LevelVar) // zero value is Info, serve's starting point
	a := &app{
		cfgPath:  path,
		lg:       slog.New(slog.DiscardHandler),
		holder:   holder,
		metrics:  metrics.New(),
		router:   balance.NewRouter(holder, func(string, string) bool { return true }, rand.New(rand.NewSource(1))),
		logLevel: lvl,
	}

	write("debug")
	if _, _, _, errs := a.applyReload(); errs != nil {
		t.Fatalf("applyReload to debug = %v", errs)
	}
	if lvl.Level() != slog.LevelDebug {
		t.Fatalf("after reload to debug: level = %v, want %v", lvl.Level(), slog.LevelDebug)
	}

	write("")
	if _, _, _, errs := a.applyReload(); errs != nil {
		t.Fatalf("applyReload back to default = %v", errs)
	}
	if lvl.Level() != slog.LevelInfo {
		t.Fatalf("after reload to default: level = %v, want %v", lvl.Level(), slog.LevelInfo)
	}
}
