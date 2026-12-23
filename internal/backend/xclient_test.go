package backend

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/littlebugger/bifrost/internal/fakesmtp"
)

func TestXtextEncoding(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"alice", "alice"},
		{"client.example", "client.example"},
		{"a b", "a+20b"},
		{"a+b=c", "a+2Bb+3Dc"},
		{"caf\xc3\xa9", "caf+C3+A9"},
	}
	for _, c := range cases {
		if got := xtext(c.in); got != c.want {
			t.Errorf("xtext(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// fullIdentity is the richest identity buildXclient can be handed; the
// table below trims the advertised list against it.
func fullIdentity() Opts {
	return Opts{
		Xclient:      true,
		XclientAddr:  netip.MustParseAddr("192.0.2.9"),
		XclientPort:  4321,
		XclientEsmtp: true,
		XclientHelo:  "client.example",
		XclientLogin: "alice",
	}
}

func TestBuildXclient(t *testing.T) {
	full := fullIdentity()

	helo6 := full
	helo6.XclientAddr = netip.MustParseAddr("2001:db8::9")

	smtpOnly := full
	smtpOnly.XclientEsmtp = false

	noPort := full
	noPort.XclientPort = 0

	longHelo := full
	longHelo.XclientHelo = strings.Repeat("x", 256)

	cases := []struct {
		name       string
		advertised string
		opts       Opts
		want       string
		wantNames  string // space-joined lowercase attr names, "" for none
	}{
		{
			"all attrs", "NAME ADDR PORT PROTO HELO LOGIN", full,
			"XCLIENT NAME=[UNAVAILABLE] ADDR=192.0.2.9 PORT=4321 PROTO=ESMTP HELO=client.example LOGIN=alice",
			"name addr port proto helo login",
		},
		{
			"intersection drops unadvertised", "ADDR PROTO", full,
			"XCLIENT ADDR=192.0.2.9 PROTO=ESMTP", "addr proto",
		},
		{"ipv6 prefix", "ADDR", helo6, "XCLIENT ADDR=IPV6:2001:db8::9", "addr"},
		{"helo proto smtp", "PROTO", smtpOnly, "XCLIENT PROTO=SMTP", "proto"},
		{"port omitted when unknown", "ADDR PORT", noPort, "XCLIENT ADDR=192.0.2.9", "addr"},
		{"oversized helo dropped", "ADDR HELO", longHelo, "XCLIENT ADDR=192.0.2.9", "addr"},
		{"case-folded advertisement", "addr", full, "XCLIENT ADDR=192.0.2.9", "addr"},
		{"empty intersection", "DESTADDR DESTPORT", full, "", ""},
		{"bare capability", "", full, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, names := buildXclient(c.advertised, c.opts)
			if got != c.want {
				t.Errorf("buildXclient(%q) = %q, want %q", c.advertised, got, c.want)
			}
			if joined := strings.Join(names, " "); joined != c.wantNames {
				t.Errorf("buildXclient(%q) names = %q, want %q", c.advertised, joined, c.wantNames)
			}
		})
	}
}

// verbSequence extracts the command verbs a fake backend session saw, in
// wire order.
func verbSequence(t *testing.T, srv *fakesmtp.Server) []string {
	t.Helper()
	sessions := srv.Sessions()
	if len(sessions) == 0 {
		t.Fatal("no sessions recorded")
	}
	var verbs []string
	for _, ev := range sessions[0].Transcript() {
		if ev.Verb != "" {
			verbs = append(verbs, ev.Verb)
		}
	}
	return verbs
}

func TestXclientHappyPathWireLine(t *testing.T) {
	srv := fakesmtp.Start(t, fakesmtp.Script{
		Caps: []string{"XCLIENT NAME ADDR PORT PROTO HELO LOGIN", "PIPELINING"},
	})

	opts := fullIdentity()
	opts.EhloName = "balancer.example"
	opts.TLSMode = "none"
	opts.Timeouts = testTimeouts()
	c, err := dialTest(t, srv.Addr(), opts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if attrs := strings.Join(c.XclientAttrs(), " "); attrs != "name addr port proto helo login" {
		t.Errorf("XclientAttrs() = %q, want the sent attribute names in wire order", attrs)
	}

	wantLine := "XCLIENT NAME=[UNAVAILABLE] ADDR=192.0.2.9 PORT=4321 PROTO=ESMTP HELO=client.example LOGIN=alice\r\n"
	var got string
	for _, ev := range srv.Sessions()[0].Transcript() {
		if ev.Verb == "XCLIENT" {
			got = string(ev.Line)
		}
	}
	if got != wantLine {
		t.Errorf("XCLIENT wire line = %q, want %q", got, wantLine)
	}
	if cmd := c.XclientCommand(); cmd != strings.TrimSuffix(wantLine, "\r\n") {
		t.Errorf("XclientCommand() = %q, want the wire line without CRLF", cmd)
	}
	if verbs := verbSequence(t, srv); strings.Join(verbs, " ") != "EHLO XCLIENT EHLO" {
		t.Errorf("verb sequence = %v, want [EHLO XCLIENT EHLO]", verbs)
	}
}

// TestXclientModeDoubleEhlo pins the double-EHLO hazard: an accepted
// XCLIENT answers with a fresh 220 greeting and forces a second EHLO,
// and the capability set that governs from then on is the second one —
// the backend may apply the forwarded identity's own policy to it.
func TestXclientModeDoubleEhlo(t *testing.T) {
	script := func() fakesmtp.Script {
		return fakesmtp.Script{
			Caps: []string{"XCLIENT ADDR", "8BITMIME"},
			OnEHLO: []fakesmtp.Step{
				{}, // first EHLO: the default block built from Caps
				{Reply: "250-fakesmtp\r\n250-XCLIENT ADDR\r\n250 DSN"},
			},
		}
	}

	base := fullIdentity()
	base.EhloName = "balancer.example"
	base.TLSMode = "none"
	base.Timeouts = testTimeouts()

	t.Run("caps are re-read from the second EHLO", func(t *testing.T) {
		srv := fakesmtp.Start(t, script())
		c, err := dialTest(t, srv.Addr(), base)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		if !c.Caps().Has("DSN") || c.Caps().Has("8BITMIME") {
			t.Errorf("Caps() = %v, want the second EHLO's set (DSN, no 8BITMIME)", c.Caps())
		}
	})

	t.Run("superset check runs against the second set", func(t *testing.T) {
		srv := fakesmtp.Start(t, script())
		opts := base
		opts.RequiredCaps = []string{"8BITMIME"} // present pre-XCLIENT, gone after
		_, err := dialTest(t, srv.Addr(), opts)
		var incompat *IncompatibleError
		if !errors.As(err, &incompat) {
			t.Fatalf("Dial err = %v, want IncompatibleError from the post-XCLIENT set", err)
		}
	})
}

func TestXclientMissingCapIncompatible(t *testing.T) {
	srv := fakesmtp.Start(t, fakesmtp.Script{Caps: []string{"PIPELINING"}})

	opts := fullIdentity()
	opts.EhloName = "balancer.example"
	opts.TLSMode = "none"
	opts.Timeouts = testTimeouts()
	_, err := dialTest(t, srv.Addr(), opts)

	var incompat *IncompatibleError
	if !errors.As(err, &incompat) {
		t.Fatalf("Dial err = %v, want IncompatibleError", err)
	}
	if len(incompat.Missing) != 1 || incompat.Missing[0] != "XCLIENT" {
		t.Errorf("Missing = %v, want [XCLIENT]", incompat.Missing)
	}
}

func TestXclientRejectedTaxonomy(t *testing.T) {
	cases := []struct {
		name      string
		reply     string
		permanent bool
	}{
		{"5xx is permanent", "550 5.7.0 denied", true},
		{"4xx is transient", "421 4.3.2 try later", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakesmtp.Start(t, fakesmtp.Script{
				Caps:      []string{"XCLIENT ADDR"},
				OnXCLIENT: []fakesmtp.Step{{Reply: c.reply}},
			})

			opts := fullIdentity()
			opts.EhloName = "balancer.example"
			opts.TLSMode = "none"
			opts.Timeouts = testTimeouts()
			_, err := dialTest(t, srv.Addr(), opts)

			var xerr *XclientError
			if !errors.As(err, &xerr) {
				t.Fatalf("Dial err = %v, want XclientError", err)
			}
			if xerr.Permanent() != c.permanent {
				t.Errorf("Permanent() = %v, want %v (reply %q)", xerr.Permanent(), c.permanent, c.reply)
			}
		})
	}
}

// TestXclientBeforeAuth pins the ordering constraint: the state reset an
// accepted XCLIENT triggers would discard a prior authentication, so
// XCLIENT (and its re-EHLO) must come first and AUTH after.
func TestXclientBeforeAuth(t *testing.T) {
	srv := fakesmtp.Start(t, fakesmtp.Script{
		Caps: []string{"XCLIENT ADDR", "AUTH PLAIN"},
	})

	opts := fullIdentity()
	opts.EhloName = "balancer.example"
	opts.TLSMode = "none"
	opts.Timeouts = testTimeouts()
	opts.AuthUsername, opts.AuthPassword = "relay", "secret"
	opts.AuthAllowCleartext = true
	if _, err := dialTest(t, srv.Addr(), opts); err != nil {
		t.Fatalf("Dial: %v", err)
	}

	if verbs := verbSequence(t, srv); strings.Join(verbs, " ") != "EHLO XCLIENT EHLO AUTH" {
		t.Errorf("verb sequence = %v, want [EHLO XCLIENT EHLO AUTH]", verbs)
	}
}

// TestXclientCapCheckOnlyWithoutIdentity pins the probe shape: Xclient
// set with no client identity (the health prober has no client to speak
// for) verifies the capability but sends no XCLIENT command.
func TestXclientCapCheckOnlyWithoutIdentity(t *testing.T) {
	srv := fakesmtp.Start(t, fakesmtp.Script{Caps: []string{"XCLIENT ADDR"}})

	opts := Opts{
		Xclient:  true,
		EhloName: "balancer.example",
		TLSMode:  "none",
		Timeouts: testTimeouts(),
	}
	c, err := dialTest(t, srv.Addr(), opts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	if verbs := verbSequence(t, srv); strings.Join(verbs, " ") != "EHLO" {
		t.Errorf("verb sequence = %v, want [EHLO] (no XCLIENT without an identity)", verbs)
	}
	if attrs := c.XclientAttrs(); attrs != nil {
		t.Errorf("XclientAttrs() = %v, want nil when no command was sent", attrs)
	}
}
