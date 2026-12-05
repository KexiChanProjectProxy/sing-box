package adapter

import (
	"context"
	"net/netip"
	"time"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/json"
	N "github.com/sagernet/sing/common/network"
)

type preferDomainContextKey struct{}

func ContextWithPreferDomain(ctx context.Context, effective bool) context.Context {
	return context.WithValue(ctx, (*preferDomainContextKey)(nil), effective)
}

func PreferDomainFromContext(ctx context.Context) bool {
	value := ctx.Value((*preferDomainContextKey)(nil))
	if value == nil {
		return false
	}
	return value.(bool)
}

type overrideIPContextKey struct{}
type overrideIPAppliedContextKey struct{}

func ContextWithOverrideIP(ctx context.Context, options *option.OverrideIPOptions) context.Context {
	return context.WithValue(ctx, (*overrideIPContextKey)(nil), options)
}

func OverrideIPFromContext(ctx context.Context) *option.OverrideIPOptions {
	value := ctx.Value((*overrideIPContextKey)(nil))
	if value == nil {
		return nil
	}
	return value.(*option.OverrideIPOptions)
}

func ContextWithOverrideIPApplied(ctx context.Context) context.Context {
	return context.WithValue(ctx, (*overrideIPAppliedContextKey)(nil), true)
}

func OverrideIPAppliedFromContext(ctx context.Context) bool {
	value := ctx.Value((*overrideIPAppliedContextKey)(nil))
	if value == nil {
		return false
	}
	return value.(bool)
}

// Note: for proxy protocols, outbound creates early connections by default.

type Outbound interface {
	Type() string
	Tag() string
	Network() []string
	Dependencies() []string
	N.Dialer
}

type OutboundWithPreferredRoutes interface {
	Outbound
	PreferredDomain(metadata *InboundContext, domain string) bool
	PreferredAddress(metadata *InboundContext, address netip.Addr) bool
}

type OutboundWithPreferDomain interface {
	Outbound
	PreferDomain() bool
}

type OutboundWithOverrideIP interface {
	Outbound
	OverrideIP() *option.OverrideIPOptions
}

// OutboundWithRuntimeOptions is implemented by outbounds whose options can
// change while they run, through the Clash API. Changes are not written back
// to the configuration.
type OutboundWithRuntimeOptions interface {
	Outbound
	// RuntimeOptions returns the effective value of every option that can
	// change, defaults included, as a JSON-encodable value.
	RuntimeOptions() any
	// PrepareRuntimeOptions validates patch, a JSON object of the options to
	// change, against the current options, and returns a function that
	// applies it. Nothing changes until that function runs, so that a caller
	// can validate several updates before applying any. Applying fails only
	// when the outbound can no longer take changes, such as once it closed.
	PrepareRuntimeOptions(patch map[string]json.RawMessage) (func() error, error)
}

type OutboundWithMultiplex interface {
	Outbound
	MultiplexEnabled() bool
}

// OutboundWithSessionLatency is implemented by outbounds that measure the
// connections they reuse. SessionLatency is the latency of the connection a
// new dial would use right now, or false when none is measured.
type OutboundWithSessionLatency interface {
	Outbound
	SessionLatency() (time.Duration, bool)
}

type FlowOutbound interface {
	Outbound
	tun.Port
	PreMatchFlow(network string, destination netip.Addr) PreMatchAction
}

type OutboundRegistry interface {
	option.OutboundOptionsRegistry
	CreateOutbound(ctx context.Context, router Router, logger log.StructuredLogger, tag string, outboundType string, options any) (Outbound, error)
}

type OutboundManager interface {
	Lifecycle
	Outbounds() []Outbound
	Outbound(tag string) (Outbound, bool)
	Default() Outbound
	Create(ctx context.Context, router Router, logger log.StructuredLogger, tag string, outboundType string, options any) error
}

type IdleConnectionKeeper interface {
	SetKeepIdleConnections(keep bool)
	CloseIdleConnections()
}

type Referrer interface {
	References() []string
}
