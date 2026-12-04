# SBOX 交付与验收清单

已勾选表示代码与对应的本地检查已经交付。物理主机验收有单独条目。

- [x] `cmd/sboxd`、`internal/state`、`internal/control`。鉴权、任务、并发预算、SQLite WAL、WebSocket 有序重放、工程工作台嵌入、断电重启时未结算预留处理。
- [x] `cmd/sbox-guest`、`cmd/sbx`、`cmd/sbox-mcp`。静态 Rust/musl Guest、有界日志、PTY、进程组取消、范围读取、任务专属 socket 和八个 MCP 工具。
- [x] `internal/runtime`、`deploy/`。crun、CHV、QEMU 启动适配器，EROFS/pmem、virtio-fs、XFS 配额、cgroup 回收、快照恢复实现和硬件测试入口。
- [x] `internal/egress`、`internal/runtime/network.go`。离线、实验室网段、受限拉取、审计出口。规则和代理单元测试。
- [x] `internal/agent`、`internal/proxy`。双引擎协议、任务假令牌、有界 SSE 解析、预留与结算。真实 Pi/Claude 命令行控制协议以及本地 TLS 上游夹具测试。
- [x] `web/`。三栏工作台、虚拟事件流、GPU/Canvas 终端、时间轴、快照/恢复、预算编辑、配置、快捷键。八种场景截图；实际 daemon 的登录、持久化和实时事件检查。
- [x] `scripts/verify_acceptance.sh`、`verification/`。构建、静态尺寸、Go race/vet、Guest 取消、流式预算、实际浏览器和缺少主机条件时的非零退出。
- [x] 独立宿主 上实测 L1/L2/L3、五节点 DAX、L2 空载 PSS、实体任务级联打断、virtio-fs 路径、网络边界、XFS 块与 inode 配额、四个执行域的凭证哨兵。
- [x] 真实免费模型逐请求核对 token，验证触限、加额、进程清理和重启持久性。美元计费可选。
- [ ] L2 冷启动与恢复时延、500k PPS 满载控制面与故障窗口控制域内存波动。含真实 Pi 的端到端恢复及本轮云端 KVM、独立宿主 原始现场读数见[本轮验收](verification/STAGE-3.md)。
- [ ] 流式 UI 稳定达到 ≥60 FPS、零长任务、CLS 0。此前 独立宿主 三次达标；本轮云端 Chromium 保留每次帧率、长任务和位移。
- [ ] 物理 GPU 长时间端到端实测，当前 Chromium 使用软件 WebGL。
- [x] 原生 Pi 会话树按父 ID 和游标分页浏览。Pi 成功结束后在全 L2 拓扑空闲时自动保存恢复点。恢复建立独立原生会话，真实 Pi 验证归档叶、分叉内容、独立追加和重新打开。
- [x] 保留历史 JSONL 浏览。时间轴只在具有对应 RAM 和文件系统快照时提供 Restore。
- [x] 恢复日志与暂存目录不挂载给来宾。实际 SIGKILL 覆盖移动旧文件、部分新文件安装、回滚和 SQLite 提交前后，并对每个状态重放两次。等额 XFS 项目回退保留工作区根和原始文件 inode。托管 XFS 实测验证额度受限、两项目换入，以及 Pi 项目重标途中 SIGKILL 后回退。
- [x] 真实 Pi 重启后打开 SQLite 提交的分支，即使弃用会话的修改时间更新。SIGKILL 恢复测试同步核对选中的会话文件、工作区和使用量。
- [ ] 物理端到端 Pi 恢复门槛。`SBOX_HARDWARE_DIR` 指向已准备的 XFS 卷时，`python3 scripts/verify-pi-checkpoints.py` 以真实 Pi 和 L2 来宾测 20 次完整 REST 热恢复，再独立采集一次阶段追踪，并验证拒绝回退和守护进程重启后的冷恢复。

- [x] 真实 Pi、受控 TLS 上游、REST、Supervisor、SQLite 与命名空间 Guest 联调。覆盖用户 Interrupt 和预算 429 两条回收路径。
- [x] 多节点恢复失败回退测试；浏览器注销持久化及 WebSocket 回收；MCP 并发打断和取消。
- [x] 正在执行的命令提供只读实时日志预览并保留完整字节范围读取。HTTP/WebSocket 测试覆盖文件增长、跨任务拒绝、符号链接拒绝、重连与注销，Chromium 验证展开、切换标签、隐藏页面与完成收尾。
- [x] Terminal 可以按需启动所选节点。访问同一任务互斥首个模型提示，并维持任务额度。`verify-task-workloads.py --gate interrupt` 另测真实 crun 首次 Shell、重连、注销，以及来宾长日志的尾部游标、续读和结束后范围读取。
- [x] 8,192 条会话记录、512 个快照、大帧背压、短页与单条超大事件回放检查。
- [x] 同机 SQLite 事件持久化基准、Go 漏洞数据库检查与 npm 依赖审计。见 [云端验收](verification/CLOUD.md)。

- [x] SQLite 故障下的命令准入、单任务 Agent 清理、预算中断和同步/流式回执结算拒绝；同次回归核对旁路任务、未结算预留与暂停次数。
- [x] 真实浏览器操作已贯通新建任务免模型费终端、重连、Pi/L2 时间轴恢复、工作区内容及账本核对。
