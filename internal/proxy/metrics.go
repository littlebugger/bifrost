package proxy

import "strconv"

// Metrics receives Bifrost's traffic-plane observability events — the
// Prometheus counters/gauges epic-09 defines (PROJECT.md's Produces
// block). It is a plain interface, not internal/metrics itself, for the
// same closure-inversion reason as HealthSignals/PickFunc/LeaseFunc:
// internal/proxy must never import internal/metrics. internal/metrics'
// concrete Metrics type satisfies this structurally, with no import
// needed on its side either.
//
// A nil Metrics is a no-op (noMetrics{}), exactly like a nil
// HealthSignals/LeaseFunc.
type Metrics interface {
	// SessionStarted/SessionEnded bracket one accepted client connection
	// that became a Session, labeled by the listener it arrived on
	// (bifrost_sessions_active/_total).
	SessionStarted(listener string)
	SessionEnded(listener string)

	// BackendDial reports one backend.Dial attempt and whether it
	// produced a usable leg (bifrost_backend_dials_total).
	BackendDial(server string, ok bool)

	// Transaction reports one concluded mail transaction: listener is the
	// one the transaction arrived on; pool/server are best-effort ("" when
	// nothing ever attached, e.g. every candidate failed to dial) and
	// verdictClass is one of "2xx"/"4xx"/"5xx" for a relayed backend
	// verdict or "synth_421"/"synth_451" for one Bifrost synthesized
	// (bifrost_transactions_total).
	Transaction(listener, pool, server, verdictClass string)

	// SynthesizedReply reports one reply Bifrost generated itself rather
	// than relaying a backend's, keyed by its code and enhanced status
	// (e.g. "451 4.4.1") (bifrost_synthesized_replies_total).
	SynthesizedReply(codeEnhanced string)

	// RelayBytes reports n verbatim bytes moved in direction
	// ("to_backend" | "to_client") (bifrost_relay_bytes_total).
	RelayBytes(direction string, n int)

	// DuplicateRisk reports PROJECT.md's duplicate-delivery window: a
	// backend died after the final dot but before a verdict
	// (bifrost_duplicate_risk_total).
	DuplicateRisk()

	// BackendReuse reports one backend connection reuse: outcome is one
	// of "reused" (connection was reused) or "capped" (reuse limit reached)
	// (bifrost_backend_conn_reuse_total).
	BackendReuse(server string, outcome string)

	// BackendXclient reports one XCLIENT command a backend accepted at
	// dial time: attrs are the lowercase attribute names it carried, in
	// wire order (bifrost_backend_xclient_args_total, one increment per
	// attribute). Names only — attribute values never reach the metrics
	// path through this method.
	BackendXclient(server string, attrs []string)

	// BackendXclientAddr reports one accepted XCLIENT command that
	// carried ADDR, labeled by the forwarded client address — the one
	// deliberate exception to the names-only rule, called only for a
	// pool that opted in with xclient_addr_metric
	// (bifrost_backend_xclient_addr_total).
	BackendXclientAddr(addr string)
}

// Byte-relay direction labels (bifrost_relay_bytes_total{direction}).
const (
	dirToBackend = "to_backend"
	dirToClient  = "to_client"
)

// noMetrics is the do-nothing Metrics used when nothing was wired in —
// mirrors noSignals (relay.go).
type noMetrics struct{}

func (noMetrics) SessionStarted(string)                      {}
func (noMetrics) SessionEnded(string)                        {}
func (noMetrics) BackendDial(string, bool)                   {}
func (noMetrics) Transaction(string, string, string, string) {}
func (noMetrics) SynthesizedReply(string)                    {}
func (noMetrics) RelayBytes(string, int)                     {}
func (noMetrics) DuplicateRisk()                             {}
func (noMetrics) BackendReuse(string, string)                {}
func (noMetrics) BackendXclient(string, []string)            {}
func (noMetrics) BackendXclientAddr(string)                  {}

// firstMetrics returns overrides[0], or noMetrics{} if empty — the
// optional-trailing-argument shape NewRelay/Serve use so every pre-
// epic-09 call site keeps compiling unchanged. More than one argument
// is a caller bug (there is only ever one Metrics to wire in), and a
// nil first argument followed by a real one would otherwise silently
// discard the real one instead of using it — both panic rather than
// guess.
func firstMetrics(overrides []Metrics) Metrics {
	if len(overrides) > 1 {
		panic("proxy: at most one optional override")
	}
	if len(overrides) == 1 && overrides[0] != nil {
		return overrides[0]
	}
	return noMetrics{}
}

// codeEnhanced extracts a synthesized reply constant's code and enhanced
// status, e.g. "451 4.4.1 No backend available...\r\n" -> "451 4.4.1".
// Every constant in replies.go follows exactly this "CODE X.Y.Z text"
// shape.
func codeEnhanced(reply string) string {
	fields := 0
	for i := 0; i < len(reply); i++ {
		if reply[i] == ' ' {
			fields++
			if fields == 2 {
				return reply[:i]
			}
		}
	}
	return reply
}

// codeOf parses a synthesized reply constant's leading 3-digit code.
func codeOf(reply string) int {
	if len(reply) < 3 {
		return 0
	}
	n, err := strconv.Atoi(reply[:3])
	if err != nil {
		return 0
	}
	return n
}

// verdictClass turns a reply's leading digit into the metric's
// verdict_class label: a relayed backend reply classes by its first
// digit (2xx/4xx/5xx); a synthesized one names its own code instead
// (synth_421/synth_451), since PROJECT.md's contract cares about the
// difference between "the backend really said 451" and "Bifrost made
// this up".
func verdictClass(code int, synthesized bool) string {
	if synthesized {
		return "synth_" + strconv.Itoa(code)
	}
	switch code / 100 {
	case 2:
		return "2xx"
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	default:
		return strconv.Itoa(code/100) + "xx"
	}
}
