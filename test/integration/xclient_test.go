//go:build integration

package integration

import (
	"bytes"
	"log/slog"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/littlebugger/bifrost/internal/balance"
	"github.com/littlebugger/bifrost/internal/config"
	"github.com/littlebugger/bifrost/internal/fakesmtp"
	"github.com/littlebugger/bifrost/internal/proxy"
	"github.com/littlebugger/bifrost/internal/smtpdrv"
)

// xclientMetricsRec records BackendXclient calls; every other
// proxy.Metrics method is a no-op.
type xclientMetricsRec struct {
	mu    sync.Mutex
	calls []string // "server:attr1 attr2 ...", in call order
	addrs []string // BackendXclientAddr values, in call order
}

func (m *xclientMetricsRec) BackendXclient(server string, attrs []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, server+":"+strings.Join(attrs, " "))
}

func (m *xclientMetricsRec) BackendXclientAddr(addr string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addrs = append(m.addrs, addr)
}

func (m *xclientMetricsRec) recorded() ([]string, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...), append([]string(nil), m.addrs...)
}

func (*xclientMetricsRec) SessionStarted(string)                      {}
func (*xclientMetricsRec) SessionEnded(string)                        {}
func (*xclientMetricsRec) BackendDial(string, bool)                   {}
func (*xclientMetricsRec) Transaction(string, string, string, string) {}
func (*xclientMetricsRec) SynthesizedReply(string)                    {}
func (*xclientMetricsRec) RelayBytes(string, int)                     {}
func (*xclientMetricsRec) DuplicateRisk()                             {}
func (*xclientMetricsRec) BackendReuse(string, string)                {}

// TestXclientForwardsClientIdentity is the end-to-end source-transparency
// proof: with the pool's xclient knob on, every backend leg announces the
// *original* client — its real IP, source port and HELO name — with one
// XCLIENT command placed after the handshake and strictly before MAIL,
// while the client sees a plain, unchanged transaction.
func TestXclientForwardsClientIdentity(t *testing.T) {
	fake := fakesmtp.Start(t, fakesmtp.Script{
		Caps: []string{"PIPELINING", "8BITMIME", "XCLIENT NAME ADDR PORT PROTO HELO LOGIN"},
	})

	cfg := &config.Config{
		Defaults: config.Defaults{Timeouts: m1Timeouts()},
		Listeners: []config.Listener{{
			Hostname:     "bifrost.test",
			Capabilities: []string{"PIPELINING", "8BITMIME"},
		}},
		Pools: []config.Pool{{
			Name: "p", Balance: "roundrobin", EhloName: "bifrost.test",
			Xclient: true, XclientAddrMetric: true,
			Servers: []config.Server{{Name: "s0", Address: fake.Addr(), Weight: 1}},
		}},
		Routing: config.Routing{DefaultPool: "p"},
	}
	mrec := &xclientMetricsRec{}
	holder := &config.Holder{}
	holder.Swap(cfg)
	router := balance.NewRouter(holder, alwaysEligible, rand.New(rand.NewSource(1)))
	// Debug-level logger: the forwarded command must show up verbatim in
	// the log (asserted below), which is where identity VALUES go —
	// metrics only ever see attribute names.
	logs := &lockedBuf{}
	relay := proxy.NewRelay(router.Pick, holder,
		slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		nil, router.Lease, mrec)
	addr := serve(t, cfg, relay)

	c := smtpdrv.Dial(t, addr)
	c.Expect("220")
	c.Send("EHLO client.example")
	c.Expect("250")
	if reply := c.SendMsg(0); len(reply.Lines) != 1 || reply.Lines[0] != "250 2.0.0 OK: queued" {
		t.Fatalf("message verdict = %q, want the backend's own 250", reply.Lines)
	}
	c.Send("QUIT")
	c.Expect("221")

	sessions := fake.Sessions()
	if len(sessions) != 1 {
		t.Fatalf("backend sessions = %d, want 1", len(sessions))
	}
	var xclientLine string
	xclientIdx, mailIdx := -1, -1
	for i, ev := range sessions[0].Transcript() {
		switch ev.Verb {
		case "XCLIENT":
			xclientIdx, xclientLine = i, string(ev.Line)
		case "MAIL":
			mailIdx = i
		}
	}
	if xclientIdx == -1 || mailIdx == -1 || xclientIdx > mailIdx {
		t.Fatalf("transcript order: XCLIENT at %d, MAIL at %d — want XCLIENT present and before MAIL", xclientIdx, mailIdx)
	}

	// The test client dials bifrost from loopback with an ephemeral
	// source port, and greeted with EHLO: that exact identity — not
	// bifrost's own — must be what the backend was told.
	want := regexp.MustCompile(`^XCLIENT NAME=\[UNAVAILABLE\] ADDR=127\.0\.0\.1 PORT=[1-9][0-9]* PROTO=ESMTP HELO=client\.example\r\n$`)
	if !want.MatchString(xclientLine) {
		t.Errorf("XCLIENT line = %q, want match for %q", xclientLine, want)
	}

	// The metrics path sees the same command: one BackendXclient call,
	// carrying exactly the attribute names that went on the wire (no
	// login — this client never authenticated; names only, no values),
	// and — because the pool opts in with xclient_addr_metric — one
	// BackendXclientAddr call with the forwarded address itself.
	calls, addrs := mrec.recorded()
	if len(calls) != 1 || calls[0] != "s0:name addr port proto helo" {
		t.Errorf("BackendXclient calls = %v, want [s0:name addr port proto helo]", calls)
	}
	if len(addrs) != 1 || addrs[0] != "127.0.0.1" {
		t.Errorf("BackendXclientAddr calls = %v, want [127.0.0.1]", addrs)
	}

	// Debug mode logs the accepted command verbatim — the exact line the
	// backend transcript saw, minus CRLF.
	logText := logs.String()
	if !strings.Contains(logText, "xclient forwarded") ||
		!strings.Contains(logText, strings.TrimSuffix(xclientLine, "\r\n")) {
		t.Errorf("debug log = %q, want a %q record carrying %q",
			logText, "xclient forwarded", strings.TrimSuffix(xclientLine, "\r\n"))
	}
}

// lockedBuf is a goroutine-safe log sink: the relay logs from session
// goroutines while the test reads after the SMTP dialogue completes.
type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
