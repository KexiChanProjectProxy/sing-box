package anytls

import (
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"

	anytls "github.com/anytls/sing-anytls"
)

var _ adapter.OutboundWithRuntimeOptions = (*Outbound)(nil)

func (h *Outbound) runningClient() *anytls.Client {
	h.statsAccess.Lock()
	defer h.statsAccess.Unlock()
	return h.client
}

// RuntimeOptions returns the effective session options, defaults included.
func (h *Outbound) RuntimeOptions() any {
	client := h.runningClient()
	if client == nil {
		return sessionOptionsFromPool(poolOptionsFromConfig(h.clientOptions))
	}
	return sessionOptionsFromPool(client.PoolOptions())
}

// PrepareRuntimeOptions validates a change of the session options and
// returns a function applying it to the running client.
//
// When the change sets min_idle_session or ensure_idle_session, applying it
// also closes the idle sessions beyond the larger of the two right away, most
// preferred kept; sessions carrying connections are never closed. Setting both
// to zero therefore closes every idle session, and sending them again closes
// the session a later probe left behind.
func (h *Outbound) PrepareRuntimeOptions(patch map[string]json.RawMessage) (func(), error) {
	client := h.runningClient()
	if client == nil {
		return nil, E.New("outbound is not started")
	}
	options, err := option.PatchOptions(sessionOptionsFromPool(client.PoolOptions()), patch)
	if err != nil {
		return nil, err
	}
	err = options.Check()
	if err != nil {
		return nil, err
	}
	_, setMin := patch["min_idle_session"]
	_, setEnsure := patch["ensure_idle_session"]
	pool := poolOptionsFromSession(options)
	return func() {
		err := client.SetPoolOptions(pool)
		if err != nil {
			h.logger.WarnEvent("anytls.runtime_options.error", "apply session options", log.Err(err))
			return
		}
		if setMin || setEnsure {
			closed := client.TrimIdleSessions(max(pool.MinIdleSession, pool.EnsureIdleSession))
			if closed > 0 {
				h.logger.DebugEvent("anytls.runtime_options.trim", "closed surplus idle sessions", log.Int64("closed", int64(closed)))
			}
		}
	}, nil
}

func poolOptionsFromConfig(config anytls.ClientConfig) anytls.PoolOptions {
	return anytls.PoolOptions{
		IdleSessionCheckInterval:    config.IdleSessionCheckInterval,
		IdleSessionTimeout:          config.IdleSessionTimeout,
		MinIdleSession:              config.MinIdleSession,
		MinIdleSessionForAge:        config.MinIdleSessionForAge,
		EnsureIdleSession:           config.EnsureIdleSession,
		EnsureIdleSessionCreateRate: config.EnsureIdleSessionCreateRate,
		Heartbeat:                   config.Heartbeat,
		MaxConnectionLifetime:       config.MaxConnectionLifetime,
		ConnectionLifetimeJitter:    config.ConnectionLifetimeJitter,
		CloseAfterIdle:              config.CloseAfterIdle,
		CloseAfterLifetime:          config.CloseAfterLifetime,
		ClientMetadata:              config.ClientMetadata,
	}
}

func sessionOptionsFromPool(pool anytls.PoolOptions) option.AnyTLSSessionOptions {
	return option.AnyTLSSessionOptions{
		IdleSessionCheckInterval:    badoption.Duration(pool.IdleSessionCheckInterval),
		IdleSessionTimeout:          badoption.Duration(pool.IdleSessionTimeout),
		MinIdleSession:              pool.MinIdleSession,
		EnsureIdleSession:           pool.EnsureIdleSession,
		MinIdleSessionForAge:        pool.MinIdleSessionForAge,
		EnsureIdleSessionCreateRate: pool.EnsureIdleSessionCreateRate,
		Heartbeat:                   badoption.Duration(pool.Heartbeat),
		MaxConnectionLifetime:       badoption.Duration(pool.MaxConnectionLifetime),
		ConnectionLifetimeJitter:    badoption.Duration(pool.ConnectionLifetimeJitter),
		ClientMetadata:              pool.ClientMetadata,
		CloseAfterIdle:              badoption.Duration(pool.CloseAfterIdle),
		CloseAfterLifetime:          badoption.Duration(pool.CloseAfterLifetime),
	}
}

func poolOptionsFromSession(options option.AnyTLSSessionOptions) anytls.PoolOptions {
	return anytls.PoolOptions{
		IdleSessionCheckInterval:    time.Duration(options.IdleSessionCheckInterval),
		IdleSessionTimeout:          time.Duration(options.IdleSessionTimeout),
		MinIdleSession:              options.MinIdleSession,
		MinIdleSessionForAge:        options.MinIdleSessionForAge,
		EnsureIdleSession:           options.EnsureIdleSession,
		EnsureIdleSessionCreateRate: options.EnsureIdleSessionCreateRate,
		Heartbeat:                   time.Duration(options.Heartbeat),
		MaxConnectionLifetime:       time.Duration(options.MaxConnectionLifetime),
		ConnectionLifetimeJitter:    time.Duration(options.ConnectionLifetimeJitter),
		CloseAfterIdle:              time.Duration(options.CloseAfterIdle),
		CloseAfterLifetime:          time.Duration(options.CloseAfterLifetime),
		ClientMetadata:              options.ClientMetadata,
	}
}
