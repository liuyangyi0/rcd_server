# RCD OPC Manager

`manager/` 是与现有 Rust 采集程序并列的独立 Go 模块。它同时扮演两种角色：

- 作为 OPC UA Client 连接多台下级 RCD 程序，发现并订阅 `urn:SerialServer` 点表；
- 作为 OPC UA Server 向上级客户端提供旧点表兼容视图，以及按 OPC Session 隔离的选源管理视图。

管理 Web、REST/SSE、OPC UA Server 和下级连接监督器运行在同一进程内。前端构建产物通过 `go:embed` 打进最终 EXE；SQLite 只保存配置、目录和审计，实时值留在内存。

面向现场运维，内嵌 Web 控制台采用精简的 **4 页工业工作台** 架构：

- **网关与选源**（`/`）：查看运行总览、维护分组与下级 OPC 来源、执行保存前草稿连接测试与已保存来源探测、重连扫描、查看在线 OPC Session 及原子批量切源（默认源与全部或指定 Session）；
- **点位浏览**（`/points`）：按组默认源、指定 Session 或指定来源只读查看实时点位样本（含质量与时间戳）并导出 CSV；
- **告警与记录**（`/operations`）：查看持久运维告警（含连接、目录、订阅、点位质量 `source.point_quality` 与数据更新停滞 `source.data_stale` 告警，支持单条与一键批量确认）、来源状态历史、命令审计（含客户端、负载预览与响应及 CSV 导出）及管理操作审计；
- **系统维护**（`/settings`）：查看运行参数、证书有效期、磁盘与进程队列状态、Prometheus 指标入口、不含密码的配置 JSON 备份导出与脱敏诊断包下载。

旧版入口路径 `/groups`、`/sources`、`/commands` 会自动重定向至对应工作台页面。为降低误操作并贴合隔离内网定位，Web 端已移除浏览器本地操作者名称覆盖（Web 写操作统一记录为 `web@<remote-ip>`）、双来源对比、前端 JSON 导入表单及告警静默控件；上述全部运维能力都不会启用自动故障转移。

## 快速开始

开发机需要 Go 1.26、Node.js/npm 和 PowerShell。Windows 发布构建：

```powershell
Set-Location .\manager
.\build.ps1 -Version 0.1.0 -Commit (git rev-parse --short HEAD)
```

脚本依次执行前端 `npm ci`、`npm test -- --run`、`npm run build`，再在 `CGO_ENABLED=0` 下先执行 `third_party/awcullen-opcua` 的 `go test -count=1 ./ua ./server`，然后执行主模块 `go test -count=1 ./...` 和 Go 发布构建，默认生成：

```text
manager\dist\RcdManager.exe
```

前台启动：

```powershell
$env:RCD_MANAGER_OPC_PASSWORD = '<请设置强密码>'
.\dist\RcdManager.exe run --opc-advertise-host manager01
```

默认地址如下：

- OPC UA：监听 `0.0.0.0:4840`，对外地址 `opc.tcp://<opc-advertise-host>:4840`（按设计支持内网直连业务写命令与选源管理写入）；
- Web/REST/SSE：监听 `0.0.0.0:8080`（`http://<主机>:8080`）；`--http-allowed-hosts` / `RCD_MANAGER_HTTP_ALLOWED_HOSTS` 默认为空，允许任意内网 IP 或主机名直连访问，按需可启用可选 `Host` 白名单；
- 数据目录：`%ProgramData%\RcdManager\`；
- 数据库：`manager.db`；日志：`logs\rcd-manager.log`；PKI：`pki\`；运维历史默认保留 90 天、单表上限 100000 行（`--audit-retention` / `--max-audit-rows`）。

首次运行数据库为空。先在 Web 或 REST 中创建分组，再创建下级来源；来源完成首次目录发现并进入 `Ready` 后，才能设置为默认源。使用缓存目录离线启动时，来源状态为 `Cached`，仍可被选择。

Web 首页（“网关与选源”）会在空配置时引导创建首个分组与下级来源；新增或编辑来源时可先执行保存前连接测试，日常排障也可对已保存来源执行连接测试或“重连扫描”。管理程序的每次下级重连都会重新读取 NamespaceArray、浏览目录并重建订阅，且不会改变默认源或在线 Session 的选择。在“系统维护”导出的配置备份 JSON 不包含密码；如需恢复拓扑，可通过 REST 接口 `POST /api/v1/configuration/import` 在任意实例预检，实际导入仅允许在空管理器中执行。

## Windows 服务

在管理员 PowerShell 中执行：

```powershell
.\RcdManager.exe service install --opc-advertise-host manager01
.\RcdManager.exe service start
.\RcdManager.exe service stop
.\RcdManager.exe service uninstall
```

服务名为 `RcdManager`，显示名为 `RCD OPC Manager`，安装为延迟自动启动。`service install` 仅将 `--data-dir` 绝对路径与显式传入的命令行参数写入服务配置，未显式传参的项继续读取机器级环境变量（如 `RCD_MANAGER_OPC_PASSWORD`、`RCD_MANAGER_OPC_ADVERTISE_HOST`）；服务在数据库、PKI 及 HTTP/OPC UA 监听端口绑定就绪前保持 `StartPending`。完整部署、升级、备份和证书说明见 [Windows 部署、配置与 PKI](docs/windows-deployment.md)。

## 文档

- [架构与 OPC 行为](docs/architecture.md)
- [REST 与 SSE 接口](docs/rest-api.md)
- [Windows 部署、配置与 PKI](docs/windows-deployment.md)
- [安全边界](docs/security.md)
- [验证命令与发布验收](docs/validation.md)

## 当前真实性边界

仓库内自动测试已经覆盖：两种上级安全端点和匿名/用户名身份、Browse/Read/Write/Call、双 Session 选源隔离、固定命名空间、旧点表黄金元数据、目录冲突与热增删、命令锁和 epoch、SQLite 恢复、REST/SSE 以及浏览器端主要流程。发布脚本也会从生产前端资源生成单一 EXE。具体执行口径见 [验证文档](docs/validation.md)。

仓库内还使用当前 Rust 项目完成了本地真实互操作：None/None + Anonymous、Basic256Sha256/SignAndEncrypt + Anonymous/Username 均已完成发现、Browse、Read/Subscribe、Write/Call 和断线重订阅；详细限制见验证文档。该结果仍不能代替目标环境验收。当前不得宣称以下项目已经通过：

- 目标现场证书链、Namespace index 变化和 SecureChannel 原 Session 重附着的完整互操作矩阵；
- 从现场版本 Rust 下级导出的点表与仓库黄金约束之间的逐项差异审批；
- 20×约 5300 下级点、10 个上级全量订阅客户端下的 P95 ≤ 500 ms 压测；
- 1 小时稳定性、24 小时 soak、0%/1%/100% 变化率和切源 5300 点突发；
- 目标 Windows 主机上的服务安装、重启自启、备份恢复和防火墙/VLAN 验证。

以上项目必须按验证文档在目标环境执行并保存结果后，才可以对外声明通过。
