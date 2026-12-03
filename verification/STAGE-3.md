# SBOX 第三阶段验收

本轮从组织仓库主线 `70cce593` 开始。上轮 PVE 为 8 vCPU、48 GiB。本轮虚机指标在 GitHub 托管 KVM 上执行，工作负载使用独立控制和计算 CPU，其中计算域只有一个有效 CPU。物理主机不同，跨主机数值用于复验对照。同机倍数单列。原始 16 条门槛中 11 项通过、5 项仍会超标。各行同时列出单次达标与跨轮超标样本。[上轮 PVE](STAGE-2.md) · [原始物理读数节选](stage-3-physical.log) · [便携构建与浏览器原始输出](stage-3-portable.log)

| 项 | 合格线 | 已测读数 | 判定 |
|---|---|---|---|
| L1 冷启 | P95 ≤60 ms | 真实 crun，20 次。19.28、19.93、22.34 ms | PASS |
| L2 冷启 | P95 ≤200 ms | 启用保护的 gzip 首组 199.19 ms；其他 20 次组 236.36、266.71、308.06 ms。V23/V24 默认分别为 233.484/262.558 ms。尺寸优化 gzip/LZ4 配对 346.741/322.746 ms；PVH 来宾报告 KASLR 未激活 | FAIL |
| L2 三元恢复 | P95 ≤80 ms | 每组 20 次。V10 运行时 89.50 ms，完整 Pi/REST 810.88 ms。V12 运行时 453.19 ms、完整 1,405.88 ms。引入原生文件设备迁移后，V16 完整 85.025 ms，V17 完整 172.503 ms。V19 运行时 79.764 ms，同机完整匿名 RAM 97.149 ms、XFS RAM 93.490 ms。V21 同一宿主完整匿名、XFS、旧拔插分别 227.566、362.865、252.155 ms。V22 三者 163.843、169.243、195.421 ms。V23 三者 92.095、97.310、101.091 ms。V24 三者 156.003、177.771、186.040 ms。每次核对 RAM、工作区、会话 | FAIL |
| L2 单节点空闲 PSS | ≤45,000,000 B | 早期恢复后超过 46 MB。回收旧 VMM 并细化空闲页上报后，默认 gzip 首次空闲 20 次峰值 44,513,280 B，稳定空闲 37,394,432 B。尺寸优化的 gzip 峰值 40,172,544 B。恢复后跨宿主 37,747,712 至 40,033,280 B | PASS |
| 五节点 DAX | 增量 ≤250 MB | 五个 L2 各读同一 1 GiB 只读 EROFS 文件，V10 宿主 MemAvailable 峰值下降 20,623,360 B；V23/V24 分别为 13,578,240 / 22,257,664 B | PASS |
| 级联打断 | P95 ≤50 ms | 真实 REST、Pi、crun、Guest，每组 24 次，V10 8.347 ms、V12 27.996 ms，V24 24.416 ms，进程树退场 | PASS |
| 满载控制 API | ≥500k 实收 PPS 且 CPU 满额，P99 ≤15 ms | 32 个独立接收端合计 190,547.2 PPS，网桥 195,249.4 帧/s。CPU/配额 0.9997，930 个 HTTP 调用 P99 1.227 ms。W25 实收 163,463.6 PPS、CPU/配额 0.9988、HTTP P99 12.360 ms | FAIL |
| 二进制与空载 | daemon ≤35 MB、guest <2.5 MB、CLI <4 MB、RSS ≤40 MB | daemon 12,834,864 B，Rust/musl Guest 643,880 B，CLI 3,141,792 B，daemon RSS 11,456,512 B | PASS |
| 凭证隔离 | 四个域真实密钥匹配 0 | Agent Box、L1、L2、L3 内，对可读文件、环境、进程命令行执行相同哨兵检查，四域 0 处匹配；退出及不可读条目另计 | PASS |
| 模型限额 | $0.05 封顶至 ≤$0.06，429 与级联清场；真实 token 可核对 | TLS 付费夹具 $0.040、下一笔 429。实际 Pi/crun 40,960 token、预留归零、exit 137，加额 IDLE。PVE 外部免费模型回执 1,510 token | PASS |
| virtio-fs 路径 | 导出目录外读取被拒 | 两种 VM 的正向文件测试、外部哨兵、只读源/可写产物通过。恢复保留说明与私有会话的绑定 | PASS |
| XFS | 4 GiB 与 250,000 inode 硬限 | 实际 XFS 达限返回 ENOSPC，单次实建 249,994 个空文件。另测近额两个 10 MiB 版本在 16 MiB 项目限额内切换与 SIGKILL 回退 | PASS |
| 网络边界 | offline、mesh、pull 无泄漏 | 同任务 mesh 连通，offline 拒绝，非白名单 GET/POST 拒绝。负载窗口 conntrack 0→0，默认上联 0 个 mesh 包 | PASS |
| 故障半径 | Agent 和控制域 CPU/内存均 <2% | V10 的 PID/OOM 窗口控制内存 1.974%/0.729%；V18 OOM 1.759%，V19 OOM 3.600%，W22 OOM 2.479%。V24 的 PID/OOM 分别为 3.500%/3.217%，W25 为 3.712%/0.345%。四次内核 OOM kill、旁路节点存活、任务 RUNNING | FAIL |
| 流式 UI | ≥60 FPS，长任务 0，CLS 0 | 1440×900，实送约 203 行/s、81 token/s、1.14 Hz。60.0023、58.8605、58.7176 FPS；分别 0、87、53 ms 最大长任务；三组 CLS 均 0。托管 Chromium 60.0026 FPS、0 长任务、CLS 0；本地发布构建 59.4312 至 60.0026 FPS；W25 托管 59.8597 FPS。本轮最后两次本地运行 59.7172、60.0023 FPS，均 0 长任务、CLS 0 | FAIL |
| 八种 UI 状态 | 八态及键盘路径真实渲染 | Chromium 八个状态截图，真实 daemon 登录、建任务、持久化、实时重放、129 条历史跨页、注销后旧 cookie 401；8,192 条历史回放期间 Home 保持首条在视口，Latest 返回末尾；另在 KVM 里的真实 Pi/L2 执行浏览器恢复，在全新 crun 任务零 token 打开 shell 并重连；WebGL 和 Canvas 降级分别验证 | PASS |

## 可复现的同机比较

下列为 AMD EPYC 9V74、Linux/amd64、GOMAXPROCS=2 的七轮中位数。每轮交替基线和候选顺序，使用同一份 benchmark 源、相同数据量、固定操作数。Go fixture 模拟连接的心跳和任务列表接口分别衡量 IPC 与 HTTP 处理开销。PSS fixture 使用真实进程的 smaps_rollup，不能代表所有 VMM 内存映射。[七轮逐项原始输出](stage-3-paired.log)

| 操作 | 基线 ns/op | 候选 ns/op | 倍数 |
|---|---:|---:|---:|
| 任务列表，1 个任务 | 11,487 | 2,124 | 5.41× |
| 任务列表，128 个任务 | 396,649 | 9,665 | 41.04× |
| 串口，普通短行 | 76,508 | 4,350 | 17.59× |
| 串口，单个长行 | 42,629 | 2,293 | 18.59× |
| Guest 心跳往返 | 46,514 | 8,367 | 5.56× |
| 节点 CPU、内存用量 | 7,982 | 1,374 | 5.81× |
| SQLite 持久化 64 事件 | 204,946 | 51,906 | 3.95× |
| 节点 PSS | 103,551 | 73,078 | 1.42× |
| 已鉴权单任务状态 GET，外部 Agent/MCP 的轮询接口 | 11,212 | 1,664 | 6.74× |
| Rust Guest 真实 ping，含 Python 客户端、连接建立与响应解析 | 99,963 | 50,215 | 1.99× |

单任务状态行单独以第三阶段首个主线提交 `73dcaf3` 为基线，七对交替运行，每对各 30,000 次。Rust Guest 行使用同机、独立进程与真实 musl 二进制，每组 2,000 次完整 RPC。缓存只提供已提交的公开状态视图。任一任务或账单修改均使旧视图失效。另测双工作项同步开销，七轮顺序对照中位数 799.5 → 400.0 ns，208 → 120 B/op；各轮保留在同一原始日志中。

## 原始运行与复验

- [早期完整 Pi 恢复，20 次](https://github.com/AI4Tuffy/sbox/actions/runs/47185524094) · [V10 KVM/XFS/Pi 恢复与故障窗口](https://github.com/AI4Tuffy/sbox/actions/runs/47186777996)。
- [V11 postcopy 拒绝、gzip/LZ4 交叉对照](https://github.com/AI4Tuffy/sbox/actions/runs/47188383241) · [V12 真实来宾 KASLR 标志、完整 REST 阶段、强制退出后冷恢复](https://github.com/AI4Tuffy/sbox/actions/runs/47190802572)。
- [UDP 三方计数、CPU 配额与上联抓包](https://github.com/AI4Tuffy/sbox/actions/runs/47189702414) · [近额 XFS 故障注入](https://github.com/AI4Tuffy/sbox/actions/runs/47178673456)。
- [三次新进程原生 virtio-fs 恢复实验](https://github.com/AI4Tuffy/sbox/actions/runs/47191825585) · [原生迁移贯通真实 Pi/REST，20 次](https://github.com/AI4Tuffy/sbox/actions/runs/47197932831) · [磁盘回退与独立宿主复验](https://github.com/AI4Tuffy/sbox/actions/runs/47198316596)。
- [64 个计算节点、网桥隔离、PID/OOM 旁路存活](https://github.com/AI4Tuffy/sbox/actions/runs/47194749856) · [真实内核 nftables 与 XFS 语义](https://github.com/AI4Tuffy/sbox/actions/runs/47194787080)。
- [V18 空闲页与进程回收](https://github.com/AI4Tuffy/sbox/actions/runs/47199098519) · [V19 同机两种 RAM 的完整 REST 与 1 GiB EROFS](https://github.com/AI4Tuffy/sbox/actions/runs/47199432491)。
- [托管 Chromium 全部断言](https://github.com/AI4Tuffy/sbox/actions/runs/47201025003) · [64 个真实接口上的 ifindex 与安全撤销](https://github.com/AI4Tuffy/sbox/actions/runs/47201223155)。
- [新旧快照双向与多节点拒绝恢复、L3 私有 GDB、三种恢复路径](https://github.com/AI4Tuffy/sbox/actions/runs/47201020923) · [真实新任务终端零模型费用与 40,993 字节日志续读](https://github.com/AI4Tuffy/sbox/actions/runs/47201025115)。
- [尺寸优化保护内核同机比较](https://github.com/AI4Tuffy/sbox/actions/runs/47200407649) · [接口索引与实际单 CPU 满载](https://github.com/AI4Tuffy/sbox/actions/runs/47203237780)。
- [真实浏览器恢复 Pi/L2、热切 mesh、首次终端与重连](https://github.com/AI4Tuffy/sbox/actions/runs/47203784789/job/144602265662) · [对应 KVM 截图与原始产物](https://github.com/AI4Tuffy/sbox/actions/runs/47203784789/artifacts/15773569558)。
- [V23 真实 Rust Guest、三种恢复、DAX 和完整浏览器路径](https://github.com/AI4Tuffy/sbox/actions/runs/47205275425)。
- [V24 并行准备和 XFS 持久化屏障，真实新旧快照与三种 REST 路径](https://github.com/AI4Tuffy/sbox/actions/runs/47206017281)。
- [托管 Chromium 59.8597 FPS 的失败记录](https://github.com/AI4Tuffy/sbox/actions/runs/47207552097) · [工作台修复后独立托管复验](https://github.com/AI4Tuffy/sbox/actions/runs/47208270162)。
- [W25 真实计费、独立终端与负载窗口](https://github.com/AI4Tuffy/sbox/actions/runs/47207552016/job/144615801825) · [最终程序构建](https://github.com/AI4Tuffy/sbox/actions/runs/47208959093) · [最终程序浏览器检查](https://github.com/AI4Tuffy/sbox/actions/runs/47208959000)。
- [浏览器截图与逐帧指标](../web/evidence/) · [8,192 条历史和 512 个快照](history-updated.json) · [字节级重放](byte-replay.json)。

在已配置的主机上，从仓库执行以下命令。物理验收每次创建独立任务及私有流量，不需要供应商密钥。原生产模型单据保存在 PVE 报告中。

```sh
scripts/verify_acceptance.sh --portable
sudo bash -c 'set -a; . /etc/sbox/runtime.env; set +a; export SBOX_HARDWARE_DIR=/var/lib/sbox SBOX_QUALIFY_TASK_WORKLOADS=1 SBOX_HARDWARE_DAX_FILE=/opt/runtimes/benchmark-1g.bin; exec scripts/verify_acceptance.sh --physical'
```

物理脚本的 CPU/内存范围与流量接收计数以同一个窗口计算。脚本对失败和宿主能力缺失分别退出 1 和 2。浏览器采用软件 WebGL，物理 GPU 长时间运行尚无本轮数据。
