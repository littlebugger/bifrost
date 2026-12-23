package metrics

import (
	"context"
	"math/rand"
	"net"
	"sort"
	"testing"
	"time"

	"github.com/littlebugger/bifrost/internal/balance"
	"github.com/littlebugger/bifrost/internal/config"
	"github.com/littlebugger/bifrost/internal/health"
)

// closedAddr returns a loopback address nothing is listening on —
// deterministic and fast (no dial-timeout wait): listen, then close.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// oneServerConfig is the minimal loaded config a ServerCollector needs
// to have something to walk: one pool, one server, with a fast
// "connect"-level check (L0, no SMTP bytes) so a real probe against the
// closed addr completes well within this test's bounded wait.
func oneServerConfig(addr string) *config.Config {
	return &config.Config{
		Pools: []config.Pool{{Name: "p", Servers: []config.Server{{
			Name: "s", Address: addr, Weight: 1,
			Check: config.CheckParams{
				Level: "connect", Rise: 1, Fall: 1,
				Interval: 15 * time.Millisecond, DownInterval: 15 * time.Millisecond, Timeout: time.Second,
			},
		}}}},
	}
}

// waitForProbe polls (bounded) until (pool,server) has completed at
// least one active probe.
func waitForProbe(t *testing.T, c *health.Checker, pool, server string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for c.Status(pool, server).LastProbe.Level == "" {
		if time.Now().After(deadline) {
			t.Fatalf("no probe completed for (%s,%s) in time", pool, server)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestMetricNamesStable is the golden-list contract test: a real
// registry — the push-based Metrics and the pull-based ServerCollector
// registered together on it, exactly the way internal/admin.New wires
// them for a live /metrics scrape — Gather()s exactly the eighteen
// stable names PROJECT.md's Produces block documents, no more, no fewer.
//
// Registering ServerCollector here (rather than only checking its
// Describe() output in isolation, as an earlier version of this test
// did) also means a Desc collision between it and Metrics' own vecs —
// two collectors on one registry describing the same fqName — fails
// this test loudly via MustRegister, instead of silently only ever
// being exercised by internal/admin's own suite.
func TestMetricNamesStable(t *testing.T) {
	m := New()
	m.sessionsActive.WithLabelValues("l1")
	m.sessionsTotal.WithLabelValues("l1")
	m.transactions.WithLabelValues("l1", "p", "s", "2xx")
	m.synthReplies.WithLabelValues("451 4.4.1")
	m.relayBytes.WithLabelValues("to_client")
	m.backendDials.WithLabelValues("s", "ok")
	m.backendConnReuse.WithLabelValues("s", "reused")
	m.backendXclient.WithLabelValues("s", "addr")
	m.backendXclientAddr.WithLabelValues("192.0.2.9")
	m.dnsDiscovery.WithLabelValues("p/t", "ok")
	m.dnsDiscoveryChanges.WithLabelValues("p/t")
	m.discoveredMembers.WithLabelValues("p", "t")

	holder := &config.Holder{}
	holder.Swap(oneServerConfig(closedAddr(t)))
	checker := health.New(holder, nil, nil)
	router := balance.NewRouter(holder, checker.Eligible, rand.New(rand.NewSource(1)))
	m.Registry.MustRegister(NewServerCollector(holder, checker, router))

	// bifrost_probe_total only has anything to report once an active
	// probe has actually completed.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { checker.Run(ctx); close(done) }()
	waitForProbe(t, checker, "p", "s")
	cancel()
	<-done

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	got := map[string]bool{}
	for _, mf := range mfs {
		got[mf.GetName()] = true
	}

	want := []string{
		"bifrost_sessions_active",
		"bifrost_sessions_total",
		"bifrost_transactions_total",
		"bifrost_synthesized_replies_total",
		"bifrost_relay_bytes_total",
		"bifrost_backend_dials_total",
		"bifrost_backend_conn_reuse_total",
		"bifrost_backend_xclient_args_total",
		"bifrost_backend_xclient_addr_total",
		"bifrost_probe_total",
		"bifrost_server_up",
		"bifrost_server_eligible",
		"bifrost_server_state_changes_total",
		"bifrost_in_flight",
		"bifrost_duplicate_risk_total",
		"bifrost_dns_discovery_total",
		"bifrost_dns_discovery_changes_total",
		"bifrost_pool_discovered_members",
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("missing metric %q", name)
		}
	}

	var gotNames []string
	for name := range got {
		gotNames = append(gotNames, name)
	}
	if len(got) != len(want) {
		sort.Strings(gotNames)
		sort.Strings(want)
		t.Errorf("registry exposes %v, want exactly %v", gotNames, want)
	}
}

// TestTransactionListenerLabel verifies Transaction records under the
// listener it was called with, distinct from a different listener's own
// count on the same pool/server/verdict_class.
func TestTransactionListenerLabel(t *testing.T) {
	m := New()
	m.Transaction("a", "p", "s1", "2xx")
	m.Transaction("a", "p", "s1", "2xx")
	m.Transaction("b", "p", "s1", "2xx")

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	want := map[string]string{"listener": "a", "pool": "p", "server": "s1", "verdict_class": "2xx"}
	if got := CounterValue(mfs, "bifrost_transactions_total", want); got != 2 {
		t.Errorf("transactions_total{listener=a} = %v, want 2", got)
	}
	want["listener"] = "b"
	if got := CounterValue(mfs, "bifrost_transactions_total", want); got != 1 {
		t.Errorf("transactions_total{listener=b} = %v, want 1", got)
	}
}

// TestSessionsByListener verifies SessionStarted/SessionEnded move the
// active/total gauges under the listener they were called with, not
// commingled with a different listener's own count.
func TestSessionsByListener(t *testing.T) {
	m := New()
	m.SessionStarted("a")
	m.SessionStarted("a")
	m.SessionEnded("a")
	m.SessionStarted("b")

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	if got := GaugeValue(mfs, "bifrost_sessions_active", map[string]string{"listener": "a"}); got != 1 {
		t.Errorf("sessions_active{listener=a} = %v, want 1", got)
	}
	if got := CounterValue(mfs, "bifrost_sessions_total", map[string]string{"listener": "a"}); got != 2 {
		t.Errorf("sessions_total{listener=a} = %v, want 2", got)
	}
	if got := GaugeValue(mfs, "bifrost_sessions_active", map[string]string{"listener": "b"}); got != 1 {
		t.Errorf("sessions_active{listener=b} = %v, want 1", got)
	}
}

// TestBackendReuse verifies BackendReuse counter records correctly.
func TestBackendReuse(t *testing.T) {
	m := New()
	m.BackendReuse("s1", "reused")
	m.BackendReuse("s1", "reused")
	m.BackendReuse("s1", "capped")

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	if got := CounterValue(mfs, "bifrost_backend_conn_reuse_total", map[string]string{"server": "s1", "outcome": "reused"}); got != 2 {
		t.Errorf("BackendReuse s1 reused: got %v, want 2", got)
	}
	if got := CounterValue(mfs, "bifrost_backend_conn_reuse_total", map[string]string{"server": "s1", "outcome": "capped"}); got != 1 {
		t.Errorf("BackendReuse s1 capped: got %v, want 1", got)
	}
}

// TestBackendXclientArgs verifies one BackendXclient call increments one
// series per attribute carried, keyed by server and attribute name.
func TestBackendXclientArgs(t *testing.T) {
	m := New()
	m.BackendXclient("s1", []string{"addr", "port", "proto"})
	m.BackendXclient("s1", []string{"addr"})
	m.BackendXclient("s2", nil)

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	for attr, want := range map[string]float64{"addr": 2, "port": 1, "proto": 1} {
		if got := CounterValue(mfs, "bifrost_backend_xclient_args_total", map[string]string{"server": "s1", "attr": attr}); got != want {
			t.Errorf("s1 %s: got %v, want %v", attr, got, want)
		}
	}
	for _, mf := range mfs {
		if mf.GetName() != "bifrost_backend_xclient_args_total" {
			continue
		}
		for _, series := range mf.GetMetric() {
			for _, lp := range series.GetLabel() {
				if lp.GetName() == "server" && lp.GetValue() == "s2" {
					t.Errorf("found an s2 series; a nil attrs call must create none")
				}
			}
		}
	}
}

// TestBackendXclientAddr verifies the opt-in per-client-address counter
// keys by the forwarded address alone.
func TestBackendXclientAddr(t *testing.T) {
	m := New()
	m.BackendXclientAddr("192.0.2.9")
	m.BackendXclientAddr("192.0.2.9")
	m.BackendXclientAddr("2001:db8::9")

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	if got := CounterValue(mfs, "bifrost_backend_xclient_addr_total", map[string]string{"addr": "192.0.2.9"}); got != 2 {
		t.Errorf("addr 192.0.2.9: got %v, want 2", got)
	}
	if got := CounterValue(mfs, "bifrost_backend_xclient_addr_total", map[string]string{"addr": "2001:db8::9"}); got != 1 {
		t.Errorf("addr 2001:db8::9: got %v, want 1", got)
	}
}

// TestDNSDiscoveryMetrics verifies the three internal/discover.Metrics
// methods (design doc's Observability section): Discovery/DiscoveryChange
// counters and the DiscoveredMembers gauge, each with their documented
// labels.
func TestDNSDiscoveryMetrics(t *testing.T) {
	m := New()
	m.Discovery("routes/node", "ok")
	m.Discovery("routes/node", "ok")
	m.Discovery("routes/node", "error")
	m.DiscoveryChange("routes/node")
	m.DiscoveredMembers("routes", "node", 3)

	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	if got := CounterValue(mfs, "bifrost_dns_discovery_total", map[string]string{"template": "routes/node", "result": "ok"}); got != 2 {
		t.Errorf("dns_discovery_total{result=ok}: got %v, want 2", got)
	}
	if got := CounterValue(mfs, "bifrost_dns_discovery_total", map[string]string{"template": "routes/node", "result": "error"}); got != 1 {
		t.Errorf("dns_discovery_total{result=error}: got %v, want 1", got)
	}
	if got := CounterValue(mfs, "bifrost_dns_discovery_changes_total", map[string]string{"template": "routes/node"}); got != 1 {
		t.Errorf("dns_discovery_changes_total: got %v, want 1", got)
	}
	if got := GaugeValue(mfs, "bifrost_pool_discovered_members", map[string]string{"pool": "routes", "template": "node"}); got != 3 {
		t.Errorf("pool_discovered_members: got %v, want 3", got)
	}

	// DiscoveredMembers is a gauge: a later call with a smaller n must
	// overwrite, not accumulate.
	m.DiscoveredMembers("routes", "node", 1)
	mfs, err = m.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	if got := GaugeValue(mfs, "bifrost_pool_discovered_members", map[string]string{"pool": "routes", "template": "node"}); got != 1 {
		t.Errorf("pool_discovered_members after overwrite: got %v, want 1", got)
	}
}
