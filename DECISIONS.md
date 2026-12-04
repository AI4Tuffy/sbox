# SBOX 工程决策与实证

| 需求或冲突 | 实际实现与原因 | 验证边界 |
|---|---|---|
| 单进程持久化与事件重放 | SQLite 单连接 WAL，状态变更和对应事件同一事务提交。WS 客户端先订阅唤醒，再读有序页，避免查询和等待之间丢事件。 | 竞态测试、真实浏览器重连测试，包含 2,048 条前端积压和 128 条连续补页。 |
| 命令日志与取消 | 静态 Rust/musl Guest 调用 Linux PTY、vsock、seccomp 和进程组接口。日志独占创建并顺序写入，内存保留前 8 KiB、后 24 KiB。取消请求可处理命令尚未完成登记的情况。 | 用隔离的 Guest 夹具验证日志边界与派生进程退出。当前 ELF 的体积和链接方式由本轮构建记录提供。 |
| 宿主文件读取 | URL 解析后再用 Go 的 os.Root 锚定工作区。以非阻塞模式打开并检查普通文件，字节数有上限。 | 真实 REST 范围与越界符号链接回归。宿主通过此测试不代表来宾文件共享已经过相同验证。 |
| 模型账单与 HTTP 状态码 | 已发出 SSE 标头的响应无法改为 429，末尾 usage 也可能丢失。预留最坏费用，把途中 usage 按增量从预留转为已用。准入拒绝返回 429，已开始的流通过 SSE 错误/关闭终止。重启时对未决预留保守结算。 | 32 个并发申请争抢五个额度，重启后保留封顶金额。TLS 上游夹具检查原请求字节、真实鉴权替换、逐次扣费及 429。独立宿主 的免费模型实测回执为 1,510 token；付费美元结果来自可核对的本地 TLS 夹具。 |
| Pi 对话回滚 | Pi 成功回合在全 L2 拓扑空闲时自动保存来宾 RAM、工作区与对话，从已归档的 JSONL 核对结束回合并记录真实叶 ID。来自旧版本、没有 RAM 映像的记录保留浏览能力。 | 真实 Pi 0.73.1 验证结束事件与归档叶匹配、原生克隆和重新打开规范会话。物理主机复验完整的来宾 RAM 路径。 |
| Agent 与计算节点故障 | 单个节点的进程异常会清理其 cgroup，将最多 200 行诊断存入事件库，并将诊断发送给当前运行的 Agent。取消并行通知多个节点。Pi 确认不再流式执行且队列为空后保留温热会话。 | Guest 派生进程取消由独立命名空间实测。整任务恢复和故障资源扰动没有物理数据。 |
| virtio-fs 与快照 | 用户态文件服务使用 namespace sandbox。CHV 卸载设备后重新启动 virtiofsd，恢复前保存回滚映像。只读运行时单独使用 EROFS/pmem。身份转换使用特权 virtiofsd 支持的 translate-uid/gid。 | 所有适配器可构建。缺 KVM、virtiofsd 和 XFS，未声称毫秒级达标。 |
| 四档网络 | 每任务独立 netns 内创建 br-lab，桥接规则绑定端口、MAC 和 IP。离线走默认丢弃，mesh 在同任务内转发，代理模式只放行网关。宿主解析并固定公网目的 IP，切换策略时关闭已有隧道。 | 可移植测试检查规则生成、拒绝非白名单、拒绝 POST/CONNECT 和保留地址。实际 nft 规则、链路计数及流量整形要在宿主上运行。 |
| 视觉与流畅度 | 修复关闭重载时丢失中段帧、500 行预览滚动窗口引起的布局偏移、终端视图切换和遥测订阅。 | 早期滚动窗口 CLS 0.001393。修复后出现过 CLS 0 的测量。保留同版本低于 60 FPS 的样本，不能保证所有运行都达标。 |
| CPU 与磁盘边界 | systemd 的连字符 slice 位于 sbox.slice 父级。初始化从 systemd 查询并验证实际路径，再启用子树控制器。XFS 同时限制块和 inode，空文件主要消耗 inode。 | 代码与宿主脚本已对齐。XFS 达限可能报告 EDQUOT。未测出该环境内 ENOSPC。 |

命令卡片在滚动时只绘制视口和预渲染区的日志，500 行数据仍可滚动查看。相同的流式输入下，平均帧率由 56.725 升至 60.003，最长主线程长任务由 80 ms 降至 0 ms，两轮 CLS 均为 0。

原始运行输出在 [验收日志](verification/acceptance.log) 和 [工作台历史样本](web/VERIFICATION.md)。

## 本轮云端打磨

| 现场问题 | 落地改动与证据 |
|---|---|
| 用户打断与预算暂停会竞争，HTTP 请求断开会提前取消清理 | 每任务合并同一轮打断，预算暂停优先。清理由 daemon 管理其生命周期。PTY 在握手前登记，失败回收的节点从可执行集合移出并保留重试信息。用真实 Pi、真实 REST/SQLite 和命名空间内的 Guest 验证了运行中的派生进程终止和 429 触发的暂停。 |
| 多节点快照在重挂前标为成功 | 全部目标 VM 恢复与重挂完成后，切换并克隆 Pi 会话，最后在 SQLite 事务保存恢复点。提交前失败会回退已修改节点和工作区，回退失败保留现场。提交后清理错误保留已提交的会话与状态。故障注入覆盖部分文件安装与丢失的确认消息。 |
| daemon 在工作区换入过程中退出 | 旧实现把进度留在内存，SIGKILL 后可能留下部分移动的文件。新实现将阶段日志和暂存目录放在任务私有父目录，暂存文件仍计入原 XFS 项目。恢复提交前同步 Pi 的规范分支，SQLite 事务同时落盘恢复操作 ID、分支与事件。启动先停止残留执行域，再按操作 ID 保留目标或回退原目录和 Pi。五个 SIGKILL 边界各重放两次，工作区、Pi 与 SQLite 一致，token 和 USD 账本保持原值。此用例未测物理宿主掉电或保留运行中的 VM。 |
| Pi 通过文件修改时间选择会话 | 恢复操作在 SQLite 同步存储实际的分支文件名，重启时用 Pi 原生参数打开指定文件。后续回合可记录新的活动会话。真实 Pi 测试将弃用文件的修改时间调新，重启仍打开提交的分支。 |
| Pi 原生切换和克隆会重复初始化会话运行时 | 当前 v3 记录沿归档叶的父 ID 原样写入新 UUIDv7 会话，提交前只用一次原生切换。旧版本、带标签或超过 131,072 条记录的历史走 Pi 原生迁移和克隆。真实 Pi 测试对比原生克隆的记录字节，验证独立追加、切回原会话和重启后的模型历史。物理测试的 20 次延迟采样后独立运行一条带阶段追踪的 REST 恢复。 |
| Pi 文件写入和同步占据恢复关键路径 | 旧路径的单次独立物理追踪从挂载完成到分叉同步花费 93.64 ms，随后一次原生 Pi 切换花费 1.41 ms。工作区换入且 XFS 项目确认后，在 Agent Box 仍冻结时准备分叉，与来宾恢复并行。完成文件及父目录同步后才允许 Pi 切换并提交 SQLite。任何准备或来宾恢复失败均先等待并行工作结束，再按日志回退。追踪分别记录读取、索引、写入、文件同步与原生切换。[物理阶段记录](https://github.com/AI4Tuffy/sbox/actions/runs/47190802572/job/144555449895) |
| 分叉累积让每次 checkpoint 复制的历史文件增加 | 新 checkpoint 在 Agent Box 冻结期间只 reflink 当前会话的完整 JSONL。原生父链接、标签与其他记录保留，旧 checkpoint 仍按记录的文件名恢复。真实 Pi 的 `switch_session` 在包含 2 至 2,048 个文件的本地会话目录中未枚举该目录。 |
| 工作区换入移动了 Agent Box 绑定挂载的定位 inode | 托管物理测试中，Pi 正常写下 checkpoint，首次恢复切换会话时返回 `EACCES`。Linux 绑定挂载随旧目录项保留。恢复保留 `/workspace/.sbox` 所在 inode、其 `sessions` 挂载点，以及 `/workspace/AGENTS.md`、`/workspace/CLAUDE.md` 两个只读挂载点，只切换其余内容。XFS 等额项目换入时保留上述 inode 并重新记账。工作区回归验证挂载点 inode 保留且日志内容切换，SIGKILL 测试验证重放后定位文件和日志一致。实体门禁由真实 Pi 工具读取两份工作区指令，并检查主动恢复、故障回退及 daemon 重启。[初次物理诊断](https://github.com/AI4Tuffy/sbox/actions/runs/47181840727/job/144522949793) |
| XFS 单项目无法同时容纳两版工作区 | 托管 XFS 上，原版已记 20,480/32,768 个 512 字节块时，第二版 reflink 返回 ENOSPC，inode 夹具也在第二版返回 ENOSPC。目标在相同硬限制的独立项目可成功复制。本地恢复仅在原项目空间不足时启用同额项目，保留原工作区和 `src` inode。SQLite 提交前以持久阶段记录工作区根和 Pi 文件项目的切换。托管测试覆盖 Pi 项目重标途中 SIGKILL 后回退，确认硬限制和原文件未变。[物理原始记录](https://github.com/AI4Tuffy/sbox/actions/runs/47178673456/job/144511513883) |
| 历史记录过多时，分页耗时和 DOM 行数随记录数增长 | 时间轴及恢复选择器使用虚拟窗口。保持滚动位置与键盘焦点，分页失败可重试。链接包含任务、视图与快照，只有显式操作才会执行恢复。 |
| 同一模型回复逐 token 强制刷 SQLite WAL | 已在队列中的原始事件每批最多 64 条，在约 256 KiB 或回合边界提早提交。没有积压时立即写入。按序回放同时限制条数与字节，浏览器在 4 MiB 或 2,048 条时触发背压。 |
| 流式计费可能只收到部分 usage | 保留原样转发的 HTTP 字节，按完整 SSE 事件计量，区分供应商的终结帧和用量收据。缺少最终用量时保守结算并记录估算原因。相矛盾的计费回执保留申报值，触发暂停和人工对账。 |
| 依赖缓存命中后 HEAD、Range、条件请求丢失资源语义，写缓存失败可截断下载 | 同一原子文件保存响应元数据和内容。保留 ETag、内容类型和分段语义，遵循缓存限制，磁盘缓存不可用时继续发送完整响应。单次上游取回服务了 GET、HEAD、Range 与 304 测试。 |
| 同秒登录共享 Cookie，退出仅清理当前浏览器的副本 | 为每次登录签发随机标识，只将已注销 Cookie 的摘要和到期时间保存在 SQLite。退出主动结束相关终端和事件流，其他浏览器继续使用。提供旧库 WAL、保留预算和历史快照迁移回归。 |
| MCP 的串行输入循环使同连接的打断排在长请求之后 | 并发分派有界，优先给打断保留容量，响应携带原请求 ID。客户端取消只影响匹配的在途请求。 |
| 旧编译器与依赖的可达告警 | 构建最低 Go 版本设为 1.27.4，更新 SQLite 驱动和 WebSocket 依赖。保留 Go 调用图扫描与 npm 审计的原始结果。 |

[本轮数据和复验命令](verification/CLOUD.md)

## 本轮实现及反证

| 实际问题 | 发布行为和约束 | 测量依据 |
|---|---|---|
| 旧 CHV PVH ELF 引导绕开内核解压路径，运行时 KASLR 未开启 | L2 使用保留 KASLR、硬化 freelist、seccomp 和 SRSO 支持的单 vCPU gzip bzImage。L3 继续使用通用内核。 | 在真实 KVM 来宾核对启动标志。同一宿主上的 ELF 为 false，gzip 与 LZ4 为 true。LZ4 的即时 PSS 一度达 46.66 MB。宿主微码状态单独记录。 |
| 每次恢复都先写出正在运行的来宾 RAM，挤占时延；预留空 VMM 又可能挤占 PSS | 余量足够时将当前虚机冻结为回退点。独立候选 cgroup 在相同节点总额内装入目标，独立 virtiofsd 挂载工作区。整机与代理确认后才提交。已脱离网络的备用 TAP 仅属该节点。低余量使用磁盘回退。提交后同步回收旧 VMM 与旧文件服务，避免空监听器在内存回收期间失效。 | KVM 多次读回来宾 tmpfs 和工作区。实测 CHV55 按需分页在添加 virtiofs 时被拒，生产继续用 eager restore。单独启用文件 RAM 的快照使用 XFS 私有 inode，与旧 memfd 格式兼容。 |
| Pi 复用分支、会话错误绑定及任务说明挂载失效 | 完成回合核对真实叶，保存活动 JSONL。恢复使用独立 UUID 和规范会话。保留挂载中的工作区根、说明和会话锚点 inode。通过 SQLite 中的操作 ID 判定重启后选择哪一代。 | 真实 Pi、随机关联数据、强制恢复失败和 SIGKILL 后冷恢复。V12 分段实测原生 switch 1.409 ms。 |
| 代理上游限流和本地额度不足在工作台呈现同一个结果；并发小请求可能覆盖实际缺口 | 持久化第一笔被拒的预留，继续阻止新请求。工作台按真实缺口分别补 token 和美元。结算后已经充足时显示 Resume。上游 429 返回供应商限流和 Retry-After。连接建立前失败释放预留，发送结果不明维持估算。 | TLS、并发、重启和浏览器验证；原 独立宿主 的真实免费回执 1,510 token 仍保留。 |
| 读取任务列表反复反序列化全部 JSON，1Hz 遥测一直重新打开伪文件，大段串口日志频繁搬移字符串 | 已提交任务列表用版本戳失效，已提交事件支持协商批帧。相同事件类型批量绑定 SQLite 预编译语句。新 cgroup 仍读取实时内核值，复用三个计量描述符。串口保留定长环与准确 panic 检测。 | 七轮交替同机基准，包含一次不足 5 倍的 SQLite 组和完整 PSS 内核读取。 |
| 双端口协议包数、实际接收包数和控制域资源扰动可能混淆 | 验收使用生产任务的无上联网桥，64 个节点、32 个接收命名空间、独立网桥帧计数及上联抓包。控制扰动保留无故障对照和绝对峰值。容器在第一次执行前进入目标 cgroup。 | 10 秒窗口最多实收 190,547.2 PPS，CPU 配额 99.97%。保留所有低于 500k 或扰动 ≥2% 的结果。 |

本阶段的数据、测试对象和失败记录见[完整验收](verification/STAGE-3.md)。前文的“缺 KVM”描述属于早期执行环境，本轮另有托管 KVM、XFS、crun、QEMU 与 Chromium 的实测。


| 本轮后续验证的根因 | 实现 | 真实观察 |
|---|---|---|
| 热拔 PCI 要等待 Guest 与后端关闭设备，新 VMM 仍要重新枚举 | 能力探测经 CHV 55 和 virtiofsd 1.15 通过时，Guest 刷盘卸载但保留设备编号，使用原生设备状态迁移。恢复固定到新一代私有套接字。旧快照按原格式载入。 | 在替换底层 inode、关闭全部 VM 和 FUSE 服务后，以新进程取回正确 RAM 和文件，三组至重新挂载 54.06、59.19、57.22 ms。完整 Pi/REST 在两个宿主 P95 为 85.025、172.503 ms。 |
| 同步文件日志与迁移存在独立工作 | 工作区准备与冻结旧机并行，准备 Pi 分叉与替代机启动并行。提交、失败补偿和目录同步都要完成才应答。 | V16 一次完整跟踪 73.219 ms，SQLite 在 57.996 ms 提交，旧机在 72.248 ms 回收。20 次完整 P95 仍为 85.025 ms。 |
| 已确认用量、上游限流与本地预算拒绝具有不同的恢复动作 | 本地配额区分 token 与费用，保留导致暂停的请求大小并允许用户加额后恢复。上游 429 单独记录并释放未用预留。宿主支持由服务管理器注入临时凭据。 | 实际免费模型回执和 独立宿主 修复保留。受控付费流、真实 Pi、crun 与重启核对另见第三阶段验收。 |
| 新任务只能在首个模型提示后打开终端 | 终端按任务配置仅启动选中的计算节点。终端与模型启动共用任务级互斥，启动失败保留节点诊断，注销结束相应 PTY 或串口。 | 本地回归核对未登录、预算暂停和缺运行时三种路径。托管 crun 实测从新任务启动第二个节点，执行首条命令、重连及注销时均保持零用量。真实来宾日志共 40,993 字节，尾部偏移 8,208，续读偏移 40,976，自然结束后范围读取逐字节匹配。[原始记录](https://github.com/AI4Tuffy/sbox/actions/runs/47201025115/job/144592379227) |


- 单任务状态查询曾对完全相同的已提交 SQLite 行重复反序列化并回写 JSON。主线增加有界只读缓存，所有账单和任务事务使旧视图失效。真实鉴权 HTTP 处理七对中位数从 11,212 降至 1,664 ns。
- Guest 原先每次心跳、卸载和重新挂载都创建线程。每个监听器现在通过零容量通道复用一个空闲线程，繁忙终端和执行请求仍可独立调度，保留全局连接上限。真实 musl Guest 七对完整 RPC 中位数从 99.96 降至 50.21 µs。

热恢复把不可变归档的元数据暂存与空 VMM 的私有套接字启动并行。工作区的同一组目录 fsync 并发提交，等待全部完成后才推进日志状态。失败路径仍等待所有工作，顺序汇总各节点错误。

部署脚本原先只探测传入的 XFS 数据目录，服务却总从默认目录启动。安装器现在记录与实测相同的挂载依赖、数据参数和配额注册表默认值，并安装可直接用于外部工具的 stdio MCP 程序。

SQLite 拒绝写入时，命令必须先记录启动事件，失败直接释放执行租约。用户消息写入失败时停止发往模型。Agent 的输出事件无法持久化时只取消该任务并回收子进程，遥测或诊断写入失败记入宿主日志。手动打断和预算熔断即使无法先写 INTERRUPTING 也会取消活跃操作，并向调用方返回持久化错误。SQLite 触发器分别拒绝三种事件的回归覆盖了这些错误分支、任务状态和旁路任务。

未结束的单段 Markdown 之前随每个 token 重新解析整个尾部。现在限制每个活跃尾部的解析输入为 16,384 个 UTF-16 代码单元，超出时持续显示转义原文，结束时排版整篇。在相同 95,498 个代码单元的 Chromium 输入上，HTML 净化次数从 13 降到 3，单次最大输入从 95,543 降到 15,961。

同步模型响应在写给客户端之前完成账本结算。对于流式或同步回执，SQLite 拒绝落盘时立即暂停任务、保留未结算预留，并向尚未收到内容的客户端返回 503。已开始的 SSE 返回明确的计费错误事件。真实 TLS 上游配合 SQLite 写入拒绝，分别覆盖同步、首个流式回执和已发送 SSE 前缀三种时序，验证均保留 22 token 预留、确认用量为 0、熔断只触发一次。

Session 收到 Home 后，浏览器队列中可能仍有一个旧的贴底滚动通知。自动跟随现在需要真正向下滚动并进入最后 24px 才会重新启用。Chromium 在 Home 期间送入新消息，验证首条消息仍在视口内，切换 Timeline 后保留阅读位置，点击 Latest 才回到末尾。

## 审阅修复决策

| 运行边界 | 实现 |
|---|---|
| 快照、Pi 会话 | 快照保留期限按归档时间计算，保留当前恢复点和最新快照。先在 SQLite 删除可见记录并登记待回收项，再删除归档、同步父目录，最后结束登记。Pi 会话使用独立 XFS 项目；管理员按文件手动删除。 |
| 命令输出 | 新 Guest 在既有控制连接上传输有界二进制帧，宿主创建只读日志并核对回执字节数。旧 Guest 明确拒绝新操作后才走兼容读取，宿主保存独立副本，取消沿用同一运行标识。 |
| 网络 | 为每个任务创建独立网桥和 nftables 规则。端口 egress 使用 TBF，ingress 使用 clsact policing。审计代理限制任务并发、请求率和双向字节率，缓存使用数据盘项目配额。 |
| 模型额度 | 文本请求按请求实际大小和输出上限预留，媒体和未知结构按模型上限预留。以供应商回执结算 token 与已配置费率，未配置价格时保留 token 限额。 |
| 状态与交互 | 部分拓扑恢复前回收旧租约。L3 串口预留排空窗口，故障事件持久化。终端会话按节点和模式保留，PTY 尺寸传到 Guest，快照恢复需要用户独立确认。 |

自动快照将已完成回合的时间戳与唯一的归档叶子核对。出现分叉或手动快照时，控制面读取运行中 SessionManager 导出的精确叶子 ID，再核对归档。早期任务缺少持久选中记录时，按修改时间选择第一份完整的原生 JSONL。显式选中的会话保留其原始身份。

模型代理按请求内容为文本及本地工具调用预留 token。远程媒体和类型未知的内容按模型窗口预留。将空闲任务的限额降至已记用量会在同一事务内写入 PAUSED。真实供应商验收核对模型身份、逐笔用量、Guest 文件、原生快照、限额拒绝、补额及节点释放。

计算镜像由计算 rootfs 和锁定的 Guest 二进制构建。Pi、Claude 及其依赖由独立 Agent 镜像提供。内核启动分析从 Guest 日志缓冲区读取 initcall，保留串口严重故障输出。

Task prompt admission publishes RUNNING after the configured nodes and agent are live. Interrupt admission immediately revokes an in-flight start and coalesces concurrent pause requests. SQLite commits and guest cancellation run outside the task resource lock. An interrupt response waits for resource cleanup and the durable final state.

Claude follow-up admission and turn completion share a queue. The driver orders dequeue against interrupt on its stdin writer and clears queued work on revocation. The browser keeps a stable reserved-token row and fixed execution-status columns while real provider receipts and guest logs arrive together.

The 64-node mesh qualification starts sender and receiver programs through the task control socket and the release guest in each L1 node. The host observes receiver, firewall and cgroup counters. The start, interrupt and cleanup paths match normal sbx exec workloads.

The control daemon sets a 64 MiB Go soft memory limit at process entry. GOMEMLIMIT overrides it. Systemd and direct launches use the same runtime policy during resource-isolation measurements.

L3 startup failure preserves the bounded serial ring in the task error, including the kernel stack trace before guest readiness. Streamed guest log reads allocate their bounded frame buffer when output arrives and grow it to match observed frames.

Task lifecycle commits share a per-task ordering lock. Lease inspection and interrupt registration use the short-lived task mutex while SQLite or agent pipes are busy. One read-only WAL connection serves committed views during writer contention. The single FULL-synchronous writer obtains its reservation at transaction start so SQLite can wait for an existing writer before it reads the task.

## v3 编排、凭据与数据所有权

- 主会话与子任务共用任务状态、Pi RPC、额度预留和事件表。独立 Unix socket 决定每个角色可以执行的操作。主会话只调度有明确父任务关系的子任务。
- 队列、工作槽、收件箱与报告存入同一个 SQLite WAL。报告提交后调度器负责释放计算资源。看板更新只通知工作台。主会话休眠后仍可从原 Pi 会话续接。
- 宿主独占供应商凭据。注册表以原子操作发布新路由，并在每次请求开始时固定该次使用的费率。模型窗口与输出限制读取已启用的配置。未定价模型使用 token 限额。
- 工作区、Pi 会话、快照、附件和不可变成果各有明确路径。工作区回滚只恢复检查点内的数据。后台服务由节点 guest 管理，暂存的可执行文件与服务日志都位于节点本地内存盘。
- 全局事件按持久序号恢复。遥测只对在线订阅者推送最近一次采样。浏览器与 MCP 共用 REST 权限、字节范围及任务生命周期。
