# 46 首字节 Mark / 后续 Space 发送时序

## 实测与边界

本轮先对运行中的通信程序和采集程序做只读观测，未改串口设置、未额外发送硬件报文。两者使用 `wchpciserial` PCI 驱动。通信程序PID258663，ttyWCH12，描述符12；采集程序PID2233，ttyWCH0，描述符18。

- `perf trace`记录通信程序实际write调用：每包先写1字节，后写94字节，3次间隔20.164、20.160、20.163 ms。
- 同机采集程序8次首字节/后续write间隔1.516～1.820 ms，平均1.703 ms。它发送的是采集请求，不能把报文内容或配置当成通信程序的要求。
- 只调用TCGETS2观察通信句柄对应TTY内核参数，没有read/write/配置ioctl/清空缓冲：Space为c_cflag=0x40001db0，Mark为0x40001fb0；PARENB和CMSPAR均启用，PARODD按阶段切换，速率28800、1停止位保持不变。
- 上述证明软件确实分段发送且内核参数切换成功，**不等于测量线路实际校验位或电气字节间隔**。对端拒收是否仅由时序导致仍待现场确认。

证据在46 `/home/lenovo/code/rcd_identity_20261110/`：`communication-send-perf.txt`、`acquisition-send-perf.txt`、`send-timing-comparison.json`、`communication-parity-observation.json`。

## 修复

1. 通信worker原来每次推进TX状态前先等待最多10ms接收，导致首字节到后续数据约20ms。首字节准备/排空改为最多1ms的接收片段，且不得越过保护或截止时间；仍继续处理接收，不引入第二个串口读写者。
2. 保留既有5ms切换保护、完整线速预算、排空检查、结果未知不重投、最新快照合并；不直接把采集程序的现网1ms配置写到通信配置。
3. 首字节排空截止时间从write返回后起算，避免驱动接受较慢时提前耗尽排空预算。
4. 继续使用采集程序的修改版 `serialport-rs`：根Cargo路径为`serialport-rs`，通信程序为`../serialport-rs`。不替换官方库。修复该库POSIX校验读回忽略CMSPAR、把Mark/Space误报Odd/Even的问题；通信程序每次set_parity后读回，不匹配即报告失败，不盲目发送。

## 针对性验证

46隔离目录 `timing-source`：通信程序lib、marked_transmission、synchronization、tx_completion、transmit_inputs、unit_reports，共66项通过；修改版串口库 `--no-default-features --lib posix::termios::tests` 3项通过。日志 `serial-timing-tests.log`、`serial-library-tests.log`。

额外尝试采集程序 `--lib normal_send_uses_bounded_settle_without_flush` 时，隔离目录缺少 `contracts/command-tracking/v1/ack-received.json`，测试二进制未编译完成，不能报告其通过。用户随后要求不扩大测试、直接部署，本轮采集程序不更新。

## 发布进度与阻碍（2026-11-10 22:13 北京时间）

- 修复包 `0.3.6-timing.20261110.1` 已构建并上传 Semaphore，发布编号 `communicate-serial-timing-20261110-1`，包 SHA-256 为 `974f1e9e08bc49313d6b5d2cf3a041efdcb42b718ee7c1c16e20c892d4c31132`。尚未创建升级任务、尚未替换运行程序。
- 旧通信程序在约22:00:18记录 `serial write timed out after 1 bytes; delivery may be partial`，置 `tx_result_unknown=true`，当时 `transmission_in_progress=false`。这不是修复版运行结果，不能据此声称新版本发送失败或成功。
- 22:08:24提交唯一安全停止请求 `serial-timing-stop-b9c4493b1feb47f0a56445d184547ca9`；22:10:25排空超时，原作业为 `unknown`。22:13复查仍为旧PID258663、旧版本0.3.5，维护保留。未重投停止、未强杀、未删除维护文件、未改写为成功。
- 原因：旧通信程序保留不确定发送的 Admission，正常生命周期要求排空后才停机。现有对账接口不会以“当前没有write”代替原事务已排空的证据，因此需要显式人工故障恢复；普通升级无法自行解锁。
- 原始证据：46工作目录下 `timing-drain-check.json`、`serial-timing-lifecycle-stop.json`、`platform-serial-timing-upload-package/`。接收仍在运行；发送已被故障及维护阻止。其他程序未重启。部署后验证尚未执行。

## 人工恢复及发布完成（2026-11-10 22:19 北京时间）

用户明确授权人工故障恢复后，停止通信专用 Agent，确认原 Agent 和旧通信 PID 均已退出；未操作原采集 Agent。原进程状态、维护文件、宿主机操作记录保存在46 `manual-timing-recovery/`。在原 active fence/token 26 下短暂运行旧通信程序，取得真实 `drained=true`、零占用的 OPC 快照后退出，未解除发送禁入、未重投旧失败报文。

对原停止作业进行离线人工恢复登记：原作业标为 `failed/operator_recovered`（不伪装正常排空成功），原维护身份和新取得的排空证据保存在 `deferred_stop_fence`，期望状态设为已停止，宿主机记录同样标为失败已人工处理。历史发送结果仍未知。恢复 Agent 后确认 stopped，再执行正常平台发布与安全启动。

- Semaphore 原生升级任务 **130555** 成功，操作ID `ddead6cdc9879f9849aace4149e0b1fe1274bf0e3844f6517d11081f34d24112`。
- 新通信版本 **0.3.6-timing.20261110.1**，22:19:11启动，PID **292461**。磁盘与 `/proc/292461/exe` SHA-256均为 `3079baa662310aaba6015656e13c06b4d4bfdd8d01308ad4ca0b3a7a632068ce`。
- 安全启动作业 `serial-timing-start-1e7ef40913584babaddb178732993a7b` 成功；原维护token 26由正常接口解除，未删除或回退代次。
- 22:19:50：管理端 Connected/Active，通信端口 Open；完整写出7包、解析收到6包，解码错误0、拒收0、部分帧超时0、重连0，`tx_result_unknown=false`、发送错误为空。39项客户端未写入，按原 `fill_normal` 配置使用既有默认载荷；补齐发送不把输入点伪装为实测 Good。
- 配置与点表 SHA 校验未变化。管理端PID256014、原采集PID2233、原采集Agent PID2046未变；30/58未操作。
- 启动期间有一次 OPC `Connection failed while waiting for channel ... BadCommunicationError`，随后安全启动和管理端安全订阅连接成功；未据此声称整个日志没有任何错误。
- 完成范围为安装与短时收发检查，**对方是否已正确识别发送报文仍须对端确认**；没有把完整写出当作对端接收证明，没有扩展长时间测试或测量电气信号。

证据：`platform-serial-timing-upgrade-46/`、`serial-timing-lifecycle-start.json`、`timing-postdeploy.json`、`serial-timing-deployment-result.json`。维护窗口结束，可恢复客户端控制写入。
