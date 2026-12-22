`loadbalance` outbound is a group that health-checks member outbounds, prefers healthy primaries over backups, and selects a member per connection with consistent hashing or random.

### Structure

```json
{
  "type": "loadbalance",
  "tag": "my-lb",

  "primary_outbounds": [
    "proxy-a",
    "proxy-b"
  ],
  "backup_outbounds": [
    "proxy-c"
  ],
  "url": "https://www.gstatic.com/generate_204",
  "interval": "3m",
  "timeout": "15s",
  "idle_timeout": "30m",
  "tolerance": 10,
  "sorter": {
    "latency": 1
  },
  "top_n": {
    "primary": 0
  },
  "strategy": "consistent_hash",
  "hash": {
    "key_parts": ["src_ip", "matched_ruleset_or_etld"],
    "virtual_nodes": 100,
    "on_empty_key": "random",
    "key_salt": ""
  },
  "empty_pool_action": "error",
  "interrupt_exist_connections": false,
  "prefer_domain": false,
  "override_ip": "",
  "latency_mode": "url_test",
  "latency_offset": {},
  "periodic_probe": "all",
  "enable_time": {},
  "enable_time_zone": ""
}
```

!!! quote ""

    The group is visible in the [Clash API](/configuration/experimental/clash-api/) (`now` / `all`). `now` is the best-ranked candidate, or the first primary before the first health result. Members cannot be selected through the API.

    Every field except `primary_outbounds`, `backup_outbounds` and the deprecated `weighted_delay` can be changed while sing-box runs, through the Clash API's [runtime options](/configuration/experimental/clash-api/#runtime-options).

### Fields

#### primary_outbounds

==Required==

List of primary outbound tags. At least one tag is required. Healthy primary outbounds are always preferred over backup outbounds.

The group's own tag cannot appear here. Tags cannot overlap with `backup_outbounds`. Nested groups (`selector`, `urltest`, `loadbalance`) are allowed.

#### backup_outbounds

==Optional==

List of backup outbound tags. Backup outbounds are only used when no primary candidate is healthy. All healthy backups enter the pool; `top_n` does not apply.

The group's own tag cannot appear here. Tags cannot overlap with `primary_outbounds`.

#### url

==Optional==

URL for health check testing. `https://www.gstatic.com/generate_204` will be used if empty.

#### interval

==Optional==

Health check interval. `3m` will be used if empty.

Must be less than or equal to `idle_timeout`.

#### timeout

==Optional==

Unhealthy latency threshold. A candidate is unhealthy when it has no stored latency, a zero latency, or a latency greater than or equal to this value. `15s` will be used if empty.

The HTTP probe itself always uses a 15s deadline, independent of this field.

#### idle_timeout

==Optional==

Idle timeout for periodic health checking. Health checks stop when no traffic is detected for this duration, and resume on the next connection. `30m` will be used if empty.

#### top_n

==Optional==

Top N candidate selection options. Only `primary` is used.

#### top_n.primary

==Optional==

Select top N healthy primary outbounds by score (see [sorter](#sorter)). `0` means all healthy primary outbounds are used. Default: `0`.

#### top_n.backup

Not supported. Must be omitted or `0`.

#### tolerance

==Optional==

Score tolerance when choosing the top-N candidate set, in milliseconds.

On the first snapshot, the N best-scoring healthy primaries are taken as-is.
Afterwards, a better outbound replaces an incumbent only if it is better by more than this value. An equal delta keeps the incumbent.
`10` will be used if empty.

Scores are millisecond equivalent (see [sorter](#sorter)), so this value keeps its meaning whatever the sorter ranks on.

#### sorter

==Optional==

Ranking weights, as a map of metric keyword to weight.
Ranking (`top_n`, sort order, `now`, `tolerance`) uses the resulting score, lowest first.
Health checking and the timeout still use the raw measured delay.
Connection fail-over uses the raw delay plus [`latency_offset`](#latency_offset).

`{"latency": 1}` will be used if omitted, which ranks on the last measured delay alone. An empty object is a configuration error.

A member's score is the weighted sum of its metrics:

```
score = Σ weight × metric
```

Every weight is positive, and says **how many milliseconds one unit of that metric is worth**. Metrics where a higher value is better are subtracted rather than added, so a lower score is always better and scores stay comparable with the raw delay they replace.

```json
{
  "sorter": {
    "latency_avg_1m": 1,
    "client_rtt": 0.5,
    "server_loss_rate_1m": 20,
    "server_delivery_rate": 0.1
  }
}
```

Read as: rank mostly on the one minute average delay, count half a millisecond for each millisecond of transport RTT, treat one percent of downstream loss as 20 ms, and credit 0.1 ms for each Mbps of measured throughput.

Supported keywords:

| Keyword                | Unit | Window     | Better |
|------------------------|------|------------|--------|
| `latency`              | ms   | latest     | lower  |
| `latency_avg_1m`       | ms   | 1m mean    | lower  |
| `latency_avg_5m`       | ms   | 5m mean    | lower  |
| `client_rtt`           | ms   | 1m mean    | lower  |
| `client_rttvar`        | ms   | 1m mean    | lower  |
| `client_loss_rate_30s` | %    | 30s totals | lower  |
| `client_loss_rate_1m`  | %    | 1m totals  | lower  |
| `client_loss_rate_5m`  | %    | 5m totals  | lower  |
| `client_delivery_rate` | Mbps | 1m peak    | higher |
| `server_rtt`           | ms   | 1m mean    | lower  |
| `server_rttvar`        | ms   | 1m mean    | lower  |
| `server_loss_rate_30s` | %    | 30s totals | lower  |
| `server_loss_rate_1m`  | %    | 1m totals  | lower  |
| `server_loss_rate_5m`  | %    | 5m totals  | lower  |
| `server_delivery_rate` | Mbps | 1m peak    | higher |

Windows are accumulated in ten second buckets, so a window covers between one bucket less than its name and its name. A loss rate is lost packets over sent packets across the window, an RTT keyword is the mean of the samples in it, and a delivery rate is its highest bucket, because a proxy connection is usually limited by what the application asks for rather than by the path.

An unknown keyword or a negative weight is a configuration error, as is a set of weights that are all zero. A single keyword weighted zero is simply dropped.

!!! note "Which members report transport statistics"

    Only [`hysteria2`](/configuration/outbound/hysteria2/) and [`anytls`](/configuration/outbound/anytls/) members report `client_*` and `server_*`. Other members are scored on the pool average for them, and a nested group is measured through the member it currently selects.

    | Keyword          | `hysteria2`                                   | `anytls`                                       |
    |------------------|-----------------------------------------------|------------------------------------------------|
    | `*_rtt`          | QUIC smoothed RTT                             | `TCP_INFO` RTT                                 |
    | `*_rttvar`       | QUIC RTT mean deviation                       | `TCP_INFO` RTT variance                        |
    | `*_loss_rate_*`  | packets declared lost over packets sent        | retransmitted segments over data segments sent |
    | `*_delivery_rate`| measured throughput                           | kernel delivery rate estimate                  |

    `client_*` is read locally: always for `hysteria2`, and on Linux for `anytls`. `server_*` is reported by the server over the protocol and needs a sing-box server that supports it; for `anytls` the server must also run on Linux. The request is negotiated when a connection is set up, so it covers connections opened after the group starts. A server that does not support it ignores the request, and the member is then scored on the pool average for `server_*`.

    Limits worth knowing:

    - An `anytls` member with a `detour` does not report `client_*`, since the socket under it belongs to another transport.
    - A connection that sent fewer than 32 packets since the last sample — for example only keepalives, heartbeats or the statistics exchange — contributes nothing to that sample unless it lost at least half of what it sent, and at least two packets. A member carrying little traffic is therefore scored on the pool average rather than on that noise once its earlier samples age out of the window, while an `anytls` member whose retransmissions start failing shows its losses for a while, until its backed-off retransmissions become too sparse and it too returns to the pool average. A `hysteria2` path that stops delivering anything shows no loss here, since QUIC finds such losses by its probe timer and does not report them; health checks catch that case instead.
    - For `hysteria2`, if one request for the server's statistics fails, the server direction stops reporting for the rest of that connection and resumes on the next one.

    When no member of the group reports at all, `loadbalance.sorter.unsupported` is logged at startup.

!!! note "Latency keywords"

    `latency` is the last health check result. `latency_avg_1m` and `latency_avg_5m` average the results measured within that window, and fall back to the last result when the window holds no sample.

    An average is only meaningful when the window holds several probes, so lower `interval` to around `15s`–`30s` before ranking on one. A `loadbalance.sorter.coarse_interval` warning is logged at startup when `interval` is more than half the narrowest window configured, which the default `interval` of three minutes is for both of them.

!!! note "Transport keywords"

    `client_*` is measured locally and describes the client to server direction. `server_*` is measured by the proxy server and reported back over the protocol, and describes the server to client direction — downstream loss is not visible to the client on its own.

    Both cover only the hop between this machine and the proxy server. A member that cannot report a metric is scored on the average of the members that can, so it is neither favoured nor penalised for it, and a keyword no member can report has no effect on the order.

    Members that are not in the current candidate set carry no user traffic, so their transport metrics are often missing. A member that is itself a group is measured through the outbound it currently selects; for a nested `loadbalance` that is its best-ranked member, which stands in for its whole pool.

    Members with equal scores are ordered by raw delay plus [`latency_offset`](#latency_offset), then by tag. This matters whenever a sorter cannot tell members apart — for example when no member reports its keywords, or when several members report none of them and all take the same pool average — so latency still decides rather than tag names. The `loadbalance.sorter.unsupported` warning is logged once at startup, and only when no member implements the reporting interface at all.

!!! note "Reading the scores"

    At `debug` level the group logs each member's score and the contribution of each keyword after every health check round, which is how a weight is tuned.

#### weighted_delay

==Deprecated==

Use [sorter](#sorter) instead. It is translated to an equivalent sorter, and configuring both is an error.

When this object is present, ranking latency blends the window average with the last sample. The blend is preserved by the translation, the window is not: `weighted_delay` counted samples, while the sorter's `latency_avg_5m` covers a fixed five minutes. Because the translation always produces `latency_avg_5m`, the default `interval` of three minutes raises the `loadbalance.sorter.coarse_interval` warning described under [sorter](#sorter).

```json
{"weighted_delay": {"window_weight": 7, "last_weight": 3}}
```

is equivalent to

```json
{"sorter": {"latency_avg_5m": 0.7, "latency": 0.3}}
```

#### weighted_delay.window

==Deprecated==

Number of samples in the window. `5` will be used if empty. Must be between `1` and `64`. Ignored by the translation, which always uses a five minute window.

#### weighted_delay.window_weight

==Deprecated==

Weight of the sum of samples in the window. `1` will be used if empty.

#### weighted_delay.last_weight

==Deprecated==

Weight of the newest sample. That sample is also included in the window sum. `1` will be used if empty.

#### strategy

==Optional==

Selection strategy. Supported values: `consistent_hash`, `random`. Default: `consistent_hash`.

`hash` is ignored when `strategy` is `random`.

When `strategy` is `consistent_hash` (the default) but `hash.key_parts` is empty, the hash key is empty and selection follows `hash.on_empty_key` (default `random`). Set `hash.key_parts` to get session affinity.

#### hash

==Optional==

Consistent hash options. Ignored when `strategy` is `random`.

#### hash.key_parts

==Optional==

Parts used to construct the hash key, joined with `|`. Empty parts are skipped.

Supported values:

* `src_ip`: client source IP
* `matched_ruleset_or_etld`: the first matched [rule set](/configuration/rule-set/) tag, or the eTLD+1 of the sniffed domain / destination FQDN if no rule set matched

No default. An empty list (including when `hash` is omitted) produces an empty key.

#### hash.virtual_nodes

==Optional==

Number of virtual nodes per candidate in the hash ring. Higher values improve distribution uniformity. Default: `100`.

#### hash.on_empty_key

==Optional==

Behavior when the hash key is empty. `random` selects a random candidate; `error` returns a dial error. Default: `random`.

#### hash.key_salt

==Optional==

Salt prepended to the hash key and to virtual-node names. Default: `""`.

#### empty_pool_action

==Optional==

Action when no healthy candidate exists. Supported values: `error`, `random`. `error` picks no first choice and the connection goes straight to [connection fail-over](#connection-fail-over), walking every configured primary and then every configured backup; the dial fails only when all of them fail, or immediately when no outbound is configured. `random` picks a random first choice from all configured primary and backup outbounds without health filtering, then fails over through the rest. Default: `error`.

#### latency_mode

==Optional==

Where member latency comes from. Default: `url_test`.

With `session`, members that measure their connections, currently [`anytls`](/configuration/outbound/anytls/#session-selection), are ranked on the latency of the connection a new dial would use, the lowest-latency idle session, instead of their last health check. The ranking is redone for every connection, so the pool follows those latencies between health checks. Other members, and members with no measured idle session, are ranked on their health check result.

The ranking decides which primaries enter the pool only when [`top_n.primary`](#top_nprimary) limits it, still within [`tolerance`](#tolerance) of the pool published by the last health check. It also orders [connection fail-over](#connection-fail-over). With `top_n.primary` at `0` every healthy primary is in the pool and `strategy` picks among them as before. A pool that changes per connection can move a hash key to another member. The `latency` sorter keyword reads the session latency, while `latency_avg_*` still average health check results.

A session latency covers only the hop to the proxy server, while a health check covers the whole path to `url`, so a group that mixes both compares different measures. Set [`heartbeat`](/configuration/outbound/anytls/#heartbeat) on `anytls` members to keep their latency current.

#### latency_offset

==Optional==

A manual latency adjustment per member, as a map of member tag to milliseconds.
A positive value makes the member less preferred, as if its latency were that much higher; a negative value makes it more preferred.

```json
{
  "primary_outbounds": ["hk-1", "jp-1", "sub-lb"],
  "latency_offset": {
    "hk-1": 30,
    "jp-1": -20,
    "sub-lb": 15
  }
}
```

The offset is added to the member's [sorter](#sorter) score, so it shifts `top_n`, the sort order, `now` and the [`tolerance`](#tolerance) comparison by the same number of milliseconds whatever the sorter ranks on.
It also orders [connection fail-over](#connection-fail-over).
It applies in both [`latency_mode`](#latency_mode)s.

It changes only how members are ranked.
Health checking and `timeout` read the measured delay, so a negative offset never keeps an unhealthy member in the pool; stored results, the delays shown in the Clash API, and the delay a parent group sees for this group are all unshifted.
A shifted value below zero is fine and does not wrap.

With [`top_n.primary`](#top_nprimary) at `0` every healthy primary is in the pool and `strategy` picks among them without looking at latency, so the offset then only affects fail-over order.
Use `top_n.primary` to make it decide which members carry traffic.

Keys must be tags from `primary_outbounds` or `backup_outbounds`; any other key is a configuration error.
Members without a key have no offset.
To adjust a nested group as a whole, give it an offset in the parent group under its own tag; offsets configured inside the nested group only shift the ranking inside it.

When an offset is configured, the `loadbalance.score` debug event is logged even with the default sorter, and lists the offset as `latency_offset`.

#### periodic_probe

==Optional==

Which members the group's own health checks probe every `interval`:

| Value | Behavior |
|-------|----------|
| `all` (default) | Every member, including the check right after startup. |
| `pool` | Only the members of the current candidate pool. The others keep their last delay until a full check measures them again. |
| `off` | None. Nothing is probed at startup either, so the pool stays the startup seed until a check is requested. |

A health check requested through the Clash API (`GET /group/{tag}/delay`) always probes every member, whatever this is set to. A delay is never discarded for its age: it stays until a probe replaces it, or a failed probe or dial removes it.

With `pool`, members outside the pool, backups included, are measured only by a check requested through the Clash API, or once the pool is empty, when the next check probes every member.

#### enable_time

==Optional==

The daily time windows in which a member takes new connections, as a map of member tag to a list of `HH:MM-HH:MM` ranges.

```json
{
  "primary_outbounds": ["hk-1", "jp-1"],
  "enable_time": {
    "hk-1": ["08:00-12:00", "22:00-02:00"]
  },
  "enable_time_zone": "Asia/Shanghai"
}
```

A range includes its start and excludes its end.
An end before the start wraps past midnight, so `22:00-02:00` runs from 22:00 to 02:00 the next morning, and `24:00` is accepted as an end.
A range whose start and end are the same is rejected; to enable a member all day, leave it out.
Keys must be tags from `primary_outbounds` or `backup_outbounds`; members without a key are always enabled.

Outside its windows a member:

* takes no new connection: it leaves the candidate pool, connection [fail-over](#connection-fail-over) skips it, even mid-way through a connection's attempts, and so does `empty_pool_action` `random`.
  The group's selection for TUN flows and in the Clash API (`now`) skips it too, and with every member disabled there is none.
  When every primary is outside its windows the healthy backups take over, as when no primary is healthy;
* serves its existing connections to the end;
* is not probed by the periodic health checks, so that probes open no connection.
  A check requested through the Clash API still probes it.
  A member that is itself a `urltest` or `loadbalance` runs its own health checks, which stop once nothing used it for its `idle_timeout`;
* keeps no idle connection, unless something else still uses it.
  The group stops referencing it, and outbounds nothing references drop their idle connections, as upstream sing-box does for unreferenced outbounds: an [`anytls`](/configuration/outbound/anytls/#unreferenced-outbounds) member closes its idle sessions, closes each session once its last connection ends, and dials nothing for `ensure_idle_session`; multiplexed and QUIC based members close their idle connections the same way.
  This reaches through nested groups, and a member that a route, a `selector`, another group or anything else still references keeps its idle connections.
  `noisy-shuttle`, `firefox-vpn`, `cloudflare-warp`, `naive`, `tor` and the standard gRPC transport (`with_grpc`) have no idle connection management and keep their sessions or tunnels open regardless.

A pool change made by `enable_time`, in this group or in a nested `loadbalance`, interrupts no connection, whatever [`interrupt_exist_connections`](#interrupt_exist_connections) says.
Neither do the pool changes that follow from the health check described below, until it has finished.
A later pool change for another reason, such as a member failing a health check, interrupts connections as `interrupt_exist_connections` says, those still served by a disabled member included; leave it `false`, the default, so that they run to the end.
Internal connections, such as DNS queries routed through the group, are interrupted by such a change either way, as before.
A `urltest` or `selector` above this group follows its own rules: a `urltest` with `interrupt_exist_connections` that switches away from this group because its windows left it empty interrupts as for any other switch.

When a member's state changes, the group health checks at once the members whose window opened, whose stored delay may be old, and the enabled members missing from the pool, such as backups taking over from disabled primaries.
This also happens with `periodic_probe` `pool`, and while nothing has used the group for its `idle_timeout`, but not with `off`.
A member enabled again first joins the pool on its last health result, if it has one, and its idle connections are kept again.
At startup the pool holds only enabled members, and the startup health check measures them; a member disabled at startup is logged, but is not a change and starts no check.
Without `enable_time` the group runs no schedule of its own; a group with nested groups checks theirs once a minute, so a parent stops picking a nested `loadbalance` emptied by its windows within a minute, falling over to another member meanwhile.
An anytls member with `ensure_idle_session` that is disabled at startup can dial idle sessions while sing-box is still starting, until the outbounds are first found unreferenced.

Windows are applied at their boundaries to the second, and the wall clock is checked at least once a minute, so a clock change is caught within a minute.
Every change of a member's state is logged at info level as `loadbalance.enable_time.disabled` or `loadbalance.enable_time.enabled`.

#### enable_time_zone

==Optional==

The time zone `enable_time` is read in: an IANA name such as `Asia/Shanghai` or `UTC`, or a fixed offset such as `+08:00`.
Empty or `Local` uses the local time zone of the machine sing-box runs on, and the Clash API reports it as `Local`.

An IANA name needs the system's time zone database, which Windows and minimal containers may lack; a fixed offset needs none, but does not follow daylight saving time.

#### interrupt_exist_connections

==Optional==

Interrupt existing connections when the healthy candidate **set** changes (membership), not when a later connection hashes to a different member of the same set.
A change made by [`enable_time`](#enable_time), or by the health check that follows it, never interrupts.

Only inbound connections are affected by this setting, internal connections will always be interrupted.

#### prefer_domain

==Optional==

See [Dial Fields](/configuration/shared/dial/#prefer_domain).

Applied at this group before the connection is delegated to the selected member.

#### override_ip

==Optional==

See [Dial Fields](/configuration/shared/dial/#override_ip).

`prefer_domain` and `override_ip` are mutually exclusive.

### Startup Behavior

The outbound starts immediately and seeds the candidate pool with all primary outbounds that [`enable_time`](#enable_time) enables, or the enabled backups when it enables no primary. A background health check then replaces that seed with the healthy top-N set. Nested `loadbalance` / `urltest` members that have not produced a delay yet keep the seed. `empty_pool_action` applies only after health results exist and no candidate remains healthy. Leaf members that fail HTTP still empty the pool, but with the default `error` action a connection still [fails over](#connection-fail-over) through every configured member before it fails.

### Health Check

Members are probed in the background. Unlike [`urltest`](/configuration/outbound/urltest/), loadbalance measures HTTP RTT after dial, proxy handshake, and destination TLS have finished.

A member is healthy only when a stored latency exists, is non-zero, and is strictly below `timeout`. Health never depends on the [sorter](#sorter): a member is filtered on its raw delay, then the survivors are scored and ranked. Failed probes and failed dials delete that member's stored latency, and any member filtered out as unhealthy — including one whose delay merely reached `timeout` — has its latency history reset, so it is not ranked on averages from before it degraded. A failed dial also moves the current connection to the next member (see [Connection Fail-over](#connection-fail-over)). The candidate pool is rebuilt after each health-check round, not after a failed dial, so transport metrics reach the ranking on the next round.

Nested `loadbalance` and `urltest` members are never HTTP-probed by the parent. The parent reuses the child's current delay (the lowest raw delay in its snapshot, or last urltest history). For transport keywords a nested group is instead measured through its current selection, so for a nested `loadbalance` the two can describe different members. A nested `selector` is treated as a leaf: reuse a fresh history of the selected outbound, otherwise HTTP-probe that outbound.

### Connection Fail-over

When the chosen member fails before any payload is forwarded, the same connection tries the next member instead of failing. Failures that trigger this include TCP connect errors, TLS or proxy handshake errors, authentication failures, rejections, and timeouts returned by the member's dial (or UDP listen).

Attempt order is fixed when the connection starts:

1. The first choice from `strategy` and the current candidate pool, exactly as without fail-over.
2. Every other configured `primary_outbounds` member.
3. Every other configured `backup_outbounds` member, only after all primaries have failed.

Within steps 2 and 3, members are ordered by their last measured raw latency plus their [`latency_offset`](#latency_offset), lowest first, with ties broken by tag.
With [`latency_mode`](#latency_mode) `session`, a member that measures its connections is ordered on its live session latency instead.
Members without a measurement come last, ordered by their offset, then by tag.
`sorter`, `top_n`, `tolerance`, and health filtering do not apply here: a dial that is already failing falls back on the simplest signal available, and unhealthy members are still tried as long as they are configured.
A backup is never tried before an untried primary, even when it is faster.

Each member is tried at most once per connection. Members that do not support the connection's network are skipped. A nested `loadbalance`, `urltest`, or `selector` counts as one member and handles its own members. When every member fails, the error of the last attempt is returned.

Fail-over stops as soon as a member succeeds. Errors after the tunnel is established, such as resets, empty responses, or destination HTTP errors, never trigger fail-over. Cancelling the connection stops the walk.

A failed connection does not rebuild the candidate pool, change consistent-hash affinity, or interrupt other connections. The next connection still picks its first choice from the current pool; failed members leave the pool only through their deleted latency and the next health-check round.

There is no overall fail-over timeout. In the worst case a connection waits for the connect timeout of every member in turn, bounded by the caller's own deadline.

Each failed attempt logs a `urltest.error` event with the member tag. A connection that succeeds on a member other than the first choice logs an info `loadbalance.failover` event with `selected` (empty when the pool was empty), `used`, and `tried`. A connection that fails after more than one attempt logs an error `loadbalance.failover.exhausted` event with `selected`, `tried`, and the last error.

!!! warning "Behaviour change in 1.14.0.15"

    With `empty_pool_action: error`, an empty candidate pool no longer fails the dial immediately. Deployments that relied on fast failure when every member is unhealthy now wait for real dial attempts.

### Primary/Backup Semantics

Healthy primary outbounds are always preferred over backup outbounds. Backup outbounds are only used when no primary candidate is healthy.

When `top_n.primary` is `0` or at least as large as the healthy primary set, every healthy primary is used. Otherwise the pool is the N best-scoring healthy primaries (see [sorter](#sorter)), with `tolerance` hysteresis after the first snapshot.

Backup outbounds skip top-N: if no primary is healthy, every healthy backup is used.

### Consistent Hash

With the `consistent_hash` strategy, the same hash key consistently selects the same candidate as long as the candidate set does not change. When a candidate is removed, only keys that mapped to that candidate are remapped.

Without `hash.key_parts`, this degenerates to `hash.on_empty_key` (default random).

### Random Strategy

With the `random` strategy, each connection request selects a candidate randomly from the current healthy candidate pool. No hash key computation is performed, and no session affinity is provided. Every selection is independent.
