---
icon: material/new-box
---

!!! quote "Changes in sing-box 1.14.4.9"

    :material-plus: [faketcp](#faketcp)

!!! quote "Changes in sing-box 1.14.4.8"

    :material-plus: [forward_source](#forward_source)

!!! question "Since sing-box 1.12.0"

### Structure

```json
{
  "type": "anytls",
  "tag": "anytls-out",

  "server": "127.0.0.1",
  "server_port": 1080,
  "server_unix": "",
  "password": "8JCsPssfgS8tiRwiMlhARg==",
  "idle_session_check_interval": "30s",
  "idle_session_timeout": "30s",
  "min_idle_session": 5,
	"ensure_idle_session": 10,
	"heartbeat": "30s",
	"min_idle_session_for_age": 2,
	"max_connection_lifetime": "300s",
	"connection_lifetime_jitter": "10s",
	"ensure_idle_session_create_rate": 5,
	"close_after_idle": "",
	"close_after_lifetime": "",
	"client_metadata": "",
  "forward_source": false,
  "faketcp": {
    "enabled": false,
    "interface": [],
    "xdp_mode": "",
    "sessions": 2,
    "heartbeat": "10s",
    "max_lifetime": "",
    "lifetime_jitter": "",
    "no_fallback": false
  },
  "tls": {},

  ... // Dial Fields
}
```

### Fields

#### server

==Required==

The server address.

Not required when [server_unix](#server_unix) is set.

#### server_port

==Required==

The server port.

Not required when [server_unix](#server_unix) is set.

#### server_unix

!!! quote ""

    Only supported on Linux.

Path of a Unix domain socket to connect to instead of `server`:`server_port`, such as a local reverse proxy or another sing-box listening with [listen_unix](/configuration/shared/listen/#listen_unix).

When set, `server` and `server_port` are never dialed or resolved and become optional. If they are set, they are still used as the default TLS `server_name` and as the default `Host` of the V2Ray transport, if any. Otherwise set `tls.server_name`.

Only TCP is carried over the socket. UDP keeps working where the protocol carries it inside the TCP connection, for example with `udp_over_tcp`.

Cannot be used with `detour`, `tcp_fast_open`, `tcp_multi_path`, `bind_interface`, `routing_mark` or `network_strategy`.

#### password

==Required==

The AnyTLS password.

#### idle_session_check_interval

Interval of the pool maintenance that applies `idle_session_timeout`, `max_connection_lifetime`, `ensure_idle_session`, `close_after_idle` and `close_after_lifetime` to idle sessions. Default: 30s. A value of 5s or less is replaced by the default.

#### idle_session_timeout

In the check, close sessions that have been idle for longer than this, except those kept by `min_idle_session`. Default: 30s. A value of 5s or less is replaced by the default.

#### min_idle_session

In the check, keep at least `n` idle sessions open, counting those not yet past `idle_session_timeout`. The expired sessions kept are the lowest-latency ones, see [Session selection](#session-selection). Default: `0`.

#### ensure_idle_session

Target number of idle sessions to maintain in the pool. Each check dials the missing ones, at most `ensure_idle_session_create_rate` at a time.

#### heartbeat

Interval for sending heartbeat packets to keep sessions alive.

Each heartbeat round trip also refreshes the session's latency, see [Session selection](#session-selection).

#### min_idle_session_for_age

Minimum number of idle sessions that `max_connection_lifetime` leaves open. When it has to choose, it keeps the lowest-latency ones.

#### max_connection_lifetime

Maximum age of a session. In each check, idle sessions past it are closed, the highest-latency ones first, while at least `min_idle_session_for_age` idle sessions stay open. A session carrying a connection is not affected and can still be reused after it is past this age; use [`close_after_lifetime`](#close_after_lifetime) to stop reusing old sessions.

#### connection_lifetime_jitter

Random jitter applied to `max_connection_lifetime`. Each session's lifetime is drawn uniformly between `max_connection_lifetime` minus and plus this value, and is at least one second, so sessions created together do not expire together.

#### ensure_idle_session_create_rate

Maximum rate at which new idle sessions are created per interval.

#### close_after_idle

Close a session that has been idle for longer than this. Disabled when empty.

Unlike `idle_session_timeout`, it ignores `min_idle_session` and `ensure_idle_session`, so a session that new connections keep passing over, such as a slow one, is always replaced; `ensure_idle_session` dials a fresh session in its place. Sessions are checked every `idle_session_check_interval`.

Without traffic, the sessions kept by `ensure_idle_session` are replaced once per `close_after_idle`.

#### close_after_lifetime

Stop reusing a session older than this, and close it. Disabled when empty.

Each session's limit is drawn between 90% and 100% of this value, so sessions created together do not all retire at once. From then on the session is never given a new connection. It closes at once when idle, and otherwise as soon as the connection it carries ends, so no connection is interrupted. A connection that stays open keeps its session alive until it ends.

Unlike `max_connection_lifetime`, it ignores `min_idle_session_for_age`.

#### client_metadata

!!! question "Since sing-box 1.13.16"

Check [AnyTLS client metadata](/manual/misc/anytls-client-metadata/).

#### forward_source

!!! question "Since sing-box 1.14.4.8"

Send each connection's source address to the server, for an outbound that relays other people's connections, such as a relay node.
It is only sent to a server that offers to take it with [accept_forwarded_source](/configuration/inbound/anytls/#accept_forwarded_source); other servers work as before.

The address sent is the forwarded source a rule trusted, when the connection came through another relay, and the connection's own source otherwise. Only IP addresses are sent.

The first connection on a new session waits for the server's session settings, usually one round trip, before sending its destination, for at most 3 seconds; past that it goes on without its source.

#### faketcp

!!! question "Since sing-box 1.14.4.9"

!!! warning ""

    Linux only, and sing-box needs `CAP_NET_ADMIN` and `CAP_BPF` (root).

Carry UDP over FakeTCP connections to a server whose inbound offers [faketcp](/configuration/inbound/anytls/#faketcp), which describes how they work.

The outbound keeps a pool of FakeTCP connections. Each UDP flow uses one of them, and moves to another when it fails, without changing the flow's source on the server.
A connection is pinged every `heartbeat`, which also keeps middleboxes' state for it, and is replaced when the server stops answering, after an RST the server does not confirm, or when the default interface or its addresses change.
UDP datagrams too large for the path are dropped, as on a path with a smaller MTU.

Without a FakeTCP connection, for example when the server does not offer it, UDP is carried over AnyTLS streams as before.

Not compatible with `detour` or kernel TLS (`kernel_tx`, `kernel_rx`).

An [unreferenced](#unreferenced-outbounds) outbound keeps FakeTCP connections only while UDP flows use them, and opens one when a flow needs it.

##### faketcp.enabled

Carry UDP over FakeTCP.

##### faketcp.interface

The interfaces to attach the programs to when the outbound starts.

By default, the programs are attached to the interface that holds a connection's local address.

##### faketcp.xdp_mode

As the inbound's [xdp_mode](/configuration/inbound/anytls/#faketcpxdp_mode).

##### faketcp.sessions

The number of FakeTCP connections to keep.

`2` is used by default.

##### faketcp.heartbeat

The interval between pings on each connection. A connection that answers nothing for three intervals and two seconds is replaced.

The server's middleboxes must keep idle TCP state for longer than this. The server accepts between `1s` and `2m`.

`10s` is used by default.

##### faketcp.max_lifetime

Replace a connection this old, opening its replacement first. Flows move to the replacement.

Not replaced by default, except after about 2<sup>28</sup> datagrams in either direction, well before its keys would wear out.

##### faketcp.lifetime_jitter

Shorten each connection's `max_lifetime` by up to this much at random. Must be less than `max_lifetime`.

##### faketcp.no_fallback

Fail UDP when there is no FakeTCP connection, instead of carrying it over AnyTLS streams.

#### tls

==Required==

TLS configuration, see [TLS](/configuration/shared/tls/#outbound).

### Runtime changes

Every session option above, from `idle_session_check_interval` to `client_metadata`, can be changed while sing-box runs, through the Clash API's [runtime options](/configuration/experimental/clash-api/#runtime-options), which also says when each change takes effect.

### Unreferenced outbounds

Like other outbounds that keep idle connections, an AnyTLS outbound that nothing references drops its idle session pool: its idle sessions close, a session closes once its last connection ends instead of returning to the pool, and `ensure_idle_session` dials nothing.
Connections carrying traffic are never interrupted, and new connections still work, each on a new session.
A URL test still times a warmed session: the session its warm-up request used is kept for the next stream, normally the timed request that follows, and closed after it.
The pool is kept again, and refilled, as soon as something references the outbound.

An outbound is referenced when a route rule, the final outbound, a DNS server, an endpoint, an inbound or a service names it, directly or through groups.
A `selector` or `urltest` references only its selected member, unless `latency_mode` is `session`; a [`loadbalance`](/configuration/outbound/loadbalance/#enable_time) references the members its `enable_time` enables.
Each change is logged at info level as `anytls.idle.suspended` or `anytls.idle.resumed`.

### Session selection

The client measures the end-to-end latency of every session itself, so no server support is needed. A session sends its settings as soon as it is opened and is timed by the server's reply, and every [heartbeat](#heartbeat) adds another sample to a smoothed average.

* A new connection uses the idle session with the lowest latency. Sessions not yet measured come after measured ones, newest first.
* Sessions closed by `max_connection_lifetime` are the highest-latency ones first, with unmeasured ones before them; `min_idle_session_for_age` keeps the lowest-latency ones.
* `min_idle_session` likewise keeps the lowest-latency idle sessions open.

Pre-created sessions from `ensure_idle_session` are measured right after they connect, before they carry any traffic. Without `heartbeat`, a session's latency is only measured once.

At `debug` level every new connection logs an `anytls.session.selected` event describing its session. Durations are in milliseconds and times in UTC.

| Field | Meaning |
|---|---|
| `session` | Session number, from 1 |
| `source` | `pool` for an idle session reused, `new` for one dialed for this connection |
| `streams` | Connections opened on the session, this one included |
| `created_at`, `age` | When the session was created, and its age |
| `idle_for` | How long a reused session was idle |
| `latency`, `latency_last`, `latency_samples` | Smoothed and latest latency, and the number of samples; the first two are omitted until measured |
| `max_lifetime`, `expires_at`, `lifetime_left` | The session's lifetime with jitter, when it expires, and the time left, negative once expired; omitted without `max_connection_lifetime` |
| `retire_at`, `retire_left` | When the session stops being reused under `close_after_lifetime`, and the time left; omitted without it |
| `idle_sessions`, `total_sessions` | Idle and total sessions after the pick |

### DNS

!!! question "Since sing-box 1.14.2.11"

The outbound can also carry DNS queries to its server inside its sessions, without opening a stream.
Use it from an [AnyTLS DNS server](/configuration/dns/server/anytls/); the server must enable [`dns`](/configuration/inbound/anytls/#dns) on its inbound.

### Dial Fields

See [Dial Fields](/configuration/shared/dial/) for details.
