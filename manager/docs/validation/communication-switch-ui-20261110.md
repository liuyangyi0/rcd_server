# 通信开关页面修复与 46 部署记录

## 改动

- 将通信开关明确命名为“串口总开关”“接收数据”“发送数据”，与“本方通信角色”一起放入常用参数的“通信角色与启停”分组。
- 说明接收和发送可同时启用，但均依赖串口总开关；显示的是草稿状态，保存并重启后才生效。
- 切换角色时突出提示点表匹配会将三个开关重置为停用。先校验角色草稿，再选择需要启用的开关并重新校验，最后保存并申请重启。角色尚未校验时禁用开关，避免产生会被覆盖的操作。
- 取消角色切换可保留已有开关编辑；同步更新帮助说明。没有修改通信后端的角色切换及安全停用语义。

## 远端验证

全部构建与可执行测试在 192.168.10.46 完成，本地仅编辑和查看证据。

- 三个针对性 Vitest 文件，共 24 项通过：ConfigParameters、configParameterPresentation、帮助内容契约。
- TypeScript/Vite 构建通过；`RCD_VERIFY_WEB_HELP=1 go test ./web -count=1` 通过；最终二进制 `check-web` 通过。
- 部署后使用远端浏览器实际打开配置页，确认三个开关默认可见；切换角色出现停用提示、开关禁用并预览为关闭；恢复原角色后草稿恢复。未提交配置或触发通信程序重启，浏览器错误为零。
- 浏览器检查时现有角色为 unit1，三个开关均为开启。本次未改变其值，也不将页面验收视为真实串口收发验收。

## 发布结果

- 仅通过 Semaphore 原生升级流程更新 46 OPC 管理端，任务 **130336** 成功。
- 版本：`0.6.32-switches.20261110.1`。
- 实际运行二进制 SHA-256：`2cdca59f48436b891d709658b9ec3c1d8a5afa6bfb54a682ea092e8fe170d8dc`。
- 启动时间：2026-11-10 21:08:07（北京时间）；检查时 NRestarts=0，healthz 返回 ok。
- 原采集、Agent、通信程序运行映像未更换；30、58未部署本次版本。

证据位于 46：`/home/lenovo/code/rcd_identity_20261110/`，包括 `switch-ui-browser-result.json`、`switch-ui-common.png`、`switch-ui-role-warning.png`、`switch-ui-binary-final.log` 和 `platform-switch-ui-upgrade-46/`。最终发布包为 `manager-switch-ui-final.rcd.tar.gz`。
