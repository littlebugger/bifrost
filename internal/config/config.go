// Package config implements Bifrost's HCL configuration: strict schema
// decoding, semantic validation with line-precise diagnostics, defaults
// inheritance, and the atomic runtime holder used by hot reload.
//
// Every exported type in this file is plain Go — no hcl.Range or cty value
// ever appears in an exported field. Source-range bookkeeping needed for
// range-anchored diagnostics (see validate.go) is kept in unexported
// fields, populated by load.go from the HCL AST and never exposed outside
// this package.
package config

import (
	"crypto/x509"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2"
)

// Config is the fully decoded, resolved, and validated Bifrost
// configuration returned by Load.
type Config struct {
	Defaults  Defaults
	Listeners []Listener
	Pools     []Pool
	Routing   Routing
	Admin     *Admin // nil: no admin plane configured (logged warning, see Validate)
	Limits    Limits

	// LogLevel is the process log threshold: "debug" | "info" | "warn" |
	// "error", lowercased at load; "" means the default, "info". Applied
	// through a slog.LevelVar in cmd/bifrost, so a reload changes it live.
	LogLevel string

	// fileRange backs Validate's structural checks (e.g. "at least one
	// listener block") that have no single resolved field to anchor to.
	// Zero value (unset) for a Config built by hand rather than by Load;
	// Validate degrades to an unanchored diagnostic in that case.
	fileRange hcl.Range

	logLevelRange hcl.Range // anchors the log_level enum rule; zero when omitted
}

// PrimaryListener returns the first configured listener. Multi-listener
// routing is live and per-transaction code paths use the arriving
// listener's own fields directly, never this; its one remaining caller is
// defaults.go's pool.EhloName fallback, a listener-agnostic default that
// has to pick *some* hostname when a single-listener config leaves
// ehlo_name unset everywhere (see docs/operations.md's "Multiple
// listeners" section for the multi-listener caveat this implies).
// Defensive against a zero-listener Config instead of indexing bare into
// Listeners: a syntactically valid but listener-less file can reach
// resolveInheritance and the holder before Validate's "Missing listener
// block" error has a chance to reject it (see cmd/bifrost's
// diags.HasErrors() gate, which runs after both).
func (c *Config) PrimaryListener() *Listener {
	if len(c.Listeners) == 0 {
		return &Listener{}
	}
	return &c.Listeners[0]
}

// UnionCapabilities returns every capability advertised by any listener,
// deduped case-insensitively by name (first spelling wins), with SIZE
// collapsed to one entry carrying the maximum required byte count (a
// bare "SIZE" — unlimited required — loses to any numeric one; absent
// entirely if no listener advertises SIZE at all). A numeric "SIZE 0" is
// treated the same as bare SIZE: both mean unlimited-required (RFC 1870),
// so neither ever wins over a real positive value. STARTTLS and every
// other capability pass through unchanged; backend.checkSuperset already
// ignores STARTTLS.
//
// This is the health prober's required-capability referent (see
// internal/health's sync): probes are per-server, not per-transaction,
// so a backend must satisfy every listener that could route to it, not
// just one (design doc's "Backend capability referent"). Per-transaction
// checks are unaffected — those use the arriving listener's own
// Capabilities directly.
//
// Output order is stable: first-seen order across listeners (SIZE keeps
// the position of its first occurrence), so callers can assert exact
// slices.
func (c *Config) UnionCapabilities() []string {
	var union []string
	seen := make(map[string]int) // uppercased capability name -> index in union
	sizeIdx := -1
	var sizeMax int64

	for _, l := range c.Listeners {
		for _, capa := range l.Capabilities {
			verb, arg, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(capa)), " ")
			if verb == "SIZE" {
				if sizeIdx == -1 {
					sizeIdx = len(union)
					union = append(union, "SIZE") // placeholder, fixed up below
				}
				if n, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64); err == nil && n > sizeMax {
					sizeMax = n
				}
				continue
			}
			if _, ok := seen[verb]; !ok {
				seen[verb] = len(union)
				union = append(union, capa)
			}
		}
	}

	if sizeIdx >= 0 && sizeMax > 0 {
		union[sizeIdx] = "SIZE " + strconv.FormatInt(sizeMax, 10)
	}
	return union
}

// Defaults holds the config-wide fallback values consulted by pool/server
// inheritance (see defaults.go).
type Defaults struct {
	EhloName string
	Timeouts Timeouts
	Check    CheckParams
}

// Timeouts is every row of PROJECT.md's timeout budget table. All fields
// are configurable; Validate rejects non-positive or internally inverted
// values and warns (never errors) when a value sits below its RFC 5321
// §4.5.3.2 floor.
type Timeouts struct {
	ClientIdle       time.Duration // client first-command / idle
	SessionMax       time.Duration // session max lifetime
	BackendConnect   time.Duration // backend connect, per attempt
	BackendHandshake time.Duration // backend greeting+EHLO+TLS handshake
	BackendMailReply time.Duration // backend MAIL/RCPT reply
	Backend354Wait   time.Duration // backend 354 wait
	DataProgress     time.Duration // DATA progress watchdog, per direction
	BackendFinalDot  time.Duration // backend final-dot reply
	LameDuck         time.Duration // drain: lame duck (healthz 503 before listener close)
	DrainTimeout     time.Duration // drain: force deadline

	rng hcl.Range
	// fieldRanges anchors each field's own diagnostics at its exact
	// source attribute (e.g. "backend_handshake") rather than the whole
	// timeouts{} block; keyed by HCL attribute name. nil for a Timeouts
	// built by hand rather than by Load, in which case Validate falls
	// back to rng.
	fieldRanges map[string]hcl.Range
}

// CheckParams is a health-check probe configuration. It appears at the
// defaults, pool, and server tiers; Server.Check holds the fully resolved
// effective value for that server (see defaults.go).
type CheckParams struct {
	Level        string // "connect" | "banner" | "ehlo" | "deep"
	Port         int    // probe port override; 0 = the server's traffic port
	Interval     time.Duration
	DownInterval time.Duration
	Timeout      time.Duration
	Rise         int
	Fall         int
	EhloName     string
	ProbeRcpt    string
	TLS          string // "none" | "starttls" | "starttls-verify"

	// CAPool is the parsed backend_tls_ca of the pool this check belongs
	// to (see Pool.CAPool): the probe ladder's starttls-verify handshake
	// needs the same roots the traffic path uses, and CheckParams is all
	// internal/health ever sees of a pool. nil means "no private CA
	// configured" — the platform's own roots.
	CAPool *x509.CertPool

	// AuthUsername and AuthPassword are the pool's plaintext backend-leg SMTP
	// AUTH credentials (from Pool.Auth): the probe ladder's SMTP AUTH exchange
	// needs the same credentials the traffic path uses, and CheckParams is all
	// internal/health ever sees of a pool. Empty when pool auth is nil.
	AuthUsername string
	AuthPassword string

	// AuthAllowCleartext mirrors PoolAuth.AllowCleartext (resolved the same
	// way as AuthUsername/AuthPassword, see resolvePoolAuth): lets the probe
	// ladder originate AUTH PLAIN over a non-TLS-upgraded connection, for a
	// pool whose backend_tls is "none" because the link is already secured
	// at the network layer.
	AuthAllowCleartext bool

	// Xclient mirrors Pool.Xclient (resolved by resolvePoolAuth's loop):
	// the probe ladder applies the same configured-equals-required policy
	// to the XCLIENT capability the traffic path does, so a backend that
	// stops advertising it flips to the incompatible verdict instead of
	// failing at first mail. Probes never send the command itself — they
	// have no client identity to forward.
	Xclient bool

	rng hcl.Range
	// fieldRanges anchors level/port/interval/down_interval/timeout/
	// rise/fall at their own attribute, the way Timeouts.fieldRanges
	// does; TLS/EhloName/ProbeRcpt have no enum/range rule of their own
	// so they stay anchored at rng. nil for a hand-built CheckParams.
	fieldRanges map[string]hcl.Range
}

// Listener is one client-facing bind. Name is the block's label ("default"
// when the single configured listener block was left unlabeled — see
// rawFile.convert); Validate requires a label the moment there is more
// than one (see validateListenerIdentity).
type Listener struct {
	Name     string
	Bind     string
	Hostname string
	StartTLS *StartTLS     // nil: STARTTLS not advertised
	Auth     *ListenerAuth // nil: client-leg SMTP AUTH disabled

	// Capabilities is the advertised EHLO set, resolved: the built-in
	// default when the block omitted it, plus STARTTLS whenever a
	// certificate is configured (see resolveCapabilities).
	Capabilities []string

	rng hcl.Range
	// hostnameRange and capabilitiesRange anchor the syntactic checks on
	// those two attributes at the attribute itself rather than the whole
	// listener{} block. Zero for a hand-built Listener.
	hostnameRange     hcl.Range
	capabilitiesRange hcl.Range
}

// StartTLS configures the listener's client-facing TLS.
type StartTLS struct {
	Cert       string
	Key        string
	MinVersion string

	rng hcl.Range
}

// ListenerAuth configures client-leg SMTP AUTH: the set of users allowed
// to authenticate against this listener, each checked against a
// salted-SHA256 hash (never a plaintext password) rather than the
// backend-leg plaintext of PoolAuth.
type ListenerAuth struct {
	Users []AuthUser

	// AllowCleartext lifts the "client auth requires starttls" load error
	// and the client-leg 538 gate for this listener: AUTH PLAIN is then
	// advertised and accepted on plaintext sessions too. Default false —
	// for links secured at the network layer (in-cluster k8s) only; see
	// docs/operations.md's SMTP AUTH section.
	AllowCleartext bool

	rng hcl.Range
}

// AuthUser is one client-leg SMTP AUTH credential. HashedPassword is
// lowercase hex SHA256(salt + password), normalized to lowercase at load
// so comparison never has to case-fold it again.
type AuthUser struct {
	Name           string
	Salt           string
	HashedPassword string

	rng hcl.Range
}

// PoolAuth configures backend-leg SMTP AUTH: the plaintext credentials
// Bifrost presents to every server in the pool. Plaintext, unlike
// ListenerAuth's hash, because it must be replayed verbatim in the
// backend's own AUTH exchange.
//
// PasswordFile is an alternative to Password (e.g. a Kubernetes secret
// mount): exactly one of the two may be set in source. Once Load has run,
// Password always holds the effective credential — if PasswordFile was
// set and readable, its trimmed contents were copied into Password (see
// resolveBackendCAs) — so every other consumer (validatePoolAuth,
// resolvePoolAuth's CheckParams copy, attach.go) only ever reads Password.
type PoolAuth struct {
	Username     string
	Password     string
	PasswordFile string

	// AllowCleartext lifts the "pool auth requires backend TLS" and "pool
	// auth requires TLS probes" load errors and backend.Dial's cleartext-
	// AUTH refusal for this pool. Default false — for links secured at the
	// network layer (in-cluster k8s) only; see docs/operations.md's SMTP
	// AUTH section.
	AllowCleartext bool

	rng               hcl.Range
	passwordFileRange hcl.Range // anchors password_file diagnostics at the attribute itself
}

// Pool is a named group of weighted backend servers.
type Pool struct {
	Name                 string
	Balance              string // "roundrobin" | "leastconn"
	BackendTLS           string // "none" | "starttls" | "starttls-verify"; default "none"
	BackendTLSServerName string
	BackendTLSCA         string
	EhloName             string // resolved: pool -> defaults.ehlo_name -> first listener's hostname (PrimaryListener; set defaults.ehlo_name explicitly with multiple listeners)
	MaxTransactions      int    // pool-level default for servers' max_transactions
	ReuseEnvelopes       int    // 0 or 1 (default): fresh conn per envelope; N>1: session-affine reuse, capped at N envelopes per backend conn
	Xclient              bool   // forward the original client identity to backends via XCLIENT; requires every backend in the pool to advertise it
	XclientAddrMetric    bool   // opt-in bifrost_backend_xclient_addr_total: per-client-IP counter whose cardinality grows with distinct clients; requires Xclient
	Check                CheckParams
	Servers              []Server
	DNSTemplates         []ServerDNS // server_dns blocks: each expands at runtime into per-IP Server members (see internal/discovery)
	Auth                 *PoolAuth   // nil: backend-leg SMTP AUTH disabled

	// CAPool is BackendTLSCA parsed exactly once per config load (see
	// resolveBackendCAs): both consumers of a pool's backend-leg TLS —
	// internal/proxy's dialer and internal/health's probe ladder — read
	// the roots from here rather than re-reading the PEM file per
	// transaction or per probe. nil when no backend_tls_ca is configured.
	CAPool *x509.CertPool

	rng     hcl.Range
	caRange hcl.Range // anchors backend_tls_ca diagnostics at the attribute itself

	maxTxnRange          hcl.Range // set only when this tier wrote max_transactions itself
	reuseEnvelopesRange  hcl.Range // set only when this tier wrote reuse_envelopes itself
	xclientAddrMetricRng hcl.Range // anchors the requires-xclient rule at the attribute; zero when omitted
}

// Server is one backend destination within a Pool.
type Server struct {
	Name            string
	Address         string
	Weight          int
	Backup          bool
	MaxTransactions int
	Check           CheckParams

	// DNSTemplate names the server_dns template this Server was expanded
	// from (ExpandDNS sets it); empty for a plain, operator-declared
	// server. internal/admin's /servers row builder reads this to decide
	// a row's "discovered"/"template" fields (design doc's Observability
	// section).
	DNSTemplate string

	rng         hcl.Range
	weightRange hcl.Range // anchors "weight out of range" at the weight attribute itself

	maxTxnRange hcl.Range // set only when this tier wrote max_transactions itself
}

// ServerDNS is a server template: one DNS name that expands at runtime
// into per-IP members. Its field set otherwise mirrors Server — Weight, Backup,
// MaxTransactions, and Check are inherited by every member a template
// expands into, and Check rides the exact same defaults cascade and pool-
// auth copy as a static server's (see defaults.go, load.go).
type ServerDNS struct {
	Name            string
	Address         string // host:port; host must not be an IP literal (see validateServerDNSAddress)
	ResolveInterval time.Duration
	Weight          int
	Backup          bool
	MaxTransactions int
	Check           CheckParams

	rng         hcl.Range
	weightRange hcl.Range // anchors "weight out of range" at the weight attribute itself

	resolveIntervalRange hcl.Range // anchors "resolve_interval out of range" at the attribute itself
	maxTxnRange          hcl.Range // set only when this tier wrote max_transactions itself
}

// Routing is the ordered set of pool-selection rules plus the fallthrough
// default.
type Routing struct {
	Rules       []RoutingRule
	DefaultPool string

	rng hcl.Range
}

// RoutingRule matches on client CIDR and/or MAIL FROM domain (wildcard
// prefix allowed, e.g. "*.news.example.com") and selects a pool. Listener
// optionally restricts the rule to sessions accepted on one of the named
// listeners (see internal/balance/rules.go for the match against the
// session's actual listener).
type RoutingRule struct {
	ClientCIDR     []string
	MailFromDomain []string
	Listener       []string
	Pool           string

	rng hcl.Range
}

// Admin configures the runtime admin API bind. A TCP bind must be loopback
// unless AllowRemote is set.
type Admin struct {
	Bind        string
	AllowRemote bool

	rng hcl.Range
}

// Limits holds config-wide capacity limits.
type Limits struct {
	GlobalMaxConn   int
	MaxTransactions int // default tier for per-server max_transactions; 0 = unlimited

	rng          hcl.Range
	maxConnRange hcl.Range // set only when global_maxconn was written
	maxTxnRange  hcl.Range // set only when max_transactions was written
}
