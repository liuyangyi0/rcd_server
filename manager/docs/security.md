# 安全边界

## 部署假设

本程序按“受信任、隔离的工业内网”设计，不是可直接暴露到办公网、互联网或不受信任租户网络的多用户管理平台。部署至少需要：

- Windows 防火墙仅允许明确的上级 OPC 客户端、下级 OPC 服务器和运维终端；
- VLAN/ACL 隔离 4840 和 8080；
- 限制本机管理员和数据目录 ACL；
- 记录并审阅配置、命令和系统日志；
- 在发布前替换默认上级 OPC 密码。

为适配现场隔离内网运维，本程序默认遵循以下直连约定：

- **HTTP 内网直连默认放行**：`--http-allowed-hosts` / `RCD_MANAGER_HTTP_ALLOWED_HOSTS` 默认为空，允许通过任意内网 IP 或主机名直连 HTTP 管理端而不阻断；仅当现场希望限制可接受的 `Host` 头时，才显式配置逗号分隔白名单（未命中返回 HTTP 403）；
- **OPC UA 内网直连写入按设计支持**：上级 OPC UA 客户端通过内网直连写 `<port>_Send`、调用 `<port>_SendCommand`、修改组 `DefaultSourceId` 及 Session `SelectedSourceId` 属于正常设计功能。

## 已有保护

- 上级 OPC Secure endpoint 使用 Basic256Sha256/SignAndEncrypt；
- endpoint policy/mode 是精确白名单，未公布的组合会被拒绝；
- 下级密码在 Windows 上使用 DPAPI `CRYPTPROTECT_LOCAL_MACHINE` 加密保存；
- REST 不回传下级密码明文，只返回 `has_password`；更新来源（`PUT /api/v1/sources/{id}`）与保存前草稿探测（`POST /api/v1/sources/probe`）共用防凭据误发护栏——当用户名变更、目标 `host:port` 变更或安全策略/模式降级时，省略 `password` 不会复用已保存密文；
- 浏览器写请求进行同源/CSRF 检查（校验 `Sec-Fetch-Site`、`Origin` 或回退 `Referer` 与当前请求的 scheme/host 一致，对简单表单 `Content-Type` 要求 `X-RCD-Request`），后端不开放 CORS；
- 支持可选的 `--http-allowed-hosts` / `RCD_MANAGER_HTTP_ALLOWED_HOSTS` `Host` 白名单（默认为空，不阻断内网 IP/主机名直连）；
- HTTP 响应设置 `X-Frame-Options: DENY`、`Content-Security-Policy`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: same-origin`；CSV 导出对公式触发前缀进行转义；
- REST 修改与控制操作使用 revision/`If-Match`（批量切源 `PUT /api/v1/groups/{id}/switch` 支持可选 `If-Match`），避免无意覆盖并发变更；
- SQLite 使用外键和事务；配置、命令写入管理/命令审计；
- Web 静态资源内嵌，运行时不从 CDN 加载代码；Web 界面精简为 4 页工业工作台（`/`、`/points`、`/operations`、`/settings`），移除了浏览器端本地操作者名称覆写（Web 写操作默认按 `web@<remote-ip>` 记录审计）、前端 JSON 导入表单及告警静默控件，减少非认证界面带来的安全错觉与误操作面。

## 明确不提供的保护

以下限制是当前实现/需求的组成部分，不能在部署说明中淡化：

- Web/REST 没有登录、token、RBAC 或 API key；后端为脚本保留的可选 `X-RCD-Operator` 请求头仅用于内网审计标注，不是身份认证；
- HTTP 默认是明文 `0.0.0.0:8080`，程序内没有 HTTPS 终止，也不读取或信任 `X-Forwarded-Proto`；
- 不含请求级速率限制；
- None/None OPC endpoint 允许 Anonymous；
- Basic256Sha256/SignAndEncrypt endpoint 也允许 Anonymous；
- 匿名 OPC Session 拥有 Browse、Read、Write 和 Call 权限（支持内网直连控制写入 `_Send`、`_SendCommand` 与管理节点 `DefaultSourceId` / `SelectedSourceId`）；
- 上级服务端当前使用宽松的客户端证书校验设置，没有在本程序中实现受信任客户端证书白名单；
- 同源检查只约束正常浏览器语义。脚本、恶意主机或既不带 `Origin`/`Referer` 也不触发跨站 `Sec-Fetch-Site`/无 `X-RCD-Request` 简单表单规则的客户端仍可写；
- DPAPI machine scope 保护静态数据库密文，但同机高权限主体以及正在运行的服务仍能解密；
- 默认兼容凭据 `user1`/`pwd` 是公开弱默认值；
- 程序没有高可用、审计远传、防篡改日志或独立安全监控。

因此，“关闭跨域”和“使用安全 OPC endpoint”都不等于完成身份认证。若网络环境不能满足隔离假设，应先在外部增加网络准入、VPN 或经正确配置的反向代理身份认证/HTTPS 等正式控制，再部署本程序；不要把 8080/4840 直接映射到互联网。

## 端口建议

| 方向 | 端口 | 建议规则 |
|---|---:|---|
| 上级客户端 → 管理程序 | TCP 4840 | 仅允许已登记上级 OPC 主机 |
| 运维终端 → 管理程序 | TCP 8080 | 仅允许运维网段；不允许互联网/访客网 |
| 管理程序 → 下级 OPC | 下级 endpoint 端口 | 仅允许已配置的下级 IP/端口 |

## HTTPS 反向代理注意事项

由于后端 HTTP 服务仅监听明文 HTTP（`r.TLS == nil`）且不信任 `X-Forwarded-Proto`，同源检查始终要求写请求的 `Origin`（若无 `Origin` 则检查 `Referer`）为 `http://<r.Host>`。**若 HTTPS 反向代理把浏览器的原始 `Origin: https://...`（或 `Referer: https://...`）原样透传给明文 HTTP 后端，所有浏览器写请求都会因 scheme 不匹配被后端以 `403 cross_origin_write` 拒绝。**

若现场确需通过 HTTPS 反向代理访问 Web，代理必须同时满足：

1. 在代理层完成 HTTPS 终止、身份认证以及对客户端原始 `Origin` / `Referer` / `Sec-Fetch-Site` 的同源与 CSRF 校验；
2. 转发已通过校验的写请求到明文 HTTP 后端时，将 `Origin`（以及 `Origin` 缺失时的 `Referer`）的 scheme 规范化改写为 `http` 且 host 与转发给后端的 `Host` 头保持完全一致（例如 `Origin: http://<upstream-host>`）；不要在跳过代理校验的情况下直接剥离 `Origin`/`Referer`；
3. 若后端启用了 `--http-allowed-hosts` / `RCD_MANAGER_HTTP_ALLOWED_HOSTS`，转发给后端的 `Host` 必须包含在白名单中；
4. 对 `/api/v1/events` SSE 接口关闭响应缓冲并允许长连接；
5. 上线前必须实际验证代理链路下的读、写（POST/PUT/DELETE）和 SSE 行为。

## 密钥和凭据运维

- `pki/rcd-manager-key.pem`：用 Windows ACL 限制到服务账户和管理员；备份时加密；
- `manager.db`：包含 DPAPI 密文、目录和审计，仍按敏感数据保护；
- `RCD_MANAGER_OPC_PASSWORD`：设置为机器级环境变量时，对本机管理员可见；定期轮换；
- 下级密码：通过 Web/REST 更新后不再从 API 取回；应保存在正式密码库中；
- 日志：当前实现避免主动记录密码，但 endpoint、来源 ID、错误和操作目标可能属于敏感运行信息。

## 威胁检查清单

- [ ] 4840 和 8080 的入站规则使用明确源地址，而非 Any；
- [ ] 管理主机没有通往互联网的端口映射；
- [ ] 默认 `pwd` 已替换；
- [ ] 上级客户端优先使用 Basic256Sha256/SignAndEncrypt；
- [ ] 已评估 Anonymous Write/Call 是否符合现场风险接受；
- [ ] 数据目录和安装目录 ACL 已核对；
- [ ] 证书指纹、有效期和 SAN 已登记；
- [ ] 数据库/PKI 备份已加密并完成恢复演练；
- [ ] 非浏览器 REST 调用方受网络和主机身份控制；
- [ ] 发布验证结果和例外批准已归档。

