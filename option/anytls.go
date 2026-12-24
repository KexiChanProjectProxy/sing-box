package option

import (
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json/badoption"
)

type AnyTLSInboundOptions struct {
	ListenOptions
	InboundTLSOptionsContainer
	Users         []AnyTLSUser               `json:"users,omitempty"`
	PaddingScheme badoption.Listable[string] `json:"padding_scheme,omitempty"`
	Fallback      *ServerOptions             `json:"fallback,omitempty"`
	DNS           *AnyTLSInboundDNSOptions   `json:"dns,omitempty"`
	Probe         *AnyTLSInboundProbeOptions `json:"probe,omitempty"`
	// NonTLSHandler is the tag of a shadowsocks inbound that takes the
	// connections whose first bytes are not a TLS ClientHello.
	NonTLSHandler string `json:"non_tls_handler,omitempty" reference:"inbound"`
	// AcceptForwardedSource offers clients to send the address each of their
	// connections came from. Whether to believe it is a route rule's
	// decision, see trust_forwarded_source.
	AcceptForwardedSource bool `json:"accept_forwarded_source,omitempty"`
	// FakeTCP offers clients to carry their UDP over a faketcp connection.
	FakeTCP *AnyTLSInboundFakeTCPOptions `json:"faketcp,omitempty"`
}

// AnyTLSInboundFakeTCPOptions lets clients take an anytls connection over
// for UDP: after the anytls handshake both ends freeze the TCP socket with
// TCP_REPAIR and eBPF programs rewrite its segments to and from UDP
// datagrams. Linux only, with CAP_NET_ADMIN and CAP_BPF.
type AnyTLSInboundFakeTCPOptions struct {
	Enabled bool `json:"enabled,omitempty"`
	// Interface lists the interfaces to attach the programs to at start.
	// Empty attaches to the interface that holds a connection's local
	// address when the connection is taken over.
	Interface badoption.Listable[string] `json:"interface,omitempty"`
	// XDPMode is "native", "generic" or empty to try native first.
	// Generic mode needs GRO off on the interface.
	XDPMode string `json:"xdp_mode,omitempty"`
	// FlowIdleTimeout forgets a client's UDP flow that carried nothing for
	// this long. Zero is five minutes.
	FlowIdleTimeout badoption.Duration `json:"flow_idle_timeout,omitempty"`
}

// AnyTLSOutboundFakeTCPOptions carries the outbound's UDP over faketcp
// connections to a server that offers them; see
// AnyTLSInboundFakeTCPOptions.
type AnyTLSOutboundFakeTCPOptions struct {
	Enabled   bool                       `json:"enabled,omitempty"`
	Interface badoption.Listable[string] `json:"interface,omitempty"`
	XDPMode   string                     `json:"xdp_mode,omitempty"`
	// Sessions is how many faketcp connections to keep. Zero is 2.
	Sessions int `json:"sessions,omitempty"`
	// Heartbeat is how often each connection is pinged, which also keeps
	// middleboxes' state for it. Zero is 10s.
	Heartbeat badoption.Duration `json:"heartbeat,omitempty"`
	// MaxLifetime replaces a connection this old, less up to
	// LifetimeJitter, opening the replacement first.
	MaxLifetime    badoption.Duration `json:"max_lifetime,omitempty"`
	LifetimeJitter badoption.Duration `json:"lifetime_jitter,omitempty"`
	// NoFallback fails UDP when no faketcp connection is up instead of
	// carrying it over anytls streams.
	NoFallback bool `json:"no_fallback,omitempty"`
}

// AnyTLSInboundProbeOptions bounds the throughput probes clients may ask for.
// Probes are on unless disabled; a zero limit takes the default.
type AnyTLSInboundProbeOptions struct {
	Disabled      bool               `json:"disabled,omitempty"`
	MaxBytes      int64              `json:"max_bytes,omitempty"`
	MaxDuration   badoption.Duration `json:"max_duration,omitempty"`
	Cooldown      badoption.Duration `json:"cooldown,omitempty"`
	MaxConcurrent int                `json:"max_concurrent,omitempty"`
}

// AnyTLSInboundDNSOptions lets clients send DNS queries inside their session.
type AnyTLSInboundDNSOptions struct {
	Enabled bool `json:"enabled,omitempty"`
	// Server is the tag of the DNS server that answers, bypassing the DNS
	// rules. Empty sends queries through the DNS rules.
	Server string `json:"server,omitempty"`
}

// AnyTLSDNSServerOptions sends queries to the server of an AnyTLS outbound
// inside its sessions.
type AnyTLSDNSServerOptions struct {
	Outbound string `json:"outbound,omitempty"`
}

type AnyTLSUser struct {
	Name     string `json:"name,omitempty"`
	Password string `json:"password,omitempty"`
}

type AnyTLSOutboundOptions struct {
	DialerOptions
	ServerOptions
	ServerUnixOptions
	OutboundTLSOptionsContainer
	Password                    string             `json:"password,omitempty"`
	IdleSessionCheckInterval    badoption.Duration `json:"idle_session_check_interval,omitempty"`
	IdleSessionTimeout          badoption.Duration `json:"idle_session_timeout,omitempty"`
	MinIdleSession              int                `json:"min_idle_session,omitempty"`
	EnsureIdleSession           int                `json:"ensure_idle_session,omitempty"`
	MinIdleSessionForAge        int                `json:"min_idle_session_for_age,omitempty"`
	EnsureIdleSessionCreateRate int                `json:"ensure_idle_session_create_rate,omitempty"`
	Heartbeat                   badoption.Duration `json:"heartbeat,omitempty"`
	MaxConnectionLifetime       badoption.Duration `json:"max_connection_lifetime,omitempty"`
	ConnectionLifetimeJitter    badoption.Duration `json:"connection_lifetime_jitter,omitempty"`
	ClientMetadata              string             `json:"client_metadata,omitempty"`
	CloseAfterIdle              badoption.Duration `json:"close_after_idle,omitempty"`
	CloseAfterLifetime          badoption.Duration `json:"close_after_lifetime,omitempty"`
	// ForwardSource sends each connection's source address to a server that
	// accepts it, for an outbound that relays other people's connections.
	ForwardSource bool `json:"forward_source,omitempty"`
	// FakeTCP carries UDP over faketcp connections when the server offers
	// them.
	FakeTCP *AnyTLSOutboundFakeTCPOptions `json:"faketcp,omitempty"`
}

// AnyTLSSessionOptions are the session options of an anytls outbound that
// can change while it runs, through the Clash API. They have the same names
// and meaning as in AnyTLSOutboundOptions.
type AnyTLSSessionOptions struct {
	IdleSessionCheckInterval    badoption.Duration `json:"idle_session_check_interval"`
	IdleSessionTimeout          badoption.Duration `json:"idle_session_timeout"`
	MinIdleSession              int                `json:"min_idle_session"`
	EnsureIdleSession           int                `json:"ensure_idle_session"`
	MinIdleSessionForAge        int                `json:"min_idle_session_for_age"`
	EnsureIdleSessionCreateRate int                `json:"ensure_idle_session_create_rate"`
	Heartbeat                   badoption.Duration `json:"heartbeat"`
	MaxConnectionLifetime       badoption.Duration `json:"max_connection_lifetime"`
	ConnectionLifetimeJitter    badoption.Duration `json:"connection_lifetime_jitter"`
	ClientMetadata              string             `json:"client_metadata"`
	CloseAfterIdle              badoption.Duration `json:"close_after_idle"`
	CloseAfterLifetime          badoption.Duration `json:"close_after_lifetime"`
}

// Check rejects negative values.
func (o AnyTLSSessionOptions) Check() error {
	for name, value := range map[string]int64{
		"idle_session_check_interval":     int64(o.IdleSessionCheckInterval),
		"idle_session_timeout":            int64(o.IdleSessionTimeout),
		"min_idle_session":                int64(o.MinIdleSession),
		"ensure_idle_session":             int64(o.EnsureIdleSession),
		"min_idle_session_for_age":        int64(o.MinIdleSessionForAge),
		"ensure_idle_session_create_rate": int64(o.EnsureIdleSessionCreateRate),
		"heartbeat":                       int64(o.Heartbeat),
		"max_connection_lifetime":         int64(o.MaxConnectionLifetime),
		"connection_lifetime_jitter":      int64(o.ConnectionLifetimeJitter),
		"close_after_idle":                int64(o.CloseAfterIdle),
		"close_after_lifetime":            int64(o.CloseAfterLifetime),
	} {
		if value < 0 {
			return E.New(name, " is negative")
		}
	}
	return nil
}
