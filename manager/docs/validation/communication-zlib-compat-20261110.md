# 46 通信压缩兼容修复

原客户端 `rcd_server_communicate/client/Cargo.toml` 启用了 flate2 的 `zlib` 后端；`client/src/frame_parser.rs::Packet::to_frame` 使用 `Compression::new(2)`、三个小端 UInt16 长度和末尾小端 CRC32。新通信程序保留等级2，但合并时使用了 `rust_backend`。对同一载荷，新后端输出85字节压缩数据，而参考报文为80字节。

本轮将通信程序 flate2 后端恢复为 zlib，Cargo.lock 固定新增 libz-sys 1.1.22，保留串口库、发送时序及现场配置。未修改采集程序依赖。

46隔离环境唯一针对性回归：`cargo test --offline --manifest-path timing-source/communicate/Cargo.toml --test frames legacy_zlib_level_two_matches_received_wire_bytes`，1项通过。测试解码真实参考帧后重新编码，比较完整报文，确保包括压缩字节、包头和CRC均一致，不只比较解压载荷。发布构建通过。

版本：`0.3.7-zlib.20261110.1`；发布ID：`communicate-zlib-compat-20261110-1`；包SHA-256：`d74e0b6a6d4670cafb241a2812b897089cb7132de865c2cb8ea2d692581f4be4`。

证据目录：46 `/home/lenovo/code/rcd_identity_20261110/`，`zlib-wire-test.log`、`build-zlib-compat.log`、`platform-zlib-compat-upload-package/`。

## 部署结果

Semaphore任务130593成功。22:31:16启动新通信进程PID303533，实际运行映像与安装文件SHA-256均为 `9d1c5e803833e0f64d0c390b8e4710b775d178097f3b8d70598df550c1b2c53d`。本轮正常安全停止、启动均成功，无人工状态恢复；仅更新通信程序，Agent、管理端、采集程序不重启。

22:31:51管理端已重新取得通信状态：已完整发送6包（540字节），解码收到6包，串口错误、解码错误、重连均0，发送结果未知为false。配置及点表SHA校验未变。完整报文字节对比证据保存在 `zlib-current-wire-evidence.json` 与 `zlib-deployment-result.json`。本地发送记录不能代替对端接收确认。

## 对比对象澄清

上述完整一致针对用户提供并保存为fixture的参考帧，不代表与46全部历史RX记录一致。后续按用户要求读取46 `rcd_communication_diagnostics_20261030_PRJ0jz/enable-serial/` 保存的真实RX/decoded记录，按时间与HEX去重找到34条1→9记录：24条90字节、10条88字节，均解压为1156字节。本次找到的历史样本未包含91字节，不能据此断言现场从未收到91字节。

现发送默认载荷与已找到的现场记录无整包完全匹配；最接近的是北京时间2026-10-30 19:13:46的90字节接收帧，解压数据仅offset20（第21字节）不同：当前0x15，历史0x21，位于不透明HW数据块，含义未确定。其余1155字节一致。不得把这项差异解释为已证实的协议错误或时间字段。数据内容变化可以改变压缩后的长度，整包长度不是固定常量。

取证：46工作目录 `historical-unit1-rx-search.json`、`actual-rx-versus-current-tx.json`。本次只读核对，未更改默认数据或部署。

## 默认快照改用现场记录

随后用户明确要求使用现场数据。将 `unit1-to9.bin` 改为上文北京时间19:13:46真实RX快照的完整解压载荷；新增独立fixture `unit1-to9-field-rx-20261030.hex`，保留原粘贴帧用于压缩后端回归。默认载荷原有测试改为引用现场fixture，补充 `field_received_default_matches_original_wire`，验证默认载荷重新编码后与完整现场帧逐字节相同。

46仅执行该项针对性测试，1项通过，发布构建通过。版本 `0.3.8-field.20261110.1`，包SHA-256 `c517d80868f8e5b25e3974ccdde1f1fa98523a647eaa7847ebe020845d84458e7`。仍是固定历史快照，保留故障/未知状态原字节，不宣称全正常；客户端字段覆盖和9→1行为不变。

平台任务130631成功，22:44:07安全启动PID313632，收发设置保留。22:44:37取得5个完整发送帧，均与选定现场90字节帧一致；发送错误为空、结果未知false、接收已解码3包。但当时距最近接收约19秒，状态为peer snapshot timeout，不能声称双方通信始终正常。证据 `field-current-wire-evidence.json`、`field-default-deployment-result.json`。

用户随后指出希望采用今天的现场数据。该版本当时已进入平台安装，完成后恢复收发，未擅自再换模板。核查今天三个相关工作目录保存的JSON快照，未找到今天RX/decoded的1→9整帧；17:33—17:34快照对应接收字节0，稍后快照为9→1。不能由有限快照断言今天未收到过1→9。源码确认原始帧仅保留进程内最近128条事件，未持久化，轮转覆盖或重启会丢失未导出的历史帧；普通日志不含完整原始字节。本轮没有删除日志。选择10月30日记录前未先核清今天记录，是本轮执行遗漏。
