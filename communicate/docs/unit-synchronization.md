# 机组间串口数据同步

客户端连接、完整变量清单、状态编号及读写示例统一见[OPC客户端接入说明](opc-client-guide.md)。业务点名与 FromUnit 原文逐字一致，例如 `DATA.Buildings.91UBH.Fire`、`DATA.PumpStationCtrl[0]`。内部task/port ID不参与业务NodeId。

## 协议与字段布局

依据用户提供的01BAOWEIFENXI.xlsx、91BAOWEIFENXI.xls及FromUnit清单。三个小端UInt16依次为总字节数、原始载荷长度、存储载荷长度；后接载荷和小端CRC32。CRC覆盖头及存储载荷。两种载荷长度相等时不压缩，否则校验完整zlib流、解压长度及边界。短帧可在传输层合法，但不能用不完整布局刷新全部接收点。

偏移以解压载荷第0字节为起点：

| 方向 | 原始字段 | 偏移 | 字节数 | OPC类型 |
| --- | --- | ---: | ---: | --- |
| 1→9 | DATA.Header.nBlock.z | 0 | 2 | UInt32，固定1 |
| 1→9 | DATA.Header.detectorTemp3 / detectorTemp6 | 2 / 3 | 各1 | UInt32 |
| 1→9 | DATA.AKONs.1CYE18GH204.HW | 4 | 969 | String，1938位十六进制 |
| 1→9 | DATA.PumpStationCtrl | 973 | 8 | String，16位十六进制 |
| 1→9 | DATA.Buildings.<楼宇>.Fire / Fire_01，35栋（70项） | 981 | 每栋5（1 + 4） | UInt32（首字节0..255 + 后4字节大端） |
| 9→1 | DATA.Header.nBlock.z | 0 | 2 | UInt32，固定9 |
| 9→1 | DATA.AES.SGC85.State | 2 | 5 | String，10位十六进制 |
| 9→1 | DATA.AES.GMM1 | 7 | 35 | String，70位十六进制 |
| 9→1 | DATA.PumpStationCtrl[0] | 42 | 8 | String，16位十六进制 |
| 9→1 | DATA.Buildings.<楼宇>.Fire / Fire_01，11栋（22项） | 50 | 每栋5（1 + 4） | UInt32（首字节0..255 + 后4字节大端） |

布局严格为1156/105字节。接收分别75/26个变量；去掉自动填写的Header后，发送输入为74/25个。名称、类型、缺项、同名均在启动和配置保存前检查，不能通过静默加前缀修复冲突。9→2的100字节布局已由反编译确认；按本次范围，2号侧暂不实现，角色仍不可选。

每栋楼的原5字节楼宇Fire拆分为两个UInt32变量：`DATA.Buildings.<楼宇>.Fire` 为第0字节（0..255），`DATA.Buildings.<楼宇>.Fire_01` 为第1..4字节按大端序（Big-Endian）组成的UInt32（0..4294967295）。八组文档参考值为：正常 `10 / 2231371264 (0x85000600)`、红色报警 `1 / 2281703168 (0x88000700)`、红色报警闪 `1 / 3355444992 (0xC8000700)`、黄色报警 `5 / 2248150016 (0x86000C00)`、黄色报警闪 `5 / 2785020928 (0xA6000C00)`、故障报警 `6 / 2181042688 (0x82001200)`、故障报警闪 `6 / 3254784512 (0xC2001200)`、闭锁 `9 / 2231370752 (0x85000400)`。常亮与闪烁报警共用同一首字节，需结合 `Fire_01` 判断；未列出的原始五字节按字节透传。91BAOWEIFENXI.xls Sheet2中的开路、短路、手动编码重复，不能区分细因。`DATA.AES.SGC85.State` 保持5字节10字符十六进制String不拆分。Good表示有效帧观测，报警与采集质量分别判断。

## 收发时序

1↔9同步报文使用首字节标记：**线路完整帧的第一个字节（总长度低字节）使用Mark，后续所有字节（包括长度高字节、载荷、CRC）使用Space**。不额外插入地址字节，不改变包长、压缩内容或CRC。发送前切到Mark并等待5 ms；首字节驱动排空后等待其线速时间及 `first_byte_gap_ms` 间隔（默认50 ms，范围5–500），再切Space发送剩余报文。等待期间仍由同一个worker接收。整包排空并完成保护后才恢复配置的接收校验方式；任何阶段失败都不重投旧包。网页的校验选项是端口初始化及空闲接收参数，不取消此协议规定的发送标记。

每物理串口只允许一个同步任务，持续解码接收。先处理对方数据；有半帧时等待完整包。同步模式的`frame_timeout_ms`为软重同步周期：尝试寻找后续长度、CRC及解压均有效的完整包，没有找到时保留原片段，不因首字节与包身暂时分离就清空。残片从首次收到起最多保留`receive_timeout_ms`，持续噪声不续期；到期丢弃并计入`PartialTimeouts`，随后满足`idle_gap_ms`才允许发送。请求/响应轮询仍使用原来的严格帧截止时间。`send_interval_ms`从本次发送完成计时，不追赶积压周期。两端`initial_delay_ms`错峰；静默检测不能保证物理层永不同时起发。

发送输入来自OPC客户端。变化立即更新缓存；默认仅按周期发送，`send_on_change=true`时在下一个安全机会尽快发送最新整包，并保留周期发送。接收中或仍在启动错峰时不抢占串口；连续变化可合并，发送中更新供下一次使用。发送开始固定完整快照。部分写失败结束当前连接，不从第一字节重发。没有业务ACK，不借用采集程序的_Send/00 50 50。

同一物理串口最多一个发送中的固定报文。驱动接受报文后进入排空阶段，不把下一包追加到驱动队列；期间继续接收，客户端多次更新仅保留最新快照。观察到输出队列为0后，再等待实际压缩帧在线路上传输所需的完整保守预算：`实际帧字节数 × (1起始位 + 数据位 + 校验位数 + 停止位) / 波特率`，向上取整。若队列再次非0，重新开始线速保护。通用串口接口不能证明故障USB硬件已完成；这里的判断是驱动排空加配置线速保护，不是对方接收确认。

`write_timeout_ms`仍限制提交字节给驱动的阶段；独立排空截止时间为最后一次驱动接受完成后`max(write_timeout_ms, 20 ms) + 2 × 完整帧线速预算`。排空轮询不调用可能无限等待的`tcdrain`，也不增加另一个串口读取者。完成后才计入`complete_writes`、释放在途维护占用并开始本机发送后的`idle_gap_ms`；下一包还须满足接收侧空闲、半帧和启动错峰规则。周期从该完成时刻计时，不追赶积压周期。

超时、取消或查询失败不能确认排空时，`tx_result_unknown=true`、`transmit_state="uncertain"`，保留维护占用并停止自动发送；普通串口重连不会重投旧报文或清除该状态。应由维护人员核对原状态再处理，不能删除维护记录或用新的操作编号绕过。

连续`receive_timeout_ms`没有有效完整业务包后清零并标记`BadNoCommunication`，保留最后有效`SourceTimestamp`。收到字节或保留残片都不续期有效接收时间；例如15秒内未取得有效包，即使仍在等待包身，也上报通信中断。完整包校验通过并恢复发布后解除当前接收超时提示；`RejectedFrames`、`DiscardedBytes`、`PartialTimeouts`及失败次数仍累计保留。

## 输入缓存和原子提交

直接写原名发送节点，或通过辅助变量TransmitSnapshot提交完整fields。Snapshot读取为状态JSON，不回显提交正文。完整字段、类型、枚举和revision联合校验后才替换；失败不修改值和revision。首次原子成功后进入atomic模式，拒绝逐点混写。进程重启清空输入，禁止重放旧快照。

串口发送时序配置：

```toml
[ports.synchronization]
send_interval_ms = 5000
first_byte_gap_ms = 50 # Mark首字节排空后的额外间隔；范围5–500 ms
send_on_change = false
missing_input_policy = "fill_normal" # 或 require_complete
```

客户端首次写入后，仅需在值变化时更新。同值写入不触发额外一包；通信程序重启后需重新写入当前值。

默认`fill_normal`在1→9方向使用历史接收样本对应字节补齐（含故障/非标准五字节），9→1方向把楼宇补为正常值（`Fire=10`、`Fire_01=2231371264` / `0x85000600`）、原始块补零；这些是已明确选择的发送默认值，不是设备真实观测。补齐不把OPC输入改为Good或伪造客户端写入时间。`require_complete`则在任一输入缺失时暂停整包发送。完整原子请求仍严格要求全部字段；已接受的原子快照持续发送，直到成功提交新的完整快照或通信程序重启。提交Good只表示缓存接受，complete_writes只证明完整串口写出。

`TransmitStatus.snapshot_fresh`表示客户端提供的输入是否实际齐全；即使为false，选择补齐时也可能`send_ready=true`。结合`missing_inputs`、`stale_inputs`、`filled_inputs`和`send_wait_reason`判断。`send_ready`只是输入策略满足且开关已启用，不保证串口已打开或对方收到。

`transmission_in_progress=true`表示正在写入或排空，`transmit_state`为`writing`或`draining`；此时不能把缓存接受当作发送完成。`idle`表示当前没有发送中的报文，仍可能等待周期或空闲间隔；`uncertain`和`tx_result_unknown`需要维护核对。结果不明时`send_ready=false`，即使输入齐全也不自动发送。

管理端按Session组选源固定来源和epoch，转发原始NodeId与类型；无ACK等待、自动重投或向其它来源补写。同步输入与采集命令FIFO是独立路径；在途写入仍计入维护排空和组选源保护。

## 诊断与配置

直连通信程序的命名空间URI `urn:RcdCommunicate:diagnostics` 仍有
`Diagnostics/Ports/<port_id>/SetTransmitSnapshot(Request String)->Response String`，用于已有原始完整载荷诊断。日常客户端优先使用管理端的TransmitSnapshot及原名字段。

配置网页沿用Operations v1，可编辑config.toml及name列点表，校验/CAS保存后重启生效。默认样例端口和任务停用；仅完成OPC配置验证不代表真实串口验收。
