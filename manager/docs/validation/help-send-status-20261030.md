# 命令状态帮助补充（2026-10-30）

只补充帮助及说明，不修改命令执行、FIFO、OPC节点或协议，不部署、不重启现场程序。

- 帮助中心“下发命令、队列与结果”新增“_Send状态码0/1/2/3/4和IDLE”，追加在原有详情之后，保留原章节及截图索引。
- 明确String类型：0为旧兼容复位/占位，1为正常流程中收到ACK，2可为排队或执行中，3为非成功终态，4未定义；IDLE及空值不证明某条命令已完成。
- 区分Write受理、设备ACK、设备动作反馈；手动状态写不能当成功证据或清空队列。同步Method失败为Bad且无输出参数；CommandResult使用JSON。站点状态、Fire编号与UA质量码分别说明。
- 同步更新`使用说明.md`和`command-tracking.md`。另一个Agent只读核对了Rust状态映射、管理端排队/终态映射及Method输出，没有阻断问题。

46隔离目录：`/home/lenovo/code/rcd_help_status_20261030_W2E8se/`。

| 验证 | 结果 |
| --- | --- |
| `npm test -- src/features/help/content.test.ts --maxWorkers=1 --minWorkers=1` | 11项通过，含新状态表及章节搜索回归；`logs/help-tests.log` |
| `npm run build` | TypeScript及Vite通过；`logs/web-build.log` |
| 本地`git diff --check`（本次文件） | 通过；未在本机运行构建或测试 |

首次隔离副本缺少既有TypeScript测试引用的contracts目录，补齐只读夹具后构建通过，未改业务源码来规避检查。未进行现场硬件收发或网页上线验收；运行中的帮助页面仍须后续发布才会更新。未提交或推送。
