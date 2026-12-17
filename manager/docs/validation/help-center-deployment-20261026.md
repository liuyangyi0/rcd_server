# 帮助中心扩充版三台平台发布（2026-10-26）

## 范围与发布身份

用户本次明确确认控制暂停并允许按30 → 58 → 46更新三台管理端。本次只发布管理端；采集、Agent、通信程序、Semaphore及受控脚本不在更新范围。

正式版本`0.6.21-help.20261026.1`，发布编号`manager-help-20261026-1`。帮助为22篇、25张真实截图，含[48类功能覆盖复查](help-feature-coverage-20261026.md)补充内容。业务Go/Rust实现未修改。

- 基线提交：`d4e5abbf6c8a1d73713930cf4ee047e98dbce751`；完整Git归档加本轮工作树覆盖，明确标记dirty，未提交或推送。
- Git基线归档SHA-256：`59260d6a13ca1edc8304b8384311c13f3dd414e3ccc1e7d63f66df9b40eb6be5`。
- 工作树覆盖归档SHA-256：`b776429cb854ca390ffcd45053e195537aa2ea4a507c75481e0dafc3af3b8fe7`；完整包含`manager/web`及25图，排除依赖、dist和环境文件。
- 正式二进制SHA-256：`e45850618e6374183c0bfc6587957a5e21e06fc0bd4c6cdd1f61a5ebc4985a32`。
- 发布包SHA-256：`4e50c9845a1cdf1efc16ce2c1e754276f472a618927acddedf959f9ae1e51048`。
- 平台包ID：`15a2bec141398818711f79810151c28b8d6a390d5940081bd48e12951d369253e`。
- 兼容声明：适配器≥1.1.0，manager_db=16，无组件依赖变更；不能把此声明用于不兼容数据库回退。

## 正式构建与平台流程

全部构建在46的独立目录`/home/lenovo/code/rcd_help_deploy_20261026_Y8IHzl`完成。使用仓库现有`release.Release.build`，运行npm ci、376项前端测试、TypeScript/Vite生产构建、启用真实嵌入资源门禁的Go全包测试、trimpath正式构建及运行身份核对，退出码0。源码/依赖逐文件摘要在构建前后保持一致。

标准单组件包仅含程序和公开发布清单。通过现有Semaphore原生网页上传、选择目标、确认本次控制暂停，进入原生队列 → Ansible → 受控发布器。每台只提交一次，失败/未知不自动重投。平台按原流程保留一致性数据库和二进制备份，不恢复旧业务配置，不直接SSH替换程序。

## 发布与实际验收结果

| 主机 | 原生平台任务 | 正式帮助入口 | 帮助/图片 | 来源连接 |
| --- | --- | --- | --- | --- |
| 192.168.10.30 | 76847 | http://192.168.10.30:8087/#/help | 22篇 / 25张 | 3/3 |
| 192.168.10.58 | 76851 | http://192.168.10.58:8087/#/help | 22篇 / 25张 | 3/3 |
| 192.168.10.46 | 76858 | http://192.168.10.46:8087/#/help | 22篇 / 25张 | 4/4 |

三项原任务均成功，实际运行版本和二进制摘要与本包一致，非目标组件运行摘要保持原值。只提交各一次，未重投、未恢复旧二进制或数据库。

- 三台实际浏览器登录后逐篇打开帮助，25张JPEG均解码成功、与本次源码SHA-256一致；原图新标签正常，1366×768及1920×1080无页面横向溢出，页面异常及业务写请求均为0。
- 三个4840入口完成只读Browse/Read/Subscribe：Devices变量5297、5297、5355；标准时间和抽样业务点均有通知。30/58抽样点保留既有BadNoCommunication，46抽样点Good；不将物理坏质量当作软件升级失败，也不宣称全部站点正常。未Write/Call硬件命令。
- healthz和readyz通过，持久化等健康明细全部ok，待处理命令0。来源配置、分组名称/默认源/revision、活动计算revision与hash均与部署前一致；三台均为1907条计算规则，活动revision分别6/14/19。
- 新管理端PID分别3968867、197951、1118165，NRestarts均0。Agent服务PID/重启数未变，46通信及Semaphore也相同；Rust采集PID分别61572、73392、91340，运行时长证明启动早于本次维护窗口，未重启。
- 读取维护窗口内三台systemd journal与管理端应用日志：无崩溃标记，应用记录分别2/2/9条、WARN/ERROR均0，日志覆盖本轮起点。仅为短时部署验收，不是小时/过夜或性能验收。

本次验收完成后已通知用户恢复控制，控制暂停授权结束。后续动作不得沿用本次授权。没有更新或重启采集、Agent、通信程序、Semaphore，不修改端口、安全配置、下级文件或PKI，不清理日志，不提交推送。

证据：`build.log/.exit`、`build-result.json`、`releases/build-d7d2fb33c4684a7bbd330ff40c6cc514/manifest.json`、`package.json`、`platform-upload/`、各`platform-upgrade-<主机>/`、`before/after-processes.json`、`before/after-managers.json`、`live-help-browser/`、`opc-result.json`、`application-log-check.json`、三台journal/application日志和`deployment-summary.json`。凭据只从交互stdin读取，未写入代码、命令行或本记录。

构建源码清单SHA-256：`187f2c68aeaa26d438b32c4cc43dd62f25dacce909b7f036c8d4c5d487b1701d`。平台保留配套事务与回滚证据；本轮没有实施历史恢复。
