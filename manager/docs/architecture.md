# 架构与 OPC 行为

## 进程结构

```text
下级 RCD OPC UA Server（最多 20 个）
              │
              │ gopcua v0.9.1：发现、订阅、读、写、Call
              ▼
┌────────────────────── RcdManager.exe ──────────────────────┐
│ 每来源连接监督器 → 目录合并 → 分片热缓存                 │
│                         │                                  │
│ SQLite WAL              ├→ Session 路由表/命令锁          │
│ 配置、目录、审计、告警  │                                  │
│                         ├→ awcullen/opcua v1.4.0 本地 fork │
│                         │       上级 OPC UA Server          │
│                         └→ REST + SSE + 内嵌 React Web      │
└────────────────────────────────────────────────────────────┘
              │                             │
              ▼                             ▼
       上级 OPC 客户端（最多 10 Session）   浏览器/运维客户端
```

核心包的职责：

- `internal/domain`：不依赖 OPC 库的点键、样本、目录、Session 路由和命令状态；
- `internal/opc`：下级 `gopcua` 适配器和上级服务端适配器；
- `third_party/awcullen-opcua`：固定版本本地 fork；
- `internal/app`：配置提交、目录合并、选源、热缓存、命令代理和 HTTP/OPC 协调；
- `internal/store`：SQLite WAL、迁移、目录缓存、命令/管理审计、来源状态历史和持久告警；
- `web`：React + TypeScript + Vite 管理界面及嵌入资源，采用精简的 **4 页工业工作台**（`网关与选源` `/`、`点位浏览` `/points`、`告警与记录` `/operations`、`系统维护` `/settings`）；旧路径 `/groups`、`/sources`、`/commands` 自动重定向至对应工作台页面。前端移除了浏览器本地操作者名称覆盖（Web 写操作由服务端统一记为 `web@<remote-ip>`）、双来源对比视图、JSON 导入表单与告警静默控件，聚焦一线监控、选源切换与排障导出。

进程启动时按序完成数据目录检查、日志初始化、PKI 加载/生成、SQLite 打开与迁移、初始目录对账以及运行时工作者启动，并在触发就绪信号（Windows 服务从 `StartPending` 转入 `svc.Running`）之前**同步绑定 HTTP 和上级 OPC UA（`UpstreamServer`）的 TCP 监听端口**，避免端口绑定冲突在服务对外报告 `Running` 后才异步失败。优雅关闭分三阶段：先标记关闭并立即中断 SSE 流与在途探针，再在前半段关闭预算内并行排空 HTTP 与上级 OPC UA 服务，最后停止下级监督器、等待在途命令结束并刷新所有待持久化状态。

## 稳定点标识与目录

内部不保存易变化的 namespace index，而使用：

```text
NodeKey { NamespaceURI, Identifier }
```

每次下级连接后，监督器读取 NamespaceArray，以 URI 重新解析 namespace index，再浏览：

- `Objects/Devices` 下的变量；
- `Objects/Methods` 下的方法。

当前支持的变量类型为 `Boolean`、`UInt32`、`Float`、`Double` 和 `String`。`_Send` 必须是可写标量 String；`_SendCommand` 必须严格为 `HexData String -> Result String` 的标量方法。目录属性按最多 100 个节点一批读取；每个来源只创建一个 Subscription，再按最多 500 个一批加入 MonitoredItem，避免真实大点表同时触发消息尺寸和下级 Subscription 数量限制。默认 sampling/publishing interval 为 250 ms。

同组目录采用并集。同名节点只有 class、data type、value rank，以及方法签名一致时才能合并。以下情况会使涉及的来源进入 `CatalogConflict` 并不可选：

- 同一来源重复 identifier；
- 同组同名节点形状不一致；
- `_Send` 类型、秩或访问级别非法；
- `_SendCommand` 参数签名非法；
- 同一个 identifier 出现在不同组。

首次发现完成前来源处于 `Discovering`，不可作为默认源或 Session 选源。数据库中已有有效目录时，进程离线启动会将来源标记为 `Cached`，允许选择。

热更新加入的新点立即加入地址空间。当前进程内消失的点保留并标记为 retired，读取返回 `BadOutOfService`；重启加载目录时会丢弃 retired 点。

已发布到运行中上级 OPC 地址空间的业务节点不允许热更改节点形状（`NodeClass`、`DataType`、`ValueRank`），且不能与保留节点名（`Devices`、`Methods`、`<method>_Input`、`<method>_Output`）或不支持的类型冲突。当目录热发现、来源更新重置或删除来源/分组导致合并校验失败时，`UpstreamServer` 会定位全部热不兼容节点，`Runtime` 会自动将违规对端来源隔离为 `CatalogConflict`（记录 `UpstreamRejected` 冲突原因并将该来源已发布节点标记为 retired），同时让剩余健康来源继续完成提交与发布，避免单个热不兼容对端阻断整个地址空间。若某个处于 `CatalogConflict` 的在线来源在冲突解除后恢复为 `Ready`，后台会发起非中断的批量 `Read` 回填冲突期间丢失的点位样本（该回填不会写入 `_Send` 的 ACK baseline epoch）。

配置或目录版本提交后，如果向上级 OPC 地址空间应用最新快照时发生临时错误，Runtime 会保留 dirty 状态、令 `/healthz` 的 `upstream_catalog` 检查失败，并由后台在配置串行门内按最新完整快照重试。成功收敛后自动清除 dirty 健康错误；确定性的点表形状错误仍按 `CatalogConflict` 隔离来源，不进入无意义重试。

## Session 级选源

每个 OPC UA Session 都有独立的不可变路由快照语义：每个分组记录一个 `source_id` 和递增的 selection revision。

1. 新 Session 激活时复制各组当时的默认源；
2. 修改默认源只影响之后创建的新 Session，不改已有 Session；
3. OPC Session 可以写 `SelectedSourceId`，Web 也可以按 Session 修改；
4. 切源成功后递增该 Session/组的 revision，并分批强制重发该 Session 在该组的既有监控项；即使新旧来源的值、质量和时间戳相同，也会产生一次目标 Session 专属通知；
5. SecureChannel 短暂断开并重新附着原 Session 时保留路由；
6. Session Close/Timeout 或服务关闭后删除路由，新 Session 再从默认源开始。

系统不执行自动故障转移。选择离线来源时保持选择，向该 Session 返回坏质量，绝不静默改到其他来源。

## 固定 namespace 与地址空间

上级服务端要求 namespace 顺序固定：

| Index | URI | 用途 |
|---:|---|---|
| 0 | OPC UA 标准 namespace | 标准节点 |
| 1 | `urn:RcdManager:rcd_manager` | 应用 namespace |
| 2 | `urn:SerialServer` | 旧 RCD 点表兼容 |
| 3 | `urn:RcdManager:management` | 管理节点 |

`ns=2` 保留下级目录发现出的 string NodeId、BrowseName、数据类型、value rank、访问级别和父子关系：

- `Objects/Devices/<KKS>`；
- `Objects/Devices/<port>_Send`；
- `Objects/Methods/<port>_SendCommand`；
- 方法属性 `InputArguments` 和 `OutputArguments`。

`ns=3` 的 string NodeId 以以下形式提供：

- `Groups/<group_id>/DefaultSourceId`；
- `Groups/<group_id>/SelectedSourceId`；
- `Groups/<group_id>/SelectionRevision`；
- `Groups/<group_id>/MemberSourceIds`；
- `Groups/<group_id>/PendingCommandCount`；
- `Sources/<source_id>/ConnectionState`、`SessionState`、`SubscriptionState`、`CatalogState`、`LastDataAt`、`LastProbeAt`、`LastError`、`ReconnectCount`；
- `Sources/<source_id>/PointCount`（兼容别名）、`MonitoredPointCount`、`SubscriptionCount`、`TotalPointCount`、`GoodPointCount`、`BadPointCount`。

`DefaultSourceId` 是全局持久配置，写入空字符串会清除默认源；`SelectedSourceId` 和 `SelectionRevision` 的读写上下文来自当前 OPC Session，不使用全局 backing value。

## 数据值规则

下级样本在写入分片内存缓存后视为不可变，缓存同时保留下级 `SourceTimestamp`、`ServerTimestamp` 与管理程序收到时间 `ReceivedAt`（REST 均输出这三个字段，点位 CSV 按 `source_timestamp → server_timestamp → received_at` 回退输出有效时间戳）。SQLite 不参与实时读路径。

| 场景 | 上级输出 |
|---|---|
| 有正常样本且已连接 | 保留下级值、StatusCode、SourceTimestamp；ServerTimestamp 取当前管理程序时间 |
| 已连接但没有首值 | 对应类型零值 + `BadWaitingForInitialData` |
| 下级断开且进程内有末值 | 保留末值和 SourceTimestamp，StatusCode 改为 `BadNoCommunication` |
| 缓存目录离线启动且无内存样本 | 对应类型零值 + `BadNoCommunication` |
| 所选源缺少组并集中的点 | 对应类型零值 + `BadConfigurationError` |
| 当前进程内热删除点 | 对应类型零值 + `BadOutOfService` |

管理程序不会把下级计算点错误地标为 Bad，也不会把下级自身不准确的 Good 状态“修正”为其他质量；连接正常时忠实转发下级质量。

## 下级连接与 epoch

每个来源拥有独立监督器。断线后以 1 秒到 30 秒指数退避，并加入约 ±20% 抖动重新连接；每次新连接都重新解析 namespace、重新发现目录并重建订阅。连接和运行时还叠加 generation/epoch，旧连接迟到的状态、目录或数据不会覆盖新连接。若 DPAPI 凭据读取或监督器工厂本身临时失败，来源 `LastError` 会立即更新，后台继续尝试创建该来源的监督器。仅修改来源显示名称等不影响连接的元数据不会中断监督器；endpoint、group、安全参数、用户名、密码或启用状态变化才会重启对应来源。

除订阅 Publish 外，监督器默认每 20 秒读取一次下级 `NamespaceArray` 作为 Session 活性探针并记录最近一次探针耗时（`last_probe_latency_ms`），同时在来源状态视图中维护连接建立/断开时间（`connected_at`/`disconnected_at`）、最近目录发现时间（`catalog_discovered_at`）、变量/方法计数及非 Good 状态码分布（`status_code_counts`）。该探针用于兼容不会把 Publish 计入 Session 活动、且服务端 SessionTimeout 较短的下级；探针失败会结束当前连接并进入统一重连流程。探针间隔必须短于协商出的下级 SessionTimeout，当前对已知 Rust 下级的 60 秒上限留有足够余量。

## 命令路由

写 `<port>_Send` 或 Call `<port>_SendCommand` 时，管理程序在操作开始时固化 Session、组、来源和端口，并采集上游客户端名称（`client_name`）、远端地址（`remote_address`）及清洗截断后的负载预览（`payload_preview`，最多 128 字符）；终态时记录响应预览（`response`：`_Send` 记录终态 ACK 如 `1`/`3`，`_SendCommand` 记录清洗后的返回值，最多 128 字符）。pending key 为 `source_id + port`，同键不排队；冲突返回 `BadWaitingForResponse`。

任一端口命令 pending 时，其所在组的默认源和所有 Session 选源均被锁定：OPC 返回 `BadWaitingForResponse`，REST 返回 HTTP 409。Session 中途关闭或来源随后断线不会将命令改投其他来源。

`_Send` 写入被动/状态值（`""`、`IDLE`、`0`、`1`、`2`、`3`）会直接转发而不创建 pending 命令（若该端口已有 pending 命令仍返回 `BadWaitingForResponse`）。下发真实控制命令前，该端口必须在**当前 connection epoch** 上通过监控项订阅回调（`onSample`，非冲突恢复后的 `RefreshSamples` 显式读取）至少收到过一次 `_Send` 样本，以此固化 `baselineSequence`；订阅建立后异步到达的初始保留值只作为基线，既不会提前解锁写命令，也不会在写命令下发后误完成本次命令。

写成功后等待同一来源同一端口、同 `generation` 与 `epoch` 且序号严格大于 `baselineSequence`（post-baseline）的 ACK：`2` 表示仍在等待，`1` 记为 `Received` 完成，`3` 记为 `Failed` 失败。由于 Rust 下级可能在一个 250 ms 采样周期内快速完成 `2 → 1` 或 `2 → 3`（`QueueSize=1` 会合并中间态 `2`），**管理程序接受同 epoch、post-baseline 的直接 `1` 或 `3` 完成命令，不强制要求先观测到中间态 `2`**；若终态 ACK 在写 RPC 返回前就已到达，会暂存并在写成功后立即提交终态。

为处理下级在一个 250 ms 采样周期内快速完成 `2 → 1/3`、且最终字符串与上一条命令相同而导致订阅合并通知的情况，写前会读取 `_Send` 的 `ServerTimestamp` 和当前值作为基线，写成功后启动短时、仅针对该端口的 50 ms Read 探针（上限为 pending timeout）。只有 `epoch` 匹配且 `ServerTimestamp` 严格晚于基线（或同时间戳但 ACK 值发生变化）的 `1/2/3` 才会送入 ACK 状态机；旧终态不会被复用。探针遇到终态或上下文结束即停止，不替代常规订阅。超过 pending timeout 后记为 `TimedOut`。`_SendCommand` 在短超时内同步 Call，并在返回时结束命令记录。

## 持久化边界

SQLite 使用 WAL、foreign keys、5 秒 busy timeout 和 `synchronous=NORMAL`。schema migration 通过 `PRAGMA user_version` 顺序执行；在此之后每次打开数据库还会执行幂等列检查（`ensureCommandAuditColumns`），按 `PRAGMA table_info(command_audit)` 自动补齐 `payload_preview`、`response`、`client_name`、`remote_address` 四个遥测列（默认空字符串），保障既有库无感平滑升级。当前表包括：

- `groups`、`sources`；
- `catalog_nodes`；
- `command_audit`；
- `management_audit`；
- `source_events`、`alarms`。

持久化内容包括组、来源、默认源、目录缓存、revision、命令/管理审计、控制面状态变化和告警。告警只记录以下 5 类低频运维条件，**从不保存具体点值**，热样本路径不直接写 SQLite（仅在内存状态翻转时唤醒异步队列落库）：

- `source.connection`（`Critical`）：已启用来源处于 `Disconnected` 且有非空 `LastError`；重试中间态 `Connecting` 保持既有告警不抖动，恢复 `Connected` 后自动恢复；
- `source.catalog`（`Critical`）：已启用来源处于 `CatalogConflict`（含热不兼容被隔离），冲突解除后自动恢复；
- `source.subscription`（`Warning`）：已启用来源已连接且 Session 激活，但 Subscription 为 `Inactive`，订阅激活后自动恢复；
- `source.point_quality`（`Warning`）：已启用且处于 `Connected / Active / Active / Ready` 的在线来源在**当前 connection epoch** 内存在非 Good 样本点位时打开；异常点集合按 connection epoch 隔离并在目录变更时剔除已移除/retired 节点，所有点位恢复 Good、来源断开或切换 epoch 后自动恢复；
- `source.data_stale`（`Warning`）：已启用且处于 `Connected / Active / Active / Ready` 且包含活跃变量点位的在线来源，超过滞留阈值（默认 90 秒，基于 `last_data_at`，重连后尚无新样本时基于 `connected_at`）未收到新样本时打开；收到任意新样本或来源断开后自动恢复。

Session 选源及实时样本不持久化。下级密码通过 Windows DPAPI machine scope 加密后才进入数据库；API 只返回 `has_password`，不回传明文。目录、命令终态、管理审计、来源状态事件和告警在瞬时 SQLite 失败后都会保留 dirty 工作并由后台重试；`/api/v1/system` 暴露各类待写数量，`/healthz` 在未恢复前保持不健康。优雅关闭会在停止后台工作后再次尝试刷新这些记录；若持续存储故障超过关闭期限，关闭仍按配置的 deadline 返回错误。

来源状态发生变化时写入 `source_events`，异常条件按 `source_id + kind` 合并为一个打开告警并累计次数；恢复后保留历史行，后续再次发生会新开一行。单条告警确认与静默使用 revision 乐观并发，另提供 `POST /api/v1/alarms/acknowledge-all` 一键确认全部未确认的 `Open` 告警。禁用或删除来源会自动恢复其全部打开告警。运维历史在启动时与每 24 小时按保留期限（默认 90 天）及单表行数上限（默认 100000）清理：`command_audit` 保留全部 `Waiting` 命令，`alarms` 仅对 `Resolved` 已恢复告警施加期限与行数上限，所有 `Open` 未恢复告警无条件保留。
