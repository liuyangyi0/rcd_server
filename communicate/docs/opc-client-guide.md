# 串口通信程序 OPC 客户端使用说明

## 管理端通信变量名称变更（2026-11-05，已部署58/46管理端，30暂缓）

新版管理端4840将通信变量中的`.`替换为`_`，NodeId、BrowseName、DisplayName一起修改，接收和发送均适用。例如：

| 下级原名 | 管理端提供给客户端的NodeId | 类型 |
| --- | --- | --- |
| `DATA.Buildings.91UBH.Fire` | `ns=2;s=DATA_Buildings_91UBH_Fire` | UInt32 |
| `DATA.Buildings.91UBH.Fire_01` | `ns=2;s=DATA_Buildings_91UBH_Fire_01` | UInt32 |
| `DATA.Header.detectorTemp3` | `ns=2;s=DATA_Header_detectorTemp3` | UInt32 |

名称转换不改变角色决定的读写权限。新版不同时发布旧点号NodeId，客户端升级接入时需重新Browse并替换旧绑定。普通采集KKS名称保持原值。

下文点表、原始协议及旧版示例仍列下级原名；连接新版管理端时，逐点Read/Subscribe/Write的NodeId字符串按上述规则转换。直连下级4842仍用原名。**TransmitSnapshot中的JSON `fields`键继续使用原始点号名称**，不要转换JSON字段；`TransmitSnapshot`、`TransmitStatus`等无点号节点保持原名。管理端只转换对外OPC地址，内部按原名读写下级。

适用对象：组态软件、SCADA及其他OPC UA客户端的接入、配置和开发人员。\
适用接口：通信程序0.2.0及46管理端0.6.11-names.20261020.1。\
文档日期：2026-10-21。带revision的选源Method已随管理端`0.6.12-state-names.20261021.1`部署到30、58、46；其他旧服务须先确认是否支持，旧String接口继续有效。此次未升级通信程序或启用串口，见[管理端发布记录](../../manager/docs/validation/state-input-digit-names-20261021.md)。

本说明针对新增的机组间串口同步通信，不是原采集程序的 `<串口>_Send` 控制命令接口。

网页角色下拉、自动点表、串口参数和保存后申请安全重启见[通信程序网页配置](web-configuration.md)。本篇节点示例以1号侧为准；9号侧收发方向相反，9→2布局已确认，但2号侧按本次范围暂不开放，2→9布局尚未定义。本轮开发与现场已部署能力须分别核对。

发送输入在通信程序本次运行期间保留。客户端首次连接或通信程序重启后写入当前业务值，之后只需写变化的值。旧版本的行为以目标来源 TransmitStatus 报告为准。

## 1. 先看这几条

1. 客户端连接管理端 `opc.tcp://192.168.10.46:4840`。无需直连通信程序4842。
2. 当前46采用“1号侧示例角色”：接收9号侧的数据，发送1号侧的数据。**串口、接收任务和发送开关仍停用**；已完成OPC接入，尚未完成真实串口收发验收。
3. 业务名称沿用原文档，例如 `DATA.Buildings.91UBH.Fire`，不再加 `rx9.`、`RcdSync.*.TX.` 等前缀。
4. 每栋楼的原5字节Fire拆分为两个 `UInt32` 变量：`DATA.Buildings.<名称>.Fire`（首字节，0…255）和 `DATA.Buildings.<名称>.Fire_01`（后4字节大端整数，0…4294967295）。正常参考值为 `10 / 2231371264 (0x85000600)`，红色报警参考值为 `1 / 2281703168 (0x88000700)`，完整对照见第5节。
5. 发送可选“逐点写入”或“整包原子提交”。有跨变量一致性要求时使用整包。
6. 默认每5秒发整包。已写入字段使用最近值；缺项默认按方向补齐，也可选择必须齐全。可开启值变化后尽快发送。
7. **Write返回Good只表示输入已接受，不表示串口已经发送，更不表示对方已收到。**

当前串口停用时，业务节点显示 `BadOutOfService`，发送写入也会被拒绝。这不是客户端变量名或状态编号错误。不要为了消除坏质量擅自启用串口；启用前须由现场负责人确认实际角色、独占串口和通信参数。

## 2. 连接、选源和节点定位

### 2.1 连接参数

| 项目 | 当前46环境 |
| --- | --- |
| 管理OPC地址 | `opc.tcp://192.168.10.46:4840` |
| 业务浏览位置 | `Objects → Devices` |
| 业务命名空间URI | `urn:SerialServer` |
| 管理端业务命名空间索引 | `ns=2` |
| 管理命名空间URI / 索引 | `urn:RcdManager:management` / `ns=3` |
| 本通信逻辑组ID | `unit-sync-46` |
| 本通信来源ID | `communicate-46` |

安全策略、证书信任及用户令牌按现场管理端已经提供的Endpoint配置选择；Web账号与OPC身份不是同一个概念。本说明不要求修改安全配置。

### 2.2 确认本客户端Session选择的来源

通过Browse找到下列管理变量，或者使用对应字符串NodeId：

| 完整NodeId | 类型 | 操作 |
| --- | --- | --- |
| `ns=3;s=Groups/unit-sync-46/MemberSourceIds` | String数组 | 只读，组内已配置成员ID，含离线、停用及不可选成员 |
| `ns=3;s=Groups/unit-sync-46/SelectedSourceId` | String | 读写，本Session当前来源；旧写法不携带客户端期望版本 |
| `ns=3;s=Groups/unit-sync-46/SelectionRevision` | UInt64 | 只读，本Session/本组的路由版本，可用于SelectSource的ExpectedRevision |

读取SelectedSourceId，当前应为 `communicate-46`。只有一个成员且已经选中时，不需要周期性重写。成员ID列表不代表健康列表；展开 `Groups/unit-sync-46/Members/<来源ID>/`，分别检查Selectable、ConnectionState、CatalogState和CompleteCoverage。允许选择有缓存目录的离线来源，因此Selectable=true也不保证在线或数据质量Good。

推荐用新增Method防止旧操作覆盖Web或其他操作的新选择：

若要取得一致的“当前选择＋版本”用于显示确认，可依次读Revision、SelectedSourceId、Revision；前后版本相同才视为同一份路由，变化则重新读取。两个独立Read不能当成原子快照。

```text
ObjectId：ns=3;s=Groups/unit-sync-46
MethodId：ns=3;s=Groups/unit-sync-46/SelectSource
输入0 SourceId：String，communicate-46
输入1 ExpectedRevision：UInt64，刚在本Session读取的SelectionRevision
输出0 SelectedSourceId：String，本次接受的来源
输出1 SelectionRevision：UInt64，本次提交后的路由版本
```

例如读取的SelectionRevision为10，调用参数必须是String `communicate-46`、UInt64 `10`。成功时Call结果为Good，输出为来源ID和UInt64 `11`。不能把UInt64当String、UInt32或Double传入。若Web已将路由更新到11，该旧请求返回BadInvalidState，不改变来源，不输出成功结果；重新读取并让操作人员确认新选择，不能自动把ExpectedRevision改成最新值重试旧意图。

参数缺少/多余返回BadArgumentsMissing/BadTooManyArguments；类型错误返回BadTypeMismatch；空SourceId返回BadInvalidArgument。不存在的来源返回BadNotFound，来源不属于该组、停用、目录未完成或冲突返回BadConfigurationError；在途命令/写入锁定该组时返回BadWaitingForResponse。

没有Method支持的旧客户端仍可把 **String** `communicate-46` 写入SelectedSourceId，并检查Write结果及读回值。该写法保留兼容，但不会校验客户端之前读到的Revision；不能把“先读Revision再普通Write”当成并发保护。新Method部署前Browse不会出现该节点，不应盲目循环Call。

两种方式都是显式手动选源，会使本Session/本组退出自动选源参与；每次成功操作会推进路由版本，同值操作也不应当作心跳。返回的版本代表本次提交，不阻止之后的合法操作再次改变选择。已有订阅会异步刷新，Method成功不表示全部新通知已经到达。

**两个revision不能混用：** SelectionRevision用于管理端选源；TransmitStatus.revision用于下级发送快照的整包提交。前者不能填入TransmitSnapshot请求。

选源与后续业务Read/Subscribe/Write必须使用**同一个OPC Session**。另开连接写入选源不会替原连接切源。切换影响该Session的整个逻辑组，不是单独一个变量；不要把IP或网页显示名称作为来源ID填写，也不需要修改全局DefaultSourceId。

新Session从组默认来源初始化；重新建立的新Session应重新检查选择。若切换到其他物理来源，须读取该来源的发送策略、状态和revision，再按模式提供输入，不沿用前一来源的revision；原子请求仍必须完整。

不同Session的选源相互独立，但**写到同一物理来源的发送缓存是共享的**。建议每个物理发送目标只有一个数据生产客户端，避免多个客户端互相覆盖或产生revision冲突。

切源改变该 Session 后续读写的目标。旧来源继续按其串口配置发送此前接受的值。

### 2.3 怎样填写变量名

以接收变量为例：

```text
BrowseName：DATA.Buildings.91UBH.Fire
完整NodeId：ns=2;s=DATA.Buildings.91UBH.Fire
类型：UInt32
属性：Value
```

点号和方括号均属于**同一个字符串变量名**，不是额外的文件夹路径：

```text
ns=2;s=DATA.PumpStationCtrl[0]
```

这里的 `[0]` 不代表OPC数组下标。这是一个String标量，读取/写入时IndexRange应留空，不发送 `IndexRange=0`。

以下各表的“变量名”前面加上 `ns=2;s=`，就是管理端完整NodeId。大小写、点号、数字、方括号必须原样保留。

## 3. 当前46的接收变量：9号侧 → 1号侧

“接收”是指通信程序从串口对方收到后发布，OPC客户端只读/订阅。当前共26项，AccessLevel为1（CurrentRead）。

| 序号 | 完整变量名（不含ns=2;s=） | OPC类型 | 含义 / 格式 |
| --- | --- | --- | --- |
| 1 | `DATA.Header.nBlock.z` | UInt32 | 有效9→1帧的固定身份9；客户端只读 |
| 2 | `DATA.AES.SGC85.State` | String | 原始5字节，10个十六进制字符；不是Fire编号 |
| 3 | `DATA.AES.GMM1` | String | 原始35字节，70个十六进制字符 |
| 4 | `DATA.PumpStationCtrl[0]` | String | 原始8字节，16个十六进制字符；保留方括号 |
| 5 | `DATA.Buildings.91UBH.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 6 | `DATA.Buildings.91UBH.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 7 | `DATA.Buildings.91UGM.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 8 | `DATA.Buildings.91UGM.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 9 | `DATA.Buildings.91UGQ.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 10 | `DATA.Buildings.91UGQ.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 11 | `DATA.Buildings.91UKT.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 12 | `DATA.Buildings.91UKT.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 13 | `DATA.Buildings.91UKZ.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 14 | `DATA.Buildings.91UKZ.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 15 | `DATA.Buildings.91UYA.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 16 | `DATA.Buildings.91UYA.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 17 | `DATA.Buildings.91UZD.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 18 | `DATA.Buildings.91UZD.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 19 | `DATA.Buildings.11UGS.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 20 | `DATA.Buildings.11UGS.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 21 | `DATA.Buildings.12UGS.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 22 | `DATA.Buildings.12UGS.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 23 | `DATA.Buildings.13UGS.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 24 | `DATA.Buildings.13UGS.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |
| 25 | `DATA.Buildings.91UYZ.Fire` | UInt32 | Fire首字节（0…255），见第5节 |
| 26 | `DATA.Buildings.91UYZ.Fire_01` | UInt32 | Fire后四字节大端UInt32，见第5节 |

例如，同时读取 `DATA.Buildings.91UBH.Fire` 得到 `Value=1, StatusCode=Good` 且 `DATA.Buildings.91UBH.Fire_01` 得到 `Value=3355444992`（`0xC8000700`）`StatusCode=Good`，表示对方上报“红色报警闪”（原五字节 `01 C8 00 07 00`）。

Header只有在收到有效帧后才有对应身份含义。当前停用时可能显示0和BadOutOfService，不能把这个0解释为“0号机组”。

HW、AES、GMM和泵站原始块没有足够的内部业务字段定义，因此保持原始定长十六进制String，不擅自拆分或套用Fire状态含义。

## 4. 当前46的发送变量：1号侧 → 9号侧

“发送输入”由OPC客户端提供，通信程序负责类型校验、数据整合、组包和串口发送。当前共74项，AccessLevel为3（CurrentRead | CurrentWrite）。

| 序号 | 完整变量名（不含ns=2;s=） | OPC类型 | 允许写入的范围 / 格式 |
| --- | --- | --- | --- |
| 1 | `DATA.Header.detectorTemp3` | UInt32 | 0…255，协议原始字节；不自行换算温度 |
| 2 | `DATA.Header.detectorTemp6` | UInt32 | 0…255，协议原始字节 |
| 3 | `DATA.AKONs.1CYE18GH204.HW` | String | 969字节，严格1938个十六进制字符 |
| 4 | `DATA.PumpStationCtrl` | String | 8字节，严格16个十六进制字符 |
| 5 | `DATA.Buildings.11UBE.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 6 | `DATA.Buildings.11UBE.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 7 | `DATA.Buildings.11UBF.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 8 | `DATA.Buildings.11UBF.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 9 | `DATA.Buildings.11UBN.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 10 | `DATA.Buildings.11UBN.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 11 | `DATA.Buildings.11UBR.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 12 | `DATA.Buildings.11UBR.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 13 | `DATA.Buildings.11UBS.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 14 | `DATA.Buildings.11UBS.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 15 | `DATA.Buildings.11UBT.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 16 | `DATA.Buildings.11UBT.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 17 | `DATA.Buildings.11UBU.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 18 | `DATA.Buildings.11UBU.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 19 | `DATA.Buildings.11UBZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 20 | `DATA.Buildings.11UBZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 21 | `DATA.Buildings.11UCB.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 22 | `DATA.Buildings.11UCB.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 23 | `DATA.Buildings.11UJA.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 24 | `DATA.Buildings.11UJA.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 25 | `DATA.Buildings.11UJE.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 26 | `DATA.Buildings.11UJE.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 27 | `DATA.Buildings.11UJG.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 28 | `DATA.Buildings.11UJG.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 29 | `DATA.Buildings.11UJZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 30 | `DATA.Buildings.11UJZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 31 | `DATA.Buildings.11UKA.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 32 | `DATA.Buildings.11UKA.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 33 | `DATA.Buildings.11UKC.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 34 | `DATA.Buildings.11UKC.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 35 | `DATA.Buildings.11UKD.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 36 | `DATA.Buildings.11UKD.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 37 | `DATA.Buildings.11UKT.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 38 | `DATA.Buildings.11UKT.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 39 | `DATA.Buildings.11UMA.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 40 | `DATA.Buildings.11UMA.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 41 | `DATA.Buildings.11UMZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 42 | `DATA.Buildings.11UMZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 43 | `DATA.Buildings.11UQA.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 44 | `DATA.Buildings.11UQA.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 45 | `DATA.Buildings.11UQB.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 46 | `DATA.Buildings.11UQB.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 47 | `DATA.Buildings.11USG.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 48 | `DATA.Buildings.11USG.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 49 | `DATA.Buildings.11USP.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 50 | `DATA.Buildings.11USP.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 51 | `DATA.Buildings.11USZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 52 | `DATA.Buildings.11USZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 53 | `DATA.Buildings.11UYZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 54 | `DATA.Buildings.11UYZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 55 | `DATA.Buildings.12UBE.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 56 | `DATA.Buildings.12UBE.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 57 | `DATA.Buildings.12UBF.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 58 | `DATA.Buildings.12UBF.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 59 | `DATA.Buildings.12UBT.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 60 | `DATA.Buildings.12UBT.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 61 | `DATA.Buildings.12UBZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 62 | `DATA.Buildings.12UBZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 63 | `DATA.Buildings.13UBF.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 64 | `DATA.Buildings.13UBF.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 65 | `DATA.Buildings.13UBZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 66 | `DATA.Buildings.13UBZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 67 | `DATA.Buildings.14UBZ.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 68 | `DATA.Buildings.14UBZ.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 69 | `DATA.Buildings.1JME34.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 70 | `DATA.Buildings.1JME34.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 71 | `DATA.Buildings.1JMF10.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 72 | `DATA.Buildings.1JMF10.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |
| 73 | `DATA.Buildings.1JMF34.Fire` | UInt32 | 0…255，Fire首字节，见第5节 |
| 74 | `DATA.Buildings.1JMF34.Fire_01` | UInt32 | 0…4294967295，Fire后四字节大端UInt32，见第5节 |

不要将接收的 `DATA.PumpStationCtrl[0]` 与发送的 `DATA.PumpStationCtrl` 混淆；二者是文档定义的不同变量名。

发送输入中**不包含** `DATA.Header.nBlock.z`。本方发送身份由程序固定填写为1，客户端不能写入或在整包fields中附加该字段。

原始块String统一要求：

- 两个十六进制字符表示一个字节，例如8字节为16字符。
- 接受数字0…9、字母A…F/a…f；不含空格、换行、逗号、`0x`、冒号或其他分隔符。
- 长度必须严格一致，不能省略前导0，不得写入原始二进制ByteString。
- 空字符串不是“保持原值”，不足长度也不会自动补0。

## 5. Fire五字节拆分与参考值

本节只适用于 `DATA.Buildings.<名称>.Fire` 与 `DATA.Buildings.<名称>.Fire_01`。每栋楼原本的串口5字节拆分为两个 `UInt32` 变量：

- `DATA.Buildings.<名称>.Fire`：第0字节（`0…255`，发送超过255被拒绝）。
- `DATA.Buildings.<名称>.Fire_01`：第1…4字节按大端序（Big-Endian）组成的 `UInt32`（`0…4294967295`）。

所有接收和发送方向采用同一套拆包与组包规则，收发透传任意合法五字节组合。下表列出文档已确认的8组参考值：

| 含义 | 对应串口五字节（十六进制） | Fire（首字节，UInt32） | Fire_01（后四字节大端，UInt32） |
| --- | --- | --- | --- |
| 正常 | `0A 85 00 06 00` | `10` (`0x0A`) | `2231371264` (`0x85000600`) |
| 红色报警 | `01 88 00 07 00` | `1` (`0x01`) | `2281703168` (`0x88000700`) |
| 红色报警闪 | `01 C8 00 07 00` | `1` (`0x01`) | `3355444992` (`0xC8000700`) |
| 黄色报警 | `05 86 00 0C 00` | `5` (`0x05`) | `2248150016` (`0x86000C00`) |
| 黄色报警闪 | `05 A6 00 0C 00` | `5` (`0x05`) | `2785020928` (`0xA6000C00`) |
| 故障报警 | `06 82 00 12 00` | `6` (`0x06`) | `2181042688` (`0x82001200`) |
| 故障报警闪 | `06 C2 00 12 00` | `6` (`0x06`) | `3254784512` (`0xC2001200`) |
| 闭锁 | `09 85 00 04 00` | `9` (`0x09`) | `2231370752` (`0x85000400`) |

客户端按上表成对读写 `Fire` 与 `Fire_01`，不需要自行处理压缩、长度头或CRC。常亮与闪烁报警共用同一首字节（红警与红警闪均为 `1`，黄警与黄警闪均为 `5`，故障与故障闪均为 `6`），必须结合同楼宇 `Fire_01` 区分；发送状态切换时应成对写入。

该拆分不适用于 `DATA.AES.SGC85.State`（保持5字节10字符十六进制String），也不适用于HW、GMM或泵站原始块。依据 `91BAOWEIFENXI.xls` 状态表，开路、短路、手动等部分故障示例使用相同五字节，现有报文不能区分具体原因，不提供虚构的细分类。

请区分两种0：

- **Good / 0**：收到有效业务帧，该字节位置原始值确实为0（未列于上表的五字节同样原样透传）。
- **非Good / 0**：可能是尚无数据、停用或通信中断，不能据此判定设备状态。

发送必须选择真正的OPC **UInt32** 类型。下列写法不同：

| 写法 | 是否正确 |
| --- | --- |
| `Fire` 写 OPC UInt32 `1` 且 `Fire_01` 写 OPC UInt32 `2281703168` | 正确，红色报警（`01 88 00 07 00`） |
| OPC String `"1"` 或 `"2281703168"` | 错误，类型不符 |
| OPC Double/Float 数值 `1.0` | 错误，不是UInt32 |
| `Fire` 写 OPC UInt32 `256` | 错误，首字节超出 `0…255` |
| OPC String `"0188000700"` 写Fire | 错误，Fire不接受五字节字符串 |

整包JSON里的 `Fire` 和 `Fire_01` 也必须使用无符号整数（如 `1`、`2281703168`），不能写为字符串或浮点数。

## 6. 发送方式一：逐点写入

### 6.1 操作顺序

1. 确认本Session选中正确来源，检查串口和发送功能已经由现场负责人启用。
2. 读取 TransmitStatus，确认当前目标和 input_mode="individual"。
3. 在`require_complete`策略下首次写齐第4节的全部74项；`fill_normal`策略可只写实际提供的项，缺项由发送阶段补齐，不会把输入读值伪造为正常。
4. 值变化时写相应输入。通信程序按周期发送，send_on_change 开启时在串口可用时提前发送。
5. 对每一项检查Write的节点级结果。不能只看网络调用成功或整次服务请求成功。
6. 读取发送状态，核对策略、`send_ready`及补齐数量；输入条件满足仍须等待串口调度。

默认 fill_normal 仅补未写过的字段：1→9 使用历史样本的对应字段，9→1 未写入的楼宇补正常（`Fire=10`、`Fire_01=2231371264` / `0x85000600`）、原始块为零。require_complete 等待所有字段至少写入一次。

### 6.2 单点示例A：设置11UBE红色报警

在客户端的写入对话框中成对填写首字节与后四字节（管理端4840用下划线NodeId `DATA_Buildings_11UBE_Fire` 与 `DATA_Buildings_11UBE_Fire_01`）：

```text
NodeId：ns=2;s=DATA.Buildings.11UBE.Fire
Attribute：Value
Value类型：UInt32
Value：1
IndexRange：留空

NodeId：ns=2;s=DATA.Buildings.11UBE.Fire_01
Attribute：Value
Value类型：UInt32
Value：2281703168
IndexRange：留空
```

发送普通Value即可，不附带Bad/Uncertain状态码。检查每个节点的Write结果：

- Good：本次输入被接受。其他72项按缺项策略处理，实际发送等待串口调度。
- BadOutOfService：当前发送或串口停用，输入未被接受。
- 其他非Good：按第10节处理，不能当作刷新成功。

### 6.3 单点示例B：泵站控制原始块

```text
NodeId：ns=2;s=DATA.PumpStationCtrl
Value类型：String
Value：0000000000000000
IndexRange：留空
```

这只是长度正确的8字节格式示例，**不是确认过的业务安全指令**。实际值须由上层系统提供并确认。

### 6.4 逐点方式的一致性边界

逐点写入互相独立。即使一次OPC Write请求携带74个节点，也**不是74项全成全败的事务**；在分项到达与串口发送之间可能出现“部分字段新、部分字段旧”（同一楼宇的 `Fire` 与 `Fire_01` 分开写入时也可能短暂不同步）。

同一输入的并发写入可能因占用被拒绝。建议由一个写入任务串行管理数据刷新；需要整批一致性时改用第7节，而不是尝试通过写入顺序模拟原子性。

## 7. 发送方式二：整包原子提交（跨变量一致性时使用）

### 7.1 入口与操作步骤

整包通过写入一个String变量完成，不需要调用Method：

```text
NodeId：ns=2;s=TransmitSnapshot
Attribute：Value
Value类型：String
Value：完整JSON文本
IndexRange：留空
```

请求结构为 `{"revision": 当前版本, "fields": {完整发送字段}}`。

1. 使用**同一个Session**读取 `ns=2;s=TransmitStatus`，解析返回的JSON字符串，取得当前 `revision`。
2. 将全部74个当前业务值放入fields，不带接收字段，也不带Header身份字段。
3. 将整个JSON文本作为一个OPC **String**写入TransmitSnapshot。不要把JSON对象作为OPC结构体，也不要再次对整段JSON加一层外部字符串引号。
4. 检查该单节点的Write结果。Good后，成功提交的revision为本次请求值加1。
5. 值变化时使用当前 revision 提交完整新快照。原快照持续用于周期发送，直到成功替换或通信程序重启。
6. 再读TransmitStatus和需要的发送输入确认接受状态，观察complete_writes，而不是期待Write返回设备ACK。

管理端的读取来自订阅缓存，成功写入后短时间仍可能看到旧revision。等待状态推进；不要因此将旧revision/旧数据反复重投。每次成功的逐点写入也会推进同一revision。

### 7.2 当前46可用的完整74项示例：1号侧 → 9号侧

以下是**完整字段集**，没有省略项；HW使用了1938个十六进制字符（969字节）的全0示例。温度字节20/21、Fire及原始块均为格式演示值，不能直接作为真实业务数据使用。

示例revision为0，必须替换为刚从目标来源读取的当前值。当前46串口停用，实际写入预期被拒绝；本例不表示已经允许启用发送。

<!-- example: unit1-to9 -->

```json
{
  "revision": 0,
  "fields": {
    "DATA.Header.detectorTemp3": 20,
    "DATA.Header.detectorTemp6": 21,
    "DATA.AKONs.1CYE18GH204.HW": "000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000",
    "DATA.PumpStationCtrl": "0000000000000000",
    "DATA.Buildings.11UBE.Fire": 1,
    "DATA.Buildings.11UBE.Fire_01": 2281703168,
    "DATA.Buildings.11UBF.Fire": 10,
    "DATA.Buildings.11UBF.Fire_01": 2231371264,
    "DATA.Buildings.11UBN.Fire": 10,
    "DATA.Buildings.11UBN.Fire_01": 2231371264,
    "DATA.Buildings.11UBR.Fire": 10,
    "DATA.Buildings.11UBR.Fire_01": 2231371264,
    "DATA.Buildings.11UBS.Fire": 10,
    "DATA.Buildings.11UBS.Fire_01": 2231371264,
    "DATA.Buildings.11UBT.Fire": 10,
    "DATA.Buildings.11UBT.Fire_01": 2231371264,
    "DATA.Buildings.11UBU.Fire": 10,
    "DATA.Buildings.11UBU.Fire_01": 2231371264,
    "DATA.Buildings.11UBZ.Fire": 10,
    "DATA.Buildings.11UBZ.Fire_01": 2231371264,
    "DATA.Buildings.11UCB.Fire": 10,
    "DATA.Buildings.11UCB.Fire_01": 2231371264,
    "DATA.Buildings.11UJA.Fire": 10,
    "DATA.Buildings.11UJA.Fire_01": 2231371264,
    "DATA.Buildings.11UJE.Fire": 10,
    "DATA.Buildings.11UJE.Fire_01": 2231371264,
    "DATA.Buildings.11UJG.Fire": 10,
    "DATA.Buildings.11UJG.Fire_01": 2231371264,
    "DATA.Buildings.11UJZ.Fire": 10,
    "DATA.Buildings.11UJZ.Fire_01": 2231371264,
    "DATA.Buildings.11UKA.Fire": 10,
    "DATA.Buildings.11UKA.Fire_01": 2231371264,
    "DATA.Buildings.11UKC.Fire": 10,
    "DATA.Buildings.11UKC.Fire_01": 2231371264,
    "DATA.Buildings.11UKD.Fire": 10,
    "DATA.Buildings.11UKD.Fire_01": 2231371264,
    "DATA.Buildings.11UKT.Fire": 10,
    "DATA.Buildings.11UKT.Fire_01": 2231371264,
    "DATA.Buildings.11UMA.Fire": 10,
    "DATA.Buildings.11UMA.Fire_01": 2231371264,
    "DATA.Buildings.11UMZ.Fire": 10,
    "DATA.Buildings.11UMZ.Fire_01": 2231371264,
    "DATA.Buildings.11UQA.Fire": 10,
    "DATA.Buildings.11UQA.Fire_01": 2231371264,
    "DATA.Buildings.11UQB.Fire": 10,
    "DATA.Buildings.11UQB.Fire_01": 2231371264,
    "DATA.Buildings.11USG.Fire": 10,
    "DATA.Buildings.11USG.Fire_01": 2231371264,
    "DATA.Buildings.11USP.Fire": 10,
    "DATA.Buildings.11USP.Fire_01": 2231371264,
    "DATA.Buildings.11USZ.Fire": 10,
    "DATA.Buildings.11USZ.Fire_01": 2231371264,
    "DATA.Buildings.11UYZ.Fire": 10,
    "DATA.Buildings.11UYZ.Fire_01": 2231371264,
    "DATA.Buildings.12UBE.Fire": 10,
    "DATA.Buildings.12UBE.Fire_01": 2231371264,
    "DATA.Buildings.12UBF.Fire": 10,
    "DATA.Buildings.12UBF.Fire_01": 2231371264,
    "DATA.Buildings.12UBT.Fire": 10,
    "DATA.Buildings.12UBT.Fire_01": 2231371264,
    "DATA.Buildings.12UBZ.Fire": 10,
    "DATA.Buildings.12UBZ.Fire_01": 2231371264,
    "DATA.Buildings.13UBF.Fire": 10,
    "DATA.Buildings.13UBF.Fire_01": 2231371264,
    "DATA.Buildings.13UBZ.Fire": 10,
    "DATA.Buildings.13UBZ.Fire_01": 2231371264,
    "DATA.Buildings.14UBZ.Fire": 10,
    "DATA.Buildings.14UBZ.Fire_01": 2231371264,
    "DATA.Buildings.1JME34.Fire": 10,
    "DATA.Buildings.1JME34.Fire_01": 2231371264,
    "DATA.Buildings.1JMF10.Fire": 10,
    "DATA.Buildings.1JMF10.Fire_01": 2231371264,
    "DATA.Buildings.1JMF34.Fire": 10,
    "DATA.Buildings.1JMF34.Fire_01": 2231371264
  }
}
```

检查点：只有74个fields；11UBE的 `Fire=1` 与 `Fire_01=2281703168`（`0x88000700`）表示红色报警，其余楼宇示例 `Fire=10` 与 `Fire_01=2231371264`（`0x85000600`）表示正常；HW必须保留完整1938字符。若从排版工具复制，请确认没有把长字符串截断或插入换行。

### 7.3 原子模式规则

- 所有字段先完成名称、类型、长度和状态校验，再一次接受整份快照；失败不会只更新前半包。
- 缺项、多项、重复键、错误类型、非法状态、错误长度或revision冲突均整体拒绝；失败保留上次成功值。`fill_normal`不放宽原子请求的完整字段校验。
- 单次完整请求最大64KiB；String采用正常JSON文本编码。
- 首次整包成功后，目标通信程序本次进程进入 `atomic` 模式。后续**不能再逐点写入**，必须继续提交完整快照，不能随意混用。
- 同一物理来源的所有客户端共用该模式和revision。关闭或重建OPC Session不会退出atomic模式。
- 通信程序重启会清空发送输入、revision和模式；客户端必须重新读取状态，再按模式提供输入。重新使用整包入口仍须完整字段；不能只在OPC重连时假定通信程序也重启了。
- 多变量“一包一致”只由TransmitSnapshot保证；多个独立OPC Read也不构成跨请求的一致性快照。

若revision冲突，先重新读取目标来源的状态，确认是否有其他写入者或是否刚切过来源，再依据最新业务数据重新组织完整包。

若请求超时/连接中断，结果可能不明；**不要盲目重发旧快照**。重新连接、核实来源和当前状态，必要时核对输入值，确认后再提交最新完整数据。多个写入者存在时，revision增加本身不能证明“是哪一个客户端的包被接受”。

### 7.4 反向角色的完整25项示例：9号侧 → 1号侧

仅供以后配置为“9号发送侧”的实例使用。**不能将此25项示例写到当前46的74项发送入口**；会因字段集不匹配被拒绝。

反向角色接收第4节的1→9清单（含Header共75项，只读），发送第3节清单中除Header外的25项（读写）。角色改变的是权限和方向，原变量名不改。

<!-- example: unit9-to1 -->

```json
{
  "revision": 0,
  "fields": {
    "DATA.AES.SGC85.State": "0285000000",
    "DATA.AES.GMM1": "0000000000000000000000000000000000000000000000000000000000000000000000",
    "DATA.PumpStationCtrl[0]": "0000000000000000",
    "DATA.Buildings.91UBH.Fire": 1,
    "DATA.Buildings.91UBH.Fire_01": 2281703168,
    "DATA.Buildings.91UGM.Fire": 10,
    "DATA.Buildings.91UGM.Fire_01": 2231371264,
    "DATA.Buildings.91UGQ.Fire": 10,
    "DATA.Buildings.91UGQ.Fire_01": 2231371264,
    "DATA.Buildings.91UKT.Fire": 10,
    "DATA.Buildings.91UKT.Fire_01": 2231371264,
    "DATA.Buildings.91UKZ.Fire": 10,
    "DATA.Buildings.91UKZ.Fire_01": 2231371264,
    "DATA.Buildings.91UYA.Fire": 10,
    "DATA.Buildings.91UYA.Fire_01": 2231371264,
    "DATA.Buildings.91UZD.Fire": 10,
    "DATA.Buildings.91UZD.Fire_01": 2231371264,
    "DATA.Buildings.11UGS.Fire": 10,
    "DATA.Buildings.11UGS.Fire_01": 2231371264,
    "DATA.Buildings.12UGS.Fire": 10,
    "DATA.Buildings.12UGS.Fire_01": 2231371264,
    "DATA.Buildings.13UGS.Fire": 10,
    "DATA.Buildings.13UGS.Fire_01": 2231371264,
    "DATA.Buildings.91UYZ.Fire": 10,
    "DATA.Buildings.91UYZ.Fire_01": 2231371264
  }
}
```

反向同样先读取自己的revision；值变化时整包更新，Fire拆分规则与参考值不变。`DATA.AES.SGC85.State`仍为原始5字节String，不拆分，缺项补齐时使用全零原始块而非楼宇Fire正常值。

## 8. 刷新、超时和实际串口发送的关系

| 项目 | 默认值 | 客户端需要做什么 |
| --- | --- | --- |
| 客户端写入 | 首次及值变化时 | 进程重启后重新写入当前值 |
| 串口周期发送间隔 | 5000ms | 程序按时隙发送最新有效快照，不由客户端逐字节发送 |
| 值变化触发 | false | 改为true后值变化尽快发送整包，同时保留周期发送；同值写入不触发 |
| 缺失输入处理 | fill_normal | 1→9按历史接收样本补齐（含故障/非标准五字节）；9→1楼宇补正常（`Fire=10`、`Fire_01=2231371264`）、其余补零；可改为require_complete（不全停发） |
| 对方接收数据超时 | 15000ms | 长时间没有有效对方业务帧，接收变量输出坏质量 |

兼容节点 InputRefreshIntervalMs 和 InputTimeoutMs 在本版均返回 0。

**“有变化立即写”始终指客户端立即向OPC提交最新输入。** 默认仅按周期发送；网页开启“值变化触发发送”后，变化会在下一个安全机会尽快发送最新整包，并保留无变化的周期发送。实际发送仍受启动错峰、对方正在发送的帧、空闲间隔和串口状态限制，程序不会为新值打断对方帧。

这是**当前状态快照同步**，不是逐条事件/控制队列。同一发送时隙前连续更新（例如首字节1→5→10），可能只发出最后的10，不保证三个中间状态都在线路出现。原采集程序的 `_Send` FIFO与本接口是两回事；需要每个动作逐条执行时，不能用本同步接口代替命令协议。

同一串口最多一包在发送。发送开始后该包内容固定；期间收到的新输入只覆盖最新待发快照，不追加到驱动发送队列。程序继续接收对方数据，等待驱动输出队列排空后，再按实际压缩帧长度与串口参数完成保守线速保护，最后满足本机发送后的空闲间隔及对方帧避让条件，再发最新整包。周期也从该完成时刻重新计时。

线速预算包括起始位、数据位、校验位和停止位。驱动队列为0不等于USB/UART内部没有数据，因此还保留完整实际帧的线速保护。提交给驱动仍受`write_timeout_ms`约束；独立排空阶段从最后一次驱动接受完成起，最多等待`max(write_timeout_ms, 20 ms) + 2 × 完整帧线速预算`，没有无期限阻塞的flush。该完成判断不是对方接收或业务ACK，也不能证明故障硬件的内部状态。

客户端断开后，通信程序继续按周期发送本进程内最后成功写入的值。重启后由客户端重新提供当前值；此时尚未写入的字段执行缺项策略。

## 9. 状态监视：怎样判断接收、接受和发送

### 9.1 四个辅助变量

均位于 `Objects → Devices`，与业务变量一样受该Session组内选源影响。

| 完整NodeId | 类型 / 权限 | 用途 |
| --- | --- | --- |
| `ns=2;s=TransmitSnapshot` | String，读写 | 写入完整原子请求；读取返回状态JSON，**不是上次提交原文** |
| `ns=2;s=TransmitStatus` | String，只读 | 当前输入与发送状态JSON |
| `ns=2;s=InputRefreshIntervalMs` | UInt32，只读 | 本版为 0，无周期刷新要求 |
| `ns=2;s=InputTimeoutMs` | UInt32，只读 | 本版为 0，已写入值不过期 |

当前46共104个业务/辅助节点：26接收变量＋74发送输入＋以上4项。两侧的总数相同，但收发权限和发送输入数量不同。

### 9.2 TransmitStatus字段

| JSON字段 | 含义及判断方式 |
| --- | --- |
| `revision` | 目标发送缓存的版本；逐点成功写入及整包成功提交均加1，不是发送次数 |
| `input_mode` | `individual`逐点模式；`atomic`整包模式 |
| `transmit_enabled` | 配置中的发送开关；true不等于串口已就绪或对方已连接 |
| `send_on_change` | 是否在有效发送内容变化后尽快发送；仍受半双工避让和启动错峰限制 |
| `missing_input_policy` | `fill_normal`补齐默认值；`require_complete`任一缺失则停发 |
| `input_expiry_enabled` | 本版固定为 false |
| `required_inputs` | 必需发送输入数；当前46为74，反向为25 |
| `received_inputs` | 本进程已接受的不同字段数 |
| `stale_inputs` | 本版固定为 0 |
| `missing_inputs` | 尚未由客户端提供的字段数 |
| `filled_inputs` | 当前可发送包采用默认值补齐的字段数；不是客户端已写入数量 |
| `snapshot_fresh` | 客户端提供的输入是否实际齐全；false时补齐策略仍可能允许发送 |
| `send_ready` | 开关及输入策略已满足；仍须串口打开和调度机会，不代表已发送 |
| `send_wait_reason` | 不可发送原因，如`port_disabled`、`transmission_disabled`、`missing_inputs`、`stale_inputs`、`tx_result_unknown`；空字符串不证明实际串口已写出 |
| `change_pending` | 当前有效发送内容与最近完整写出内容不同，待下一次发送；不代表每次中间变化都排队 |
| `input_refresh_interval_ms` | 0，无刷新要求 |
| `input_timeout_ms` | 0，无输入有效期 |
| `snapshot_age_ms` | 普通fields输入方式可能为null；不要用null推断从未收到或发生故障 |
| `transmit_state` | `idle`无在途包，仍可能等周期/避让；`writing`正在提交字节；`draining`等待排空和线速保护；`uncertain`发送完成状态不明 |
| `transmission_in_progress` | true表示写入或排空阶段；尚不能判定当前包已完成 |
| `tx_result_unknown` | true表示无法确认TX完成；保留维护占用并停止自动发送，普通串口重连不清除、不重投旧包 |
| `complete_writes` | 本次进程通过驱动排空及保守线速保护的完整帧累计次数，周期发送也会增加，不与revision一一对应 |
| `last_send_error` | 最近发送错误；空字符串不等于已发送成功，可能尚未尝试 |
| `meaning` | 状态语义说明文本 |

当前停用且刚启动时，常见状态为：transmit_enabled=false、required_inputs=74、received_inputs=0、complete_writes=0。这与停用配置一致，不是队列丢失。

### 9.3 三种“成功”不要混淆

| 看到的结果 | 能说明什么 | 不能说明什么 |
| --- | --- | --- |
| 发送变量Write返回Good | 通信程序接受了这一项输入 | 其他字段齐全、已经发出 |
| TransmitSnapshot Write返回Good | 完整快照校验通过并原子接受 | 对方已经收到或动作完成 |
| complete_writes增加 | 当前帧已通过驱动排空和保守线速保护 | 对方已接收、已处理或动作已完成 |

本同步协议没有对方逐包接收ACK，**不要等待 `00 50 50` 作为本接口的成功依据**；该ACK属于原采集控制命令，不能套用到机组同步。

本接口的常规状态刷新不逐条进入原 `_Send` 命令审计列表。请观察TransmitStatus、业务质量及实际对方反馈，而不是只在“命令记录”页寻找每个数据输入。

若排空超时、取消或驱动不支持/无法查询输出队列，不能把结果不明算作发送完成。`tx_result_unknown=true`时请保留原错误和维护作业，交维护人员核对；程序不自动续发，安全排空也不会伪装成功。不要删除维护状态或换操作编号反复重启来清除提示。

## 10. 数据质量与写入失败处理

### 10.1 Read/Subscribe时

必须同时使用Value与DataValue.StatusCode，不能只显示数值。

| 质量 | 十六进制码 | 客户端含义与处理 |
| --- | --- | --- |
| Good | `0x00000000` | 当前业务值有效；辅助状态节点Good仅表示诊断状态可读 |
| BadWaitingForInitialData | `0x80320000` | 已启用但尚无首份有效数据/输入 |
| BadNoCommunication | `0x80310000` | 串口/对方数据超时，或管理端与下级连接不可用；结合来源连接及发送状态定位 |
| BadConfigurationError | `0x80890000` | 解析/字段配置不匹配、所选来源缺点等配置问题 |
| BadOutOfService | `0x808D0000` | 停用、退出或退役；当前46停用通信节点出现此质量是预期结果 |

经本文主入口——管理端4840——读取时，接收超时或来源断线导致BadNoCommunication，管理端将这些非计算变量按类型清零：UInt32为0，String为空字符串，并保留可用的源时间。清零只影响对外读取，不表示客户端成功提交了0或清除了下级缓存。

发送字段的 SourceTimestamp 保留最后成功写入的时间；串口重复发送不会刷新这个时间。

接收变量SourceTimestamp表示完整有效报文解析后的本方接收时间，不是对方设备内部时间。发送输入的SourceTimestamp表示最后一次成功输入时间；ServerTimestamp不是“最后正常接收时间”。

### 10.2 Write时

每次检查WriteResponse中**对应节点的结果**。服务请求本身无异常，不代表每个变量都写成功。

| 常见结果 | 处理 |
| --- | --- |
| Good | 已接受输入，不等于串口或业务完成 |
| BadOutOfService | 检查停用、维护、程序退出状态；当前停用环境不得持续重试 |
| BadNotWritable | 选到了接收变量/只读辅助变量；核对权限和方向 |
| BadTypeMismatch / BadInvalidArgument / BadConfigurationError | 核对真正的OPC类型、字段集、状态值、String长度及模式；不同校验层可能返回不同码 |
| BadInvalidState（整包） | revision冲突；重新核对目标来源和当前版本，不覆盖他人新数据 |
| BadWaitingForResponse | 可能有维护、选源锁或同一输入在途占用；先检查状态，避免高频并发重试 |
| BadIndexRangeInvalid | 清空IndexRange；名称中的[0]不是OPC数组 |
| BadNodeIdUnknown | 节点不存在；检查是否还在使用旧前缀名，或连接到错误角色/实例 |
| BadTimeout / 请求中断 | 结果可能不明；对账后提交最新状态，不盲目重放旧包 |

逐点方式即使字段显示AccessLevel=3，也可能因atomic模式拒绝写入。此时应继续整包提交，不能通过换Session绕过模式限制。

### 10.3 收不到预期数据时的排查顺序

1. 查客户端是否连接46管理端4840，而不是其他环境。
2. 查本Session选源是否为communicate-46，来源是否连接正常。
3. 查变量名、数据类型、收发方向及是否旧前缀。
4. 查DataValue质量；当前停用时先停止数据发送测试，不把坏质量当正常业务值。
5. 查input_mode、required_inputs、received_inputs、stale_inputs、snapshot_fresh。
6. 核对目标节点、每次 Write 的结果和最后成功写入时间。
7. 查complete_writes是否推进、last_send_error是否出现错误。
8. 若已完整写出但对方未收到，由现场人员继续核对线路、串口参数、实际角色及对方程序；不能只凭OPC Write Good认定对方故障。

## 11. 客户端联调检查表

- [ ] 使用完整原始变量名和正确命名空间，未添加任务/方向前缀。
- [ ] 已在执行Read/Subscribe/Write的同一Session中核对选源。
- [ ] Fire与Fire_01均使用UInt32（Fire取0…255，Fire_01取后4字节大端UInt32）；原始块使用定长String。
- [ ] Header只读，整包fields不包含Header。
- [ ] 已选择逐点或整包方式，未将多个普通Write误认为原子事务。
- [ ] 核对变化触发及缺项策略；采用原子提交时提供全部字段。
- [ ] 核对每项 Write 的结果。
- [ ] 多写入者已协调；revision按目标来源读取，不写死。
- [ ] 接收画面显示质量及时间，不将坏质量的0当正常。
- [ ] 明确“输入接受 / 串口写出 / 对方确认”三者区别。
- [ ] 已确认当前串口停用边界；未把OPC接入测试当作真实物理收发验收。

本次仅提供客户端说明，不更改角色、开关、配置、安全策略或运行服务。本文未实现或宣称支持9→2布局；其变量名和完整报文布局不能与9→1混用。
