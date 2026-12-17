# Windows 部署、配置与 PKI

## 构建单一 EXE

构建机需要：

- Windows PowerShell；
- Go 1.26；
- Node.js 与 npm；
- 能够按 `go.sum` 和 `web/package-lock.json` 获取依赖，或预先准备好的依赖缓存。

进入 `manager/` 目录后执行：

```powershell
Set-Location .\manager
.\build.ps1 `
  -Version '0.1.0' `
  -Commit (git rev-parse --short HEAD) `
  -Output '.\dist\RcdManager.exe'
```

> 说明：`build.ps1` 的相对 `-Output` 路径始终相对于 `manager/` 目录（脚本所在目录）解析，而非仓库根目录或当前工作目录；上述命令默认输出到 `manager\dist\RcdManager.exe`。如需输出到其他位置，请传入绝对路径。

`build.ps1` 的流程是固定的：

1. 在 `manager/web` 执行 `npm ci` 与 `npm test -- --run`；
2. 执行 `npm run build`，生成 `web/dist/index.html` 和带 hash 的静态资源；
3. 在 `CGO_ENABLED=0` 下先执行 `third_party/awcullen-opcua` 的 `go test -count=1 ./ua ./server`，再执行主模块 `go test -count=1 ./...`；
4. 使用 `-trimpath`、`-s -w` 和版本 ldflags 构建 `cmd/rcd-manager`；
5. Go 的 `//go:embed dist/*` 将刚生成的前端打进 EXE。

因此发布 EXE 不依赖外部 Web 文件，也不需要安装 Node.js；Node.js 只在构建阶段使用。仓库里的 `web/dist/embed-placeholder.txt` 只让未构建前端的 clean checkout 可以编译，不能当作可发布 Web。

建议将发布 EXE 放在独立安装目录，例如：

```text
C:\Program Files\RcdManager\RcdManager.exe
```

不要直接从临时构建目录安装服务；Windows 服务记录的是安装命令执行时 EXE 的绝对路径。

## 运行配置

命令行参数优先于环境变量。默认配置：

| 配置 | 默认值 | 环境变量 | 命令行 |
|---|---|---|---|
| 数据目录 | `%ProgramData%\RcdManager` | `RCD_MANAGER_DATA_DIR` | `--data-dir` |
| OPC 监听 | `0.0.0.0:4840` | `RCD_MANAGER_OPC_LISTEN` | `--opc-listen` |
| OPC 广播主机 | 当前主机名 | `RCD_MANAGER_OPC_ADVERTISE_HOST` | `--opc-advertise-host` |
| 上级 Username | `user1` | `RCD_MANAGER_OPC_USERNAME` | `--opc-username` |
| 上级密码 | `pwd` | `RCD_MANAGER_OPC_PASSWORD` | 无，避免进入命令行/服务配置 |
| HTTP 监听 | `0.0.0.0:8080` | `RCD_MANAGER_HTTP_LISTEN` | `--http-listen` |
| HTTP Host 白名单（可选） | 空（允许所有内网 IP/主机名） | `RCD_MANAGER_HTTP_ALLOWED_HOSTS` | `--http-allowed-hosts`（逗号分隔） |
| 下级操作/方法超时 | 5 s | 无 | `--command-timeout` |
| `_Send` pending timeout | 30 s | 无 | `--command-pending-timeout` |
| 优雅关闭超时 | 15 s | 无 | `--shutdown-timeout` |
| 运维历史保留 | 90 天 | `RCD_MANAGER_AUDIT_RETENTION` | `--audit-retention`（Go duration，如 `2160h`） |
| 单表历史行数上限 | 100000（最小 1000） | `RCD_MANAGER_MAX_AUDIT_ROWS` | `--max-audit-rows` |
| 数据更新停滞告警阈值 | `90s`（设为 `0` 禁用） | `RCD_MANAGER_DATA_STALE_THRESHOLD` | `--data-stale-threshold`（Go duration，如 `90s`、`5m`、`0`） |
| 调试日志 | false | `RCD_MANAGER_DEV` | `--dev` |

默认容量是 20 个下级来源和 10 个上级 OPC Session，当前没有公开 flag 修改这两项内置默认值。`DataStaleThreshold`（`--data-stale-threshold` / `RCD_MANAGER_DATA_STALE_THRESHOLD`）控制在线来源 `source.data_stale`（数据更新停滞）告警阈值，采用 Go duration 格式，默认 `90s`；设为 `0` 可禁用 `source.data_stale` 告警（适用于采用 `StatusValue` 订阅语义、稳态无值变化期间长时间空闲无新样本的现场机组）。参数校验要求 `--command-pending-timeout >= --command-timeout`、`--max-audit-rows >= 1000`，且 `--data-stale-threshold` 不得为负数。

`--opc-advertise-host` 必须是上级客户端实际可以解析/访问、并准备写入证书 SAN 的主机名或 IP。监听 `0.0.0.0` 不能直接作为客户端 endpoint host。

`RCD_MANAGER_OPC_PASSWORD` 必须在服务进程可见的系统环境中设置，不能只存在于安装者当前 PowerShell。示例（管理员权限）：

```powershell
setx /M RCD_MANAGER_OPC_PASSWORD "<强密码>"
setx /M RCD_MANAGER_OPC_ADVERTISE_HOST "manager01.example.local"
```

设置系统环境变量后再启动服务。系统环境值对本机管理员可见；它解决的是避免把密码写入服务命令行，并不是机密管理系统。

## 数据目录

默认目录内容：

```text
%ProgramData%\RcdManager\
├─ manager.db
├─ manager.db-wal / manager.db-shm   # 运行中可能存在
├─ logs\
│  ├─ rcd-manager.log
│  └─ rcd-manager.log.1 ... .5
└─ pki\
   ├─ rcd-manager-cert.pem
   └─ rcd-manager-key.pem
```

JSON 日志优先写入文件并尽力镜像到 `stderr`（Windows 服务模式下即使没有有效 `stderr` 句柄也不会阻塞或抑制文件日志）。单个日志超过 10 MiB 时触发轮转，保留最多 5 份备份（`.1` … `.5`）：轮转先把活动日志暂存为 `rcd-manager.log.rotating`，将现有备份依次顺移（`.5 → .6` … `.1 → .2`）并将暂存文件提升为 `.1`，全部成功后才删除溢出的 `.6` 备份；若任一步因 Windows 文件占用（如诊断导出读取日志）失败，已顺移的备份会完整回滚以保护历史备份不丢失，活动日志会重新打开继续追加并在 5 秒冷却后重试轮转。异常退出遗留的 `.rotating` 文件会在下次启动时自动恢复归档。

运维历史在启动时与每 24 小时按保留期限和单表行数上限（`--max-audit-rows`，默认 100000）自动清理：

- `source_events` 与 `management_audit`：清理早于保留期限或超出最新 `MaxAuditRows` 条的旧记录；
- `command_audit`：仅清理非 `Waiting` 的已结束命令，尚未结束的 `Waiting` 命令不会因期限或行数上限被删除；
- `alarms`：持久化连接（`source.connection`）、目录（`source.catalog`）、订阅（`source.subscription`）、来源级点位质量异常（`source.point_quality`，`Warning`）与数据更新停滞（`source.data_stale`，`Warning`，默认 `90s` 无新样本，可通过 `--data-stale-threshold` / `RCD_MANAGER_DATA_STALE_THRESHOLD` 调整或设为 `0` 禁用，适用于稳态 `StatusValue` 空闲机组）5 类运维告警，条件解除或来源禁用/删除后自动恢复；历史清理仅对 `Resolved`（已恢复）告警按保留期限和最多 `MaxAuditRows` 条上限执行，所有 `Open`（未恢复）告警无条件保留且不占用已恢复告警的行数上限。

Web“系统维护”（`/settings`）可查看当前 SQLite、日志、磁盘剩余空间及相关上限。

服务账户必须对数据目录有读取、创建、修改和删除权限。PKI 私钥、SQLite 文件和日志均不应对普通域用户开放。

## 安装与服务生命周期

以管理员身份，从最终安装目录执行：

```powershell
Set-Location 'C:\Program Files\RcdManager'
.\RcdManager.exe service install `
  --data-dir 'C:\ProgramData\RcdManager' `
  --opc-advertise-host 'manager01.example.local'
.\RcdManager.exe service start
```

服务安装信息：

- 服务名：`RcdManager`；
- 显示名：`RCD OPC Manager`；
- 启动类型：Automatic，Delayed Auto Start；
- 安装参数只把 `--data-dir`（绝对路径）和显式传入的命令行 flag 写入服务的 `run ...` 参数，未显式传参的项会继续读取系统环境变量（例如 `RCD_MANAGER_OPC_ADVERTISE_HOST`）；
- 服务在数据库、PKI、初始目录对账以及 HTTP 与上级 OPC UA 监听端口全部绑定就绪前保持 `StartPending`，随后才上报 `Running`；停止、系统关机与 `PreShutdown` 都会触发同一优雅关闭流程。

常用操作：

```powershell
.\RcdManager.exe service stop
.\RcdManager.exe service start
.\RcdManager.exe service uninstall
```

卸载前必须先停止服务。`service uninstall` 只删除 Windows 服务注册，不删除 EXE、数据库、日志或 PKI。

可在安装服务前用前台方式检查配置、端口和证书：

```powershell
.\RcdManager.exe run `
  --data-dir 'C:\ProgramData\RcdManager' `
  --opc-advertise-host 'manager01.example.local'
```

按 Ctrl+C 触发优雅停止。

## 上级 OPC endpoint

默认只公布并接受两种精确组合：

| SecurityPolicy | MessageSecurityMode | User token |
|---|---|---|
| None | None | Anonymous |
| Basic256Sha256 | SignAndEncrypt | Anonymous 或 Username |

安全 endpoint 应作为正常生产连接入口。但当前需求同时保留 None/None Anonymous，而且两种 endpoint 均允许匿名控制写入/Call；这要求网络层严格隔离，详见 [安全边界](../reference/security.md)。

默认兼容用户名/密码为 `user1`/`pwd`，必须在部署前覆盖密码。Username 只在 Basic256Sha256/SignAndEncrypt endpoint 上公布。

## 首次证书与轮换

首次启动时，如果证书和私钥都不存在，程序生成：

- 3072-bit RSA 自签名证书；
- 有效期 5 年；
- Application URI `urn:RcdManager:rcd_manager`；
- ServerAuth 与 ClientAuth EKU；
- SAN 包含 `--opc-advertise-host`、`localhost` 和 `127.0.0.1`。

同一证书/私钥既用于上级 OPC UA Server，也用于连接安全下级时的客户端身份。若只存在证书或只存在私钥，程序拒绝启动，避免悄悄替换身份。

轮换建议：

1. 停止服务；
2. 备份并将证书、私钥两者一起移出 `pki`；
3. 确认新 `--opc-advertise-host` 已配置；
4. 启动服务生成新证书；
5. 在所有上级客户端和要求客户端证书信任的下级服务器更新信任；
6. 完成两种 endpoint 的连接、读写和 Call 验证后再恢复业务。

不要只替换其中一个文件。证书轮换会改变应用身份，未经重新信任的客户端可能中断。

## 备份、恢复与升级

一致性备份的简单做法：

1. 停止服务；
2. 复制整个数据目录，包括 `manager.db`、PKI 和日志；
3. 替换 EXE；
4. 前台运行或启动服务，检查 `/healthz`、`/readyz`、OPC namespace 和来源状态；
5. 通过后再开放上级流量。

下级密码使用 Windows DPAPI machine scope 加密。把 `manager.db` 复制到另一台 Windows 主机后，原密文通常不能解密；迁移机器时必须重新录入下级密码。PKI 私钥本身不经过 DPAPI，必须用文件 ACL 和备份加密保护。

如果在服务运行时做文件级备份，必须同时正确处理 SQLite WAL/SHM；优先停服备份，或使用支持 SQLite online backup 的工具。

升级 EXE 后首次启动时，管理程序除了按 `PRAGMA user_version` 顺序应用版本迁移外，还会对 `command_audit` 执行幂等列检查，自动补齐 `payload_preview`、`response`、`client_name`、`remote_address` 四个命令遥测列，无需手工迁移数据库。

Web“系统维护”（`/settings`）和 `GET /api/v1/configuration` 可随时导出不含密码的配置 JSON。预检与恢复导入通过 REST 接口 `POST /api/v1/configuration/import` 执行（Web 控制台不再提供在线导入表单）；该文件可在任意管理器执行预检（`dry_run=true`），但只允许实际导入到空配置实例。它适合重建组/来源拓扑，不能替代包含目录缓存、审计、DPAPI 密文和 PKI 的完整停服备份。`GET /api/v1/diagnostics` 只包含运行摘要、脱敏配置、近期告警/审计和最多 2 MiB 日志尾部，不包含数据库或密码。
