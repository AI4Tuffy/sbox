# SBOX

SBOX 是面向 Linux 的本地优先安全计算沙箱与多智能体复现工作台。单个宿主机守护进程统一管理任务生命周期、隔离算力拓扑、模型代理与预算计量、有序事件重放以及持久化快照；前端工作台以静态资源方式内嵌于守护进程二进制中，开箱即用。

## 核心能力

- **分级隔离算力**：支持 L1（OCI 容器 / `crun`）、L2（Cloud Hypervisor 轻量级微虚机）与 L3（QEMU 完整内核虚拟机）三种隔离级别，支持单任务多节点拓扑与 `/workspace/src` 只读保护。
- **双引擎智能体与总控编排**：内置 Pi 与 Claude 双引擎驱动，支持 Master（总控）与 Worker（执行节点）分级编排、FIFO 并发调度、看板同步与交付产物持久化。
- **凭据隔离与模型治理**：上游模型 API Key 严格驻留宿主机，支持多模型配置注册、连通性测试、Token 限额（支持 `0` 表示无限制）与可选美元预算熔断。
- **全链路可观测与时间线回滚**：基于 SQLite WAL 提供有序事件流、命令实时日志预览、按需节点 Shell / 串口终端，以及 Pi 会话树与 L2 三元快照（工作区 + 来宾 RAM + 会话状态）热恢复。
- **四档网络隔离**：默认完全离线（`offline`），按需支持任务内网互通（`lab-mesh`）、白名单依赖拉取缓存（`pull-only`）与审计联网（`audited`）。

---

## 系统架构

```text
┌─────────────────────────────────────────────────────────────────────────┐
│                        宿主机控制平面 (sboxd)                            │
│  ┌──────────────┐  ┌────────────────┐  ┌──────────────┐  ┌───────────┐ │
│  │ 嵌入式 Web   │  │ REST / WS API  │  │ 模型代理与   │  │ Master /  │ │
│  │ 工作台 (SPA) │◄►│ & 会话鉴权     │◄►│ 预算账本     │◄►│ FIFO 调度 │ │
│  └──────────────┘  └───────┬────────┘  └──────────────┘  └─────┬─────┘ │
│                            │                                   │       │
│                   ┌────────▼────────┐                 ┌────────▼─────┐ │
│                   │  SQLite WAL     │                 │ 运行时适配器 │ │
│                   │ 状态/事件/配额  │                 │ L1 / L2 / L3 │ │
│                   └─────────────────┘                 └────────┬─────┘ │
└────────────────────────────────────────────────────────────────┼───────┘
                                                                 │ AF_UNIX / AF_VSOCK
             ┌───────────────────────────┬───────────────────────▼───────┐
             │  Agent Box（任务私有）     │     计算节点（每任务 1..N 个） │
             │  • Pi / Claude 进程        │     • sbox-guest (静态 musl)  │
             │  • sbx CLI (任务专属 sock) │     • /workspace/src & out    │
             └───────────────────────────┴───────────────────────────────┘
```

### 核心组件

| 组件 | 路径 | 职责说明 |
|---|---|---|
| `sboxd` | `cmd/sboxd`、`internal/control`、`internal/state` | 单进程控制面守护进程：HTTP/WebSocket API、SQLite WAL 状态机、模型注册与代理、快照与调度 |
| `sbox-guest` | `cmd/sbox-guest` | 静态链接 Rust/musl 来宾代理：命令执行、PTY/串口、进程组取消、后台服务托管与快照静默 |
| `sbx` | `cmd/sbx` | Agent Box 内置命令行工具：经任务专属 Unix Socket 执行节点命令、管理后台服务、读写看板与汇报 |
| `sbox-mcp` | `cmd/sbox-mcp` | 外部 MCP（Model Context Protocol）标准输入输出桥接器，支持并发工具调用与即时中断 |
| `web` | `web/src`、`web/assets.go` | React + TypeScript + Tailwind CSS 工作台，构建产物直接内嵌至 `sboxd` |

---

## 前置依赖

### 构建依赖

- **操作系统**：Linux（x86_64 或 arm64）
- **Go**：1.27.4 及以上（需要 CGO 与静态 C 工具链）
- **Node.js / npm**：Node 22.12+（或兼容 Vite 6 / TypeScript 5.8 的 LTS 版本）
- **Rust / Cargo**：1.85+，并安装对应架构的 musl 目标（例如 `rustup target add x86_64-unknown-linux-musl`）

### 运行时依赖（按隔离级别与网络模式按需准备）

- **L1 容器节点**：`crun` 与 systemd cgroup v2
- **L2 / L3 虚拟机节点**：KVM、Cloud Hypervisor 55+、`virtiofsd`、QEMU、只读系统镜像与 XFS 项目配额数据卷（详见 [宿主机部署指南](deploy/README.md)）
- **受控网络模式**：`ip`、`nft`、`tc`、`socat`（默认离线模式无需上述网络工具）

---

## 一键构建与启动

### 1. 全量构建（前端 + 来宾代理 + 控制面与工具链）

```bash
make build
```

构建完成后会在 `./bin/` 下生成四个可执行文件：`sboxd`、`sbx`、`sbox-mcp` 与 `sbox-guest`。

### 2. 启动守护进程

```bash
./bin/sboxd -listen 127.0.0.1:8173 -data ./state
```

- 工作台采用**密码登录**：推荐通过环境变量 `SBOX_PASSWORD` 设置登录密码（不少于 6 位，兼容旧版 `SBOX_ADMIN_TOKEN`）；未设置时首次启动会自动生成密码文件 `state/admin-token`。
- 浏览器访问 `http://127.0.0.1:8173`，输入令牌登录工作台。退出登录会立即吊销当前会话 Cookie 并断开关联的事件流与终端连接。

### 3. 前端独立开发与校验（可选）

```bash
npm --prefix web ci
npm --prefix web run typecheck
npm --prefix web run build
# 本地热更新开发（需确保 sboxd 已启动）
npm --prefix web run dev
```

---

## 核心使用流

1. **配置上游模型与系统策略**：点击工作台右上角「设置中心」，在「模型注册」中添加上游 API 地址、模型标识、API Key、上下文窗口与可选费率，并点击「测试连通性」验证；可按需在「系统设置」调整并发槽位与总控休眠超时，或在「提示词模板」管理常用复现模板。
2. **创建复现会话**：点击左侧「新建会话」（或快捷键 `Ctrl+N`），填写会话名称、选择智能体引擎（Pi / Claude）、网络隔离策略、Token 预算上限（`0` 表示无限制）及计算节点拓扑（L1 / L2 / L3 与源码只读选项）。
3. **导入目标源码与附件**：在会话输入框工具栏或右侧「文件与产物」抽屉上传源码文件/压缩包至 `/workspace/src`，或直接粘贴/拖拽截图（PNG / JPEG / WebP，单张上限 10 MiB）随提示词发送。
4. **智能体交互与实时排障**：发送提示词后，首次执行将按需拉起隔离节点。流式输出中可随时展开命令卡片查看实时日志，使用「引导（Steer）」或「追加（Follow-up）」介入任务，或点击「停止」即时回收派生进程。
5. **节点终端与产物交付**：在右侧「节点终端」按需打开交互式 Shell 或只读串口（免消耗模型额度）；在「文件与产物」预览、复制路径或下载归档产物与工作区文件。
6. **快照时间线与状态回滚**：全 L2 拓扑下的 Pi 会话在每轮成功结束后自动保存检查点，也可手动创建命名快照。在「快照时间线」可浏览原生会话分支，并将工作区、来宾内存与会话精准回滚至任意检查点。
7. **Master 总控编排与 MCP 接入**：通过内置「漏洞复现总控（Master）」会话统一拆解并调度多个 Worker 子任务；外部客户端也可通过 `sbox-mcp` 接入：

```bash
export SBOX_URL=http://127.0.0.1:8173
export SBOX_PASSWORD="$(cat state/admin-token)"
./bin/sbox-mcp
```

---

## 运维配置速查

### 环境变量模型配置（兼容模式）

除通过工作台「设置中心」动态管理模型外，守护进程也兼容进程环境变量或 systemd 运行时凭据（`sbox-model-key`）：

- `SBOX_MODEL_ORIGIN`、`SBOX_MODEL`、`SBOX_MODEL_KEY`、`SBOX_MODEL_INPUT_LIMIT`、`SBOX_MODEL_API`（`anthropic-messages` / `openai-completions`）
- 可选费率（单位：纳美元 / token，`1000` 对应 `$1 / 1M tokens`）：`SBOX_INPUT_NUSD`、`SBOX_CACHED_NUSD`、`SBOX_CACHE_WRITE_NUSD`、`SBOX_OUTPUT_NUSD`

### 网络与保留策略

- **网络开关**：宿主机网络工具就绪后设置 `SBOX_NETWORK_ENABLED=1`；`pull-only` 模式的允许域名通过 `SBOX_PULL_HOSTS`（逗号分隔）配置，单节点缓存上限 128 MiB（单条目 32 MiB）。
- **快照保留**：默认保留最近 30 天快照（启动 1 分钟后首次扫描，之后每小时扫描），当前恢复点与最新快照受保护。可通过 `SBOX_SNAPSHOT_RETENTION_DAYS` 设为 `1` 至 `36500` 天。
- **Pi 会话清理**：仅支持管理员手动删除（需先释放空闲任务算力，当前选中会话受保护）。

---

## 测试与验证

```bash
# 后端单元测试与竞态检测
make test

# 前端类型检查与生产构建
npm --prefix web run typecheck && npm --prefix web run build

# 便携式端到端验收（无需特权虚拟化硬件）
scripts/verify_acceptance.sh --portable
```

## 相关文档

- [接口与系统规范 (SPEC.md)](SPEC.md)
- [工程架构与设计决策 (DECISIONS.md)](DECISIONS.md)
- [宿主机部署指南 (deploy/README.md)](deploy/README.md)
