# 1→9 默认载荷

`unit1-to9.bin` 是46现场北京时间2026-10-30 19:13:46.268868135成功接收并解析的1→9报文解压后的1156字节载荷，对应 `tests/fixtures/unit1-to9-field-rx-20261030.hex`。原始记录位于46 `rcd_communication_diagnostics_20261030_PRJ0jz/enable-serial/instability-frames.json`，direction=rx、state=decoded、CRC有效。用户在2026-11-10明确要求使用现场接收快照替换此前粘贴报文模板；两者offset20分别为0x21与0x15。当前载荷SHA-256为 `9e34613b7e6bca73ea1a6357f3fb313d6b9c077695a491c337df17fdba6cd1da`。

仅 `unit1-to9-v1` 的 `fill_normal` 补齐路径使用此固定模板。客户端有效输入逐字段覆盖模板；原子快照仍要求完整。启用过期检查时，过期字段恢复模板值。`require_complete` 不使用模板补齐；9→1 保持原来的楼宇正常、原始块补零策略。

模板原样保留 HW、泵站及所有楼宇字节，包括 32 项故障编码 `06 82 00 12 00` 和最后 3 项未知编码 `00 85 00 03 00`。它不是全正常数据，不是实时状态；内部历史时间、计数等不作推测修改。OPC 输入质量和时间不被模板伪造。每次发送重新生成压缩和 CRC，不直接复用原始线缆帧，不随实时接收包自动变化。
