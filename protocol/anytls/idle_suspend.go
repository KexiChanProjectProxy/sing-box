package anytls

import (
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
)

var _ adapter.IdleConnectionKeeper = (*Outbound)(nil)

// SetKeepIdleConnections is called by the reference manager. While nothing
// references the outbound, such as a loadbalance member outside its
// enable_time or a urltest member not selected, the idle session pool is
// suspended: idle sessions close, a session closes when its last connection
// ends, and ensure_idle_session dials nothing. Connections carrying traffic
// are never interrupted.
func (h *Outbound) SetKeepIdleConnections(keep bool) {
	h.idleAccess.Lock()
	defer h.idleAccess.Unlock()
	h.dropIdle = !keep
	h.applyIdleSuspendLocked()
}

// CloseIdleConnections closes the idle sessions at once. A pool that is not
// suspended dials ensure_idle_session again at its next maintenance pass.
func (h *Outbound) CloseIdleConnections() {
	if client := h.runningClient(); client != nil {
		client.TrimIdleSessions(0)
	}
}

// applyIdleSuspend applies the reference state to a client just started.
func (h *Outbound) applyIdleSuspend() {
	h.idleAccess.Lock()
	defer h.idleAccess.Unlock()
	h.applyIdleSuspendLocked()
}

func (h *Outbound) applyIdleSuspendLocked() {
	if h.fakeTCP != nil {
		h.fakeTCP.setSuspended(h.dropIdle)
	}
	client := h.runningClient()
	if client == nil || client.IdleSuspended() == h.dropIdle {
		return
	}
	closed := client.SetIdleSuspended(h.dropIdle)
	if h.dropIdle {
		h.logger.InfoEvent("anytls.idle.suspended", "idle sessions suspended: outbound is unreferenced", log.Int64("closed", int64(closed)))
	} else {
		h.logger.InfoEvent("anytls.idle.resumed", "idle sessions resumed: outbound is referenced")
	}
}
