# SBOX 交付与验收清单

已勾选表示代码与对应的本地检查已经交付。物理主机验收有单独条目。

- [x] `cmd/sboxd`、`internal/state`、`internal/control`。鉴权、任务、并发预算、SQLite WAL、WebSocket 有序重放、工程工作台嵌入、断电重启时未结算预留处理。
- [x] `cmd/sbox-guest`、`cmd/sbx`、`cmd/sbox-mcp`。静态 Rust/musl Guest、有界日志、PTY、进程组取消、范围读取、任务专属 socket 和八个 MCP 工具。
- [x] `internal/runtime`、`deploy/`。crun、CHV、QEMU 启动适配器，EROFS/pmem、virtio-fs、XFS 配额、cgroup 回收、快照恢复实现和硬件测试入口。
- [x] `internal/egress`、`internal/runtime/network.go`。离线、实验室网段、受限拉取、审计出口。规则和代理单元测试。
- [x] `internal/agent`、`internal/proxy`。双引擎协议、任务假令牌、有界 SSE 解析、预留与结算。真实 Pi/Claude 命令行控制协议以及本地 TLS 上游夹具测试。
- [x] `web/`。三栏工作台、虚拟事件流、GPU/Canvas 终端、时间轴、快照/恢复、预算编辑、配置、快捷键。八种场景截图；实际 daemon 的登录、持久化和实时事件检查。
- [x] `scripts/verify_acceptance.sh`、`verification/`。构建、静态尺寸、Go race/vet、Guest 取消、流式预算、实际浏览器和缺少主机条件时的非零退出。
- [x] PVE 上实测 L1/L2/L3、五节点 DAX、L2 空载 PSS、实体任务级联打断、virtio-fs 路径、网络边界、XFS 块与 inode 配额、四个执行域的凭证哨兵。
- [x] 真实免费模型逐请求核对 token，验证触限、加额、进程清理和重启持久性。美元计费可选。
- [ ] L2 冷启动与恢复时延、500k PPS 满载控制面、故障窗口控制域内存波动。各项读数及完成标准见[阶段验收报告](verification/STAGE-2.md)。
- [x] 日志可视窗口优化后三次集成测试分别达到 60.002606、60.002280、60.003187 FPS，均无长任务，CLS 为 0。
- [ ] 物理 GPU 长时间端到端实测，当前 Chromium 使用软件 WebGL。
- [x] 原生 Pi 会话树按父 ID 和游标分页浏览。Pi 成功结束后在全 L2 拓扑空闲时自动保存恢复点。恢复建立独立原生会话，真实 Pi 验证归档叶、分叉内容、独立追加和重新打开。
- [ ] 没有保存 guest RAM 的历史条目仍可浏览，无法回到该条历史状态。
- [x] 恢复日志与暂存目录不挂载给来宾。实际 SIGKILL 覆盖移动旧文件、部分新文件安装、回滚和 SQLite 提交前后，并对每个状态重放两次。等额 XFS 项目回退保留工作区根和原始文件 inode。托管 XFS 实测验证额度受限、两项目换入，以及 Pi 项目重标途中 SIGKILL 后回退。
- [x] 真实 Pi 重启后打开 SQLite 提交的分支，即使弃用会话的修改时间更新。SIGKILL 恢复测试同步核对选中的会话文件、工作区和使用量。
- [ ] 物理端到端 Pi 恢复门槛。`SBOX_HARDWARE_DIR` 指向已准备的 XFS 卷时，`python3 scripts/verify-pi-checkpoints.py` 以真实 Pi 和 L2 来宾测 20 次完整 REST 热恢复，再独立采集一次阶段追踪，并验证拒绝回退和守护进程重启后的冷恢复。

- [x] 真实 Pi、受控 TLS 上游、REST、Supervisor、SQLite 与命名空间 Guest 联调。覆盖用户 Interrupt 和预算 429 两条回收路径。
- [x] 多节点恢复失败回退测试；浏览器注销持久化及 WebSocket 回收；MCP 并发打断和取消。
- [x] 8,192 条会话记录、512 个快照、大帧背压、短页与单条超大事件回放检查。
- [x] 同机 SQLite 事件持久化基准、Go 漏洞数据库检查与 npm 依赖审计。见 [云端验收](verification/CLOUD.md)。
