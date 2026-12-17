# REST 与 SSE 接口

## 基本约定

默认基地址为 `http://<manager-host>:8080`。所有业务 REST 与 SSE 接口统一使用 `/api/v1` 前缀；运维探针与指标接口位于根路径 `/metrics`、`/healthz`、`/readyz`。接口无登录、无 token，也没有用户权限模型。默认 `--http-allowed-hosts` / `RCD_MANAGER_HTTP_ALLOWED_HOSTS` 为空（允许任意内网 IP/主机名直连）；若显式配置了白名单，非白名单 `Host` 头将收到 HTTP `403`（`host not allowed`）。所有能够访问监听端口的非浏览器客户端都可以调用读写接口，因此必须依赖隔离内网、防火墙/VLAN 和主机访问控制。

所有非安全方法（除 `GET`、`HEAD`、`OPTIONS` 以外的写请求）都会经过同源/CSRF 中间件检查，不满足时返回 HTTP `403 cross_origin_write`：

- `Sec-Fetch-Site` 若存在，只接受 `same-origin` 或 `none`（不区分大小写）；
- 若 `Content-Type` 为浏览器简单表单类型（`application/x-www-form-urlencoded`、`multipart/form-data`、`text/plain`），必须携带非空的 `X-RCD-Request` 请求头（内嵌 Web 控制台在所有写请求中自动附带 `X-RCD-Request: web`）；
- 若存在 `Origin`，必须是合法的 `scheme://host[:port]`（不能包含用户信息、路径、查询串或片段），且其 scheme（明文 HTTP 后端固定为 `http`）和 host 必须与当前请求的 `Host` 完全一致（不区分大小写）；
- 若 `Origin` 为空但存在 `Referer`，`Referer` URL 必须合法且不含用户信息，其 scheme 和 host 也必须与当前请求完全一致。

服务不开放 CORS。既不带 `Origin`/`Referer`、也不触发跨站 `Sec-Fetch-Site` 或无 `X-RCD-Request` 简单表单检查的脚本/设备请求仍然允许，所以同源检查不是身份认证。若经 HTTPS 反向代理访问，请务必遵循 [安全边界](security.md) 中的 `Origin`/`Referer` 规范化要求。

带 JSON 请求体的写接口（创建/更新组与来源、设置默认源、批量切源、保存前草稿探测、Session 选源、确认/静默告警、配置导入）还必须满足：

- `Content-Type: application/json`（否则返回 `415 json_required`）；
- 请求体不超过 1 MiB，且仅包含单个 JSON 值；
- 未定义字段会被拒绝（`400 invalid_json`）。
- 其中 `PUT /api/v1/alarms/{id}/acknowledgement` 也要求 `Content-Type: application/json` 并发送空 JSON 对象 `{}`；而 `DELETE`、`POST /api/v1/alarms/acknowledge-all` 及 `/sources/{id}/probe`、`/reconnect`、`/rediscover` 不需要请求体。

## Endpoint 一览

| Method | Path | 说明 |
|---|---|---|
| GET | `/api/v1/overview` | 总览、计数、版本和时间 |
| GET/POST | `/api/v1/groups` | 组列表/创建组 |
| GET/PUT/DELETE | `/api/v1/groups/{id}` | 读取/更新/删除组 |
| PUT | `/api/v1/groups/{id}/default-source` | 修改默认源 |
| PUT | `/api/v1/groups/{id}/switch` | 原子批量切源：同时或分别更新组默认源与全部/指定在线 Session 选源（`update_default: true` 时必传 `If-Match`，否则可选） |
| GET/POST | `/api/v1/sources` | 来源列表/创建来源 |
| POST | `/api/v1/sources/probe` | 保存前草稿连接测试，支持新草稿与编辑中来源的凭据安全复用，不修改配置或在线连接 |
| GET/PUT/DELETE | `/api/v1/sources/{id}` | 读取/更新/删除来源 |
| POST | `/api/v1/sources/{id}/probe` | 独立执行 Endpoint、登录、Namespace 和目录浏览测试，不修改在线连接 |
| POST | `/api/v1/sources/{id}/reconnect` | 立即重启该来源连接监督器；重连过程也会重新浏览目录 |
| POST | `/api/v1/sources/{id}/rediscover` | 立即重连并重新发现目录；保留用于脚本表达操作意图 |
| GET | `/api/v1/sessions` | 当前在线 OPC Session 列表、连接/安全/订阅遥测及各组路由 |
| PUT | `/api/v1/sessions/{session}/groups/{group}/selection` | 修改目标 Session 的组选源 |
| GET | `/api/v1/points` | 分页点位，可查看默认源、指定 Session 或指定来源样本（支持 `kind=writable` 等服务端筛选） |
| GET | `/api/v1/points/export` | 按相同筛选条件导出点位 CSV（含 `kind=writable`） |
| GET | `/api/v1/commands` | 分页命令审计（含客户端、负载预览与响应） |
| GET | `/api/v1/commands/export` | 按相同筛选条件导出命令 CSV |
| GET | `/api/v1/alarms` | 分页持久告警 |
| POST | `/api/v1/alarms/acknowledge-all` | 批量确认所有 `Open` 且未确认的告警 |
| PUT | `/api/v1/alarms/{id}/acknowledgement` | 确认单条告警 |
| PUT | `/api/v1/alarms/{id}/silence` | 设置或取消告警静默截止时间（保留供 REST 脚本调用；Web 已移除静默 UI） |
| GET | `/api/v1/source-events` | 下级连接、Session、订阅、目录和错误状态历史 |
| GET | `/api/v1/management-audit` | revision 化管理操作审计 |
| GET | `/api/v1/system` | 运行参数、监听/白名单状态、证书有效期、存储和进程队列信息 |
| GET | `/api/v1/configuration` | 导出不含密码的配置 JSON |
| POST | `/api/v1/configuration/import` | 配置预检或导入（仅保留 REST 入口，Web 仅保留备份导出）；实际导入只允许空管理器 |
| GET | `/api/v1/diagnostics` | 下载不含数据库和密码的诊断 ZIP |
| GET | `/api/v1/events` | SSE 事件流（含命名 `heartbeat` 事件） |
| GET | `/metrics` | Prometheus 文本指标 |
| GET | `/healthz` | 存活/数据库和目录持久化健康状态 |
| GET | `/readyz` | 是否已经进入可服务状态 |

路径中的组、来源和 Session ID 必须做 URL 编码，尤其是 OPC Session NodeId 文本可能包含 `;`、`=` 等字符。

## Revision 与 `If-Match`

以下全部变更/控制接口均使用乐观并发控制，必须携带 `If-Match`：

| Method | Path | 对应 revision 来源 |
|---|---|---|
| PUT | `/api/v1/groups/{id}` | 组 `revision`（`GET /api/v1/groups/{id}` 的 JSON / `ETag`） |
| DELETE | `/api/v1/groups/{id}` | 组 `revision` |
| PUT | `/api/v1/groups/{id}/default-source` | 组 `revision` |
| PUT | `/api/v1/sources/{id}` | 来源 `revision`（`GET /api/v1/sources/{id}` 的 JSON / `ETag`） |
| DELETE | `/api/v1/sources/{id}` | 来源 `revision` |
| POST | `/api/v1/sources/{id}/reconnect` | 来源 `revision` |
| POST | `/api/v1/sources/{id}/rediscover` | 来源 `revision` |
| PUT | `/api/v1/sessions/{session}/groups/{group}/selection` | 该 Session 对应组的 `route.revision`（`GET /api/v1/sessions`） |
| PUT | `/api/v1/alarms/{id}/acknowledgement` | 告警 `revision`（`GET /api/v1/alarms`） |
| PUT | `/api/v1/alarms/{id}/silence` | 告警 `revision`（`GET /api/v1/alarms`） |

请求头格式如下：

```http
If-Match: "7"
```

支持带引号的正整数和弱 ETag 形式（如 `W/"7"`）。缺失 header 返回 HTTP `428 revision_required`；格式非法或为 `0` 返回 HTTP `400 invalid_revision`；版本已变化返回 HTTP `409 revision_conflict`：

```json
{
  "error": {
    "code": "revision_conflict",
    "message": "revision conflict: expected 7, actual 8",
    "details": {"expected": 7, "actual": 8}
  }
}
```

组的配置 revision、来源配置 revision、每个 Session/组的 selection revision 以及每条告警的 revision 相互独立。修改默认源不会改变在线 Session 的 selection revision。

以下两类批量/组合控制接口对 `If-Match` 有专门语义：

- `PUT /api/v1/groups/{id}/switch`：只要请求体中 `update_default: true`，**必须**携带 `If-Match` 校验组 `revision`（省略返回 `428 revision_required`，非法返回 `400 invalid_revision`，不匹配返回 `409 revision_conflict`）；当 `update_default: false`（仅切换在线 Session 选源）时 `If-Match` **可选**（若提供仍按组 `revision` 校验）。成功响应头 `ETag` 返回当前 `group.revision`。
- `POST /api/v1/alarms/acknowledge-all`：批量确认所有打开且未确认的告警，无需 `If-Match` 和请求体。

## 配置示例

以下 PowerShell 示例创建一个组和一个无安全下级来源：

```powershell
$base = 'http://127.0.0.1:8080'

$group = Invoke-RestMethod -Method Post `
  -Uri "$base/api/v1/groups" `
  -ContentType 'application/json' `
  -Body (@{ id = 'line-a'; name = '一号线' } | ConvertTo-Json)

$source = Invoke-RestMethod -Method Post `
  -Uri "$base/api/v1/sources" `
  -ContentType 'application/json' `
  -Body (@{
    id = 'line-a-primary'
    group_id = 'line-a'
    name = '一号线主机'
    endpoint = 'opc.tcp://192.0.2.21:4840'
    security_policy = 'None'
    security_mode = 'None'
    enabled = $true
  } | ConvertTo-Json)
```

合法的下级安全组合只有：

- `None` / `None`；
- `Basic256Sha256` / `SignAndEncrypt`。

用户名为空时使用 Anonymous；用户名非空时使用 Username。响应永不返回密码明文，只包含 `has_password`。创建来源时 `password` 可省略；更新来源（`PUT /api/v1/sources/{id}`）的密码保留规则如下：

- **显式传入空字符串 `""`**：始终清除已存储的密码；
- **省略 `password`（未提供或为 `null`）**：仅在 `username`、`endpoint` 目标 `host:port`（主机名不区分大小写）均未改变且未发生安全降级时，保留现有已加密存储的密码；
- **以下任一变更发生时，省略 `password` 不会保留旧密码，而是自动清空存储密码**（防止旧凭据被误发给新账号、新目标主机/端口或通过降级后的明文通道传输）：
  1. `username` 发生变化；
  2. `endpoint` 的目标主机名或端口发生变化；
  3. 安全策略/模式发生降级（例如从 `Basic256Sha256` / `SignAndEncrypt` 降级为 `None` / `None`）。
  若上述变更后仍需使用密码，请求必须显式提供新的 `password`。

来源完成首次发现、`catalog_state` 变为 `Ready` 后设置默认源：

```powershell
$current = Invoke-RestMethod "$base/api/v1/groups/line-a"
Invoke-RestMethod -Method Put `
  -Uri "$base/api/v1/groups/line-a/default-source" `
  -Headers @{ 'If-Match' = '"' + $current.revision + '"' } `
  -ContentType 'application/json' `
  -Body (@{ source_id = 'line-a-primary' } | ConvertTo-Json)
```

清除默认源时传空字符串。清除后仅影响以后激活的新 Session，已有 Session 的选源不变：

```powershell
$current = Invoke-RestMethod "$base/api/v1/groups/line-a"
Invoke-RestMethod -Method Put `
  -Uri "$base/api/v1/groups/line-a/default-source" `
  -Headers @{ 'If-Match' = '"' + $current.revision + '"' } `
  -ContentType 'application/json' `
  -Body (@{ source_id = '' } | ConvertTo-Json)
```

新来源处于 `Discovering`、来源被禁用或目录为 `CatalogConflict` 时，设为默认源/选中源会返回 HTTP 409 `source_not_selectable`。

## 组与来源请求体

创建/更新组：

```json
{
  "id": "line-a",
  "name": "一号线"
}
```

更新请求中的 `id` 可以省略，但如果给出必须和路径一致。`id`/`group_id` 只允许 1–64 个字母、数字、点、下划线和连字符。

创建/更新来源：

```json
{
  "id": "line-a-secure",
  "group_id": "line-a",
  "name": "一号线安全端点",
  "endpoint": "opc.tcp://192.0.2.22:4840",
  "security_policy": "Basic256Sha256",
  "security_mode": "SignAndEncrypt",
  "username": "user1",
  "password": "replace-me",
  "enabled": true
}
```

修改 `endpoint`、`group_id`、`security_policy` 或 `security_mode` 会清除该来源的持久目录并重新发现；当前进程内旧点保留为 retired，直到重启清理（若来源跨组迁移或此前处于 `CatalogConflict`，旧节点直接丢弃以免产生跨组重复）。修改用户名、密码或启用状态会重启连接但保留缓存目录；仅修改显示名称不会中断现有连接或重建大点表订阅。若来源当前被设为所属组的默认源，禁用该来源或触发目录重置会返回 HTTP `409 resource_in_use`；旧组或新组存在 pending 命令时更新来源会返回 HTTP `409 pending_command`。

删除来源前必须保证它不是任何组的默认源、没有被在线 Session 选择、也没有 pending 命令。删除整个组要求没有在线 Session、没有 pending 命令；提交后会在同一事务内删除组内来源和目录缓存。

## Session 选源示例

先读取在线 Session：

```powershell
$sessions = Invoke-RestMethod "$base/api/v1/sessions"
$session = $sessions.items[0]
$route = $session.routes.'line-a'
$sessionPath = [uri]::EscapeDataString($session.id)

Invoke-RestMethod -Method Put `
  -Uri "$base/api/v1/sessions/$sessionPath/groups/line-a/selection" `
  -Headers @{ 'If-Match' = '"' + $route.revision + '"' } `
  -ContentType 'application/json' `
  -Body (@{ source_id = 'line-a-backup' } | ConvertTo-Json)
```

Session 已结束时返回 404。成功后仅刷新该 Session 对应组的已监控点，不改变其他 Session 或全局默认源。同值切源也会递增 revision。

## 批量切源、保存前探测与批量确认告警

### 原子批量切源：`PUT /api/v1/groups/{id}/switch`

在单次配置锁保护下同时或分别更新组默认源与在线 OPC Session 的该组选源；当 `update_default: true` 时必须携带 `If-Match` 校验组 `revision`，当 `update_default: false` 时 `If-Match` 可选：

```json
{
  "source_id": "line-a-backup",
  "update_default": true,
  "apply_all_sessions": true,
  "session_ids": []
}
```

规则说明：

- `If-Match` 规则：只要 `update_default: true`，**必须**携带 `If-Match`（省略返回 HTTP `428 revision_required`）；当 `update_default: false` 时 `If-Match` 可选，若提供仍按组 `revision` 校验（非法返回 `400 invalid_revision`，不匹配返回 `409 revision_conflict`）；
- `update_default`、`apply_all_sessions`、`session_ids`（会自动去除空白与重复项）三者至少指定其一，否则返回 HTTP `400 invalid_request`；
- 只要 `apply_all_sessions=true` 或 `session_ids` 非空，`source_id` 必须非空（否则返回 `422 invalid_request`）；仅更新默认源（`update_default=true` 且不切 Session）时允许 `source_id: ""` 清空默认源；
- 组内存在 pending 命令返回 `409 pending_command`；目标来源不可选返回 `409 source_not_selectable`；`session_ids` 中任一 Session 不存在或无该组路由返回 `404 not_found`；
- 成功后按实际变更分别触发各 Session 监控项重采样、发布 `group.changed` / `selection.changed` SSE 事件并记录管理审计（`details` 含 `batch_switch: true`、`previous_source_id`、`source_id`、`actor` 及可选 `session_client_name`，其中 `actor` 统一记录 `requestActor(ctx)`）。

响应结构：

```json
{
  "group": { "id": "line-a", "default_source_id": "line-a-backup", "revision": 8 },
  "updated_default": true,
  "switched_sessions": 2,
  "session_ids": ["ns=1;i=1001", "ns=1;i=1002"]
}
```

### 保存前连接测试：`POST /api/v1/sources/probe`

在创建或修改来源持久化之前独立执行 Endpoint 发现、认证、Namespace 解析与目录浏览探测（超时 45 秒，相同参数并发探测自动合并，不修改配置或在线连接）：

```json
{
  "source_id": "line-a-secure",
  "endpoint": "opc.tcp://192.0.2.22:4840",
  "security_policy": "Basic256Sha256",
  "security_mode": "SignAndEncrypt",
  "username": "user1"
}
```

规则说明：

- 新建草稿时省略或留空 `source_id`；编辑已有来源时传入 `source_id`（不存在返回 `404 not_found`）；
- `endpoint` 校验与合法安全组合（`None`/`None` 或 `Basic256Sha256`/`SignAndEncrypt`）与创建/更新来源一致；
- 字段长度上限：`endpoint <= 512`、`username <= 256`、`password <= 1024`，超出返回 HTTP `422 invalid_request`；
- 并发上限：进程内最多同时允许 **8** 个并发草稿探测任务（相同参数的并发探测仍会自动合并）；超出上限时返回 HTTP `429 too_many_requests`；
- **编辑来源凭据复用护栏**：当传入 `source_id` 且请求省略 `password`（未提供或为 `null`）且原来源 `has_password=true` 时，**仅当与 `PUT /api/v1/sources/{id}` 相同的三条护栏全部满足**（`username` 未变、`endpoint` 目标 `host:port` 未变且未发生安全降级）才复用已存储密文进行探测；任一条件变化时不会复用旧密码，必须显式传入新的 `password`；
- 返回 `SourceProbeResult`（与 `POST /api/v1/sources/{id}/probe` 同结构，包含 `source_id`、`endpoint`、`ok`、`error`、`endpoint_count`、`namespace_count`、`variable_count`、`method_count`、`duration_ms`、`stages`、`tested_at`），并写入 `source.probe_draft` 管理审计。

### 批量确认告警：`POST /api/v1/alarms/acknowledge-all`

无需请求体或 `If-Match`，一次性将全部 `state = "Open"` 且尚未确认（`acknowledged_at` 为空）的告警标记为已确认，写入 `acknowledged_at`/`acknowledged_by` 并递增对应告警 `revision`。若实际确认数大于 0，写入一条 `alarm.acknowledge_all` 管理审计并推送 `alarm.changed` 事件。响应：

```json
{
  "acknowledged_count": 3
}
```

## 增强响应字段与审计明细

以下关键资源除原有基础字段外，提供扩展运维遥测字段（空/零值可选字段按 `omitempty` 省略）：

- **`Sample`（`GET /api/v1/points` 中每项的 `sample`）**：除 `type`、`value`、`status_code`、`source_timestamp`、`epoch` 外，新增 `server_timestamp`（下级返回的服务端时间戳）与 `received_at`（管理程序收到样本的 UTC 时间）。导出点位 CSV 时按 `source_timestamp → server_timestamp → received_at` 顺序回退取值（`EffectiveTimestamp`）。
- **`SourceView`（`GET /api/v1/sources`、`GET /api/v1/sources/{id}`）**：新增 `connected_at`（当前连接建立时间）、`disconnected_at`（最近一次断开时间）、`last_probe_latency_ms`（最近一次 20 秒活性探针耗时毫秒数）、`catalog_discovered_at`（最近一次目录发现时间）、`variable_count`（非 retired 变量数）、`method_count`（非 retired 方法数）、`status_code_counts`（按十六进制 StatusCode 如 `"0x80310000"` 统计的非 Good 点位分布映射）。
- **`SessionView`（`GET /api/v1/sessions`）**：新增 `attached`（当前是否附着有效 SecureChannel）、`security_policy`（如 `None`、`Basic256Sha256`）、`security_mode`（如 `None`、`SignAndEncrypt`）、`auth_mechanism`（`Anonymous`/`UserName`/`X509`/`Issued`）、`user_id`（认证主体标识）、`subscription_count`（当前订阅数）、`monitored_item_count`（当前监控项总数）、`timeout_ms`（协商超时毫秒数）。
- **`SystemInfo`（`GET /api/v1/system`）**：新增 `opc_listen`（OPC UA 实际监听地址）、`started_at`（进程启动 UTC 时间）、`http_allowed_hosts`（已配置的 HTTP `Host` 白名单列表，未配置时省略）、`development`（是否启用 `--dev` 调试模式）。
- **`PendingCommand`（`GET /api/v1/commands`）**：新增 `payload_preview`（清洗后的发送负载预览，最多 128 字符）、`response`（`_Send` 终态 ACK 或清洗后的 `_SendCommand` 返回值预览，最多 128 字符）、`client_name`（发起命令的 OPC Session 名称）、`remote_address`（发起命令的 OPC 客户端地址）。
- **管理审计 `details`（`GET /api/v1/management-audit`）**：`group.default_source` 与 `session.selection` 均包含 `previous_source_id`、`source_id`、`actor`，其中 `details["actor"]` 统一记录 `requestActor(ctx)`（浏览器调用为 `web@<remote_ip>`，携带 `X-RCD-Operator` 请求头时为 `<operator>@<remote_ip>`）；`session.selection` 在 Session 具备非空客户端名称时另含 `session_client_name`（经 `/groups/{id}/switch` 触发时另含 `batch_switch: true`）。

## 分页与筛选

所有列表接口使用 `limit`/`offset`，默认 `limit=100`，最大 1000。响应结构为：

```json
{
  "items": [],
  "total": 0,
  "limit": 100,
  "offset": 0
}
```

支持的 query 参数：

- `group_id`：组筛选；
- `source_id`：来源筛选（对点位接口仅用于过滤目录成员行，不改变样本路由）；
- `route_source_id`：只对点位接口有效；指定样本读取所使用的来源，不修改任何线上路由；
- `session_id`：只对点位接口有效；按该在线 OPC Session 的真实路由生成样本视图，Session 结束返回 404；
- `status`：点位可用 `good`、`bad` 或十六进制 StatusCode（如 `0x80310000`）；命令与告警按状态文本筛选；
- `kind`：对 `GET /api/v1/points` 与 `GET /api/v1/points/export` 支持 `kind=writable` 服务端筛选，返回可写变量（writable variables）和方法（methods），并保证准确的 `total`、分页结果与 CSV 导出；对来源状态历史和管理审计，用于按事件类型筛选；
- `q`：文本搜索。点位接口匹配 identifier/BrowseName；`GET /api/v1/commands` 匹配 `id`、`session_id`、`group_id`、`source_id`、`port`、`kind`、`error`、`client_name`、`remote_address`、`payload_preview`、`response`；告警/来源事件/管理审计按对应字段模糊匹配；
- `limit`、`offset`：分页。

`GET /api/v1/points`（及 `GET /api/v1/points/export`）的**样本路由优先级**严格为：

```text
session_id > route_source_id > 组默认源（group.default_source_id）
```

`source_id` **不参与**样本路由，仅用于把目录结果限制为该来源实际提供的成员行。因此：

- 若要按组并集查看指定来源的样本（含该来源缺失、输出 `BadConfigurationError` 的点），请只传 `route_source_id`；
- 若既要只看某来源提供的目录成员、又要读取该来源自身的样本，请同时传入 `source_id` 和 `route_source_id`。

诊断视图均为只读，不会修改默认源或 Session 路由。

### 数值序列化与 CSV 导出

- **非有限浮点数的 JSON 表示**：在 JSON 响应（如 `GET /api/v1/points` 的 `sample.value`）中，IEEE-754 非有限 `Float`/`Double` 标量及数组元素会被清洗为确定的 JSON 字符串 token：`"NaN"`、`"Infinity"`、`"-Infinity"`，避免标准 JSON 编码失败；有限数值仍保持原生 JSON number 类型。
- **CSV 导出（`/api/v1/points/export`、`/api/v1/commands/export`）**：输出带 UTF-8 BOM 的完整结果集（按相同筛选条件自动分页导出，忽略请求中的 `limit`/`offset`）。点位 CSV 的 `SourceTimestamp` 列按 `source_timestamp → server_timestamp → received_at` 有效时间戳回退输出（RFC3339Nano）；标量 `Float`/`Double` 的非有限值格式化为 `NaN`、`+Inf`、`-Inf`（数值型单元格不会因负号被添加前导引号）；数组等复合值先清洗为 JSON 字符串后写入（其中的非有限元素为 `"NaN"`、`"Infinity"`、`"-Infinity"`）。命令 CSV 表头为 `Id,StartedAt,FinishedAt,Kind,State,GroupId,SourceId,Port,SessionId,StatusCode,Error,ClientName,PayloadPreview,Response`（追加 `ClientName`、`PayloadPreview`、`Response` 三列）。所有字符串单元格若以 `=`、`+`、`-`、`@`、`\t`、`\r`、`\n` 开头（含去除前导空白字符后命中）会自动加前导 `'` 中和电子表格公式注入。

内嵌 Web 控制台不再提供浏览器本地操作者名称覆写输入框，所有通过浏览器发起的管理写操作默认由服务端归属为 `web@<remote_ip>`。后端仍继续可选支持程序化调用方通过请求头传入 `X-RCD-Operator`（支持 URL 编码；服务端解码后移除控制字符、Unicode 格式字符与 `@` 并截断至最多 64 个 Unicode 字符），与远端 IP 拼接为 `<operator>@<remote_ip>` 写入后续管理审计；该字段只用于内网追溯，不是身份认证，调用方不得把它当作权限凭证。

配置导出明确省略下级密码。`POST /api/v1/configuration/import` 请求体为 `{"document": <导出文档>, "dry_run": true|false}`；`dry_run=true` 始终只校验。已有任何组或来源时，真实导入返回 HTTP `409 resource_in_use`，避免覆盖在线路由。Username 来源导入后需要重新填写密码；导入文档中的默认源也会被暂缓，待来源首次目录发现进入 `Ready` 后再显式设置。

## SSE

连接：

```powershell
curl.exe -N http://127.0.0.1:8080/api/v1/events
```

建立连接后服务端首先发送 `retry: 3000` 与注释 `: connected`，随后每 15 秒发送一条命名 `heartbeat` 事件（单次写超时 10 秒）：

```text
event: heartbeat
data: {"server_time":"2026-08-26T00:00:00Z","last_lower_data_at":"2026-08-26T00:00:00Z"}

```

其中 `server_time` 为服务端当前 UTC 时间（RFC3339），`last_lower_data_at` 为最近一次收到下级样本的 UTC 时间（尚未收到任何样本时为空字符串 `""`）。单个进程最多允许 64 个并发 SSE 订阅者，超出返回 HTTP `503 too_many_subscribers`。当前全部命名事件包括：

- `heartbeat`：每 15 秒发送的连接保活与时间同步心跳（携带 `server_time` 与 `last_lower_data_at`）；
- `source.status`：来源配置变更，或下级连接/Session/订阅/目录/错误状态变化；
- `source.sample`：节流合并（约 1 秒预算）的数据样本/时间戳更新失效信号，仅携带轻量信息（如 `source_id` 或空 payload）；
- `source.event`：来源状态变化事件已持久化到 `source_events`；
- `catalog.changed`：目录发现完成、合并更新或因不兼容被隔离；
- `group.changed`：分组创建、更新、删除、默认源变化或批量切源；
- `selection.changed`：Session 选源变化（含批量切源）；
- `session.changed`：上级 OPC Session 激活或关闭；
- `command.changed`：命令创建或进入终态；
- `alarm.changed`：告警打开、更新、恢复、单条/批量确认或静默；
- `management.audit`：管理操作审计已持久化到 `management_audit`；
- `configuration.changed`：配置导入完成；
- `resync`：当慢订阅者的有界队列（64 条）溢出时，Broker 会清空其积压事件并保证投递一条 `resync` 事件，通知客户端重拉活跃查询而不是静默丢事件。

SSE 是“相关资源已变化”的失效通知流，不是全量实时点流。客户端应使相关分页查询失效后按需重取，不能把约 10 万点持续塞入全局前端状态。

## HTTP 错误

错误统一为：

```json
{
  "error": {
    "code": "pending_command",
    "message": "group has a pending command",
    "details": null
  }
}
```

主要状态：

| HTTP | 常见 code | 含义 |
|---:|---|---|
| 400 | `invalid_json`、`invalid_revision`、`invalid_page`、`invalid_id`、`invalid_request` | JSON 语法/未知字段、`If-Match` 非法、分页参数或路径整数 ID 非法、或批量切源未指定任何目标 |
| 403 | `cross_origin_write`（以及启用 `--http-allowed-hosts` 时的纯文本 `host not allowed`） | 浏览器写请求未通过同源/CSRF 检查，或 `Host` 不在白名单内 |
| 404 | `not_found` | 资源不存在或 Session 已结束 |
| 409 | `revision_conflict`、`already_exists`、`pending_command`、`resource_in_use`、`source_not_selectable` | 乐观锁冲突、ID 重复、组/端口有 pending 命令、资源被占用/非空导入、或来源不可选 |
| 415 | `json_required` | 需要 JSON 请求体的写接口未携带 `Content-Type: application/json` |
| 422 | `invalid_request` | 字段格式或业务关联关系非法（如路径与请求体 ID 不一致、`silenced_until` 非法、来源不属于组、禁用来源不可重连） |
| 428 | `revision_required` | 缺少 `If-Match` 请求头（含 `PUT /api/v1/groups/{id}/switch` 且 `update_default: true` 时省略） |
| 500 | `internal_error`、`stream_unsupported` | 内部错误（明细仅写日志）或响应写入器不支持流式刷新 |
| 503 | `too_many_subscribers`、`shutting_down` | SSE 订阅数达到上限（64）或服务正在优雅关闭（另 `/healthz`、`/readyz` 在不健康/未就绪时返回 503 及健康检查 JSON） |
