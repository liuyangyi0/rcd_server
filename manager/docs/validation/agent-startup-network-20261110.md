# 通信 Agent 开机地址未就绪：调查及修复

## 结论与现场证据

2026-11-10 在 46 只读核查：

- 主机本次启动时间为 16:43:51。通信 Agent 的维护目标和就绪探测地址是本机固定 IP `192.168.10.46:4842`。
- Agent 日志反复报告 `maintenance endpoint must use an explicit local IP and port (acquisition requires loopback)`，然后退出，systemd 按 `RestartSec=5` 重启。
- 同一启动区间，系统 journal 中 Semaphore 报 `listen tcp 192.168.10.46:3000: bind: cannot assign requested address`，直至 16:52:15 仍出现。说明该地址当时确实未就绪，不仅是 Agent 日志文案问题。
- Agent 最后一次相同校验失败为 16:52:16，16:52:21 起运行，检查时主进程 25808、通信子进程 25817；`NRestarts=93` 在检查期间未增加。
- unit 文件和 Agent 二进制修改时间仍为 10 月 27 日。当前服务使用用户级 systemd，`After=network-online.target` 不能替代实际本机 IP 就绪检查。

直接原因是配置校验依赖实时网卡地址，将“本机地址尚未配置”与永久配置错误混为一类。尚未证明网卡地址延迟的更底层原因；本轮不修改主机网络配置。

## 代码修复

- 用独立错误类型识别本机维护地址未就绪或接口枚举暂时失败。
- Agent CLI 在同一个进程内每 2 秒重新检查，首次及每分钟提示一次；收到终止信号可立即退出。
- 等待期间不创建守护状态、不启动下级、不连接该维护地址。
- IP 就绪后继续既有启动流程，保留原有人工停止、维护作业和状态恢复规则。
- 永久配置错误先校验并立即返回，不重试锁、状态、监听器或执行错误，不重放已有作业。
- 每次维护 OPC 连接前再次核实本机地址，防止地址消失后将本地维护请求路由到其它主机。
- 保留采集 Agent 仅允许 loopback 的限制；通信 Agent 仍须使用真正属于本机的明确 IP。

## 测试与执行状态

新增单元回归覆盖：缺少目标地址、同网段其它 IP、目标地址出现、loopback、接口枚举失败、等待取消、日志限频、永久错误拒绝及无状态副作用。

新增 `tools/opc/agent-startup-network-check.py`：必须在 Linux 独立网络命名空间运行，拒绝在主机网络命名空间操作。使用私有测试 IP 和无硬件测试子进程，验证地址延迟、等待取消、同一 Agent PID 恢复、仅启动一次及持久停止状态保留。

连接恢复后，46 隔离目录 `/home/lenovo/code/rcd_agent_startup_20261110` 完成原 Agent 启动补丁的 `go test -race ./internal/processagent ./cmd/rcd-manager`，分别59.397秒、1.016秒通过。这仅覆盖原等待地址补丁。

原启动补丁的验证命令及可选网络命名空间检查：

```sh
gofmt -w cmd/rcd-manager/main.go internal/processagent/config.go internal/processagent/maintenance_peer.go internal/processagent/startup_network*.go
go test -race ./internal/processagent ./cmd/rcd-manager
go build -o ../../RcdAgent-startup-test ./cmd/rcd-manager
sudo unshare --net -- python3 tools/opc/agent-startup-network-check.py /absolute/isolated/path/RcdAgent-startup-test
```

最后一条未执行。用户随后明确要求不再额外测试、直接部署；没有在真实网卡上增删地址或拔网线。

## 扩展：无网卡地址时仍可本机使用

用户进一步指出“等待 IP”不能解决离线使用，本轮增加显式本机连接映射：

- 管理端 `RCD_MANAGER_LOCAL_HOST_IP`：仅匹配本机固定 IP 的下级 OPC、Agent HTTP、统一台账连接转为回环。来源 ID、持久配置、远端来源及目标身份校验不变。
- Agent `RCD_AGENT_LOCAL_HOST_IP`：保留维护地址和历史代次，仅调整实际 OPC/TCP 目标；不能直接改旧维护记录中的地址，否则已保存的停止维护身份会不匹配。
- 通信程序监听改为 `0.0.0.0:4842`，对外公布地址仍为46；串口配置不变。
- Semaphore 监听改为 `0.0.0.0:3000`，保留账号、数据库与外部入口。
- 原采集程序本来已监听 `0.0.0.0:4841`，Agent 维护和日志推送均走回环，不重启或替换。
- 新安装脚本同步使用以上约定，参见[离线本机使用](../guides/local-offline-operation.md)。

新增回归用例已写入源码，但按用户要求未追加执行。最终发布版在46完成编译。不要把前面的 Agent-only race 结果作为扩展改动的测试通过证明。

发布候选：`0.6.29-offline.20261110.1`，二进制 SHA256 `beeccdb1a13b6a0f89eaa091c0cb0ba0a9f609a835187d61dfa8d02b3af43799`。隔离目录保留源码清单、构建身份及发布包摘要。

现场已获当次暂停控制授权，仅46：原生任务129990完成通信 Agent 替换及绑定迁移，通信程序已恢复运行；管理端通过软件包页面提交任务129997。最终状态及平台重启结果另附，不以提交任务代替完成。

### 现场完成结果（19:18—19:20 CST）

- 平台原生任务129990成功，管理端软件升级任务129997成功，平台监听生效任务130004成功。发布包 ID：`f80dc53e8e5b77e0e22a196195ae31000cb484437d83988d68328d45253a9af6`。
- 管理端PID116359、通信Agent PID113939，实际运行映像均为上述SHA256，`NRestarts=0`。通信子进程PID113950已恢复运行，通信二进制未替换。
- 原采集Agent PID2046、采集进程PID2233保持未重启。
- Semaphore PID117720，19:17:44按平台任务安排重启，日志确认 `Interface 0.0.0.0`，本机3000返回HTTP200。
- 管理端与本机4841、4842、8090、8092的实际TCP连接均为回环。管理端健康接口正常；`rcd-46`、`communicate-46` 均Connected/Active/Active。
- 逐字比较通信配置，唯一变化为 `[opc].bind_ip` 从46固定IP改为`0.0.0.0`；串口、角色、波特率、校验、收发开关均保留。
- 重启后的管理端和通信Agent journal未匹配到panic、fatal、绑定地址不存在或启动失败。
- 30来源提示 `no route to host`，58来源连接正常。本次不部署或调整这两台，不把远端断开转接成本机。
- 未执行断开现场网卡或无网络整机重启验收；按用户要求不追加完整测试。已明确通知可恢复控制。

证据位于上述46隔离目录：`postdeploy-processes.json`、`postdeploy-sources.json`、`installed-migration-scripts.json`、`platform-upgrade/`、`offline-native-task.json`、`offline-platform-task.json`及本轮journal。备份与持久操作记录位于通信运行目录下`offline-local-20261110-1-backup/`、`offline-local-20261110-1.json`，未删除维护状态或历史审计。
