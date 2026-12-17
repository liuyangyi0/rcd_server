# 多 Agent 审查修复与隔离验证（2026-10-28）

后续状态：管理端修复已于同日通过运维平台部署30、58、46，见[发布及短时验收](review-deployment-20261028.md)。本记录中的通信迁移/巡检受控脚本修复仍未上线；下文保留隔离阶段证据。

本轮确认的 5 项问题已修复，46 隔离测试通过。**未部署，未更新受控脚本，未重启现场程序，未发送硬件命令。**

工作树为 `rcd_server_device_groups`，分支 `codex/opc-device-groups`，基线提交 `d4e5abbf6c8a1d73713930cf4ee047e98dbce751`。保留此前未提交修改，本轮没有提交或推送。

## 修复内容

| 问题 | 处理 | 回归边界 |
| --- | --- | --- |
| 通信 Agent 启动后、保护记录落盘前中断，下一次发布可能漏查真实进程 | 首次启动前持久记录 `activate_intent` 和固定 Agent guard；发布准入读取固定、root 持有的迁移记录，拒绝未完成或损坏状态。完成迁移后缺 guard 也拒绝通信发布 | 启动后取消、profile 写入失败、完成记录写入失败、禁止重放、旧完成记录兼容、缺失/伪造记录 |
| 默认库存仍检查已停用的旧通信服务 | 识别固定的独立通信 Agent 服务，核实父进程映像后检查其子进程及实际运行摘要；不要求普通巡检账号读取私有迁移记录 | 默认二项库存、运行映像与磁盘版本不同、父身份错误、Agent 不可确认、未迁移旧式服务 |
| 停用中央计算只更新路由，旧目录 Conflict 继续丢弃整来源样本 | 通过 `CommitConfiguration` 先校验路由再持久化；提交重算目录与索引，统一来源状态，并重试持久保存目录 | 同名冲突解除后原始点及同名点恢复更新，心跳不改回 Conflict；独立显式隔离继续保留；数据库和路由校验失败保持原活动配置 |
| 同名变量的写权限取首个来源，选中可写来源仍被拒绝 | 兼容节点公开权限采用并集，各来源原权限保持不变，真正写入继续按 Session 所选来源校验 | 来源排序交换、两个真实上级 OPC Session、只读来源拒写、可写来源正确派发、权限热翻转、全部只读后回收公开写权限 |
| 历史事件量较大时，两分钟超预算后重扫起点，无法到达尾部 | 保留原游标、候选及局部证明，冷却后续扫，不暂停实时命令同步 | 100,200 个前缀事件、暂停期不额外读取、跨时间片保留 Accepted 证据；新增真实缺口、内存丢失、epoch 变化及重启不误清告警 |

保留原有 `prepare → 通信程序停机升级 → activate` 流程：只有严格的 `prepared` 阶段，且确认没有 Agent 文件、数据目录或已加载专用服务时，才允许中间的受控升级。其它未完成阶段继续阻断，不自动重放或猜测结果。

未改变业务 OPC NodeId、类型、方法、端口、安全策略、命令排队、ACK、串口时序、选源或计算路由语义。只读来源的写请求仍会被拒绝。目录发布失败继续沿用已提交状态的后台发布重试机制。

## 验证

所有可执行测试与编译均在 `192.168.10.46` 的独立目录执行：

```text
/home/lenovo/code/rcd_review_fixes_20261028_LUqpyz/
```

| 检查 | 结果 |
| --- | --- |
| 历史补齐专项 `go test ./internal/app -run 'TestCommandHistoryRepair' -count=1` | 通过 |
| 本轮目录权限、双 Session、计算停用及历史补齐回归 | 通过 |
| 管理端 `go test ./...` | 通过 |
| `go test -race ./internal/domain ./internal/app ./internal/opc ./internal/store` | 四包全部通过，无 race 报告 |
| `go build -trimpath -o <隔离目录>/bin/RcdManager ./cmd/rcd-manager` | 通过；仅验证编译，不是平台发布包 |
| 发布脚本最终十模块 unittest | 181 项执行通过 |
| 本次测试覆盖的 39 个 Go/Python 源码文件摘要 | 与本地当前文件逐项一致 |
| `git diff --check` | 通过 |

Python 最终命令在隔离副本 `tools/release/` 下执行：

```sh
/opt/semaphore/venv/bin/python3 -m unittest -v \
  test_communication_binding test_communicate_agent_install \
  test_component_deployment test_inspect_runtime test_release \
  test_deployment test_release_probe test_host_lock \
  test_service_control test_recovery
```

新增关键测试文件：

- `manager/internal/app/command_history_repair_budget_test.go`
- `manager/internal/domain/catalog_permissions_test.go`
- `manager/internal/app/calculation_deactivation_test.go`
- `manager/internal/app/synchronization_permissions_wire_test.go`
- `tools/release/test_communication_binding.py`

另外扩充了通信 Agent 迁移、组件发布及运行版本检查的既有 Python 测试。跨 Agent 静态复核确认了迁移阶段保护、既有升级流程兼容和实际版本检查路径。

OPC 回归只监听临时回环端口，上级使用真实协议 Session，下级为确定性测试替身；迁移和发布故障注入仅操作临时目录及被替换的 systemd/HTTP 调用。没有连接或控制现场串口，不能把这些结果当作真实设备启停、发布或物理通信验收。

源文件一致性核对发现传输后 `release_probe.py` 增加了非阻塞打开保护；重传当前文件后重新执行全部 181 项 Python 检查，并再次核对所有摘要，通过。未使用传输前的测试代替最终源码验证。

本轮未改网页代码，未重新执行前端测试或浏览器验收，也未执行现场一小时或过夜长测。

## 证据与后续上线范围

本地证据目录：`artifacts/validation/review-fixes-20261028/`，包含源码摘要、测试/编译日志、退出状态和验证摘要。源代码、现场配置及凭据不混入证据包。

上线时需更新管理端二进制，以及运维平台使用的受控检查/发布脚本；修复迁移器不意味着需要重新迁移当前已完成接入的 Agent。此记录不授予现场部署或重启权限。
