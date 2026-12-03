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
SBOX_URL=http://127.0.0.1:18174 \
SBOX_TOKEN="$SBOX_ADMIN_TOKEN" \
SBOX_CHROMIUM=/path/to/chromium \
SBOX_EVIDENCE_DIR=web/evidence node web/scripts/daemon-smoke.mjs
```

## 真实 daemon 检查

```text
PASS embedded workbench, HttpOnly login/logout, task creation, persisted selection, live replay, and fail-closed terminal
2026/12/03 20:28:51 workbench http://127.0.0.1:18174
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

浏览器额外通过快捷键、提示词模板注入、逐节点 PSS、2,400 条历史事件虚拟渲染和向上滚动解绑测试。PSS 走独立 1 Hz 遥测，数值变化只更新对应节点。2,400 条事件突发测试抓到 TanStack 测量动态行高时与自动贴底竞争的问题。贴底状态由页面统一控制，只有解除贴底后才允许列表补偿偏移。

验收强制填满 2,048 条待提交事件并拒绝首次重连。进入背压状态的连接停止接收后续帧，保留最后已提交序号。REST 回放继续请求每页 128 条事件，浏览器断言请求依次从突发起点的 +2048、+2176、+2304 处继续，随后验证 WebSocket 恢复和下一条实时消息。

Chrome 的布局偏移归因定位到日志从 500 行滚动切换时新插入的省略号文本节点，现场 CLS 为 0.001393293467。将省略号计入固定的 500 行窗口并合并到同一文本节点，同时将截断提示放入已有的操作行。修复后的两轮 CLS 均为 0。原始归因见 [measurements-layout-shift.json](evidence/measurements-layout-shift.json)。

| 1440×900 流式压测 | 前一轮（含 PSS） | 最后一轮 | 门槛 |
|---|---:|---:|---|
| 执行时长 | 7,001.18 ms | 7,001.10 ms | — |
| 输入流量 | 1,420 行、568 token、8 次遥测 | 1,420 行、568 token、8 次遥测 | 200 行/秒、80 token/秒、1 Hz |
| 平均帧率 | 59.287628 FPS | 60.003189 FPS | ≥60 FPS |
| P95 帧间距 | 16.8 ms | 16.8 ms | — |
| 最长帧间距 | 66.7 ms | 16.8 ms | — |
| 最长主线程长任务 | 51 ms | 0 ms | ≤50 ms |
| CLS | 0.00 | 0.00 | 0.00 |

最后一轮退出码为 0，上一轮在帧率和长任务门槛处失败。Chrome 长帧条目无脚本归因，保留原始值供独立复验。这次分项测试的原始测量位于 [measurements-before-final-optimization.json](evidence/measurements-before-final-optimization.json) 和 [measurements-pss-first.json](evidence/measurements-pss-first.json)。

## 发布前整体验收

在完整的 daemon、Guest、代理、浏览器验收流程中，用相同的流量再次测出了 56.725055 FPS、最长 80 ms 的长任务和 CLS 0。命令预览仍会提交大量不可见文本。保留 500 行数据，按可见行数和少量预渲染行切片提交到 DOM，并复用已解析的 Markdown 段落。复验发出 1,420 行日志、568 token 和 8 次遥测，持续 7.004 秒，录得 60.002606 FPS、最长帧间距 16.8 ms、0 次长任务和 CLS 0。两次运行均使用软件 WebGL。随后两次整体验收分别测得 60.002280 和 60.003187 FPS，均为 0 次长任务、CLS 0。八张状态截图和实际 daemon 截图取自最后一轮。真实 daemon 还通过 Chromium 浏览了 129 条 Pi 格式会话测试记录，跨两页保持父子联系。[优化前](evidence/measurements-before-windowing.json) · [首次复验](evidence/measurements-run-2.json) · [第二次复验](evidence/measurements-run-3.json) · [发布版本](evidence/measurements.json)

## 未实测范围

- 实际 daemon 检查覆盖认证、任务元数据、持久化、事件接收和终端故障状态。真实节点的终端、三元恢复、真实模型与网络切换的效果仍以宿主机验收为准。
- 八组截图中的持续输出、资源值、终端字节、回滚和预算事件由验收服务生成。截图可证明工作台在该负载下的表现。
