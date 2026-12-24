---
icon: material/new-box
---

!!! quote "sing-box 1.14.4.9 中的更改"

    :material-plus: [faketcp](#faketcp)

!!! quote "sing-box 1.14.4.8 中的更改"

    :material-plus: [forward_source](#forward_source)

!!! question "自 sing-box 1.12.0 起"

### 结构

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

  ... // 拨号字段
}
```

### 字段

#### server

==必填==

服务器地址。

设置 [server_unix](#server_unix) 时不需要。

#### server_port

==必填==

服务器端口。

设置 [server_unix](#server_unix) 时不需要。

#### server_unix

!!! quote ""

    仅支持 Linux。

要连接的 Unix 域套接字路径，用于替代 `server`:`server_port`，例如本地反向代理，或使用 [listen_unix](/zh/configuration/shared/listen/#listen_unix) 监听的另一个 sing-box。

设置后，`server` 和 `server_port` 不会被连接或解析，并变为可选。如果设置了它们，它们仍会作为 TLS `server_name` 的默认值，以及 V2Ray 传输层（如有）的默认 `Host`；否则请设置 `tls.server_name`。

套接字上只承载 TCP。如果协议在 TCP 连接内传输 UDP（例如 `udp_over_tcp`），UDP 仍可使用。

不能与 `detour`、`tcp_fast_open`、`tcp_multi_path`、`bind_interface`、`routing_mark` 或 `network_strategy` 同时使用。

#### password

==必填==

AnyTLS 密码。

#### idle_session_check_interval

连接池维护的时间间隔，每次维护对空闲会话应用 `idle_session_timeout`、`max_connection_lifetime`、`ensure_idle_session`、`close_after_idle` 和 `close_after_lifetime`。默认值：30秒。小于等于 5 秒的值会被替换为默认值。

#### idle_session_timeout

在检查中，关闭闲置时间超过此值的会话，`min_idle_session` 保留的除外。默认值：30秒。小于等于 5 秒的值会被替换为默认值。

#### min_idle_session

在检查中，至少保持 `n` 个空闲会话打开，未超过 `idle_session_timeout` 的会话也计入其中。被保留的超时会话是延迟最低的那些，参阅 [会话选择](#会话选择)。默认值：`0`。

#### ensure_idle_session

维护在连接池中的目标空闲会话数量。每次检查补建缺少的会话，每次最多 `ensure_idle_session_create_rate` 个。

#### heartbeat

发送心跳包以保持会话活跃的时间间隔。

每次心跳的往返也会更新会话的延迟，参阅 [会话选择](#会话选择)。

#### min_idle_session_for_age

`max_connection_lifetime` 至少保留的空闲会话数。需要取舍时保留延迟最低的会话。

#### max_connection_lifetime

会话的最大存在时间。每次检查中，超过此值的空闲会话会被关闭，延迟最高的优先，同时至少保留 `min_idle_session_for_age` 个空闲会话。正在承载连接的会话不受影响，超过此值后仍可能被复用；如需停止复用旧会话，请使用 [`close_after_lifetime`](#close_after_lifetime)。

#### connection_lifetime_jitter

应用于 `max_connection_lifetime` 的随机抖动。每个会话的生命周期在 `max_connection_lifetime` 减去与加上此值之间均匀随机选取，且不小于一秒，避免同时建立的会话同时到期。

#### ensure_idle_session_create_rate

每个时间间隔内创建新空闲会话的最大速率。

#### close_after_idle

关闭空闲时间超过此值的会话。为空时禁用。

与 `idle_session_timeout` 不同，它不受 `min_idle_session` 和 `ensure_idle_session` 保护的限制，因此新连接一直不选用的会话（例如延迟高的会话）总会被替换；`ensure_idle_session` 会补建新的会话。每隔 `idle_session_check_interval` 检查一次。

没有流量时，`ensure_idle_session` 保留的会话每隔 `close_after_idle` 轮换一次。

#### close_after_lifetime

会话存在时间超过此值后不再复用，并将其关闭。为空时禁用。

每个会话的期限在此值的 90% 到 100% 之间随机选取，避免同时建立的会话同时退役。到期后该会话不再分配新连接：空闲时立即关闭，否则在其承载的连接结束后立即关闭，不会打断任何连接。一直保持打开的连接会让其会话存活到连接结束。

与 `max_connection_lifetime` 不同，它不受 `min_idle_session_for_age` 保护的限制。

#### client_metadata

!!! question "自 sing-box 1.13.16 起"

参阅 [AnyTLS 客户端元数据](/zh/manual/misc/anytls-client-metadata/)。

#### forward_source

!!! question "自 sing-box 1.14.4.8 起"

随每个连接向服务器发送其来源地址，供转发他人连接的出站使用，例如中转节点。
只发送给通过 [accept_forwarded_source](/zh/configuration/inbound/anytls/#accept_forwarded_source) 提供此功能的服务器，其他服务器照常工作。

发送的是规则已信任的转发来源（连接经过另一个中转时），否则是连接自身的来源地址。只发送 IP 地址。

新会话上的第一个连接会等待服务器的会话设置（通常为一个往返）后再发送目标地址，最多等待 3 秒；超时则不带来源地址继续。

#### faketcp

!!! question "自 sing-box 1.14.4.9 起"

!!! warning ""

    仅支持 Linux，且 sing-box 需要 `CAP_NET_ADMIN` 和 `CAP_BPF`（root）。

通过 FakeTCP 连接把 UDP 送到入站提供 [faketcp](/zh/configuration/inbound/anytls/#faketcp) 的服务器，其工作方式见该处说明。

出站维护一组 FakeTCP 连接。每个 UDP 流使用其中一条，连接失效时转到另一条，服务器上该流的来源不变。
每条连接每隔 `heartbeat` 发送一次 ping，同时维持中间设备上的状态；服务器停止应答、收到服务器未确认的 RST，或默认网络接口及其地址变化时，连接会被替换。
超过路径 MTU 的 UDP 数据报会被丢弃，与较小 MTU 的路径上一样。

没有 FakeTCP 连接时（例如服务器不提供），UDP 照常通过 AnyTLS 流承载。

与 `detour` 和内核 TLS（`kernel_tx`、`kernel_rx`）不兼容。

[未被引用](#未被引用的出站)的出站只在有 UDP 流使用时保持 FakeTCP 连接，流需要时再建立。

##### faketcp.enabled

通过 FakeTCP 承载 UDP。

##### faketcp.interface

出站启动时挂载程序的网络接口。

默认挂载到持有连接本地地址的网络接口。

##### faketcp.xdp_mode

同入站的 [xdp_mode](/zh/configuration/inbound/anytls/#faketcpxdp_mode)。

##### faketcp.sessions

保持的 FakeTCP 连接数。

默认使用 `2`。

##### faketcp.heartbeat

每条连接上 ping 的间隔。连续三个间隔加两秒没有任何应答的连接会被替换。

服务器路径上的中间设备保留空闲 TCP 状态的时间必须长于此值。服务器接受 `1s` 到 `2m` 之间的值。

默认使用 `10s`。

##### faketcp.max_lifetime

替换存在了这么久的连接，先建立替代连接，流随后转过去。

默认不替换，但在任一方向约 2<sup>28</sup> 个数据报之后会替换，远早于其密钥用尽之前。

##### faketcp.lifetime_jitter

把每条连接的 `max_lifetime` 随机缩短至多这么多。必须小于 `max_lifetime`。

##### faketcp.no_fallback

没有 FakeTCP 连接时让 UDP 失败，而不是通过 AnyTLS 流承载。

#### tls

==必填==

TLS 配置, 参阅 [TLS](/zh/configuration/shared/tls/#出站)。

### 运行时修改

上面从 `idle_session_check_interval` 到 `client_metadata` 的所有会话选项都可以在运行时通过 Clash API 的[运行时选项](/configuration/experimental/clash-api/#runtime-options)修改，各项何时生效也在那里说明。

### 未被引用的出站

与其他保持空闲连接的出站一样，没有任何地方引用的 AnyTLS 出站不维护空闲会话池：空闲会话关闭，会话上最后一个连接结束后直接关闭而不放回池中，`ensure_idle_session` 不再建立会话。
承载流量的连接不会被中断，新连接也照常可用，每个都在新会话上。
URL 测试仍测量预热过的会话：预热请求用过的会话留给下一个流（通常是随后计时的请求），之后关闭。
一旦重新被引用，会话池立即恢复并补足。

出站被引用，是指路由规则、最终出站、DNS 服务器、端点、入站或服务直接或经由分组指向它。
`selector` 和 `urltest` 只引用当前选中的成员（`latency_mode` 为 `session` 时除外）；[`loadbalance`](/zh/configuration/outbound/loadbalance/#enable_time) 引用其 `enable_time` 当前启用的成员。
每次变化都会以 info 级别记录 `anytls.idle.suspended` 或 `anytls.idle.resumed`。

### 会话选择

客户端自行测量每个会话的端到端延迟，无需服务端支持。会话建立后立即发送设置帧，以服务端的回应计时；之后每次 [心跳](#heartbeat) 都会追加一个样本，计入平滑平均值。

* 新连接使用延迟最低的空闲会话。尚未测量的会话排在已测量的之后，其中较新的优先。
* 因 `max_connection_lifetime` 关闭会话时，先关闭延迟最高的，未测量的排在它们之前；`min_idle_session_for_age` 保留延迟最低的会话。
* `min_idle_session` 同样保留延迟最低的空闲会话。

`ensure_idle_session` 预建的会话在连接后立即测量，无需先承载流量。未设置 `heartbeat` 时，每个会话只测量一次。

日志级别为 `debug` 时，每个新连接都会记录一条 `anytls.session.selected` 事件，描述所用的会话。时长单位为毫秒，时间为 UTC。

| 字段 | 含义 |
|---|---|
| `session` | 会话编号，从 1 开始 |
| `source` | `pool` 表示复用的空闲会话，`new` 表示为此连接新建的会话 |
| `streams` | 该会话上已打开的连接数，包括本次 |
| `created_at`、`age` | 会话的创建时间和已存在时长 |
| `idle_for` | 复用的会话在此前空闲的时长 |
| `latency`、`latency_last`、`latency_samples` | 平滑延迟、最近一次延迟和样本数；未测量前省略前两项 |
| `max_lifetime`、`expires_at`、`lifetime_left` | 含抖动的会话生命周期、到期时间和剩余时间（到期后为负）；未设置 `max_connection_lifetime` 时省略 |
| `retire_at`、`retire_left` | 会话因 `close_after_lifetime` 停止复用的时间及剩余时间；未设置时省略 |
| `idle_sessions`、`total_sessions` | 选取后的空闲会话数和会话总数 |

### DNS

!!! question "自 sing-box 1.14.2.11 起"

此出站还可以在会话内把 DNS 查询发往其服务器，不打开流。
请通过 [AnyTLS DNS 服务器](/zh/configuration/dns/server/anytls/) 使用，服务器须在其入站上启用 [`dns`](/zh/configuration/inbound/anytls/#dns)。

### 拨号字段

参阅 [拨号字段](/zh/configuration/shared/dial/)。
