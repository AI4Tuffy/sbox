package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"text/template"
	"time"

	"sbox/internal/agent"
	"sbox/internal/proxy"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

var safeName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var errConflict = errors.New("task state conflict")
var errInvalid = errors.New("invalid request")

type job struct {
	node *rt.Node
	done chan struct{}
	log  bool
}
type interruption struct {
	done  chan struct{}
	pause bool
	err   error
}
type live struct {
	op              sync.Mutex // admission to configuration, checkpoints and compute/agent launch
	transition      sync.Mutex // orders lease decisions with durable state; never held while joining workers
	workspace       sync.RWMutex
	mu              sync.Mutex
	nodes           map[string]*rt.Node
	cleanup         map[string]*rt.Node
	nodeStartErrors map[string]error
	samples         map[chan []byte]struct{}
	jobs            map[string]*job
	agent           *agent.Session
	cancel          context.CancelFunc
	opCancel        context.CancelFunc
	turnCtx         context.Context
	turnCancel      context.CancelFunc
	running         bool
	turnDone        chan struct{}
	stopping        *interruption
	checkpointing   bool
	snapshotQuota   bool // guarded by op
	servers         []*http.Server
}
type Core struct {
	workers  sync.WaitGroup
	Store    *state.Store
	Runtime  *rt.Manager
	Data     string
	Registry *proxy.Registry
	Proxy    proxy.Config
	Token    string
	mu       sync.Mutex
	lives    map[string]*live
	ctx      context.Context
	cancel   context.CancelFunc
}

func (b *live) finishTurn() {
	if b.turnDone != nil {
		close(b.turnDone)
		b.turnDone = nil
	}
}

func (b *live) resetTurnCtxLocked(parent context.Context) {
	if b.turnCancel != nil {
		b.turnCancel()
	}
	b.turnCtx, b.turnCancel = context.WithCancel(parent)
}

func (b *live) cancelTurnLocked() {
	if b.turnCancel != nil {
		b.turnCancel()
		b.turnCancel = nil
	}
	b.turnCtx = nil
}

func (b *live) currentTurnCtx() context.Context {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.turnCtx
}

func New(store *state.Store, m *rt.Manager, data, token string, p proxy.Config) *Core {
	ctx, cancel := context.WithCancel(context.Background())
	core := &Core{Store: store, Runtime: m, Data: data, Token: token, Proxy: p, lives: map[string]*live{}, ctx: ctx, cancel: cancel}
	core.workers.Go(core.retainSnapshots)
	return core
}
func (c *Core) box(id string) *live {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.lives[id]
	if v == nil {
		v = &live{nodes: map[string]*rt.Node{}, cleanup: map[string]*rt.Node{}, jobs: map[string]*job{}}
		c.lives[id] = v
	}
	return v
}
func (c *Core) workspace(id string) string { return filepath.Join(c.Data, "tasks", id, "workspace") }
func (c *Core) event(id, kind string, data any) {
	// Background diagnostics cannot terminate unrelated tasks on a storage fault.
	if err := c.Store.Append(id, kind, data); err != nil {
		log.Printf("task %s: could not persist %s: %v", id, kind, err)
	}
}
func conflict(msg string) error              { return fmt.Errorf("%w: %s", errConflict, msg) }
func invalid(msg string) error               { return fmt.Errorf("%w: %s", errInvalid, msg) }
func textData(text string) map[string]string { return map[string]string{"text": text} }
func validConfig(engine, network string) bool {
	return (engine == "pi" || engine == "claude") && (network == "offline" || network == "lab-mesh" || network == "pull-only" || network == "audited")
}

type nodeInput struct {
	Name, Level    string
	KernelProfile  string `json:"kernel_profile,omitempty"`
	SourceReadOnly bool   `json:"source_read_only"`
}
type createInput struct {
	parent                string
	ModelID               string `json:"model_id"`
	ThinkingLevel         string `json:"thinking_level"`
	Name, Engine, Network string
	Budget                *float64 `json:"budget_usd"`
	TokenLimit            *int64   `json:"token_limit"`
	Nodes                 []nodeInput
}

func (c *Core) create(in createInput) (state.Task, error) {
	t := state.Task{Role: "worker", Parent: in.parent, ID: state.ID(), Name: strings.TrimSpace(in.Name), Engine: in.Engine, Network: in.Network, TokenLimit: state.DefaultTokenLimit, State: "IDLE"}
	if t.Engine == "" {
		t.Engine = "pi"
	}
	if t.Network == "" {
		t.Network = "offline"
	}
	if in.Budget != nil {
		t.Budget = *in.Budget
	}
	if in.TokenLimit != nil {
		t.TokenLimit = *in.TokenLimit
	}
	if err := c.setTaskModel(&t, in.ModelID, in.ThinkingLevel); err != nil {
		return t, err
	}
	if t.Budget > 0 && c.Registry == nil && !c.Proxy.SupportsUSDBudget() {
		return t, invalid("USD budget requires configured prices; use token_limit for this model")
	}
	if t.Name == "" || len(t.Name) > 120 || !validConfig(t.Engine, t.Network) || t.TokenLimit < 0 || t.TokenLimit > state.MaxTokenLimit || t.Budget < 0 || t.Budget > 1e6 || len(in.Nodes) > 64 {
		return t, invalid("invalid task configuration")
	}
	if len(in.Nodes) == 0 {
		in.Nodes = append(in.Nodes, nodeInput{Name: "worker-a", Level: "L2"})
	}
	seen := map[string]bool{}
	for _, n := range in.Nodes {
		if seen[n.Name] || !safeName.MatchString(n.Name) || (n.Level != "L1" && n.Level != "L2" && n.Level != "L3") {
			return t, invalid("invalid or duplicate node")
		}
		if n.KernelProfile != "" && (n.Level != "L3" || !safeName.MatchString(n.KernelProfile) || !filepath.IsAbs(os.Getenv("SBOX_L3_PROFILE_"+n.KernelProfile))) {
			return t, invalid("unknown L3 kernel profile")
		}
		seen[n.Name] = true
		t.Nodes = append(t.Nodes, state.Node{Name: n.Name, Level: n.Level, KernelProfile: n.KernelProfile, SourceReadOnly: n.SourceReadOnly, State: "STOPPED"})
	}
	dir := filepath.Dir(c.workspace(t.ID))
	if e := os.MkdirAll(c.workspace(t.ID), 0700); e != nil {
		return t, e
	}
	if e := c.Store.Create(t); e != nil {
		return t, errors.Join(e, os.RemoveAll(dir))
	}
	return t, nil
}
func (c *Core) set(id, to string) error {
	return c.Store.Update(id, "task.state", func(t *state.Task) error {
		if t.State == to {
			return nil
		}
		allowed := map[string]map[string]bool{"QUEUED": {"RUNNING": true, "FAILED": true, "INTERRUPTING": true, "PAUSED": true}, "IDLE": {"RUNNING": true, "PAUSED": true, "FAILED": true, "INTERRUPTING": true}, "RUNNING": {"IDLE": true, "INTERRUPTING": true, "FAILED": true}, "INTERRUPTING": {"IDLE": true, "PAUSED": true, "FAILED": true}, "PAUSED": {"IDLE": true, "INTERRUPTING": true, "FAILED": true}, "FAILED": {"IDLE": true, "RUNNING": true, "INTERRUPTING": true, "PAUSED": true}}
		if !allowed[t.State][to] {
			return conflict(fmt.Sprintf("illegal state transition %s -> %s", t.State, to))
		}
		t.State = to
		return nil
	})
}
func (c *Core) Quiesce() { c.cancel() }
func (c *Core) Close() error {
	c.cancel()
	c.mu.Lock()
	items := make(map[string]*live, len(c.lives))
	for k, v := range c.lives {
		items[k] = v
	}
	c.mu.Unlock()
	var result error
	for id, b := range items {
		b.op.Lock()
		result = errors.Join(result, c.release(id, b, true))
		b.op.Unlock()
	}
	c.workers.Wait()
	return result
}
func (c *Core) release(id string, b *live, stopNodes bool) error {
	b.transition.Lock()
	b.mu.Lock()
	s, cancel, servers := b.agent, b.cancel, b.servers
	b.agent = nil
	b.finishTurn()
	b.cancelTurnLocked()
	b.cancel = nil
	b.servers = nil
	b.running = false
	if stopNodes {
		maps.Copy(b.cleanup, b.nodes)
		clear(b.nodes)
	}
	preserved := maps.Clone(b.nodes)
	nodes := maps.Clone(b.cleanup)
	b.mu.Unlock()
	b.transition.Unlock()
	if cancel != nil {
		cancel()
	}
	var result error
	for _, srv := range servers {
		result = errors.Join(result, srv.Close())
	}
	ctx, end := context.WithTimeout(context.Background(), 10*time.Second)
	defer end()
	for _, n := range preserved {
		_, e := n.Background(ctx, "bg-stop-all", rt.BackgroundCommand{}, nil)
		result = errors.Join(result, e)
	}
	type stopResult struct {
		name string
		err  error
	}
	stops := make(chan stopResult, len(nodes))
	for name, node := range nodes {
		go func() { stops <- stopResult{name, c.stopNode(ctx, b, name, node)} }()
	}
	if s != nil {
		select {
		case <-s.Done():
		case <-ctx.Done():
			result = errors.Join(result, ctx.Err())
		}
	}
	result = errors.Join(result, c.Runtime.CleanupAgent(ctx, id))
	status := make(map[string]string, len(nodes))
	for range nodes {
		item := <-stops
		status[item.name] = "STOPPED"
		if item.err != nil {
			status[item.name] = "FAILED"
			result = errors.Join(result, item.err)
		}
	}
	if len(nodes) > 0 {
		result = errors.Join(result, c.Store.Update(id, "task.updated", func(t *state.Task) error {
			for i := range t.Nodes {
				if st, ok := status[t.Nodes[i].Name]; ok {
					t.Nodes[i].State = st
					t.Nodes[i].PSS = nil
				}
			}
			return nil
		}))
	}
	return result
}

// Retain failed teardown handles outside the map used for command admission.
func (c *Core) stopNode(ctx context.Context, b *live, name string, n *rt.Node) error {
	if err := n.Stop(ctx); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cleanup[name] == n {
		delete(b.cleanup, name)
	}
	return nil
}
func (c *Core) unix(id string, b *live, path string, h http.Handler) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, e := net.Listen("unix", path)
	if e != nil {
		return e
	}
	if e = os.Chmod(path, 0600); e != nil {
		ln.Close()
		return e
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.workers.Add(1)
		defer c.workers.Done()
		h.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	b.mu.Lock()
	b.servers = append(b.servers, srv)
	b.mu.Unlock()
	c.workers.Go(func() {
		err := srv.Serve(ln)
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return
		}
		b.op.Lock()
		defer b.op.Unlock()
		b.mu.Lock()
		current := slices.Contains(b.servers, srv)
		b.mu.Unlock()
		if current {
			c.event(id, "runtime.error", textData(fmt.Sprintf("serve task socket %s: %v", filepath.Base(path), err)))
			if failure := errors.Join(c.release(id, b, true), c.set(id, "FAILED")); failure != nil {
				log.Printf("task %s socket cleanup: %v", id, failure)
			}
		}
	})
	return nil
}
func (c *Core) start(ctx context.Context, t state.Task, b *live, restoring bool) error {
	workspace := c.workspace(t.ID)
	if err := rt.CheckRestoreResolved(workspace); err != nil {
		return conflict(err.Error())
	}
	var piSession string
	if t.Engine == "pi" && restoring {
		piSession = sessionPrefix + "restore-bootstrap-" + state.ID() + ".jsonl"
	} else if t.Engine == "pi" {
		var err error
		piSession, err = c.selectedPiSession(t.ID, workspace)
		if err == nil && piSession == "" {
			piSession, err = latestPiSession(filepath.Join(filepath.Dir(workspace), "agent-sessions"))
		}
		if err != nil {
			return err
		}
	}
	if err := c.startNodes(ctx, t, b, workspace); err != nil {
		return err
	}
	dir := filepath.Dir(workspace)
	ctl, model := filepath.Join(dir, "control.sock"), filepath.Join(dir, "model.sock")
	fake := state.ID() + state.ID()
	controlSocket := c.local(t.ID)
	if t.Role == "master" {
		controlSocket = c.masterLocal()
	}
	if e := c.unix(t.ID, b, ctl, controlSocket); e != nil {
		return e
	}
	var onPause func()
	if !t.IsMaster() {
		onPause = func() { c.workers.Go(func() { c.pause(t.ID) }) }
	}
	if e := c.unix(t.ID, b, model, proxy.Handler{Store: c.Store, Task: t.ID, Token: fake, Config: c.Proxy, Registry: c.Registry, Client: proxy.Client(), Pause: onPause, TurnContext: b.currentTurnCtx}); e != nil {
		return e
	}
	if e := c.instructions(t); e != nil {
		return e
	}
	if c.Registry != nil {
		if err := c.setTaskModel(&t, t.ModelID, t.ThinkingLevel); err != nil {
			return err
		}
		if t.ModelID == "" {
			return errors.New("configure a default model before starting an agent")
		}
		if t.Engine == "pi" {
			if err := c.writePiModels(dir); err != nil {
				return err
			}
		}
	}
	argv := agent.Argv(t.Engine, t.ModelID, piSession)
	if t.Engine == "pi" && t.ThinkingLevel != "" && c.Registry != nil {
		if route, ok := c.Registry.Table().Lookup(t.ModelID); ok && route.Profile.Thinking {
			argv = append(argv, "--thinking", t.ThinkingLevel)
		}
	}
	if t.Engine == "claude" {
		project := filepath.Join(dir, "agent-sessions", "claude", "projects", "-workspace")
		entries, err := os.ReadDir(project)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".jsonl") {
				argv = append(argv, "--continue")
				break
			}
		}
	}
	life, cancel := context.WithCancel(c.ctx)
	cmd, e := c.Runtime.AgentCommand(life, rt.AgentSpec{TaskID: t.ID, Workspace: workspace, ControlSocket: ctl, ModelSocket: model, Argv: argv, Env: []string{"CLAUDE_CONFIG_DIR=/workspace/.sbox/sessions/claude", "PI_CODING_AGENT_DIR=/tmp/sbox-pi", "SBOX_TASK_TOKEN=" + fake, "ANTHROPIC_BASE_URL=http://127.0.0.1:8174", "OPENAI_BASE_URL=http://127.0.0.1:8174/v1", "ANTHROPIC_API_KEY=" + fake, "OPENAI_API_KEY=" + fake}})
	if e != nil {
		cancel()
		return e
	}
	s := agent.NewCommand(*cmd, t.Engine)
	if e = s.Start(); e != nil {
		cancel()
		return e
	}
	b.mu.Lock()
	b.agent = s
	b.cancel = cancel
	b.mu.Unlock()
	c.workers.Go(func() { c.consume(t.ID, b, s) })
	c.workers.Go(func() { c.monitor(t.ID, b, s.Done()) })
	return nil
}

// The node ordinal fixes its IPv4/TAP identity even if independent boots
// complete in a different order. Join every worker before failure cleanup so
// a late ready node cannot escape the supervisor's teardown.
func (c *Core) startNodes(ctx context.Context, t state.Task, b *live, workspace string) error {
	pending := make(chan rt.NodeSpec, len(t.Nodes))
	for i, ns := range t.Nodes {
		b.mu.Lock()
		active, stale := b.nodes[ns.Name], b.cleanup[ns.Name]
		b.mu.Unlock()
		if stale != nil {
			if err := c.stopNode(ctx, b, ns.Name, stale); err != nil {
				return err
			}
		}
		if active == nil {
			pending <- taskNodeSpec(t, i, workspace)
		}
	}
	width := min(8, len(pending))
	close(pending)
	boot, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	run := func() {
		for spec := range pending {
			if boot.Err() != nil {
				return
			}
			n, err := c.Runtime.Start(boot, spec)
			if err != nil {
				cancel(fmt.Errorf("start %s: %w", spec.Name, err))
				return
			}
			b.mu.Lock()
			c.trackNodeLocked(t.ID, spec.Name, b, n)
			b.mu.Unlock()
		}
	}
	if width == 1 {
		run()
	} else {
		var wg sync.WaitGroup
		for range width {
			wg.Go(run)
		}
		wg.Wait()
	}
	if err := context.Cause(boot); err != nil {
		return err
	}
	b.transition.Lock()
	defer b.transition.Unlock()
	b.mu.Lock()
	for _, ns := range t.Nodes {
		if n := b.nodes[ns.Name]; n == nil || n.Err() != nil {
			b.mu.Unlock()
			return fmt.Errorf("node %s exited during startup", ns.Name)
		}
	}
	b.mu.Unlock()
	return c.Store.Update(t.ID, "task.updated", func(v *state.Task) error {
		for i := range v.Nodes {
			v.Nodes[i].State = "READY"
		}
		return nil
	})
}

func taskNodeSpec(t state.Task, index int, workspace string) rt.NodeSpec {
	node := t.Nodes[index]
	return rt.NodeSpec{TaskID: t.ID, Name: node.Name, Level: node.Level, KernelProfile: node.KernelProfile, SourceReadOnly: node.SourceReadOnly,
		Network: t.Network, NetworkSlot: index + 2, Workspace: workspace}
}

func (c *Core) trackNodeLocked(id, name string, b *live, node *rt.Node) {
	b.nodes[name] = node
	delete(b.nodeStartErrors, name)
	c.workers.Go(func() { c.watchNode(id, name, b, node) })
}

func (c *Core) instructions(t state.Task) error {
	dir := filepath.Dir(c.workspace(t.ID))
	nodes := make([]string, 0, len(t.Nodes))
	for i, n := range t.Nodes {
		properties := n.Level
		if n.KernelProfile != "" {
			properties += ", 内核配置: " + n.KernelProfile
		}
		if t.Network == "lab-mesh" {
			properties += ", lab-mesh IP: " + rt.MeshAddress(i+2)
		}
		if n.SourceReadOnly {
			properties += ", /workspace/src 只读（构建产物请写到 /workspace/src 之外）"
		}
		nodes = append(nodes, "- "+n.Name+"（"+properties+"）")
	}
	quota := fmt.Sprintf("已计入 %d / %d tokens（实时用量运行 `sbx status`）", t.AccountedTokens(), t.TokenLimit)
	if t.TokenLimit == 0 {
		quota = fmt.Sprintf("无限制（已计入 %d tokens，实时用量运行 `sbx status`）", t.AccountedTokens())
	}
	templateVar := "SBOX_INSTRUCTIONS_TEMPLATE"
	var body string
	if t.IsMaster() {
		templateVar = "SBOX_MASTER_INSTRUCTIONS_TEMPLATE"
		body = masterInstructions
	} else {
		body = fmt.Sprintf(`# SBOX 漏洞复现执行节点（Worker）

你正在隔离的 SBOX 沙箱中执行漏洞分析与复现任务，所有结论必须基于沙箱内真实运行输出与可复现证据，严禁编造结果。

## 思考与行动精炼原则
- 保持思考简洁干练，禁止在未执行命令前进行冗长空想或反复自我怀疑；
- 每次推理只聚焦当前核心假设与下一步最直接的验证命令，优先用最小命令实测拿证据。

## 当前任务拓扑与环境
- 任务 ID：%s
- 节点拓扑：
%s
- 网络策略：%s
- 预置运行时层：/opt/runtimes
- Token 配额：%s

## 沙箱网络与代理规范（重要）
- SBOX 靶机内**不开放直连外网与本地 UDP/53 DNS**，因此 `+"`getent hosts`"+`、`+"`dig`"+`、`+"`nslookup`"+`、`+"`ping`"+` 失败属于正常隔离行为，**不代表无网络**；
- 当网络策略为 `+"`pull-only`"+` 或 `+"`audited`"+` 时，系统已自动注入 `+"`http_proxy`"+` / `+"`https_proxy`"+`（`+"`10.82.0.1:<port>`"+`），由宿主机代理完成远程 DNS 解析与 HTTPS 转发。拉取源码或安装依赖（`+"`curl`"+`、`+"`git`"+`、`+"`pip`"+`、`+"`npm`"+`、`+"`apt`"+`）请直接走环境变量代理，切勿加 `+"`--noproxy`"+`；
- 若当前任务被设为 `+"`offline`"+` 且确实缺少源码/依赖无法继续，请通过 `+"`sbx report --status blocked`"+` 明确向总控申请开启 `+"`pull-only`"+` 或 `+"`audited`"+`，切勿原地死磕。

## 命令执行与多机靶标服务规范
- **短时命令（编译、探测、运行验证脚本、采集诊断结果）**：统一使用 `+"`sbx exec [--timeout DURATION] NODE -- PROGRAM [ARGS...]`"+`。前台 `+"`exec`"+` 退出时会自动回收其整个进程组，切勿用 `+"`sbx exec`"+` 后台拉起常驻服务。
- **常驻靶标/服务端进程（含多机 `+"`victim`"+` 靶机服务）**：使用 `+"`sbx bg start [--stage-bin] NODE NAME -- PROGRAM ARGS`"+` 启动，配合 `+"`sbx bg list`"+`、`+"`sbx bg logs`"+`、`+"`sbx bg stop`"+` 管理。若服务需要跨 L2 快照/检查点存活，必须加 `+"`--stage-bin`"+` 暂存可执行文件，并将服务打开的文件放在 `+"`/workspace`"+` 之外。
- **串口与内核崩溃取证**：当 L2/L3 节点发生崩溃或内核触发 KASAN / Oops / Kernel Panic 时，系统会注入最近约 200 行串口日志（`+"`serial`"+`）作为诊断信息，请直接利用崩溃栈、释放/使用调用链与寄存器现场快速定位根因、定位根因与编写修复建议。

## 中文进度看板与正式结项
- **进度看板**：在关键阶段使用 `+"`sbx board set --phase 阶段 --current 当前操作 --steps JSON`"+` 维护 3～6 个中文步骤（每项包含 `+"`title`"+` 与 `+"`status`"+`，状态取 `+"`pending|active|done|blocked`"+`），保持总控与研究员实时可见。
- **固化成果**：将最终 最小验证脚本、复现日志、编译产物与复现报告固化为交付物：
  `+"`sbx save --kind report|script|log|binary --name 文件名 --path /workspace/相对路径 --summary 简要说明`"+`
- **正式结项**：完成验证或遇到无法绕过的阻塞时，务必执行：
  `+"`sbx report --status success|partial|blocked|failed --summary 中文复现结论与关键证据 --deliverables ID1,ID2`"+`
  若进度受阻，请在 `+"`--summary`"+` 中明确说明阻塞点与已尝试方案。

## 标准漏洞分析与提交报告模板（固化为 `+"`report.md`"+` 并通过 `+"`sbx save --kind report`"+` 保存）
交付最终报告时，请严格包含以下章节，确保可直接用于内部归档或面向厂商的负责任漏洞披露：
1. **漏洞概览**：漏洞标题、目标组件与受影响版本、漏洞类型（CWE 分类）、预估影响与 CVSS 向量参考。
2. **环境与配置**：操作系统/内核版本、编译选项与关键依赖版本、拓扑结构与网络配置。
3. **根因分析**：精确定位缺陷文件、函数与代码行，说明触发条件、内存/状态异常机理及补丁缺失点。
4. **复现步骤与验证证据**：给出可重复执行的环境准备与最小验证步骤，贴出关键真实运行输出（如 Sanitizer/KASAN 报告、崩溃栈或核心诊断日志摘要），并关联通过 `+"`sbx save`"+` 固化的脚本与日志 `+"`deliverable_id`"+`。
5. **修复建议与缓解措施**：给出针对性的代码修复思路（边界校验、生命周期/引用计数修正、权限收敛等）及临时缓解方案。
`, t.ID, strings.Join(nodes, "\n"), t.Network, quota)
	}
	if path := os.Getenv(templateVar); path != "" {
		tmpl, err := template.ParseFiles(path)
		if err != nil {
			return err
		}
		var rendered strings.Builder
		if err = tmpl.Execute(&rendered, t); err != nil {
			return err
		}
		body += "\n" + rendered.String()
	}
	return writeAgentInput(filepath.Join(dir, "instructions.md"), []byte(body))
}

func writeAgentInput(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	// The agent reads the bind mount with its mapped UID under the service's 0077 umask.
	return os.Chmod(path, 0444)
}
func (c *Core) watchNode(id, name string, b *live, n *rt.Node) {
	select {
	case <-n.Done():
	case <-c.ctx.Done():
		return
	}
	if n.Err() == nil {
		return
	}
	b.transition.Lock()
	b.mu.Lock()
	if b.nodes[name] != n {
		b.mu.Unlock()
		b.transition.Unlock()
		return
	}
	delete(b.nodes, name)
	b.cleanup[name] = n
	session := b.agent
	alive := session != nil || len(b.nodes) != 0
	notify := session != nil && b.running && b.stopping == nil
	b.mu.Unlock()
	diagnostic := map[string]any{"text": n.Err().Error(), "node": name, "serial": n.Diagnostics()}
	e := c.Store.RecordNodeFailure(id, name, alive, diagnostic)
	b.transition.Unlock()
	if e != nil {
		log.Printf("task %s: could not persist failure of node %s: %v", id, name, e)
	}
	if notify {
		encoded, e := json.Marshal(diagnostic)
		if e != nil {
			c.event(id, "runtime.error", textData(e.Error()))
		} else {
			c.workers.Go(func() {
				if e := session.Diagnostic("Node failure. The following JSON contains diagnostic output from the node.\n" + string(encoded)); e != nil {
					c.event(id, "runtime.error", textData(e.Error()))
				}
			})
		}
	}
	c.workers.Go(func() {
		ctx, end := context.WithTimeout(context.Background(), 5*time.Second)
		defer end()
		if e := c.stopNode(ctx, b, name, n); e != nil {
			c.event(id, "runtime.error", textData(e.Error()))
		}
	})
}
func (c *Core) consume(id string, b *live, s *agent.Session) {
	if err := c.consumeEvents(id, b, s); err != nil {
		log.Printf("task %s: agent event storage failed: %v", id, err)
		// Stop the producer before draining its pipe. The driver cannot close
		// Done until both output streams have been consumed.
		b.mu.Lock()
		if b.agent == s && b.cancel != nil {
			b.cancel()
		}
		b.mu.Unlock()
		for range s.Events() {
		}
		b.op.Lock()
		defer b.op.Unlock()
		b.mu.Lock()
		current := b.agent == s
		b.mu.Unlock()
		if current {
			if err := errors.Join(c.release(id, b, true), c.set(id, "FAILED")); err != nil {
				log.Printf("task %s: cleanup after event storage failure: %v", id, err)
			}
		}
	}
}

func (c *Core) consumeEvents(id string, b *live, s *agent.Session) error {
	stream := s.Events()
	batch := make([]state.PendingEvent, 0, 64)
	for ev := range stream {
		batch = batch[:0]
		total := 0
		// Drain only what is already queued, stopping at the next transition.
		// An isolated token incurs no intentional batching delay.
	drain:
		for {
			batch = append(batch, state.PendingEvent{Kind: ev.Kind, Data: ev.Data})
			total += len(ev.Data)
			if ev.TurnEnded || ev.TurnFailed || len(batch) == cap(batch) || total >= 256<<10 {
				break
			}
			select {
			case next, ok := <-stream:
				if !ok {
					break drain
				}
				ev = next
			default:
				break drain
			}
		}
		if err := c.Store.AppendBatch(id, batch); err != nil {
			return err
		}
		clear(batch)
		if ev.TurnFailed || ev.TurnEnded {
			if err := c.endTurn(id, b, s, ev); err != nil {
				return err
			}
		}
	}
	b.transition.Lock()
	defer b.transition.Unlock()
	b.mu.Lock()
	current := b.agent == s
	failed := current && b.stopping == nil
	if current {
		b.running = false
		b.finishTurn()
	}
	b.mu.Unlock()
	if failed {
		msg := "agent process exited"
		if e := s.Err(); e != nil {
			msg = e.Error()
		}
		c.event(id, "runtime.error", textData(msg))
		return c.set(id, "FAILED")
	}
	return nil
}

func (c *Core) endTurn(id string, b *live, s *agent.Session, ev agent.Event) error {
	b.transition.Lock()
	defer b.transition.Unlock()
	b.mu.Lock()
	if b.agent != s {
		b.mu.Unlock()
		return nil
	}
	deliver := !ev.TurnFailed && b.stopping == nil && s.HasFollowUp()
	b.mu.Unlock()
	var sendErr error
	if deliver {
		var pending bool
		pending, sendErr = s.NextFollowUp()
		b.mu.Lock()
		continueTurn := pending && sendErr == nil && b.stopping == nil
		b.mu.Unlock()
		if continueTurn {
			return nil
		}
	}
	b.mu.Lock()
	b.running = false
	b.finishTurn()
	stopping, checkpoint := b.stopping != nil, b.checkpointing
	b.mu.Unlock()
	if stopping {
		return nil
	}
	if ev.TurnFailed || sendErr != nil {
		msg := "agent rejected or failed the turn"
		if sendErr != nil {
			msg = sendErr.Error()
		}
		c.event(id, "runtime.error", textData(msg))
		return c.set(id, "FAILED")
	}
	if checkpoint {
		return nil
	}
	t, err := c.Store.Get(id)
	if err != nil || t.State != "RUNNING" {
		return err
	}
	b.mu.Lock()
	save := ev.CheckpointTimestamp != 0 && t.Engine == "pi" && b.stopping == nil
	idle := len(b.jobs) == 0 && b.stopping == nil
	if save {
		b.checkpointing = true
	}
	b.mu.Unlock()
	if save {
		c.workers.Go(func() { c.saveCompletedTurn(id, b, s, ev.CheckpointTimestamp) })
	} else if idle {
		return c.set(id, "IDLE")
	}
	return nil
}

func (c *Core) message(ctx context.Context, id, kind, msg string) error {
	return c.messageWithFiles(ctx, id, kind, msg, nil)
}
func (c *Core) messageWithFiles(ctx context.Context, id, kind, msg string, attachments []string) error {
	return c.admitMessage(ctx, id, kind, msg, attachments, 0)
}
func (c *Core) admitMessage(ctx context.Context, id, kind, msg string, attachments []string, claim int64) error {
	if strings.TrimSpace(msg) == "" || len(msg) > 1<<20 {
		return invalid("message must be 1 byte to 1 MiB")
	}
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	if deleting, err := c.Store.Deleting(id); err != nil || deleting {
		if err != nil {
			return err
		}
		return conflict("task deletion in progress")
	}
	if claim != 0 {
		ok, e := c.Store.HasClaim(id, claim)
		if e != nil {
			return e
		}
		if !ok {
			return conflict("queued prompt was cancelled")
		}
	}
	t, e := c.Store.Get(id)
	if e != nil {
		return e
	}
	images, e := c.promptImages(t, attachments)
	if e != nil {
		return e
	}
	b.mu.Lock()
	if t.State == "INTERRUPTING" || b.stopping != nil || b.checkpointing {
		b.mu.Unlock()
		return conflict("task is interrupting or saving a checkpoint")
	}
	if !t.IsMaster() && (t.State == "PAUSED" || t.Exhausted()) {
		b.mu.Unlock()
		return state.ErrBudget
	}
	if t.State == "RUNNING" && kind == "prompt" {
		b.mu.Unlock()
		return conflict("use steer or follow-up during a turn")
	}
	if t.State != "RUNNING" && kind != "prompt" {
		b.mu.Unlock()
		return conflict("steering requires a running turn")
	}
	s := b.agent
	rebuild := t.State == "FAILED" || (kind == "prompt" && s != nil && len(b.nodes) != len(t.Nodes))
	boot, stop := context.WithCancel(ctx)
	endBoot := context.AfterFunc(c.ctx, stop)
	defer endBoot()
	b.opCancel = stop
	b.mu.Unlock()
	defer func() { stop(); b.mu.Lock(); b.opCancel = nil; b.mu.Unlock() }()
	if rebuild {
		e = c.release(id, b, true)
		s = nil
	}
	if e == nil && s == nil {
		e = c.start(boot, t, b, false)
		b.mu.Lock()
		s = b.agent
		b.mu.Unlock()
	}
	if e == nil {
		e = boot.Err()
	}
	if e == nil {
		b.transition.Lock()
		b.mu.Lock()
		stopping, checkpointing := b.stopping != nil, b.checkpointing
		valid := b.agent == s && len(b.nodes) == len(t.Nodes)
		b.mu.Unlock()
		if stopping || checkpointing {
			b.transition.Unlock()
			return conflict("task is interrupting or saving a checkpoint")
		}
		latest, readErr := c.Store.Get(id)
		e = readErr
		if e == nil && (!valid || (latest.State == "FAILED" && t.State != "FAILED")) {
			e = conflict("agent or compute node exited during startup")
		}
		if e == nil && latest.State != "RUNNING" {
			kind = "prompt"
			e = c.set(id, "RUNNING")
		}
		if e == nil {
			e = c.Store.RecordInput(id, kind, map[string]any{"text": msg, "attachment_ids": attachments}, claim)
		}
		queued := t.Engine == "claude" && kind == "follow-up"
		if e == nil {
			b.mu.Lock()
			b.running = true
			if b.turnDone == nil {
				b.turnDone = make(chan struct{})
			}
			if b.turnCtx == nil || b.turnCtx.Err() != nil {
				b.resetTurnCtxLocked(c.ctx)
			}
			b.mu.Unlock()
			if queued {
				e = s.FollowUp(msg)
			}
		}
		b.transition.Unlock()
		if e == nil {
			e = boot.Err()
		}
		if e == nil && len(images) > 0 {
			e = s.SendImages(kind, msg, images)
		} else if e == nil && !queued {
			switch kind {
			case "prompt":
				e = s.Prompt(msg)
			case "steer":
				e = s.Steer(msg)
			case "follow-up":
				e = s.FollowUp(msg)
			}
		}
	}
	if e != nil {
		e = errors.Join(e, c.release(id, b, true))
		c.event(id, "runtime.error", textData(e.Error()))
		b.mu.Lock()
		stopping := b.stopping != nil
		b.mu.Unlock()
		if !stopping {
			e = errors.Join(e, c.set(id, "FAILED"))
		}
	}
	return e
}
func (c *Core) pause(id string) {
	if id == "master" {
		return
	}
	ctx, end := context.WithTimeout(c.ctx, 15*time.Second)
	defer end()
	if e := c.interrupt(ctx, id, true); e != nil {
		c.event(id, "runtime.error", textData(e.Error()))
	}
}
func (c *Core) interrupt(ctx context.Context, id string, pause bool) error {
	b := c.box(id)
	b.mu.Lock()
	flight := b.stopping
	if flight == nil {
		active := b.agent != nil || b.opCancel != nil || len(b.nodes) != 0 || len(b.jobs) != 0
		flight = &interruption{done: make(chan struct{}), pause: pause}
		b.stopping = flight
		if b.opCancel != nil {
			b.opCancel()
		}
		c.workers.Go(func() { c.revoke(id, b, flight, active) })
	} else if pause {
		flight.pause = true
	}
	b.mu.Unlock()
	select {
	case <-flight.done:
		return flight.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Revocation belongs to the daemon even when a caller disconnects. The task
// lock remains available to guest replies and other interrupt callers during I/O.
func (c *Core) revoke(id string, b *live, flight *interruption, active bool) {
	b.op.Lock()
	defer b.op.Unlock()
	var err error
	var idle bool
	defer func() {
		b.mu.Lock()
		if idle && flight.pause {
			// A quota pause can join while SQLite commits the requested idle state.
			b.mu.Unlock()
			err = errors.Join(err, c.set(id, "PAUSED"))
			b.mu.Lock()
		}
		flight.err = err
		b.stopping = nil
		close(flight.done)
		b.mu.Unlock()
	}()
	b.transition.Lock()
	_, queueErr := c.Store.CancelQueue(id, false)
	t, persistErr := c.Store.Get(id)
	persistErr = errors.Join(queueErr, persistErr)
	if !active && (persistErr != nil || t.State == "PAUSED") {
		b.transition.Unlock()
		err = persistErr
		return
	}
	if persistErr == nil {
		persistErr = c.set(id, "INTERRUPTING")
	}
	b.transition.Unlock()
	if persistErr != nil && !active {
		err = persistErr
		return
	}
	cleanup, end := context.WithTimeout(context.Background(), 15*time.Second)
	defer end()
	stopErr := c.stopActive(cleanup, id, b)
	if persistErr != nil {
		persistErr = errors.Join(persistErr, c.set(id, "INTERRUPTING"))
	}
	b.mu.Lock()
	pause := flight.pause || t.State == "PAUSED"
	b.mu.Unlock()
	next := "IDLE"
	if pause {
		next = "PAUSED"
	}
	if stopErr != nil {
		next = "FAILED"
	}
	if !pause && stopErr == nil {
		c.event(id, "agent.interrupted", map[string]string{"reason": "已停止当前生成"})
	}
	stateErr := c.set(id, next)
	idle = next == "IDLE" && stateErr == nil
	err = errors.Join(persistErr, stopErr, stateErr)
}

func (c *Core) stopActive(ctx context.Context, id string, b *live) error {
	var nodeErr error
	var abortErr error
	b.mu.Lock()
	// Immediately abort any in-flight upstream LLM HTTP stream so thinking/streaming stops in <1ms.
	b.cancelTurnLocked()
	s := b.agent
	turn := b.turnDone
	jobs := make(map[string]*job, len(b.jobs))
	for k, j := range b.jobs {
		jobs[k] = j
	}
	nodes := maps.Clone(b.nodes)
	b.mu.Unlock()
	nodeErrs := make(chan error, len(jobs)+len(nodes))
	abortCh := make(chan error, 1)
	var wg sync.WaitGroup
	for _, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := n.Background(ctx, "bg-stop-all", rt.BackgroundCommand{}, nil)
			nodeErrs <- e
		}()
	}
	for jid, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := j.node.Cancel(ctx, jid)
			select {
			case <-j.done:
			case <-ctx.Done():
				e = errors.Join(e, ctx.Err())
			}
			nodeErrs <- e
		}()
	}
	if s != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			endCtx, end := context.WithTimeout(ctx, 2500*time.Millisecond)
			defer end()
			abortCh <- s.Abort(endCtx)
		}()
	} else {
		abortCh <- nil
	}
	wg.Wait()
	close(nodeErrs)
	for err := range nodeErrs {
		nodeErr = errors.Join(nodeErr, err)
	}
	abortErr = <-abortCh

	// Give Pi up to 1.5s to unwind the aborted stream and become quiescent so warm state survives.
	task, stateErr := c.Store.Get(id)
	b.mu.Lock()
	complete := stateErr == nil && len(b.nodes) == len(task.Nodes) && len(b.cleanup) == 0
	b.mu.Unlock()
	nodeErr = errors.Join(nodeErr, stateErr)

	keep := false
	if complete && nodeErr == nil && abortErr == nil && s != nil {
		deadline := time.Now().Add(1500 * time.Millisecond)
		if turn != nil {
			waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
			select {
			case <-turn:
			case <-waitCtx.Done():
			}
			cancelWait()
		}
		for time.Now().Before(deadline) {
			checkCtx, cancelCheck := context.WithTimeout(ctx, 250*time.Millisecond)
			ok := s.Quiescent(checkCtx)
			cancelCheck()
			if ok {
				keep = true
				break
			}
			select {
			case <-ctx.Done():
				break
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	if !keep {
		// Cleanly release the hung agent process (preserving healthy warm nodes).
		relErr := c.release(id, b, !complete || nodeErr != nil)
		// If release succeeded cleanly and nodes are intact, a transient abort RPC timeout
		// is fully recovered and should transition to IDLE rather than FAILED.
		return errors.Join(nodeErr, relErr)
	}
	b.mu.Lock()
	b.running = false
	b.mu.Unlock()
	return nodeErr
}

func (c *Core) compact(ctx context.Context, id, instructions string) (agent.CompactResult, error) {
	var res agent.CompactResult
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	if deleting, err := c.Store.Deleting(id); err != nil || deleting {
		if err != nil {
			return res, err
		}
		return res, conflict("task deletion in progress")
	}
	t, err := c.Store.Get(id)
	if err != nil {
		return res, err
	}
	if t.Engine != "pi" {
		return res, invalid("context compaction requires Pi engine")
	}
	b.mu.Lock()
	if t.State == "RUNNING" || t.State == "INTERRUPTING" || b.running || b.stopping != nil || b.checkpointing {
		b.mu.Unlock()
		return res, conflict("wait for current turn to finish or stop before compacting")
	}
	s := b.agent
	b.mu.Unlock()
	if s == nil {
		if err = c.start(ctx, t, b, false); err != nil {
			return res, err
		}
		b.mu.Lock()
		s = b.agent
		b.mu.Unlock()
	}
	if s == nil {
		return res, errors.New("agent session unavailable")
	}
	// Mark RUNNING briefly so proxy.Reserve allows the compaction LLM call.
	prevState := t.State
	if prevState != "RUNNING" {
		if err = c.set(id, "RUNNING"); err != nil {
			return res, err
		}
	}
	b.mu.Lock()
	b.resetTurnCtxLocked(c.ctx)
	b.mu.Unlock()
	c.event(id, "compaction.started", map[string]any{"auto": false, "instructions": strings.TrimSpace(instructions)})
	compactCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err = s.Compact(compactCtx, strings.TrimSpace(instructions))
	b.mu.Lock()
	b.cancelTurnLocked()
	b.mu.Unlock()
	if prevState != "RUNNING" {
		_ = c.set(id, "IDLE")
	}
	if err != nil {
		c.event(id, "compaction.failed", map[string]any{"auto": false, "error": err.Error()})
		return res, err
	}
	c.event(id, "compaction.finished", map[string]any{
		"auto":                false,
		"tokens_before":       res.TokensBefore,
		"summary":             res.Summary,
		"first_kept_entry_id": res.FirstKeptEntryID,
	})
	return res, nil
}

func (c *Core) interruptAndPrompt(ctx context.Context, id, msg string, attachments []string) (bool, error) {
	if strings.TrimSpace(msg) == "" || len(msg) > 1<<20 {
		return false, invalid("message must be 1 byte to 1 MiB")
	}
	intCtx, end := context.WithTimeout(c.ctx, 15*time.Second)
	defer end()
	if err := c.interrupt(intCtx, id, false); err != nil {
		return false, err
	}
	return c.dispatch(ctx, id, "prompt", msg, attachments)
}
func (c *Core) exec(ctx context.Context, id, name string, argv []string, timeout time.Duration) (rt.Result, error) {
	b := c.box(id)
	b.transition.Lock()
	t, e := c.Store.Get(id)
	b.mu.Lock()
	n := b.nodes[name]
	if e != nil || b.stopping != nil || b.checkpointing || n == nil || t.State != "RUNNING" {
		b.mu.Unlock()
		b.transition.Unlock()
		return rt.Result{}, errors.Join(conflict("node has no active execution lease"), e)
	}
	jid := state.ID()
	j := &job{node: n, done: make(chan struct{}), log: true}
	b.jobs[jid] = j
	b.mu.Unlock()
	b.transition.Unlock()
	defer c.finishJob(id, b, jid, j)
	if err := c.Store.Append(id, "exec.started", map[string]any{"exec_id": jid, "node": name, "argv": argv, "live_log": true}); err != nil {
		return rt.Result{}, err
	}
	res, e := n.Exec(ctx, jid, argv, timeout)
	if e != nil {
		c.event(id, "runtime.error", map[string]string{"text": e.Error(), "exec_id": jid})
		return res, e
	}
	e = c.Store.Append(id, "exec.finished", map[string]any{"exec_id": jid, "node": name, "argv": argv, "exit_code": res.ExitCode, "duration_ms": res.DurationMS, "output": res.Head + res.Tail, "bytes": res.Bytes, "tail_offset": res.TailOffset, "truncated": res.Truncated, "log_path": res.LogPath, "log_truncated": res.LogTruncated, "timed_out": res.TimedOut, "cancelled": res.Cancelled})
	return res, e
}
func equal(a, b string) bool { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (c *Core) finishJob(id string, b *live, jid string, j *job) {
	b.transition.Lock()
	defer b.transition.Unlock()
	b.mu.Lock()
	delete(b.jobs, jid)
	close(j.done)
	idle := len(b.jobs) == 0 && !b.running && b.stopping == nil && !b.checkpointing
	b.mu.Unlock()
	if idle {
		c.idleAfterTurn(id)
	}
}

func (c *Core) idleAfterTurn(id string) {
	t, err := c.Store.Get(id)
	if err == nil && t.State == "RUNNING" {
		err = c.set(id, "IDLE")
	}
	if err != nil {
		log.Printf("task %s: could not persist end of turn: %v", id, err)
	}
}
