# 通信变量对外名称改为下划线（2026-11-05）

## 范围

管理端发布 `urn:SerialServer` 中的 `DATA.*`、`RcdSync.*` 通信节点时，将标识中的全部 `.` 替换为 `_`，NodeId、BrowseName 和 DisplayName 一致。例如：

`ns=2;s=DATA.Buildings.91UBH.Fire` → `ns=2;s=DATA_Buildings_91UBH_Fire`。

接收和发送点均适用；类型、访问权限、选源、读写路由不变。内部 NodeKey、下级节点、计算依赖仍使用原名。旧点号 NodeId 不作为别名发布，升级后客户端需重新浏览并更新绑定。

点位浏览、CSV 导出和组内节点清单显示管理端名称；串口诊断明确标注下级 NodeId。帮助中心及通信客户端说明已补充名称区别。

`TransmitSnapshot`、`TransmitStatus` 不变。整包提交 JSON 的 `fields` 键仍是原始点号名称，不是 OPC NodeId，本次不变更整包协议。

发布前检查规范化后的名称冲突，覆盖现存、退役节点以及方法参数节点；冲突不覆盖已有点。

## 46 隔离验证

目录：`/home/lenovo/code/rcd_published_names_20261105_uJXfpE`。

- `go test ./internal/opc ./internal/app ./internal/api ./internal/domain -count=1`：OPC、app、API 通过；domain 初次因未复制契约样例失败。
- 补齐仓库 `contracts/command-tracking/v1` 后，`go test ./internal/domain -count=1` 通过。
- app 测试设置 `RCD_SYNC_FIXTURE`，使用既有隔离 Rust `unit_fixture`，验证管理端下划线节点读写、订阅、原名下级路由、整包提交及 Session 访问权限。仅监听 loopback，不运行串口 worker，不访问现场串口。
- OPC 测试验证旧点号 NodeId 不再发布、通知刷新使用新 NodeId，以及名称冲突在改变已有节点前被拒绝。
- `go test -race ./internal/opc ./internal/app -run 'TestPublishedCommunication|TestReconcileCatalogChangesCommunication|TestSynchronization.*Permission' -count=1` 通过，未报告数据竞争。

日志：`tests.log`、`regression.log`、`domain.log`、`race.log`（上述远端目录）。

本记录不代表现场已部署，不包含浏览器实机验收或真实串口收发验收；本轮未重启或修改现场程序及配置。

## 2026-11-05 发布构建

用户另行授权通过平台升级管理端并暂停控制。30不可达，用户明确暂不升级30；本次目标调整为58、46。

正式版本：`0.6.28-names.20261105.1`；二进制SHA-256：`9302bea5f2d72e24b8f5920512ed884eb67e8e4df49580afdef36debe6508c7f`。沿用基线提交`d4e5abbf6c8a1d73713930cf4ee047e98dbce751`，完整记录脏工作树摘要，不宣称已提交。

正式构建执行前端全量测试、TypeScript/Vite构建、启用帮助资源检查的Go全量测试以及嵌入资源构建，均通过。构建初次被前端回归拦截：7项断言没有等待TanStack Query异步通知后的React渲染，另1项缺少隔离目录的客户端说明文件。补齐文档并将断言改为等待实际界面状态；没有删除断言或放宽业务校验。针对性72项及随后正式构建的全量检查通过。

正式构建记录：远端`build-final.log`、`build-result.json`、`package-result.json`，完整来源清单及身份在相邻`rcd_published_names_20261105_uJXfpE-build/releases/build-3d6b629b35e54d9089027be878d9afe3/manifest.json`。

运维平台包ID：`a1cdabbd7bc1ff55c78c99713d476a13ea6427b78d489052703f238e55115e27`；包SHA-256：`d8c7807db2660098bd62bfefd6167ef3d81cb380acc494c4a90a83d8743829d5`。

58第一次网页升级检查在提交任务前发现巡检过期，没有创建升级操作。原只读巡检107659自11月2日起停留waiting、没有start；通过原生取消接口结束它并创建新巡检110083，保留历史。新巡检成功后再进入平台升级，不绕过检查或改数据库。30旧巡检和业务均不动。

## 现场升级及验收结果

| 主机 | 平台任务 | 结果 | 新管理端PID |
| --- | --- | --- | --- |
| 58 | 110085 | 成功，实际运行版本及SHA与发布包一致 | 2554924 |
| 46 | 110089 | 成功，实际运行版本及SHA与发布包一致 | 2833504 |
| 30 | 无 | 按用户要求暂不升级 | 未检查 |

- 46：54个`DATA_*`业务节点逐个检查NodeId、BrowseName、DisplayName、数据类型与访问级别；原点号NodeId均返回`BadNodeIdUnknown`，54个监控项均收到订阅通知。40个接收点为Good，14个发送输入为`BadWaitingForInitialData`，未伪造首值。
- 发送点合法写入及整包路由由同份源码的隔离Rust→管理端互通测试覆盖。现场只发送带非法IndexRange的写请求，确认返回`BadIndexRangeInvalid`或先被类型校验拒绝的`BadTypeMismatch`；没有成功写入业务值或触发串口发送。不能把此项说成真实设备发送验收。
- 58没有配置通信来源，通信节点数量为0；已验收新版、健康/就绪接口及标准时间节点订阅，不冒充58通信业务点验收。不擅自添加来源。
- 两台网页的点位搜索和下划线说明章节均实际打开，页面异常为0；46点位列表显示下划线名称。保留截图和JSON结果，不声称本轮完成全部页面视觉回归。
- 对比升级前后`/proc`实际映像，变化仅为两个管理端；采集、Agent、46通信程序及通信Agent的PID/SHA均不变。两个管理端`NRestarts=0`。通信Agent升级前已有`NRestarts=486`，本次未增加，不能据此宣称它从未重启。
- 检查09:15起两台管理端应用日志及用户服务journal：应用日志58为2条、46为7条，未见WARN/ERROR；journal未见panic、fatal、OOM或崩溃。此为短窗口检查，不是长期稳定性结论。

远端证据：`platform-upgrade-58-after-inspection/`、`platform-upgrade-46-after-inspection/`、`web-result.json`、`opc-result.log`、`hosts-before.json`、`hosts-after.json`、`journal-58.log`、`journal-46.log`及页面截图。验收工具首次使用未匹配服务器TokenPolicy的客户端默认匿名参数，被拒绝；改为按GetEndpoints选择原有匿名端点后通过，没有改现场认证配置。

部署和验收完成，控制暂停窗口结束。无硬件控制、无配置覆盖、无采集/通信进程重启、无提交推送。30恢复可达后需另行安排升级。

## 2026-11-07 补发30及核验58

用户本次确认暂停控制并授权部署。30恢复连接，58实际运行SHA已与目标版本一致，因此只升级30，不重复重启58。

- 30原只读巡检107658自11月2日停在running，最后输出为传输检查脚本；通过平台原生非强制取消接口结束，保留历史。自动巡检随后恢复成功，未修改平台数据库或重启平台。
- 通过平台原生网页提交管理端升级，任务 **116261**，操作 `428498026be713d370f1d819cc4bc8be25f3623289f42b7afed8651bbecda580`，结果成功。沿用上文已验证的包ID和SHA，未重新构建。
- 30于北京时间12:50:58完成启动，管理端PID266108；58管理端仍为PID2554924。两台实际运行SHA均为 `9302bea5f2d72e24b8f5920512ed884eb67e8e4df49580afdef36debe6508c7f`，管理端NRestarts均为0。
- 两台healthz/readyz正常；浏览器实际打开点位页和帮助中心下划线说明，无页面异常。两台均未配置通信来源，通信业务点为0；OPC连接及标准时间节点订阅通过，不将此结果称为通信业务读写验收。
- 比对前后运行映像：30仅管理端改变，58所有业务进程不变；两台采集和Agent的PID/SHA均不变。没有写入硬件命令或改动业务配置。
- 检查12:44至12:52的应用日志及服务journal，30只有预期停止/启动记录，58无新增记录，未见本窗口崩溃或WARN/ERROR。仅为短窗口验收。

远端证据：`/home/lenovo/code/rcd_manager_deploy_20261107/`（precheck、hosts-after、web-result、opc-result、journal和网页截图）；平台操作证据位于原发布目录 `platform-upgrade-30-after-inspection/`。本次未提交或推送代码。
