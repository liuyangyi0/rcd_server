# 串口通信诊断与真实接收验证（2026-10-30）

## 范围和结论

已完成通信程序诊断、管理端只读接口、“串口通信”菜单及帮助说明，串口校验补齐N/O/E/M/S。全部构建、测试和浏览器验收在46执行；本机仅编辑、检查源码和传输证据。初始隔离阶段未部署；随后取得当次授权，通过平台完成46通信程序、管理端更新，见末节。未发送硬件报文。

真实接收与软件隔离验收分开记录：Space下9→2帧校验和解压正常，不等同于1↔9业务点验收。没有放宽CRC、补齐/截断方向报文、启用2号侧点表或伪造Good。

## 真实线路接收

路径：`/home/lenovo/code/rcd_passive_receive_20261030_lSl8za/`。

用户授权在`/dev/ttyWCH14`临时仅接收，随后恢复停用；后续明确使用Space，并确认实际对端是9→2测试数据。临时接收器不包含串口发送路径；操作结束关闭文件描述符、恢复原termios，不改已保存配置。

| 验证 | 实际结果 | 证据 |
| --- | --- | --- |
| 28800/8E1、60秒 | 1500字节；30个50字节接收块；有效CRC/业务帧0 | `evidence/summary.json`、`evidence/received.bin` |
| 偶校验PARMRK诊断、20秒 | 500原始字节、160个校验/帧错误标记；仅为诊断还原，未发布点值 | `marker-diagnostic.json`、`marker-stripped-diagnostic.bin` |
| 28800/8S1、30秒 | 750字节、15帧，15帧CRC和解压均通过，坏CRC为0 | `space-diagnostic.json`、`space-received.bin` |
| 业务方向 | 每帧线上50字节、解压100字节、机组标识9；用户确认9→2 | 仓库黄金帧`communicate/tests/fixtures/unit9-to2-received-20261030.hex` |

现有1→9布局要求1156字节、9→1要求105字节。9→2样本必须保留“业务布局不匹配”，不能据此宣称现有接收业务点已正确赋值。真实串口发送、对方接收及完整9→2字段映射未验收。

## 实现边界

- 通信程序追加Operations v1只读能力`communication_diagnostics`，运行配置和PointStore共同绑定到该进程。三个读取动作不取得配置仓库文件锁、不写文件、不启用串口。
- 最近128条原始收发观察留在有界内存；线上字节、解压载荷各截取最多4096字节，标记截断和滚动移除。进程代次及UInt64字符串序号防止分页跨进程混用，不替代完整审计。
- 在生产FrameDecoder中保留收到的原始帧，区分片段、帧层失败、业务解析失败与成功。有效载荷仍走原业务解析和原子发布路径。
- TX记录在实际写入处固定报文；驱动接受不计完成，只有现有排空及线速保护结束才记录complete。部分写入、超时、取消和接收断开保留uncertain，不自动重投。
- 管理端三个GET接口沿用登录、物理来源、source_revision及epoch校验，并校验下级返回的分页、目标、类型、权限、HEX和长度。不随Session选源，不新增发送/重放入口。
- 菜单包含概览、接收点位、发送输入、原始收发报文、配置与进程；2秒刷新，分页搜索、暂停、复制和下载。错误时保留带时间的缓存警告，旧下级明确提示能力不支持。
- N/O/E/M/S为五个选项，配置保存后仍需明确重启应用。既有ACK、采集命令FIFO、同步最新快照策略和串口时序保持原规则。

## 46隔离软件验收

源码及日志：`/home/lenovo/code/rcd_communication_diagnostics_20261030_PRJ0jz/`。

| 检查 | 结果 | 日志 |
| --- | --- | --- |
| `cargo test --locked --all-targets -j 2`（stable 1.96） | 95项通过，0失败；含真实黄金帧、坏CRC、NUL替换、截断、代次、能力声明及生产stream RX/TX完成/未知回归 | `logs/rust-final.log` |
| `go test ./internal/api ./internal/domain ./internal/opc ./internal/app` | 全部通过 | `logs/go-final.log` |
| `go test -race ./internal/api ./internal/domain ./internal/opc -run 'TestCommunication\|Test.*Operation.*'` | 全部通过，未报告race | `logs/go-race.log` |
| 前端针对性测试 | 19项通过 | `logs/web-final.log` |
| 前端完整测试（maxWorkers=2、minWorkers=1） | 55文件、400项全部通过；首次高并发运行2项旧测试等待超时，分别复跑及限并发全量均通过 | `logs/web-suite-bounded.log`、`logs/web-recheck.log` |
| TypeScript + Vite及管理端嵌入构建 | 通过 | `logs/web-build-final.log`、`logs/manager-build.log` |
| 真实Rust OPC → Go管理端 → 浏览器 | 通过，页面异常0；1366×768、1920×1080无页面横向溢出 | `logs/result.json`、`logs/browser-current.log`及截图 |

浏览器使用两个只监听loopback的临时Rust实例：一个空态，一个将真实9→2黄金帧回放到内存诊断。两者串口、任务和发送均禁用，测试夹具没有SerialTransport、没有硬件发送。实际走通来源切换、串口选择、40个接收点/14个发送输入的类型与权限、分页、原始50字节与解压100字节分开展示、下载、复制、暂停、配置五种校验选项及帮助说明。旧代次409、错误分页400、写请求405和刷新失败缓存提示均已验证。未执行保存配置或进程动作。

完整临时浏览器现场使用`/tmp/rcd-diag-*`独立目录，实际路径见`logs/browser-current.log`；需要的结果、下载及截图已复制到上述持久证据目录的`logs/`，临时服务测试后退出。

## 现场收尾状态

`logs/final-field-state.json`及`logs/current-communication-process.json`：

- 现场通信配置摘要仍为`ce2432b839cdccb0f4053f28ced412edabc58011c4b234e494003845602c999e`，未变化。端口和接收任务均`enabled=false`；已保存校验仍为even，不声称已将现场配置改为space。原文件的`transmit_enabled=true`原样保留，停用的端口/任务阻止实际发送；本轮测试器只接收。
- 管理端PID3759206、采集PID2160188、两Agent及Semaphore均仍存在。本次没有执行其启停或发布。
- 原记录中的通信PID3768033已不是当前进程；当前通信程序PID2029689（17:15:30启动），实际映像SHA仍为`b12e92024cb63fbe842a00c823a4f63eddd1f1c3ae395d5df49bf734ef7ae892`。不能沿用旧PID宣称本轮身份完全未变；本轮开发没有重启它。
- 收尾时WCH14由外部CuteCom（PID2010893）持有，未关闭或争用。临时接收器已退出；后续启用业务通信前需先关闭现场调试工具。system级同名Agent单元inactive不代表用户级Agent停机；实际进程归属用户级`rcd-communicate-agent.service`。
- 本轮没有现场1↔9设备，因此没有宣称真实业务点、实际发送或对方动作验收通过。未提交、未推送、未部署。

## 46正式部署与验收

用户当次确认暂停控制并允许46管理端、通信程序重启，随后再次要求继续部署、修复遇到的问题。通过原生Semaphore网页上传、选择46并由原生Ansible任务安装；未直接复制替换现场二进制。30、58及原采集、两个Agent、Semaphore不升级。

| 组件 | 运行版本 | 成功平台任务 | 实际运行SHA-256 |
| --- | --- | --- | --- |
| 通信程序 | `0.3.2-diag.20261030.1` | `94856` | `033af5c2b813d9c5cdf0e0f8ac59e086f2c4395f24b47c0dacacd6456d086e31` |
| OPC管理端 | `0.6.27-diag.20261030.1` | `94875` | `de986250d78e0de58f37acae36970b872e03c63b3d2deed835699e73278d926a` |

两包源码摘要均为`f5d27886cbde28c72b63fac8e481b54d4b6c069fff65e49fea86ebec0d4c6f89`，基线提交仍为`d4e5abbf6c8a1d73713930cf4ee047e98dbce751`，明确记录未提交工作树。正式构建再次通过Rust95项、前端400项、Go全量测试、Help嵌入校验及正式构建，见`logs/release-*-build.log`。

通信程序先通过现有Agent安全停止，平台确认安装后保持停止；管理端升级后按原事务启动。首次管理端网页尝试停在设备选择页，没有提交发布操作。修复了浏览器验收工具对Vuetify隐藏原生checkbox的可见性等待：仍要求真实disabled守卫解除，再点击可见标签，不绕过平台校验。原失败截图保留在`platform-upgrade-manager-46/`，成功尝试为`platform-upgrade-manager-46-attempt2/`，没有重复发布已接受操作。

验收中发现并发网页操作导致运行串口WCH15与已保存WCH14不同，配置接口正确返回`restart_required=true`；以成套配置revision进行一次受保护重启后确认一致。18:38:43又有`admin@192.168.10.62`的正常网页重启，并应用Space；保留其最新设置，没有改回旧值。这些是有完整作业记录的启停，不是崩溃或Agent自动重启。最终参数为WCH14、28800、8S1，端口和接收任务仍停用。原文件的发送开关为true，但停用串口/任务使`send_ready=false`、`send_wait_reason=port_disabled`；实际串口FD为空、RX/TX计数均零。

现场结果：

- 平台新鲜巡检确认管理端和通信程序运行上述目标版本、实际映像匹配发布包；最终PID分别2144353、2159297。
- 原采集PID2160188、采集Agent2129、通信Agent102053、Semaphore3593及映像未变。两个Agent和管理端`NRestarts=0`；Semaphore原有`NRestarts=3`未增加。
- 浏览器在1366×768及1920×1080验证新菜单、运行状态、40个接收点/14个发送输入的类型与权限、停用报文空态、N/O/E/M/S五种真实配置选项及帮助章节。最终页面显示Space，运行配置与保存文件一致，`restart_required=false`。页面异常及失败资源请求均为0。
- 直接4842和管理4840均通过Browse、Read、Subscribe；保留停用时的`BadOutOfService`，没有写业务点或发送硬件命令。
- 最终healthz/readyz为ok，通信来源Connected、目录Ready；平台没有遗留发布占用。
- 检查本次窗口的完整用户服务journal，未见panic、崩溃、OOM或失败启动。62条WARN/ERROR均来自管理端，受控停止、重连时有下级运维不可用提示；18:38:50后复核未持续新增。通信Agent汇总输出中仍有启动时`BadCommunicationError`握手日志，保留原文；之后两端实际订阅通过，不能把它解释成串口解析失败，也不宣称日志从未出现错误。

远端证据仍在`/home/lenovo/code/rcd_communication_diagnostics_20261030_PRJ0jz/`：两个平台升级目录、`lifecycle-*-result.json`、`platform-device-final.json`、`final-processes.json`、`deployment-log-review-final.json`、`live-browser-final/`及`logs/live-opc.log`。配置的后续网页修改和作业记录单独保留，不把用户修改当作发布器覆盖配置。

已通知结束控制暂停窗口。本次为短窗口上线验收，没有启用真实串口、验证1↔9业务数据/实际发送或开展一小时、过夜长测。未提交或推送。
