!!! quote "Changes in sing-box 1.10.0"

    :material-plus: [access_control_allow_origin](#access_control_allow_origin)  
    :material-plus: [access_control_allow_private_network](#access_control_allow_private_network)

!!! quote "Changes in sing-box 1.8.0"

    :material-delete-alert: [store_mode](#store_mode)  
    :material-delete-alert: [store_selected](#store_selected)  
    :material-delete-alert: [store_fakeip](#store_fakeip)  
    :material-delete-alert: [cache_file](#cache_file)  
    :material-delete-alert: [cache_id](#cache_id)

### Structure

=== "Structure"

    ```json
    {
      "external_controller": "127.0.0.1:9090",
      "external_ui": "",
      "external_ui_download_url": "",
      "external_ui_download_detour": "",
      "secret": "",
      "default_mode": "",
      "access_control_allow_origin": [],
      "access_control_allow_private_network": false,
      
      // Deprecated
      
      "store_mode": false,
      "store_selected": false,
      "store_fakeip": false,
      "cache_file": "",
      "cache_id": ""
    }
    ```

=== "Example (online)"

    !!! question "Since sing-box 1.10.0"

    ```json
    {
      "external_controller": "127.0.0.1:9090",
      "access_control_allow_origin": [
        "http://127.0.0.1",
        "http://yacd.haishan.me"
      ],
      "access_control_allow_private_network": true
    }
    ```

=== "Example (download)"

    !!! question "Since sing-box 1.10.0"

    ```json
    {
      "external_controller": "0.0.0.0:9090",
      "external_ui": "dashboard"
      // "external_ui_download_detour": "direct"
    }
    ```

!!! note ""

    You can ignore the JSON Array [] tag when the content is only one item

### Fields

#### external_controller

RESTful web API listening address. Clash API will be disabled if empty.

#### external_ui

A relative path to the configuration directory or an absolute path to a
directory in which you put some static web resource. sing-box will then
serve it at `http://{{external-controller}}/ui`.

#### external_ui_download_url

ZIP download URL for the external UI, will be used if the specified `external_ui` directory is empty.

`https://github.com/MetaCubeX/Yacd-meta/archive/gh-pages.zip` will be used if empty.

#### external_ui_download_detour

The tag of the outbound to download the external UI.

Default outbound will be used if empty.

#### secret

Secret for the RESTful API (optional)
Authenticate by spedifying HTTP header `Authorization: Bearer ${secret}`
ALWAYS set a secret if RESTful API is listening on 0.0.0.0

#### default_mode

Default mode in clash, `Rule` will be used if empty.

This setting has no direct effect, but can be used in routing and DNS rules via the `clash_mode` rule item.

#### access_control_allow_origin

!!! question "Since sing-box 1.10.0"

CORS allowed origins, `*` will be used if empty.

To access the Clash API on a private network from a public website, you must explicitly specify it in `access_control_allow_origin` instead of using `*`.

#### access_control_allow_private_network

!!! question "Since sing-box 1.10.0"

Allow access from private network.

To access the Clash API on a private network from a public website, `access_control_allow_private_network` must be enabled.

#### store_mode

!!! failure "Deprecated in sing-box 1.8.0"

    `store_mode` is deprecated in Clash API and enabled by default if `cache_file.enabled`.

Store Clash mode in cache file.

#### store_selected

!!! failure "Deprecated in sing-box 1.8.0"

    `store_selected` is deprecated in Clash API and enabled by default if `cache_file.enabled`.

!!! note ""

    The tag must be set for target outbounds.

Store selected outbound for the `Selector` outbound in cache file.

#### store_fakeip

!!! failure "Deprecated in sing-box 1.8.0"

    `store_selected` is deprecated in Clash API and migrated to `cache_file.store_fakeip`.

Store fakeip in cache file.

#### cache_file

!!! failure "Deprecated in sing-box 1.8.0"

    `cache_file` is deprecated in Clash API and migrated to `cache_file.enabled` and `cache_file.path`.

Cache file path, `cache.db` will be used if empty.

#### cache_id

!!! failure "Deprecated in sing-box 1.8.0"

    `cache_id` is deprecated in Clash API and migrated to `cache_file.cache_id`.

Identifier in cache file.

If not empty, configuration specified data will use a separate store keyed by it.

### Runtime options

These endpoints read and change the options of a running `loadbalance` or `anytls` outbound.
Changes apply to the running sing-box only and are not written back to the configuration, so a restart or reload returns to the configured values.
Other outbound types answer `400`.

| Request | Body | Response |
|---------|------|----------|
| `GET /runtime/outbounds` | | `{"outbounds": [{"type", "name", "options"}, ...]}`, sorted by name |
| `GET /runtime/outbounds/{name}` | | `{"type", "name", "options"}` |
| `PATCH /runtime/outbounds/{name}` | an object of the options to change | `{"type", "name", "options"}` after the change |
| `PATCH /runtime/outbounds` | `{"<name>": {<options>}, ...}` | `{"outbounds": {"<name>": {"type", "name", "options"}, ...}}` |

`options` holds the effective value of every option that can change, with defaults filled in, under the names the configuration uses.
Durations are strings such as `"30s"`.

A `PATCH` is partial: only the fields sent change, and each replaces the whole value, so an object such as `sorter` or `latency_offset` is replaced, not merged.
`null` resets a field to its default.
The result is validated as the configuration is.
An unknown field, a field that cannot change at runtime, or an invalid value fails the request with `400` and `{"message": "..."}`, and nothing changes.
The batch `PATCH` validates every outbound first; if any fails it answers `400` with `{"message": "no outbound was updated", "errors": {"<name>": "..."}}` and applies none.

#### loadbalance

Every field but `primary_outbounds`, `backup_outbounds` and the deprecated `weighted_delay` can change.
Negative durations and counts are rejected.
An update made before the first health result keeps the startup pool, the unmeasured primaries, until the first check replaces it.
`GET` reports a `weighted_delay` as its `sorter` equivalent.

| Fields | Takes effect |
|--------|--------------|
| `strategy`, `hash`, `empty_pool_action`, `prefer_domain`, `override_ip`, `latency_mode` | The next connection. |
| `sorter`, `tolerance`, `top_n`, `timeout`, `latency_offset` | At once: the candidate pool is ranked again with the stored delays. When its members change, existing connections are interrupted as `interrupt_exist_connections` says, as after a health check. |
| `interrupt_exist_connections` | The next change of the pool members. |
| `interval` | A running ticker restarts with the new interval at once. |
| `idle_timeout` | The next tick. |
| `url` | The next health check. |
| `periodic_probe` | `off` stops the ticker at once. `all` or `pool` start it at the next connection through the group, and the next tick probes what it says. |
| `enable_time`, `enable_time_zone` | At once, as at a window boundary: members leave or join the pool without interrupting connections, and their idle connections are suspended or resumed. A patch replaces the whole `enable_time` map. |

`GET /group/{name}/delay` runs a health check on demand.
It probes every member at once, whatever `periodic_probe` says, even a member measured moments ago, stores each result, and ranks the pool again before it answers.
A nested `urltest` or `loadbalance` member is not probed by its parent: the parent uses the nested group's current delay, so request the nested group's own check first to refresh it.
If a health check is already running it waits for that one to finish first, within the request's `timeout`.
`GET /proxies/{name}/delay` probes one outbound, stores its result, and ranks again every group that contains it; a failed probe removes the stored result.
Stored delays never expire with time; see [`periodic_probe`](/configuration/outbound/loadbalance/#periodic_probe).

#### anytls

The session options can change: `idle_session_check_interval`, `idle_session_timeout`, `min_idle_session`, `ensure_idle_session`, `min_idle_session_for_age`, `ensure_idle_session_create_rate`, `heartbeat`, `max_connection_lifetime`, `connection_lifetime_jitter`, `close_after_idle`, `close_after_lifetime` and `client_metadata`.
The server, password, TLS and dial fields cannot.
Negative values are rejected.

Every change runs one pass of pool maintenance before the response: retirement, idle and age cleanup, then `ensure_idle_session`.

| Fields | Takes effect |
|--------|--------------|
| `idle_session_check_interval` | The maintenance ticker restarts with it at once. As in the configuration, 5 seconds or less means 30 seconds. |
| `idle_session_timeout`, `min_idle_session_for_age`, `close_after_idle` | The pass run by the change, then every check. |
| `ensure_idle_session`, `ensure_idle_session_create_rate` | The pass run by the change: raising `ensure_idle_session` starts dialing at once. A session still dialing when the target is lowered is closed instead of pooled if the pool is already full. |
| `min_idle_session` | The pass run by the change, then every check. |
| `heartbeat` | Every open session at once, and new sessions. `0s` stops heartbeats. |
| `max_connection_lifetime`, `connection_lifetime_jitter`, `close_after_lifetime`, `client_metadata` | Sessions opened from then on. Open sessions keep the lifetime they drew and the metadata they sent. |

When a `PATCH` sets `min_idle_session` or `ensure_idle_session`, sending the current value included, the idle sessions beyond the larger of the two are closed right away, keeping the preferred ones: measured first, then lowest latency, then newest.
Sessions carrying connections, and sessions with DNS queries in flight, are never closed.
So `{"min_idle_session": 0, "ensure_idle_session": 0}` closes every idle session of that outbound, and sending it again later closes the session a probe has since left behind.
A `PATCH` without either field closes nothing beyond what maintenance would.
