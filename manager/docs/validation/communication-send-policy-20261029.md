# 通信发送策略与网页配置验证（2026-10-29）

本轮在 `codex/opc-device-groups` 工作树修改源码，保留已有修改，未提交、推送或部署。所有构建和执行测试在 `192.168.10.46` 的隔离目录完成，未在本机构建或运行测试。

后续审查发现“驱动已接受不等于线路发完”的遗漏，本记录中的旧传输桩未覆盖该边界。最新排空、发送后避让及对应测试见[后续修复记录](communication-tx-completion-20261029.md)，不能用本页旧结果代替该项验收。

## 功能与边界

管理网页入口：**下级 OPC → 通信来源 → 运维 → 配置 → 参数显示范围“同步发送”**。保存仍遵守配置校验、revision/CAS与明确重启流程。

| 字段 | 默认值 | 行为 |
| --- | --- | --- |
| `send_on_change` | `false` | 可开启值变化后尽快发送，同时保留周期发送；同值刷新不额外发包。 |
| `missing_input_policy` | `fill_normal` | 未写入或过期字段：Fire补1、温度补0、原始块补定长全零；也可选择`require_complete`暂停整包。 |
| `input_expiry_enabled` | `true` | 可关闭过期检查，继续使用本进程内最近输入；重启仍清空缓存。 |
| `snapshot_max_age_ms` | `15000` | 开启检查时使用的输入有效期。 |
| `send_interval_ms` | `5000` | 无变化时发送最新可用完整包的周期。 |

补齐规则经用户明确确认。补齐只是发送默认值，不表示设备实际正常，不回填OPC输入、不伪造Good质量或客户端写入时间。允许补齐且发送启用时，无任何输入也可组成全默认包。`TransmitStatus`分别报告缺失、过期、补齐数量和`send_ready`；`snapshot_fresh`仍反映实际输入的齐全、新鲜程度。

提前发送仍遵守启动错峰、对方半帧和串口空闲保护。连续变化可以合并，发送途中到达的新值保留给下一包；部分写出失败不从头重发。原子提交仍要求完整39/14项和正确revision，不接受残缺整包。原始诊断整包提交的逐点读回同步补齐，保留其真实输入时间与过期质量。

业务NodeId、类型及四个辅助节点保持不变，两种角色仍各58个节点；未改变采集命令FIFO、ACK或串口参数。

截图复查另外确认并修复了一个真实页面问题：保存成功后立即进入进程页，编辑器卸载使旧草稿未及时清理；返回配置页会误恢复旧草稿并误报文件冲突。现在成功保存后、切页前同步清理与该次保存相符的草稿；保存失败及之后新建的草稿仍保留。增加立即切页重入、失败保留和迟到保存不覆盖新草稿3项回归，并在浏览器明确断言返回配置页后无误恢复/误冲突且可继续编辑。

## 远端结果

隔离根目录：`/home/lenovo/code/rcd_send_policy_20261029_vlCE59`。

| 验证 | 结果与证据 |
| --- | --- |
| 通信程序 `cargo test --locked --all-targets` | 75项通过；`logs/rust-tests.log`。含默认补齐、两种方向、过期检查、严格模式、原子校验、半帧避让、部分写出中更新和同值不多发。 |
| 共享配置表单 `cargo test --offline` | 9项通过；`logs/form-tests.log`。读取不改原文，新默认字段可编辑，错误类型/枚举被拒绝。独立crate没有固定lock，首次`--locked`无法生成lock，改在隔离副本离线生成；不是产品故障。 |
| 前端表单与帮助测试 | 17项通过；`logs/web-final-tests.log`。有效期关闭后禁用期限输入且保留数值，策略下拉中文说明、帮助搜索及使用步骤覆盖。 |
| 保存后返回配置页及既有草稿流程 | 35项通过；`logs/config-return-tests.log`。包含新增3项回归，以及文件/参数草稿、409、离线导出和明确放弃等既有边界。与上行合计52项前端测试。 |
| 前端与程序构建 | `npm run build`、Go管理端构建、Rust二进制及examples构建通过。 |
| 管理端转发测试 | 针对性Synchronization测试通过；真实Rust互操作另行启用并通过，未将默认跳过项计为真实互操作。 |
| 客户端 → Go管理端 → Rust OPC | `TestSynchronizationInputsThroughManagerToRust`通过；`logs/manager-rust-wire-final.log`。核对补齐状态、逐点读写、同值续期、过期和原子恢复，无串口worker。 |
| 成套配置真实互操作 | `TestCommunicateConfigurationSetInterop`通过；`logs/config-interop-final.log`。 |
| 独立Agent真实进程互操作 | `TestCommunicationSafeRestartRealProcess`及2个子场景通过；`logs/agent-interop-final.log`。仅临时程序与回环端口。 |
| 浏览器真实配置流程 | 修复版7组检查通过；`evidence/browser-fixed/result.json`。选择策略→校验→保存→隔离Agent安全重启→确认生效→返回配置页继续编辑；无错误草稿恢复/冲突，换角色后参数保留，串口/任务/发送全程停用；内嵌帮助正常。1366×768流程及1920×1080策略截图留存。 |
| 测试保护规则 | 2项通过；`logs/fixture-safety-tests.log`。区分`input_expiry_enabled`和真正串口/任务/发送开关。 |

实际工具链：Cargo/Rust 1.96.0、Node 24.14.0、Go 1.26.0；本轮不据此宣称另行完成Rust 1.87发布构建验证。

初次联调的两处失败均保留：测试保护把`input_expiry_enabled=true`误匹配为串口启用；浏览器重启后仍在进程页定位配置控件。已修正测试脚本并重跑通过，未放宽对真实串口启用的拒绝规则。

现场46管理端、采集Agent、通信Agent及Semaphore的服务状态、PID和NRestarts前后一致；隔离浏览器创建的服务均已退出。未改现场配置、未发送硬件报文、未重启或升级现场程序，也未接触30、58现场服务。真实设备收发、部署和长时间稳定性不属于本次验收。

本地证据：`artifacts/validation/communication-send-policy-20261029/`。使用说明见[通信程序网页配置](../../../communicate/docs/web-configuration.md)和[OPC客户端说明](../../../communicate/docs/opc-client-guide.md)。
