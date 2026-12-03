# SBOX 交付与验收清单

已勾选表示代码与对应的本地检查已经交付。物理主机验收有单独条目。

- [x] `cmd/sboxd`、`internal/state`、`internal/control`。鉴权、任务、并发预算、SQLite WAL、WebSocket 有序重放、工程工作台嵌入、断电重启时未结算预留处理。
- [x] `cmd/sbox-guest`、`cmd/sbx`、`cmd/sbox-mcp`。有界日志、PTY、进程组取消、范围读取、任务专属 socket 和八个 MCP 工具。
- [x] `internal/runtime`、`deploy/`。crun、CHV、QEMU 启动适配器，EROFS/pmem、virtio-fs、XFS 配额、cgroup 回收、快照恢复实现和硬件测试入口。
- [x] `internal/egress`、`internal/runtime/network.go`。离线、实验室网段、受限拉取、审计出口。规则和代理单元测试。
- [x] `internal/agent`、`internal/proxy`。双引擎协议、任务假令牌、有界 SSE 解析、预留与结算。真实 Pi/Claude 命令行控制协议以及本地 TLS 上游夹具测试。
- [x] `web/`。三栏工作台、虚拟事件流、GPU/Canvas 终端、时间轴、快照/恢复、预算编辑、配置、快捷键。八种场景截图；实际 daemon 的登录、持久化和实时事件检查。
- [x] `scripts/verify_acceptance.sh`、`verification/`。构建、静态尺寸、Go race/vet、Guest 取消、流式预算、实际浏览器和缺少主机条件时的非零退出。
- [ ] L1/L2/L3 真实隔离进程启动、VM PSS、五实例共享层、三元快照及端到端 Interrupt P95。需要专用 Linux/KVM/XFS 主机和镜像。
- [ ] 真实 Agent Box 和计算节点全量凭证扫描、真实提供商账单和进程清场。已提供真实计算域和 Agent Box 哨兵扫描，遍历工作负载可读的文件、进程环境和命令行；尚缺目标主机与真实账单实证。
- [ ] 实际 quota、网络策略、连接跟踪、500k PPS 满载 API P99、异常负载对控制域的扰动。物理及观测脚本需要宿主资源和可观察的负载窗口。
- [ ] 多轮持续达到 60 FPS 和零长任务。重复样本出现波动。GPU 硬件端到端也需复测，当前 Chromium 使用软件 WebGL。
- [ ] 原生 Pi 全量会话分支浏览与任意非快照节点的三元回滚。现有可恢复点是已保存快照；未保存 guest RAM 的会话条目无法单凭 JSONL 重建。
