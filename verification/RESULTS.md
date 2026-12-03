# SBOX 发布候选验收

本页保留早期发布候选的测量。专用 PVE 虚拟机上的后续结果见[阶段验收报告](STAGE-2.md)。

便携入口退出 0，物理入口退出 2；按生产部署口径，16 项中 3 项通过，13 项缺少完整现场证据。单项缺少现场证据时，下表按未通过验收计。测量使用 x86-64 Linux，浏览器为 Chromium 158.0.8127.0，1440×900，软件 WebGL。空载 RSS 和延迟均来自真实 sboxd。前端 UI 压测使用生产构建和受控事件源。

| 条款 | 门槛 | 测量结果 | 判定 |
|---|---|---|---|
| 4.1 L1 冷启 | P95 ≤ 60 ms | 无 crun 和带项目配额的 XFS | FAIL（未测） |
| 4.1 L2 冷启 | P95 ≤ 200 ms | 无 KVM、vsock 和 CHV | FAIL（未测） |
| 4.1 L2 三元恢复 | P95 ≤ 80 ms | 无运行中的 CHV、virtiofsd 与 XFS | FAIL（未测） |
| 4.1 L2 空载 PSS | ≤ 45 MB | 无 CHV 节点 | FAIL（未测） |
| 4.1 五节点 DAX 去重 | 5 × 1 GB，总增量 ≤ 250 MB | 无 pmem 实例与共享运行时镜像 | FAIL（未测） |
| 4.1 级联打断 | 端到端 P95 ≤ 50 ms | Guest 本地 P95 0.60 ms。真实 Pi、REST、Supervisor、SQLite、命名空间 Guest 的 P95 为 4.466 ms，各 24 次。crun/vsock 生产传输待测 | FAIL（局部实测） |
| 4.1 计算域满载隔离 | CPU 100%、500k PPS 时 API P99 ≤ 15 ms | 空载 100 次 P99 0.730 ms | FAIL（满载未测） |
| 4.1 二进制和空载开销 | daemon ≤ 35 MB、Guest < 2.5 MB、RSS ≤ 40 MB | 12,383,920 / 823,800 / 11,067,392 字节；Guest 静态链接 | PASS |
| 4.2 凭证 | Agent Box 与全部计算节点零匹配 | TLS 夹具通过假令牌替换。真实工作负载凭证哨兵扫描待测 | FAIL（局部实测） |
| 4.2 预算 | 设定 $0.05，实际 ≤ $0.06、429、自动清场 | TLS 夹具 5 次上游请求，计费 $0.040，下次 429，暂停回调 1 次。另用真实 Pi 检查预算 429 后任务暂停、Guest 派生进程清场。真实账单和生产节点待验 | FAIL（局部实测） |
| 4.2 路径 | virtio-fs 零越界 | REST 和 Guest 日志符号链接回归通过，缺实际 virtiofsd | FAIL（局部实测） |
| 4.2 XFS | 4 GB、空文件达限、ENOSPC | 块与 inode 均有上限。内核可能报告 EDQUOT，现场无 XFS | FAIL（未测） |
| 4.2 网络 | 离线全丢、mesh 零外泄及零 conntrack 增量、pull 非白名单及 POST 全拦截 | 代理和规则单测通过，缺实际链路与外网口计数 | FAIL（局部实测） |
| 4.2 失效隔离 | 仅目标失效，Agent 和控制域波动 < 2% | 缺真实 OOM/PID 达限观测窗口 | FAIL（未测） |
| 4.3 流式交互 | ≥ 60 FPS，无 > 50 ms 长任务，CLS 0 | 发布轮 60.003187 FPS，0 次长任务，CLS 0。202.74 行/秒、81.10 token/秒、1.14 次遥测/秒。保留 59.860610 FPS 的中间样本 | PASS（本轮） |
| 4.3 八种状态 | 1440×900 全部打开并截图 | 8/8；另存实际 daemon 的登录与任务冷启动。八状态使用可控遥测和 RPC 夹具，实体节点效果待验 | PASS（浏览器场景） |

额外实测包括静态 sbx 3,141,792 字节、130,000 字节日志与 8/24 KiB 首尾预览、WebSocket 断线跨页回放、真实 Pi 0.73.1 的归档切换、独立克隆、分叉及 Claude Code 2.1.335 的控制协议、129 条 Pi 格式测试记录经真实 daemon 的时间轴分页显示、八个 MCP 工具发现和真实任务创建。

[云端跨进程测试与前后对比](CLOUD.md) · [完整命令输出](acceptance.log) · [Go race 原始输出](go-race.log) · [浏览器逐帧统计](browser-release.json) · [截图及失败样本](../web/VERIFICATION.md) · [主机准备与复验条件](../deploy/README.md)

```bash
scripts/verify_acceptance.sh --portable
sudo -E scripts/verify_acceptance.sh --physical
```

物理复验须先安装依赖并准备镜像、带项目配额的 XFS、独立 cgroup、专用负载和故障观测窗口。真实供应商账单与宿主外部网口计数需要另行取证。总入口的退出码不能代替这两项证据。
