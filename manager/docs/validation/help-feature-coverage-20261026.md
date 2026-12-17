# 帮助中心功能覆盖审查（2026-10-26）

> 本文记录发布前的内容审查。审查版随后已部署到三台管理端，实际任务和验证结果见[部署记录](help-center-deployment-20261026.md)。

## 审查结论与范围

上一轮22篇说明已覆盖主要任务，但二级操作仍有遗漏。本轮按实际React页面/抽屉、管理端OPC节点、Rust通信配置实现及定制Semaphore页面核对，补充对应章节，保留旧主题与截图位置。

“有说明”指已有面向使用人员的入口、步骤、结果解释或明确能力边界；不表示本次重新执行了启停、升级、设备命令和真实串口收发。未修改业务代码、未发布、未重启现场。源码基线`d4e5abb`加本轮未提交文档/UI修改。

本索引覆盖本项目自研的日常操作功能。原生Semaphore高级用户、项目权限、凭据、库存、仓库和计划保留官方界面，本帮助说明入口与职责，**不声称逐字段替代整个上游平台手册**。REST逐字段契约、安装服务命令、发布包构建仍以仓库的专门参考文档为准，不包装成普通网页按钮。

## 页面与流程对照

主题链接格式为`/#/help?topic=<下表ID>`，搜索可定位具体章节。

| 实际功能 | 已覆盖的操作与边界 | 帮助主题ID | 核对的源码 |
| --- | --- | --- | --- |
| 入口、软件关系 | 3个独立管理端；数据/Agent启停/发布三条链路；固定身份、显示名与IP | getting-started、relationships | `AppShell.tsx`、`RelationshipDiagram.tsx`、`FleetStatus.tsx` |
| 登录与账户 | 登录、改密、退出、失效草稿、首次随机凭据、离线恢复边界 | system-settings | `AuthGate.tsx`、`api/web_auth.go` |
| 运行总览 | 服务与来源、质量与目录、路由偏差、最近命令/告警、首次配置 | overview-points、groups-sources | `OverviewPage.tsx`、`SetupWizard.tsx` |
| 免登录数据流 | 管线/矩阵、组选页、来源/串口/站点详情、动画暂停、全屏、真实计数/过期 | flow-monitor | `FlowPage.tsx`、`features/flow/*` |
| 分组维护 | 新建/编辑名称/删除限制；稳定ID不随显示名变化 | groups-sources | `GroupsPage.tsx`、`GroupFormModal.tsx` |
| 手动选源 | 当前会话确认、整组切换、组默认源、Session路由对照、在线/结束边界 | selection | `GroupDetailDrawer.tsx`、`SourceSwitchDialog.tsx` |
| OPC选源与目录 | MemberSourceIds不是健康名单；SelectSource的UInt64 CAS；DefaultSourceId全局写及版本边界；PointNodeIds与CatalogRevision | selection | `opc/upstream_nodes.go`、`opc/upstream_selection.go` |
| 自动切源 | 候选健康、时间与冷却；组/默认源/Session三种开关；不自动回切；占用保护 | redundancy | `RedundancyDialog.tsx`、`opc/redundancy.go` |
| 差异告警 | 容差、时间偏差、持续确认、跳过条件及Unknown；不因差异自动切源 | redundancy、alarms-audit | `RedundancyDialog.tsx`、`guides/redundancy.md`对应实现 |
| 来源维护 | 新增/编辑/启用连接、密码保留/清除、删除与缓存目录限制 | groups-sources | `SourcesPage.tsx`、`SourceFormModal.tsx` |
| 来源诊断 | 独立连接测试、分阶段结果、重连发现、刷新和冲突详情的区别 | groups-sources | `SourceDiagnosticsModal.tsx`、`SourcesPage.tsx` |
| 设备映射 | 下拉归组、默认归属、孤立绑定、共享命令；全管理端无在线Session、无相关命令、默认源限制 | groups-sources | `SourceTopologyDrawer.tsx`、`app/api_service.go`的`UpdateSource` |
| 点位浏览 | 默认/Session/来源样本路由；目录成员/串口/设备筛选；Method计数；质量及分页/导出 | overview-points | `PointsPage.tsx` |
| 双来源对比 | 同组同并集分页、禁用质量筛选、比较值/质量/存在性、仅左侧导出 | overview-points | `PointsPage.tsx`的`samePointValue`、`exportParams` |
| 采集开关 | 串口启用、站点读取、期望/已应用/实际打开；停读不是控制安全锁 | acquisition | `AcquisitionTab.tsx` |
| 参数配置 | 常用/分类/搜索、原文、读取/重试/间隔/校验/发送保护、下级与管理端周期区别 | acquisition、configuration | `ConfigParameters.tsx`、`src/config.rs`、`src/serial/worker.rs` |
| 文件保存 | 修改/校验/保存/应用；配置结构错误阻断、点位越界警告非阻断；revision冲突 | configuration | `ConfigurationTab.tsx`、`src/operations/files.rs` |
| 导入与备份 | 当前草稿/读取基线下载、本地导入、自动备份、保留/放弃草稿及完整配置应用 | configuration | `ConfigurationTab.tsx` |
| Agent与生命周期 | 真实实例绑定、运行身份、启动/停止/重启、持久人为停止、维护占用、原作业核对 | configuration、relationships | `ProcessTab.tsx`、`ProcessAgentIdentity.tsx`、`ProcessMaintenanceNotice.tsx` |
| 配置重启核对 | 保存revision预检、重启应用全部磁盘配置、active_revision再确认、未知不重复执行 | configuration | `ProcessTab.tsx`的`verifyConfiguration` |
| 物理命令 | `_Send` FIFO、64容量、等值多次写入、总期限、间隔、ACK、同步Method忙时拒绝 | commands、acquisition | `CommandsPage.tsx`、`app/command_routing.go`、串口命令实现 |
| 逻辑组命令 | Send/SendCommand签名、地址唯一归属、CommandResult内容及Good含义 | commands | `opc/upstream_group_commands.go`、`app/command_routing.go` |
| 命令过程与明细 | 查询/筛选/导出、独立审计、迟到ACK、未知/缺口、普通日志补发明细区别 | commands、logging | `CommandTraceDrawer.tsx`、`CommandAuditHealth.tsx`、`SerialCommandAttempts.tsx` |
| 计算结果 | 共享默认路由、来源断线输入0、执行路径质量、常量/IF、搜索/分页/导出/依赖 | calculations、calculation-rules | `CalculationsPage.tsx`、`StateDependencies.tsx` |
| 计算配置 | 文件/下级导入、分段草稿、校验、激活、类型/长度/DAG约束、删除与待重启 | calculations、calculation-rules | `CalculationEditor.tsx`、计算配置实现 |
| 历史恢复 | 明确确认后服务端复制、校验并激活，不只是载入草稿；类型变化可待重启 | calculation-rules | `CalculationsPage.tsx`的`VersionsTab`、`api/calculations.go` |
| 下级计算模式 | local/manager/unsupported、运行/已保存、hash、批量逐行结果、独立重启 | calculation-rules | `CalculationsPage.tsx`的`LowerModesTab` |
| 状态输入 | 数字开头名、fixed/group_default、站点映射、0–5、同名UInt32输出、公式使用、过期/删除 | state-inputs | `StateInputsTab.tsx`、`calculation-state-inputs`实现 |
| 模块版本 | 国产/俄供/未知、单站和批量类型/查询、原始值、失败旧值、离线缓存、只读OPC | versions-logs | `DeviceVersionsPage.tsx`、站点版本与OPC树实现 |
| 集中日志 | 来源/时间/等级/端口/站点筛选、最新、分页、当前页导出、缺失与缓存解释 | logging | `LowerLogsPage.tsx` |
| 本机及守护日志 | 下级文件按字节分页、64 KiB、尾部5秒/最多5分钟、轮转；Agent stdout/stderr | logging | `LogsTab.tsx`、`ProcessTab.tsx` |
| 日志等级 | 查看筛选与写配置分开、运行/已保存、重启、RUST_LOG覆盖 | logging | `SourceLoggingControl`及日志配置实现 |
| 告警与审计 | 告警/历史/管理审计、确认/静默/恢复区别、质量关注项、占用/审计降级 | alarms-audit | `OperationsPage.tsx` |
| 系统信息 | 软件实际版本、离线缓存、服务接口、参数队列、证书只读、存储保留、健康/Prometheus | system-settings、connect | `SettingsPage.tsx`、`SoftwareVersions.tsx`、`opc/upstream_nodes.go` |
| 配置恢复与诊断包 | JSON不含秘密/完整数据；空管理端导入；自动策略恢复关闭；计算与PKI另备份 | system-settings | `app/system_service.go`的`ExportConfiguration/ImportConfiguration` |
| 统一机器台账 | 平台地址与身份、60秒同步、缓存及占用、软件检查快照/平台跳转 | system-settings、platform | `FleetStatus.tsx`、`MachineBinding.vue` |
| 通信OPC读写 | 原始DATA.*名/类型/Fire编号、逐点续期、完整39项原子快照及状态 | communication | `communicate/docs/opc-client-guide.md`、`communicate/src/opc.rs` |
| 通信角色与时序 | 1号/9号两侧协议与点表不同；刷新、快照超时、串口周期/避让、停用边界 | communication | `communicate/examples/unit*-receiver.toml`、`synchronization.rs` |
| 通信成套配置 | configuration-set.toml联合视图、两份校验/CAS/备份、实例/路径不变、启动事务恢复 | communication | `communicate/src/operations/config_set.rs` |
| 平台主机接入 | SSH/sudo凭据、主机公钥确认、接入预检、固定IP、原接入记录 | platform-hosts | 定制`HostEnrollment.vue` |
| 首装与新增种类 | 既有/空白主机、Linux单ELF、固定服务、首装保持停止、未知不能当未安装 | platform-hosts | 定制`SoftwareDefinitions.vue`、`HostEnrollment.vue` |
| 主机资源 | CPU/内存/磁盘/网络、60秒检查、180秒过期、失败旧值、刷新不等于检查 | platform、system-settings | 定制`HostStatus.vue`、`Devices.vue` |
| 软件包 | 四内置/自定义种类、上传256 MiB校验、重复身份、下载、启停用与权限 | platform、platform-hosts | 定制`Packages.vue` |
| 升级与恢复 | 向导、30→58→46串行、兼容历史、新任务、保留配置/数据、未知与安全恢复边界 | platform | 定制`ReleaseWizard.vue`、`ComponentHistory.vue` |
| 发布任务控制 | 原任务日志、各台阶段、排队取消、执行后不能强停、补查原事务 | platform | 定制`Operations.vue` |
| 服务操作 | 平台管管理端；Agent异常恢复；自定义固定服务SIGTERM，不能假装设备排空 | platform、platform-hosts | 定制`ServiceControl.vue` |
| 高级管理 | 原生登录/权限/凭据/库存/仓库/计划入口；不复制第二套发布后台 | platform | Semaphore原生界面及定制侧导航 |
| 帮助自身 | 全文/章节搜索、6任务入口、分类、旧链接、窄屏下拉、复制/打印、25张带日期原图 | getting-started及帮助页面 | `HelpCenter.tsx`、`screenshots.ts` |

上表的React文件位于`manager/web/src/`；Go包路径相对`manager/internal/`；定制Vue位于`tools/ansible/semaphore/custom/files/web/src/views/rcd/`。功能归组用于阅读，不以表格行数充当验收用例数。

## 纠正的说明与尚未具备的能力

- 纠正计算历史恢复“先载入草稿再手工激活”的歧义，实际按钮明确确认后由服务端完成复制、校验及激活；待重启仍单独判断。
- 通信程序README仍有旧“生成配置草稿”步骤，改为当前自动合并参数后的校验、保存。
- 通信成套配置已经实现，不能再把角色/任务/点表联合修改描述为逐文件盲保存。
- 通信串口真实双机收发未因本次文档测试获得验收；9→2布局未注册，运行中的通信程序没有采集Agent安全排空能力。这些明确写能力边界，不伪装成可用按钮。
- 不把独立管理端当高可用主备，不把网卡up、Web健康、OPC连接、Write Good、完整写出、ACK或动画互相替代。

## 参考入口与验证

- 开发接口：[REST/SSE参考](../reference/rest-api.md)、[OPC架构](../reference/architecture.md)。
- 软件构建：[标准包工具](../../../tools/release/README.md)、[包契约](../../../contracts/release-package/README.md)。
- 服务安装：[Linux](../deployment/linux-autostart.md)、[Windows](../deployment/windows-deployment.md)。
- 本轮帮助页面与图片验证沿用[扩充记录](help-center-20261026.md)的46隔离目录，审查后结果追加其中。测试菜单覆盖会读取实际`AppShell.tsx`，并检查帮助链接覆盖全部业务菜单及补充章节，防止只增加菜单却没有说明。

本轮未重新验证真实设备控制、软件安装恢复或全部第三方高级管理功能；它们不属于“说明内容已补齐”的执行证据。
