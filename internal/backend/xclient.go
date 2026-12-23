package backend

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// XclientError reports that the backend rejected (or otherwise failed to
// answer cleanly to) the XCLIENT command. Code is the backend's final
// reply code; 0 when the failure was a write/read error instead of a
// reply.
type XclientError struct {
	Addr string
	Code int
	Err  error
}

func (e *XclientError) Error() string {
	return fmt.Sprintf("backend: xclient with %s failed: code %d: %v", e.Addr, e.Code, e.Err)
}
func (e *XclientError) Unwrap() error { return e.Err }

// Permanent reports whether the backend's rejection is permanent (5xx)
// rather than transient (4xx), per RFC 5321 §4.2.1.
func (e *XclientError) Permanent() bool { return e.Code >= 500 }

// xclient forwards the original client identity with one XCLIENT round
// trip, then re-reads capabilities with a fresh EHLO. The extension
// (https://www.postfix.org/XCLIENT_README.html) specifies that an
// accepted XCLIENT resets the session to the just-greeted state and
// answers with a new 220 greeting, which forces the re-EHLO — and makes
// the second EHLO's capability set the governing one, since the backend
// may apply the forwarded identity's own access policy to it. Deadline
// handling mirrors authenticate's bound-then-clear pattern.
func (c *Conn) xclient(opts Opts) error {
	cmd, attrs := buildXclient(c.caps["XCLIENT"], opts)
	if cmd == "" {
		// ponytail: a backend that advertises XCLIENT with no usable
		// attribute names gets no command at all; per-attribute config
		// can be added if a real backend ever needs it.
		return nil
	}

	if d := c.timeouts.BackendHandshake; d > 0 {
		if err := c.conn.SetDeadline(time.Now().Add(d)); err != nil {
			return &XclientError{Addr: c.addr, Err: err}
		}
	}
	defer func() { _ = c.conn.SetDeadline(time.Time{}) }()

	if _, err := c.conn.Write([]byte(cmd + "\r\n")); err != nil {
		return &XclientError{Addr: c.addr, Err: fmt.Errorf("write XCLIENT: %w", err)}
	}

	var code int
	for {
		_, cd, final, err := c.rr.Next()
		if err != nil {
			return &XclientError{Addr: c.addr, Err: fmt.Errorf("read XCLIENT reply: %w", err)}
		}
		code = cd
		if final {
			break
		}
	}
	// 220 is the reset-to-greeting reply the extension specifies; 250 is
	// tolerated for servers that acknowledge without resetting. The
	// re-EHLO is required after 220 and harmless after 250 (EHLO is
	// always legal), so it runs after either.
	if code != 220 && code != 250 {
		return &XclientError{Addr: c.addr, Code: code, Err: fmt.Errorf("XCLIENT rejected: code %d", code)}
	}

	caps, err := c.doEHLO(opts.EhloName)
	if err != nil {
		return &HandshakeError{Addr: c.addr, Stage: "ehlo-after-xclient", Err: err}
	}
	c.caps = caps
	c.xclientAttrs = attrs
	c.xclientCmd = cmd
	return nil
}

// XclientCommand returns the verbatim XCLIENT command line (no CRLF)
// the backend accepted, "" when none was sent. It carries the forwarded
// identity values, so it is for the log path — debug-level transparency
// — never for metrics labels.
func (c *Conn) XclientCommand() string { return c.xclientCmd }

// XclientAttrs returns the lowercase attribute names of the XCLIENT
// command this connection's Dial sent and the backend accepted, in wire
// order — nil when none was sent (knob off, no identity to forward, or
// the exchange failed). The traffic path feeds
// bifrost_backend_xclient_args_total from it.
func (c *Conn) XclientAttrs() []string { return c.xclientAttrs }

// buildXclient assembles "XCLIENT NAME=... ADDR=..." from the client
// identity in opts, restricted to the attribute names the backend listed
// on its XCLIENT capability line — sending an unadvertised attribute is
// a protocol error on every known implementation. Returns "" when the
// intersection leaves nothing to send, plus the lowercase names of the
// attributes included, in wire order (the metrics label values).
func buildXclient(advertised string, opts Opts) (string, []string) {
	allowed := make(map[string]bool)
	for _, a := range strings.Fields(advertised) {
		allowed[strings.ToUpper(a)] = true
	}

	var attrs, names []string
	add := func(name, value string) {
		if allowed[name] && value != "" {
			attrs = append(attrs, name+"="+value)
			names = append(names, strings.ToLower(name))
		}
	}

	// NAME: the balancer never resolves client PTR records, and omitting
	// the attribute would leave its own hostname standing as the client
	// name on the backend; [UNAVAILABLE] is the protocol's "no result".
	add("NAME", "[UNAVAILABLE]")
	add("ADDR", xclientAddr(opts.XclientAddr))
	if opts.XclientPort != 0 {
		add("PORT", strconv.Itoa(int(opts.XclientPort)))
	}
	proto := "SMTP"
	if opts.XclientEsmtp {
		proto = "ESMTP"
	}
	add("PROTO", proto)
	// HELO and LOGIN carry client-chosen text, so they are xtext-encoded
	// and bounded: the extension caps HELO at 255 characters and the
	// whole command at the 512-byte SMTP line limit, so an oversized
	// value is dropped rather than sent truncated or overlong.
	if v := xtext(opts.XclientHelo); v != "" && len(v) <= 255 {
		add("HELO", v)
	}
	if v := xtext(opts.XclientLogin); v != "" && len(v) <= 255 {
		add("LOGIN", v)
	}

	if len(attrs) == 0 {
		return "", nil
	}
	return "XCLIENT " + strings.Join(attrs, " "), names
}

// xclientAddr renders the client IP in XCLIENT's ADDR syntax: dotted
// quad for IPv4, "IPV6:" prefix for IPv6. Empty for the zero Addr.
func xclientAddr(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	if ip.Is4() {
		return ip.String()
	}
	return "IPV6:" + ip.String()
}

// xtext encodes an XCLIENT attribute value per RFC 3461 §4, the encoding
// the extension specifies for attribute values: printable US-ASCII
// passes through except '+' and '=', everything else becomes +HH with
// uppercase hex.
func xtext(s string) string {
	const hexdigits = "0123456789ABCDEF"
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '!' && c <= '~' && c != '+' && c != '=' {
			b = append(b, c)
		} else {
			b = append(b, '+', hexdigits[c>>4], hexdigits[c&0xf])
		}
	}
	return string(b)
}
