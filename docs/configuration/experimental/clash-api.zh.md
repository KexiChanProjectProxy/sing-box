!!! quote "sing-box 1.10.0 中的更改"

    :material-plus: [access_control_allow_origin](#access_control_allow_origin)  
    :material-plus: [access_control_allow_private_network](#access_control_allow_private_network)

!!! quote "sing-box 1.8.0 中的更改"

    :material-delete-alert: [store_mode](#store_mode)  
    :material-delete-alert: [store_selected](#store_selected)  
    :material-delete-alert: [store_fakeip](#store_fakeip)  
    :material-delete-alert: [cache_file](#cache_file)  
    :material-delete-alert: [cache_id](#cache_id)

### 结构

=== "结构"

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

=== "示例 (在线)"

    !!! question "自 sing-box 1.10.0 起"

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

=== "示例 (下载)"

    !!! question "自 sing-box 1.10.0 起"

    ```json
    {
      "external_controller": "0.0.0.0:9090",
      "external_ui": "dashboard"
      // "external_ui_download_detour": "direct"
    }
    ```

!!! note ""

    当内容只有一项时，可以忽略 JSON 数组 [] 标签

### Fields

#### external_controller

RESTful web API 监听地址。如果为空，则禁用 Clash API。

#### external_ui

到静态网页资源目录的相对路径或绝对路径。sing-box 会在 `http://{{external-controller}}/ui` 下提供它。

#### external_ui_download_url

静态网页资源的 ZIP 下载 URL，如果指定的 `external_ui` 目录为空，将使用。

默认使用 `https://github.com/MetaCubeX/Yacd-meta/archive/gh-pages.zip`。

#### external_ui_download_detour

用于下载静态网页资源的出站的标签。

如果为空，将使用默认出站。

#### secret

RESTful API 的密钥（可选）
通过指定 HTTP 标头 `Authorization: Bearer ${secret}` 进行身份验证
如果 RESTful API 正在监听 0.0.0.0，请始终设置一个密钥。

#### default_mode

Clash 中的默认模式，默认使用 `Rule`。

此设置没有直接影响，但可以通过 `clash_mode` 规则项在路由和 DNS 规则中使用。

#### access_control_allow_origin

!!! question "自 sing-box 1.10.0 起"

允许的 CORS 来源，默认使用 `*`。

要从公共网站访问私有网络上的 Clash API，必须在 `access_control_allow_origin` 中明确指定它而不是使用 `*`。

#### access_control_allow_private_network

!!! question "自 sing-box 1.10.0 起"

允许从私有网络访问。

要从公共网站访问私有网络上的 Clash API，必须启用 `access_control_allow_private_network`。

#### store_mode

!!! failure "已在 sing-box 1.8.0 废弃"

    `store_mode` 已在 Clash API 中废弃，且默认启用当 `cache_file.enabled`。

将 Clash 模式存储在缓存文件中。

#### store_selected

!!! failure "已在 sing-box 1.8.0 废弃"

    `store_selected` 已在 Clash API 中废弃，且默认启用当 `cache_file.enabled`。

!!! note ""

    必须为目标出站设置标签。

将 `Selector` 中出站的选定的目标出站存储在缓存文件中。

#### store_fakeip

!!! failure "已在 sing-box 1.8.0 废弃"

    `store_selected` 已在 Clash API 中废弃，且已迁移到 `cache_file.store_fakeip`。

将 fakeip 存储在缓存文件中。

#### cache_file

!!! failure "已在 sing-box 1.8.0 废弃"
 
    `cache_file` 已在 Clash API 中废弃，且已迁移到 `cache_file.enabled` 和 `cache_file.path`。

缓存文件路径，默认使用`cache.db`。

#### cache_id

!!! failure "已在 sing-box 1.8.0 废弃"
 
    `cache_id` 已在 Clash API 中废弃，且已迁移到 `cache_file.cache_id`。

缓存 ID。

如果不为空，配置特定的数据将使用由其键控的单独存储。

### 运行时选项 {#runtime-options}

以下接口读取和修改运行中的 `loadbalance` 或 `anytls` 出站的选项。
修改只作用于正在运行的 sing-box，不会写回配置；重启或重载后恢复为配置中的值。
其他类型的出站返回 `400`。

| 请求 | 请求体 | 响应 |
|------|--------|------|
| `GET /runtime/outbounds` | | `{"outbounds": [{"type", "name", "options"}, ...]}`，按名称排序 |
| `GET /runtime/outbounds/{name}` | | `{"type", "name", "options"}` |
| `PATCH /runtime/outbounds/{name}` | 要修改的选项组成的对象 | 修改后的 `{"type", "name", "options"}` |
| `PATCH /runtime/outbounds` | `{"<name>": {<options>}, ...}` | `{"outbounds": {"<name>": {"type", "name", "options"}, ...}}` |

`options` 包含所有可修改选项的实际生效值（已填入默认值），字段名与配置相同。时长为 `"30s"` 这样的字符串。

`PATCH` 是部分更新：只有发送的字段会改变，且每个字段整体替换，因此 `sorter`、`latency_offset` 这样的对象会被替换而不是合并。`null` 将字段恢复为默认值。
结果按配置解析的规则校验。未知字段、不能在运行时修改的字段或无效值都会使请求以 `400` 和 `{"message": "..."}` 失败，且不做任何修改。
批量 `PATCH` 先校验所有出站；任何一个失败时返回 `400` 和 `{"message": "no outbound was updated", "errors": {"<name>": "..."}}`，一个也不应用。

#### loadbalance

除 `primary_outbounds`、`backup_outbounds` 和已弃用的 `weighted_delay` 外的所有字段都可以修改。负的时长和数量会被拒绝。在首个健康检查结果之前进行的更新会保留启动时的候选池（未测量的主成员），直到第一次检查替换它。`GET` 将 `weighted_delay` 报告为等价的 `sorter`。

| 字段 | 生效时机 |
|------|----------|
| `strategy`、`hash`、`empty_pool_action`、`prefer_domain`、`override_ip`、`latency_mode` | 下一个连接。 |
| `sorter`、`tolerance`、`top_n`、`timeout`、`latency_offset` | 立即：用已存储的延迟重新排序候选池。池成员变化时，按 `interrupt_exist_connections` 中断现有连接，与健康检查后相同。 |
| `interrupt_exist_connections` | 下一次池成员变化。 |
| `interval` | 正在运行的定时器立即按新间隔重启。 |
| `idle_timeout` | 下一次定时触发。 |
| `url` | 下一次健康检查。 |
| `periodic_probe` | `off` 立即停止定时器。`all` 或 `pool` 在下一个经过该分组的连接时启动定时器，下一次触发按其设置探测。 |
| `enable_time`、`enable_time_zone` | 立即生效，与到达时间段边界时相同：成员离开或加入候选池而不中断连接，其空闲连接随之暂停或恢复。补丁会替换整个 `enable_time` 映射。 |

`GET /group/{name}/delay` 按需执行健康检查：无论 `periodic_probe` 如何设置，都会同时探测所有成员（包括刚测过的成员），保存每个结果，并在响应前重新排序候选池。嵌套的 `urltest` 或 `loadbalance` 成员不由父分组探测：父分组使用嵌套分组当前的延迟，如需刷新请先请求嵌套分组自己的检查。若已有健康检查在运行，会在请求的 `timeout` 内先等待其完成。
`GET /proxies/{name}/delay` 探测单个出站，保存结果，并重新排序所有包含它的分组；探测失败会删除已存储的结果。
已存储的延迟不会随时间失效，参阅 [`periodic_probe`](/configuration/outbound/loadbalance/#periodic_probe)。

#### anytls

可修改的会话选项：`idle_session_check_interval`、`idle_session_timeout`、`min_idle_session`、`ensure_idle_session`、`min_idle_session_for_age`、`ensure_idle_session_create_rate`、`heartbeat`、`max_connection_lifetime`、`connection_lifetime_jitter`、`close_after_idle`、`close_after_lifetime` 和 `client_metadata`。服务器、密码、TLS 和拨号字段不能修改。负值会被拒绝。

每次修改都会在响应前执行一轮连接池维护：退役、空闲和寿命清理，然后是 `ensure_idle_session`。

| 字段 | 生效时机 |
|------|----------|
| `idle_session_check_interval` | 维护定时器立即按新值重启。与配置相同，5 秒或更短按 30 秒处理。 |
| `idle_session_timeout`、`min_idle_session_for_age`、`close_after_idle` | 修改触发的那轮维护，之后每次检查。 |
| `ensure_idle_session`、`ensure_idle_session_create_rate` | 修改触发的那轮维护：调高 `ensure_idle_session` 会立即开始拨号。目标调低时仍在拨号的会话，若池已满则关闭而不入池。 |
| `min_idle_session` | 修改触发的那轮维护，之后每次检查。 |
| `heartbeat` | 立即作用于所有已打开的会话，以及新会话。`0s` 停止心跳。 |
| `max_connection_lifetime`、`connection_lifetime_jitter`、`close_after_lifetime`、`client_metadata` | 此后新建的会话。已打开的会话保留其抽取的寿命和已发送的元数据。 |

当 `PATCH` 设置了 `min_idle_session` 或 `ensure_idle_session`（即使发送的是当前值），超出两者中较大值的空闲会话会立即关闭，保留优先的会话：先已测量的，再延迟最低的，再最新的。承载连接的会话和有 DNS 查询进行中的会话永远不会被关闭。
因此 `{"min_idle_session": 0, "ensure_idle_session": 0}` 会关闭该出站的所有空闲会话，之后再次发送会关闭期间探测留下的会话。不含这两个字段的 `PATCH` 不会额外关闭会话。
