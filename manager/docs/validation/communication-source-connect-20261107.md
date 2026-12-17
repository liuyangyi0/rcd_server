# 30、58接入46通信来源（2026-11-07）

用户授权接入，通过管理端已有认证REST接口热配置，未部署二进制、重启服务或修改串口/发送设置。

两台新增分组 `unit-sync-46`（机组数据同步）、来源 `communicate-46`（46 串口通信程序），连接 `opc.tcp://192.168.10.46:4842/`，沿用46的 Basic256Sha256 / SignAndEncrypt / Anonymous。发现目录Ready、连接Connected后，以分组revision设置默认来源为 `communicate-46`。未改变原串口采集组、来源、Session选源或Agent绑定。

## 验收

- 两台各发现58个节点：54个业务点及4个辅助节点；54个业务点中40个接收点只读、14个发送输入可写。
- 在46运行只读OPC验收，逐一检查54个业务节点的下划线NodeId、BrowseName、DisplayName、数据类型、AccessLevel；旧点号NodeId返回BadNodeIdUnknown。每台54个监控项全部收到初始通知。验收工具不包含Write或Call，不触发现场业务发送。
- 40个接收点均Good；11个已写入但过期的发送输入为BadNoCommunication，3个未写入输入为BadWaitingForInitialData。读取46、30、58诊断，三者均显示received_inputs=11、stale_inputs=11、missing_inputs=3、filled_inputs=14、fill_normal、send_ready=true，来源连接正常。这些发送输入质量不是新接入链路断开。
- 两台浏览器实际打开点位列表、串口通信页和帮助说明，均显示54个业务点，无页面异常；healthz/readyz正常。
- 既有Session的选源不被默认源修改覆盖；需要访问新组的客户端可重新连接后浏览，或显式选择该组来源。

远端证据：`/home/lenovo/code/rcd_communication_connect_20261107/`，含接入前配置快照、创建返回值、默认源配置、网页截图、`web-result.json`、`opc-result.log`、三台最终诊断快照与只读验收源码。配置快照仅留远端私有目录，不加入Git。
