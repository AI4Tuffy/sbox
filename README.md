# SBOX

SBOX 是面向 Linux 的本地计算沙箱工作台。一个任务有独立的 Agent Box、一个或多个计算节点、任务级模型预算和可回放的事件记录。守护进程把工作台打包进同一个静态可执行文件。SQLite WAL 保存任务状态、预算和事件。

![展开命令的工作台，浏览器验收数据](web/evidence/03-exec-expanded.png)

## 启动工作台

需要 Linux、Go 1.27.4+、Node 22.12+、npm、C 编译器、静态 libc，以及安装了 `x86_64-unknown-linux-musl` 目标的 Rust/Cargo。CI 固定 Rust 1.100.1。

```bash
make build
./bin/sboxd -listen 127.0.0.1:8173 -data ./state
```

访问 `http://127.0.0.1:8173`。浏览器退出时，该次登录的 Cookie 和已打开的事件流、终端连接一并撤销。首次启动会在私有数据目录生成 `admin-token`，终端只显示文件位置。也可以从进程环境传入至少 16 字节的 `SBOX_ADMIN_TOKEN`。在左栏创建任务。首次发送提示词时启动所选隔离后端。缺少 crun、KVM 或配额时，工作台显示具体错误。

Timeline 按父子关系浏览 Pi 原生会话历史。选择保存过快照的节点可恢复工作区、会话和 L2 节点，随后在独立 Pi 分支上继续。

## 运行计算节点

按宿主机部署文档准备只读系统镜像、Linux 内核、Agent 工具链和 XFS 数据卷。运行时默认离线。为计算节点指定 `source_read_only: true` 可将 `/workspace/src` 设为只读，另有共享的 `/workspace/out`。运行代码的调用只进入所选节点。详情见 [宿主机部署](deploy/README.md)。

### 模型代理

运行时接收 `SBOX_MODEL_KEY`、`SBOX_MODEL_ORIGIN`、`SBOX_MODEL` 和 `SBOX_MODEL_INPUT_LIMIT`。systemd 部署支持通过仅宿主可读的运行时凭据 `sbox-model-key` 传入密钥，兼容原有进程管理器环境变量。Origin 是单个 HTTPS 源。输入上界应取所选模型实际可收费的最大输入 token 数。每 token 价格以十亿分之一美元指定，变量为 `SBOX_INPUT_NUSD`、`SBOX_CACHED_NUSD`、`SBOX_CACHE_WRITE_NUSD` 和 `SBOX_OUTPUT_NUSD`。例如每百万 token 一美元对应 `1000`。缓存写价和长上下文价格要覆盖允许的最高费率。

Pi 的 `SBOX_MODEL_API` 支持 `anthropic-messages` 和 `openai-completions`。Claude 使用 Messages API。省略全部四项费率可只按 token 限额。有明确价格时填全四项，确认免费的费率可填 `0`。输入上限须为正整数。新任务默认限额为 1,000,000 token，创建任务或 PATCH `token_limit` 可调整。`used_tokens` 来自回执，`reserved_tokens` 是在途预留，`estimated_tokens` 是中断或重启后缺少完整回执的保守用量。达到限额后任务暂停。美元预算 `budget_usd` 可按需另设。代理按请求字节数保守估算文本输入，并加上请求允许的最大输出。含媒体或无法估算的内容使用模型输入上限。余额无法覆盖下一次请求时，工作台显示这一笔请求需要的额度。可单独追加所缺的 token 或美元；若在途预留结算后余额已足，点击 Resume 即可继续。上游 429 会返回 MODEL_RATE_LIMITED 和经过校验的 Retry-After，保留本地额度。回执缺失时，代理保留预留费用并写入 `billing.estimated` 事件。提供商回执超过预留时，代理暂停任务并另存原始申报的纳美元金额，供对账。供应商计价变化需要同步更新宿主机费率。

### 网络

宿主机准备好 `ip`、`nft`、`tc`、`socat` 后，在启动前设置 `SBOX_NETWORK_ENABLED=1`。各任务各有一个无宿主上联的命名空间和 `br-lab`。切换策略会撤销现有代理连接。Pull 域名用 `SBOX_PULL_HOSTS` 的逗号分隔精确列表指定。节点的 `http_proxy` / `https_proxy` 给出受控网关地址。Pull 模式中，HTTPS 仓库可按 `http://网关:端口/登记域名/包路径` 配置包管理器镜像，代理校验 GET/HEAD 后从宿主发起 HTTPS。Audited 模式允许到公网 IPv4 的 HTTPS 隧道，记录域名并在节点端口限速。当前缓存每节点最多 128 MiB、每个缓存条目最多 32 MiB。

### 外部调用

```bash
export SBOX_URL=http://127.0.0.1:8173
export SBOX_ADMIN_TOKEN="$(cat state/admin-token)"
./bin/sbox-mcp
```

`sbox-mcp` 通过标准输入输出接收 MCP JSON-RPC。工件读取支持 offset 和 limit，单次上限 64 KiB。同一 MCP 连接可在工具尚未返回时发送 Interrupt，支持按请求 ID 取消等待中的调用。Agent Box 内的 `sbx status` 和 `sbx exec worker-a -- make -j8` 使用各任务独有的 Unix socket。REST 路由和事件形状在 [SPEC.md](SPEC.md)。

## 快照和会话保留

守护进程默认保留最近 30 天的快照，启动一分钟后首次扫描，此后每小时扫描。每个任务的当前恢复点和最新快照受自动清理保护。宿主可用 `SBOX_SNAPSHOT_RETENTION_DAYS` 设置 1 至 36500 天。清理中途重启时，下一次扫描会继续回收已经登记的归档。

Pi 会话只由管理员手动删除。先释放空闲任务资源，再列出会话并删除指定文件。当前选中的会话受保护。完整接口见 [SPEC.md](SPEC.md)。

## 复验

最新版本的 16 项实测和剩余瓶颈见[本轮验收](verification/STAGE-3.md)。此前的独立部署读数和供应商 token 回执见[第二阶段验收](verification/STAGE-2.md)。

```bash
npm --prefix web exec -- playwright install chromium
scripts/verify_acceptance.sh --portable
sudo env SBOX_HARDWARE_DIR=/var/lib/sbox SBOX_NETWORK_ENABLED=1 \
  SBOX_HARDWARE_DAX_FILE=/opt/runtimes/benchmark-1g.bin deploy/verify-physical.sh
```

`SBOX_CHROMIUM`、`SBOX_PI_BIN`、`SBOX_CLAUDE_BIN` 可指定已安装的程序。便携验收会启动不带工具的真实 Pi、一个本地 TLS 模型夹具及私有命名空间中的 Guest，检查手动打断和预算暂停能否清理任务进程。完整脚本 `scripts/verify_acceptance.sh` 会额外执行物理宿主及负载窗口检查。有未满足的前提时返回 2。原始命令输出、测量边界和遗留项分别见 [量化对照表](verification/RESULTS.md)、[验收日志](verification/acceptance.log)、[决策记录](DECISIONS.md)、[交付清单](MANIFEST.md)。
