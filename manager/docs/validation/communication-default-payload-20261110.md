# 1→9 历史接收载荷作为发送默认值

2026-11-10，用户明确要求“按照收到的数据发出去1→9的，作为默认数据”。本轮修改源码并在46隔离验证，没有部署、重启、修改现场配置或新增物理串口发送。

## 实现

- `communicate/src/defaults/unit1-to9.bin` 固化2026-10-30有效接收帧的完整1156字节解压载荷。SHA-256：`927d304d9363a4afc492b99b9c2161b520afa7540b8878fcf612904ae4660270`。
- 仅1→9的默认补齐改用模板；保留 `fill_normal` 配置值。有效客户端输入覆盖对应字段；过期检查启用时过期字段恢复模板。严格齐全模式不补齐；原子提交仍要求完整快照。
- 保留HW内部数据、泵站字节、32个故障楼宇编码和3个未知楼宇编码，不转换成全正常数据。模板不自动跟随实时接收，不推测修改内部日期或计数。发送重新压缩、计算长度和CRC。
- 9→1默认数据不变。补齐不伪造OPC输入值、质量和源时间。
- 参数说明、通信状态页、帮助内容及通信使用文档说明历史样本默认值，不称为实测正常状态。

## 46隔离验证

目录：`/home/lenovo/code/rcd_identity_20261110/default-payload-source`。

命令：`CARGO_BUILD_JOBS=2 cargo test --offline --manifest-path communicate/Cargo.toml --lib --test unit_reports --test transmit_inputs --test synchronization --test marked_transmission --test tx_completion`。

结果：64项通过。覆盖黄金接收帧与默认载荷逐字节一致、重新编码CRC、单字段覆盖不污染其他字段、模板不可变、缺项/过期/关闭过期检查、严格齐全模式、原子快照与连续发送合并、首字节Mark/后续Space、发送排空及避让回归。

前端：`npm test -- src/pages/CommunicationPage.test.tsx src/features/operations/configParameterPresentation.test.ts src/features/help/content.test.ts`，37项通过。初次隔离目录漏复制Vitest配置、公共图片并使用了错误目录层级，导致环境错误；补齐隔离目录后重跑全部通过，不属于现场功能异常。

日志位于上述父目录的 `default-payload-tests.log` 和 `default-payload-web-tests.log`。格式化仅在46执行，本机只读写源码和传输。

## 未验收

未部署此模板；未在真实线路发送新默认包，不能据此声称对端已能识别。历史样本的内部业务有效性及对端接受结果仍需部署后现场确认。

## 随后授权部署

用户要求“部署过去我要测试”后，通过Semaphore原生网页完成46部署：管理端任务 **130461**，通信程序任务 **130466**，均成功。通信程序经现有Agent生命周期安全停止、平台替换、明确启动，恢复原有收发。

- 管理端 `0.6.33-defaults.20261110.1`，实际PID256014，映像SHA-256 `4b2bdd9418e4def408d63702b1cbc696e820445d38e906ddbacca2bcef63d50e`。
- 通信程序 `0.3.5-defaults.20261110.1`，实际PID258663，北京时间21:50:10启动，映像SHA-256 `8ca97e53fa3d727f4b91d15c4769de57f9b2e23a4fed2b9de28b585971a639fa`。
- 配置和点表SHA与部署前一致；角色unit1，ttyWCH12/28800/8S1，总开关、收发开启。30、58、原采集、两套Agent均未更新。
- 21:50:36检查：来源Connected/订阅Active，5次完整发送、3个有效接收帧；重连、拒绝帧、解码错误、半帧超时为0，发送错误为空。通信日志有启动建链前一条BadCommunicationError，随后连接和订阅已恢复，不声称日志全无错误。
- 从实际TX诊断帧独立解压并校验CRC：完整帧95字节、载荷1156字节，与内嵌历史样本逐字节一致。原帧90字节与当前95字节是重新压缩的结果差异，不要求压缩字节一致；实际业务载荷完全一致。
- 远端浏览器实际打开通信页，默认样本说明可见，无页面JS错误；manager healthz所有检查ok。
- 不将本机完整写出或本机CRC校验当成对端接收确认。用户继续现场测试。

证据目录仍为46 `/home/lenovo/code/rcd_identity_20261110/`：`platform-default-ui-upgrade-46/`、`platform-default-payload-upgrade-46/`、`default-payload-lifecycle-{stop,start}.json`、`default-payload-postdeploy.json`、`default-payload-wire-check.json`、`default-payload-ui-result.json`及页面截图。
