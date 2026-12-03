# SBOX 工作台验收

## 构建与复验

```bash
npm --prefix web ci
npm --prefix web run typecheck
npm --prefix web run build
SBOX_CHROMIUM=/path/to/chromium npm --prefix web run verify
```

`SBOX_CHROMIUM` 可省略，Playwright 会使用 `npx playwright install chromium` 安装的浏览器。`SBOX_EVIDENCE_DIR` 可覆盖默认的 `web/evidence`。本次系统 Chromium 的包装脚本缺少实际二进制，Playwright CDN 下载返回 403，因此使用 npm `@sparticuz/chromium` 158.0.0 解包出的 Chromium 158.0.8127.0。浏览器依赖仅用于验收，未加入应用运行依赖。

`web/assets.go` 将 Vite 的生产 `dist` 嵌入 `sboxd`。验收真实 daemon 时，先启动一个拥有独立数据目录的实例，使用同一个临时 `SBOX_ADMIN_TOKEN` 配置下列命令的 `SBOX_TOKEN`。

```bash
SBOX_URL=http://127.0.0.1:18173 \
SBOX_TOKEN="$SBOX_ADMIN_TOKEN" \
SBOX_CHROMIUM=/path/to/chromium \
SBOX_EVIDENCE_DIR=web/evidence node web/scripts/daemon-smoke.mjs
```

## 真实 daemon 检查

```text
PASS embedded workbench, HttpOnly login/logout, task creation, persisted selection, live replay, and fail-closed terminal
2026/12/03 20:15:55 workbench http://127.0.0.1:18173
```

Chromium 在 1440×900 下访问实际 Go 二进制提供的资源。测试使用临时 token，检查 HttpOnly 登录和退出、创建任务和重载页面后的持久化记录、同源 WebSocket 事件、无运行节点时的终端错误。截图见 [09-daemon-cold-start.png](evidence/09-daemon-cold-start.png)。测试 daemon 和临时数据目录已回收。联调发现 Go `ServeMux` 的静态 `GET /` 与 API 方法无约束模式冲突，修正静态路由后重跑通过。

## 渲染与流量

`verify.mjs` 用测试服务生成有序的 WebSocket 事件、命令输出、API 响应及二进制终端字节。浏览器运行完整生产包，包括 React 19、Zustand、TanStack Virtual 和 xterm.js。测试服务不启动计算节点、Agent 或真实终端 shell。软件 WebGL 使用 Chromium SwiftShader，禁用 WebGL 的独立页面另行验证 Canvas 后备。

在 1440×900 下核对参考图的三栏、边框、明暗层级以及控件对齐，程序同时断言左右栏宽度分别为 240px 和 280px。参考图基础上加入了 `audited` 和预算编辑，以覆盖要求中的四档网络策略和热配置。资源缺少实测数据时显示 `—`。

| 截图 | 浏览器检查 |
|---|---|
| [01-initial.png](evidence/01-initial.png) | 初始三栏布局、节点和资源宽度 |
| [02-streaming.png](evidence/02-streaming.png) | 混合 WebSocket 事件和持续回复 |
| [03-exec-expanded.png](evidence/03-exec-expanded.png) | 展开输出、8 KiB 请求和前后分页 |
| [04-terminal-webgl.png](evidence/04-terminal-webgl.png) | WebGL 渲染和二进制输入，切换视图时保持连接 |
| [05-timeline-restore.png](evidence/05-timeline-restore.png) | 分支快照链和回滚请求 |
| [06-interrupt.png](evidence/06-interrupt.png) | Esc 发送打断并展示反馈 |
| [07-budget-cap.png](evidence/07-budget-cap.png) | 预算触顶和 +$1.00 快捷编辑 |
| [08-configuration.png](evidence/08-configuration.png) | 网络策略、引擎和预算更新 |

浏览器额外通过快捷键、提示词模板注入、2,400 条历史事件虚拟渲染和向上滚动解绑测试。2,400 条事件突发测试抓到 TanStack 测量动态行高时与自动贴底竞争的问题。贴底状态由页面统一控制，只有解除贴底后才允许列表补偿偏移。机器测量保存在 [measurements.json](evidence/measurements.json)，包含原始帧数、速率、P95、最长帧和三项判定。

## 未实测范围

- 实际 daemon 检查覆盖认证、任务元数据、持久化、事件接收和终端故障状态。真实节点的终端、三元恢复、真实模型与网络切换的效果仍以宿主机验收为准。
- 八组截图中的持续输出、资源值、终端字节、回滚和预算事件由验收服务生成。截图可证明工作台在该负载下的表现。
