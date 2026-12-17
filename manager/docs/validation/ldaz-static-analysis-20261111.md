# LDAZ 串口路径静态分析：已确认事实与待确认入口

日期：2026-11-11。输入为用户复制的 `rcd_server/tools/LDAZ/`。只对分析副本使用 IDA MCP，不执行旧 EXE/DLL，不改配置、不连接旧系统、不部署。当前开发树为 `rcd_server_device_groups`，分支 `codex/opc-device-groups`；本轮没有修改业务代码。

## 当前结论

用户明确现场关系为：**另一个软件提供业务数据，LDAZ 负责串口收发**。据此继续追踪 LDAZ 的串口实现。目录里的注册表导出显示网络数据源，不能据此否定用户描述，更不能推断另一个软件就是串口执行者；它可能只是数据输入端，导出的注册表也未必是现场当前配置。

已经定位到 LDAZ 的串口能力和接收条件分支，但尚未确认机组同步实际使用哪一个分支。**不预设现场拒收；接线和旧软件配置也可能影响现象，目前没有根因结论，不能按这些通用分支擅自修改现有通信程序。**

后续已定位公共分发、VPC内部接收解析与变量更新，详见[服务器通信逻辑整理](ldaz-server-link-analysis-20261111.md)第6节。本报告保留通用串口分支证据，不将其与VPC内部协议或机组线缆帧混为一层。

## 分析对象与证据

递归扫描了目录内全部 487 个文件，按文件内容识别出 91 个 PE 文件：18 个 EXE、72 个 DLL、1 个驱动；另有 8 个 HAM、2 个注册表导出。普通导入和延迟导入均解析完成，没有解析失败项，也没有发现更换扩展名隐藏的额外 PE 文件。标准串口配置 API 的导入只在 `Common/Bin/Modules/MCCLIENT.dll` 找到。这个范围不排除通过运行时配置加载目录外的模块。

| 文件 | SHA-256 |
| --- | --- |
| MCCLIENT.dll | `848998b57061f9a390f6e66b7b27cceb7242053216673e8d9ced39b7c22b888f` |
| RawPackDLL.dll | `f3b41219c8f8e40b172d2581aa3064aa90d7a5b3e9aadc871afec5e247b4b557` |
| zLib32.dll | `1af6161f0a6d6e05ec8589a575d57cd3c561b2c49cb98effb0b1e36e16740856` |
| Common/Data/Regs/1CWR01.reg | `e5b4b8f9b9ec5f95967ac49898033af80a874dc318d1ce2a44b76b15db456ee8` |

MCCLIENT 为 32 位模块，首选基址 `0x10840000`。以下地址均为该分析副本的静态地址，不是现场进程地址。IDA 自动分析完成后读取交叉引用及反编译；局部变量类型或数组边界仍可能是反编译器推断，不以它们认定旧软件缺陷。

本机证据在 `C:/Users/here/AppData/Local/Temp/rcd-ldaz-review-20261111/`：IDA 数据库、`serial-analysis-evidence.json`、`followup-analysis-evidence.json`、`all-file-inventory.json` 和 `resource-strings.json`。后两项由只读 PE/资源解析脚本生成，没有加载或执行目标 DLL。资源表共提取 1598 项。第三方二进制、完整注册表及原始日志不加入项目。

## 已确认的实现

### 1. MCCLIENT 按配置选择不同传输模块

工厂 `sub_108483E0` 读取目标的 `Active?` 和 `Type`。

| Type | 路径 | 已定位依据 |
| --- | --- | --- |
| 0 | 通用串口 | 构造 `0x1084A4A0`，配置 `0x1084ACA0`，打开 `0x1084B040` |
| 3 | 网络 Socket | 构造 `0x1084BB50`，配置 `0x1084CF50` 调用 `CreateSocketHelper2` |
| 4 | MVS 外部硬件接口 | `0x10853880` 动态加载 `Mvs32.dll`，调用其硬件及 DMA 接口；不能仅凭 port 字样归为本次 UART 协议 |
| 12 | 脚本驱动的串口接收 | 构造 `0x1085AC90`，配置 `0x1085AD60`，读取脚本 `0x1085B070` |

提供的 `1CWR01.reg` 中，`9.1.VPC dynamic` 配置了四个 Type=3 目标，分别连接 `192.168.101.11:15001/15002` 和 `192.168.103.11:15003/15004`。此事实只描述这份导出，不证明现场没有其他串口配置。

### 2. 通用串口分支的参数、发送与拒收

- `0x1084ACA0` 读取 `Port`、`TimeoutIn/Out`、`ConfirmTimeoutOut`、`PacketIn/Out`、`BufferIn/Out`、`Flowcontrol`、`Send/Receive`、`WaitForConfirmation`、`CheckCsum`、`UseSOTIHeader` 等配置。
- `0x1084B040` 打开串口并设置 DCB。Baud、Databits、Stopbits、Parity 来自配置；代码含有缺省参数，但缺省不等于现场值。
- `0x1084B3E0` 一次 `WriteFile` 写入指定长度，然后 `FlushFileBuffers`。部分流控模式下，发送前后检查 CTS，等待循环使用 `Sleep(2)`。这 2 ms 是轮询等待步长，不能当作首字节与包身的规定间隔。
- 已查到的该分支没有每包先 Mark 首字节、再切 Space 写其余字节的调用序列。不能据此断定现场没有使用其他模块或驱动实现该行为。
- `0x1084B5D0` 接收前调用 `ClearCommError` 和 `PurgeComm(0xF)`；读取失败或不足期望长度进入失败分支，并清理接收缓冲。启用 `CheckCsum` 时调用 `0x1084AA50`，它是带初始值 43690 的 16 位字累加校验，不是本次机组帧的尾部 CRC32。
- 外层 `0x1084A670` 还要求返回长度等于 `PacketIn`，才向上交付数据。

这些严格长度、清缓冲、可选校验是该分支的真实行为；尚不能写成“现场报文就是被这里丢弃”。必须先确认实际 Type 和配置。

### 3. 脚本串口分支

- `0x1085AD60` 读取 `Port`、`Params`、`Script file name`，使用 `BuildCommDCBA` 构建串口参数。
- `0x1085B070` 打开并映射外部脚本文件，交给 `0x1085B670` 解析。
- `0x1085B0F0` 采用重叠 I/O 单字节读取；字节送入 `0x1085B2B0` 的状态机。
- 状态机动作包含缓冲追加、清空、上交完整数据、DTR 操作及由脚本标志组合的等待时间。未找到实际使用的脚本路径，因此不能确定此分支的机组帧边界或丢包条件。

### 4. 压缩库

`zLib32.dll` 含版本字符串 `1.1.4`，导出 `CompressMemoryBlock`、`DecompressMemoryBlock`、`MaximumCompressedSize`。压缩函数 `0x108B6A30` 将调用方的等级参数传给压缩实现 `0x108B1130`，不是固定压缩等级。

已确认 `RawPackDLL.dll` 使用该库，并包含 `.dat/.idx` 档案操作。仅存在 zlib 不能证明当前机组串口帧使用此调用路径，也不能据此认定压缩等级或压缩字节差异是拒收原因。

另查 `QPack.dll`，`PackStream`（`0x103A2170`）先统计字节，再构建编码树、写树头及编码数据；不能将这个独立压缩实现当成 zlib。没有找到它参与本次机组串口帧的调用证据。

## 继续追踪上层程序的结果

用户已确认上层软件同样包含在这个目录，不能再把“需要另一份上层软件”作为继续分析的前提。本轮增加分析 `vpc.exe`、`McqSvcCon.exe`、`vEng.exe` 和 `McqLib.dll`。

已确认的装配关系为：

```text
VPC/vpc.exe（0x45FFA0）或 Tools/McqSvcCon.exe（0x4014DF）
  → McqLib.dll!CDispatcher::LoadProfile（0x10046A40）
  → 读取 HKLM\Software\LDAZ\Profiles\<选中配置>
  → LoadExtensions2（0x100466B0）加载配置中的 DLL
  → dtTargetsCount[2] / dtCreateTarget[2] 创建目标
  → MCCLIENT 的 Type 分派（0x108483E0）
  → 对应目标的串口、网络或其他实现
```

这是一条已证实的模块加载链，不代表已证实现场机组数据正在走 Type=0。

- `vpc.exe` 有 `CSVCCTL::Request` 业务请求及本地 Dispatcher，不能仅凭主程序没有 `SetCommState` 导入，就认定它与串口无关。
- `vEng.exe` 是带 `Virtual Engineer` 注册表路径的服务管理工具。已抽查请求路径用于加载模块、枚举目标、查看路由，不应把名称中的 Eng 直接解释为机组报文引擎。
- `McConfig.exe`、控制台、日志查看器、VNC 等小程序均已纳入目录和依赖清单；导入扫描不等于逐函数完整审计所有小程序。
- `Tools/Backup/backup_data.cmd` 明确把 `HKLM\Software\LDAZ` 单独导出到 `D:\Backup\Backup1\LDAZ.reg`。因此程序文件齐全与运行配置齐全是两件事。本次目录里的两份 `.reg` 不含通用串口或脚本串口目标的活动配置。`VPC\...\Routing` 下的 `Type=0` 是另一类路由项，不能误认成串口目标。

## 丢包、校验位和时序的具体结论

以下条件限于已经定位的实现，尚未证明就是现场启用的分支。

### 通用串口：何时不交付接收数据

| 条件 | 代码行为 | 定位 |
| --- | --- | --- |
| 开始新一轮读取前，驱动缓冲里已有字节 | 调用 `PurgeComm(0xF)`，清收发缓冲并终止未完成的重叠操作 | `0x1084B6B0` |
| `ReadFile` 失败，或返回字节少于要求的 `PacketIn` | 清接收缓冲，返回 `-2`；旧界面将这一类结果显示为接收超时，不足以单凭提示区分短帧、驱动错误等原因 | `0x1084B79F`、`0x1084B939`；资源 500 |
| 开启 `CheckCsum`，16 位字累加校验不通过 | 清接收缓冲，返回 `-1` | `0x1084B7C9`；资源 501 |
| 返回长度不等于 `PacketIn` | 外层不向数据分发器交付 | `0x1084A6F5` |
| 串口打不开或接收缓冲指针无效 | 分别返回 `-6` / `-7` | `0x1084B60E`、`0x1084B630` |

界面资源把 `CheckCsum` 标成 `Check packet CRC`，但 `0x1084AA50` 实际对 `length >> 1` 个 16 位字求和，加上初始值 43690，再检查低 16 位是否为零。**不能把界面上的 CRC 字样直接当成本次报文使用的 CRC32。** 奇数字节长度的最后一个字节不参与此函数的校验。

`PurgeComm` 清除的是未读/未发的缓冲数据，并非确保数据送达的排空操作；这与发送路径的 `FlushFileBuffers` 不同。API 语义依据 [Microsoft PurgeComm 文档](https://learn.microsoft.com/en-us/windows/win32/api/winbase/nf-winbase-purgecomm)。

### 校验位

通用分支的配置值与 DCB 映射在 `0x10863B14`：

| 配置 Parity 值 | 实际校验方式 |
| --- | --- |
| 0 | Even |
| 1 | Odd |
| 2 | None |
| 3 | Mark |
| 4 | Space |

资源表 38 也给出 `Even / Odd / None / Mark / Space`，与汇编一致。`Stopbits` 配置值 `0/1/2` 对应 `1/1.5/2` 个停止位，不能把配置整数直接当停止位数量。

已核对 `SetCommState` 的全部直接交叉引用：一处为通用串口打开，一处为脚本串口初始化。通用发送 `0x1084B3E0` 是整段 `WriteFile`，没有发现逐包“Mark 首字节 → 切 Space → 写包身”的 API 调用序列。此结论只针对所给程序中已经确认的路径，不能取代现场加载模块及串口波形证据。

汇编还显示通用初始化设置 `fAbortOnError`，并以 Parity 枚举最低位构造 `fParity`。因此“选择了 Even/Space”与“启用了接收校验错误上报”并不等价；这一细节已经核对汇编，不能仅凭 UI 的校验名称判断错误行为。`fAbortOnError` 开启后，驱动报告通信错误会中断 I/O，须经 `ClearCommError` 确认才能继续。字段语义依据 [Microsoft DCB 文档](https://learn.microsoft.com/en-us/windows/win32/api/winbase/ns-winbase-dcb)。未据此认定现场一定发生校验错误。

### 发送间隔与所谓 ACK

- 通用发送不是首字节、包身分两次写，而是一次写入整个请求缓冲。
- 流控不是 Hardware 模式时，发送前等 CTS 置位；循环 `Sleep(2)`，由 `TimeoutOut` 限制等待。超时返回 `-9`，资源 511 为 `Receiver not ready`。
- 写后调用 `FlushFileBuffers`。若配置 `WaitForConfirmation`，再等 CTS 清零，由 `ConfirmTimeoutOut` 限制，超时返回 `-5`。**这一路的“Wait for ACK”是 CTS 硬件线确认，不是读取 `00 50 50` 或机组报文里的确认字节。**
- 打开串口时，写 I/O 的总超时乘数和常数均设为零；`TimeoutOut` 实际用于前述 CTS 等待，不能理解成涵盖整次 `WriteFile + FlushFileBuffers` 的总时限。零写总超时不启用该超时机制，见 [Microsoft COMMTIMEOUTS 文档](https://learn.microsoft.com/en-us/windows/win32/api/winbase/ns-winbase-commtimeouts)。
- 外层循环先接收再处理待发送数据。接收开启时，阻塞读取会延后发送。读取总时限来自 `TimeoutIn`；此值为零时，并不是“立即返回”。
- 这条路径没有固定每 5 秒发送一次的调度，也没有已经确认的首字节后 5 ms 保护。不能把 CTS 轮询的 2 ms 或另一分支脚本中的等待时间，套用成现场发送规范。

### 上层交来的发送数据如何保存

`0x1084AAA0` 接收请求类型 3602：先设置待发送标志，检查长度不超过 `PacketOut`，再复制到同一个发送缓冲；串口循环 `0x1084A670` 使用 `PacketOut` 长度发送，成功后清标志。

汇编已核对三个值得警惕的旧实现细节：

1. 这是单缓冲覆盖，不是逐包 FIFO；多次更新不保证逐项发出。
2. 接受短于 `PacketOut` 的输入时，只覆盖前部；发送仍用固定 `PacketOut`，尾部可能保留前次内容。
3. 待发送标志在长度/指针校验前置位；无效请求也可能留下待发送标志。

此外，`0x1084B340` 复制原缓冲、修改副本首字并计算末尾校验，但调用真正的发送函数时传入的是原始指针，随后释放副本。已核对汇编 `0x1084B3B5–0x1084B3BE`。因此，不能声称该封装一定替发送者修正了原缓冲的校验。

这些是所给旧二进制的静态行为；是否被本次业务路径触发仍未确定，不作为修改现代程序的直接依据。

### 脚本串口

已定位按字节的状态机、4096 字节缓存和外部 `.sts` 规则加载。无匹配状态转移时退回初始状态；追加缓存达到上限后不再追加新字节；其他清空、回退、交付动作由脚本决定。I/O 错误会清串口缓冲，之后等待 40 ms；零字节路径等待 50 ms，循环还有 1 ms 等待。脚本可另加 10/50/100/200/400/800/1600 ms，按标志累加。

脚本里的 `Done/Send/Pump` 调用的是数据上交函数（虚表偏移 84），不能把这些词当成物理串口发送。目录未找到 `.sts` 文件；目前没有实际规则可用于认定机组报文在哪个状态被丢弃。

## 需要补齐的关联证据

1. Win2000 上实际运行的 LDAZ 进程/服务路径及当前启用的串口配置：目标 Type、COM 口、Params 或 Baud/Parity/Stopbits、PacketIn/Out、Timeout、Script file name。现有 `.reg` 只能作历史参考。
2. 在已提供目录中的上层程序、配置和目标间，确认本次机组链路的具体活动绑定。上层程序已经在目录，不再要求重新提供另一套软件；尚未取得的是把现场运行目标与上述通用代码关联起来的证据。
3. 如果实际配置指定外部脚本或硬件 DLL，再收集该特定文件。当前发现的 `Mvs32.dll` 不在所给目录，但没有证据表明本次链路需要它，不要求盲目收集所有系统文件。

下一步以实际启用路径为准，对照文档、46 原始帧、接收长度及校验条件，才能决定修改帧内容、发送时序或接收处理。此前的帧结构核对见 `communication-document-wire-review-20261110.md`；帧校验通过不代表对端已经接受。
