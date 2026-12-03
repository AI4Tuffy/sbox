# 云端发布验收

便携验收退出 0。物理宿主入口退出 2。生产部署的 16 项门槛及其逐项判定见[完整对照表](RESULTS.md)。测试使用 x86-64 Linux、Go 1.27.4、Chromium 158.0.8127.0 和 1440×900 视口。每组比较在同一执行环境内运行。

## 打断、预算和恢复

真实 Pi 0.73.1 向本地 TLS 模型服务发起流式请求。测试通过 REST 打断进行中的任务，等待 Supervisor 完成撤销、Guest 内父子进程结束、SQLite 状态回到 IDLE 且预留金额归零，随后检查 Pi 会话仍可复用。发布轮 24 次手动打断的 P95 为 4.465801 ms。开发中的独立 24 次样本分别为 12.423440、7.339739、15.905806 ms。另一次预算不足返回 429，任务转入 PAUSED，执行树被回收。此轮上游共收到 25 次请求。Guest 单独测得 P95 0.60 ms（24 次）。

Guest 在私有 user、mount、network、PID 命名空间和 chroot 内运行。云端测试专用构建通过继承的 socketpair 传递描述符。生产 crun、CHV、AF_VSOCK 和带项目配额的 XFS 仍需宿主机验收。TLS 计费回归另测得预算 $0.05，5 次上游请求对应本地记账 $0.040，下一次返回 429。实际供应商费用须用账单核对。

恢复故障注入覆盖节点暂停或卸载的确认消息丢失、工作区部分安装、先停止全部已修改 VM 再回退工作区。隔离策略和 SQLite 状态提交之间发生故障时会恢复既有策略。注销会撤销当前会话并关闭已打开的 WebSocket，重启后失效状态仍可查询。[完整命令输出](acceptance.log) · [运行时验收](../deploy/VERIFICATION.md)

## 性能与使用体验

| 测量 | 基线 | 发布版本 | 条件 |
|---|---:|---:|---|
| SQLite 每秒落盘事件 | 41,415 | 215,989 | 每次提交一条与每次 64 条，同一负载，各 5 轮中位数 |
| 另组 SQLite 每秒落盘事件 | 35,718 | 106,046 | 与其他测试同时运行，各 5 轮中位数 |
| 时间轴全部加载后挂载行数 | 8,192 | 22 | 共 8,192 条历史、512 个快照，滚动期间峰值 28 |
| 分页动作中位耗时 | 233.20 ms | 138.48 ms | Chromium 点击至滚动范围变化 |
| 分页动作 P95 | 321.92 ms | 165.20 ms | 基线 63 个动作，发布轮 62 个动作 |
| 单独的会话历史回放 | — | 2,471.04 ms | 8,192 个事件，头尾各挂载 19 行 |

SQLite 指标是相同负载的存储微基准。逐条提交与批量提交分别计量，新路径只合并队列中已到达的事件。空载的真实 daemon 100 次任务列表 P99 为 0.730 ms，RSS 为 11,067,392 字节。与上一轮相比，daemon 从 11,439,328 增到 12,383,920 字节，Guest 保持 823,800 字节，空载 RSS 从 9,912,320 增至 11,067,392 字节。[独立基准](event-benchmark.log) · [并行负载样本](event-benchmark-concurrent.log) · [历史基线](history-baseline.json) · [历史发布轮](history-updated.json)

生产前端在软件 WebGL 下接收 202.74 行/秒、81.10 token/秒、1.14 次遥测/秒，测试时长 7.004 秒，平均 60.003187 FPS、最长帧间距 16.8 ms、0 个长任务、CLS 0。开发中一轮为 59.860610 FPS，出现过 33.3 ms 的帧间距。Canvas 后备另行通过。八种视觉状态使用可控事件源，登录、持久化与原生 Pi 历史分页另在真实 daemon 上验证。短页和单条 4,500,144 字节事件经断线回放保持游标连续。[发布轮](browser-release.json) · [中间未达标样本](browser-intermediate.json) · [字节边界](byte-replay.json) · [截图与交互](../web/VERIFICATION.md)

## 构建与依赖

生产前端通过类型检查，Vite 转换 1,622 个模块，用时 4.50 秒。四个发布二进制均为静态 ELF。Go 全包非缓存竞态测试和 vet 通过，另对打断、注销、恢复、缓存、计费和回放等选定回归进行了 12 次竞态重复测试。旧版工具链的 Go 调用图扫描曾报告 35 个可达告警。升级 Go、WebSocket 与 SQLite 依赖之后，govulncheck 报告 0；npm 含开发依赖的审计也报告 0。结果反映扫描时数据库已知条目。[Go race](go-race.log) · [重复回归](regression-race.log) · [Go 调用图扫描](govulncheck.log) · [npm 审计](npm-audit.json)

```bash
scripts/verify_acceptance.sh --portable
go test -run '^$' -bench BenchmarkPersistBurst -benchtime=240x -benchmem -count=5 ./internal/state
go test -race -count=12 -run 'TestInterruptedCaller|TestLogout|TestReplayPages|TestBatchCommits|TestRestore|TestStdioInterrupt|TestReceipts|TestOverCeiling|TestPackageCache' ./cmd/sbox-mcp ./internal/control ./internal/state ./internal/egress ./internal/runtime ./internal/proxy
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
npm --prefix web audit --json
```

物理验收需要专用宿主、镜像与负载窗口。环境变量与准备步骤见[部署说明](../deploy/README.md)。准备后总入口为 `sudo -E scripts/verify_acceptance.sh --physical`。
