//go:build linux

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type restoreTraceKey struct{}

func WithRestoreObserver(ctx context.Context, observe func(string)) context.Context {
	return context.WithValue(ctx, restoreTraceKey{}, observe)
}

func ObserveRestorePhase(ctx context.Context, phase string) { restorePhase(ctx, phase) }

// Qualification supplies a timeline on a separate, untimed restore.
func restorePhase(ctx context.Context, phase string) {
	if observe, ok := ctx.Value(restoreTraceKey{}).(func(string)); ok {
		observe(phase)
	}
}

// The saved guest still sees the same PCI devices, MAC and vsock CID. Each
// local VMM needs its own host sockets and TAP while its predecessor is parked.
func stageCHV(source, stage, socket, tap, ramDir, fsSocket string) (ram string, err error) {
	if err := os.Mkdir(stage, 0700); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return "", fmt.Errorf("unexpected CHV snapshot entry %q", entry.Name())
		}
		if entry.Name() != "config.json" && entry.Name() != ramArchive {
			if err := os.Link(filepath.Join(source, entry.Name()), filepath.Join(stage, entry.Name())); err != nil {
				return "", err
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(source, "config.json"))
	if err != nil {
		return "", err
	}
	var config map[string]json.RawMessage
	if err = json.Unmarshal(raw, &config); err != nil {
		return "", err
	}
	var vsock map[string]json.RawMessage
	if err = json.Unmarshal(config["vsock"], &vsock); err != nil || vsock == nil {
		return "", errors.New("missing snapshot vsock configuration")
	}
	vsock["socket"], err = json.Marshal(socket)
	if err != nil {
		return "", err
	}
	config["vsock"], err = json.Marshal(vsock)
	if err != nil {
		return "", err
	}
	var nets []map[string]json.RawMessage
	if netData := config["net"]; len(netData) > 0 {
		if err = json.Unmarshal(netData, &nets); err != nil {
			return "", err
		}
	}
	if (tap == "" && len(nets) != 0) || (tap != "" && len(nets) != 1) {
		return "", errors.New("saved VM network topology differs from current node")
	}
	if tap != "" {
		if len(nets[0]["tap"]) == 0 {
			return "", errors.New("saved VM has no managed TAP")
		}
		nets[0]["tap"], err = json.Marshal(tap)
		if err != nil {
			return "", err
		}
		config["net"], err = json.Marshal(nets)
		if err != nil {
			return "", err
		}
	}
	if err := stageFilesystem(config, fsSocket); err != nil {
		return "", err
	}
	ram, err = stageGuestMemory(config, source, ramDir)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, retireRAM(ram))
			ram = ""
		}
	}()
	raw, err = json.Marshal(config)
	if err != nil {
		return ram, err
	}
	return ram, os.WriteFile(filepath.Join(stage, "config.json"), raw, 0600)
}

// A detached snapshot cannot silently supply a host backend. A native one
// gets exactly the current generation's private socket, never the saved path.
func stageFilesystem(config map[string]json.RawMessage, socket string) error {
	var fs []map[string]json.RawMessage
	if raw := config["fs"]; raw != nil {
		if err := json.Unmarshal(raw, &fs); err != nil {
			return err
		}
	}
	if socket == "" {
		if len(fs) != 0 {
			return errors.New("detached checkpoint unexpectedly contains a filesystem device")
		}
		return nil
	}
	if len(fs) != 1 || string(fs[0]["id"]) != `"workspace"` || string(fs[0]["tag"]) != `"workspace"` || !filepath.IsAbs(socket) {
		return errors.New("invalid quiesced workspace device")
	}
	var err error
	fs[0]["socket"], err = json.Marshal(socket)
	if err != nil {
		return err
	}
	config["fs"], err = json.Marshal(fs)
	return err
}

// While a replacement is tentative, keep its console and failure signals
// independent. Only the active generation may report a fatal guest panic.
type candidateLog struct {
	mu      sync.Mutex
	node    *Node
	pending lines
	active  bool
}

func (d *candidateLog) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.active {
		return d.node.diagnostics.Write(p)
	}
	return d.pending.Write(p)
}
func (d *candidateLog) park() {
	d.mu.Lock()
	d.active = false
	d.pending = lines{}
	d.mu.Unlock()
}

func (d *candidateLog) check(activate bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	// pending is private to this writer under d.mu. Keep panic state even
	// when the last 200 console lines have already rolled past the signal.
	if d.pending.panicked {
		return errors.New("candidate guest kernel panic")
	}
	if activate {
		d.active = true
	}
	return nil
}

// Charge both generations to the same node cap. A tighter memory.max on the
// provisional subtree confines a target-restore OOM away from the parked RAM.
func (n *Node) initVMMemoryDomain() error {
	if err := os.WriteFile(filepath.Join(n.group, "cgroup.subtree_control"), []byte("+memory"), 0); err != nil {
		return err
	}
	for _, sub := range []string{"services", "vm-a"} {
		if err := os.Mkdir(filepath.Join(n.group, sub), 0755); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(n.group, "vm-a", "memory.oom.group"), []byte("1"), 0)
}

const (
	restoreSafetyMargin = 32 << 20
	minimumParkedBudget = guestRAMBytes + restoreSafetyMargin
)

func restoreHeadroom(n *Node) (int64, error) {
	read := func(name string) (int64, error) {
		b, e := os.ReadFile(filepath.Join(n.group, name))
		if e != nil {
			return 0, e
		}
		return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	limit, err := read("memory.max")
	if err != nil {
		return 0, err
	}
	used, err := read("memory.current")
	if err != nil {
		return 0, err
	}
	return min(int64(256<<20), limit-used-restoreSafetyMargin), nil
}

// CHV writes immutable snapshots from inside the node. Cold file pages can
// remain charged after their writer exits. Reclaim only inside this node and
// re-read the hard accounting before authorizing a second VM. The original
// VM has swap disabled, and retains its full rollback state throughout.
func (n *Node) stageBudget(ctx context.Context) (int64, error) {
	space, err := restoreHeadroom(n)
	if err != nil || space >= minimumParkedBudget {
		return space, err
	}
	stats, err := os.ReadFile(filepath.Join(n.group, "memory.stat"))
	if err != nil {
		return 0, err
	}
	var inactive, dirty, writeback int64
	for line := range strings.Lines(string(stats)) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		var to *int64
		switch key {
		case "inactive_file":
			to = &inactive
		case "file_dirty":
			to = &dirty
		case "file_writeback":
			to = &writeback
		default:
			continue
		}
		*to, err = strconv.ParseInt(value, 10, 64)
		if err != nil {
			return 0, err
		}
	}
	required := int64(minimumParkedBudget) - space
	if inactive-dirty-writeback < required {
		return space, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// EAGAIN means the kernel could reclaim only part of the request.
	// Older hosts without memory.reclaim retain the disk rollback path.
	err = os.WriteFile(filepath.Join(n.group, "memory.reclaim"), []byte(strconv.FormatInt(required+(8<<20), 10)), 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EOPNOTSUPP) {
		return space, nil
	}
	if err != nil && !errors.Is(err, syscall.EAGAIN) {
		return 0, err
	}
	restorePhase(ctx, "inactive node file cache reclaimed")
	return restoreHeadroom(n)
}

type chvSwitch struct {
	oldFS, nextFS                                                              *virtualMachine
	node                                                                       *Node
	old, next                                                                  *chvInstance
	oldTap, nextTap                                                            string
	tapCreated, switched, detached, parked, activated, fsStarted, scopeCreated bool
	offline                                                                    bool
}

func newSwitch(n *Node) *chvSwitch {
	old := n.vm.current.Load()
	api, sock := "standby.sock", "standby-vs.sock"
	if filepath.Base(old.socket) == "standby.sock" {
		api, sock = "vmm.sock", "vsock.sock"
	}
	group := "vm-b"
	if filepath.Base(old.group) == "vm-b" {
		group = "vm-a"
	}
	next := &chvInstance{group: filepath.Join(n.group, group), diagnostic: &candidateLog{node: n}, socket: filepath.Join(n.dir, api), vsock: filepath.Join(n.dir, sock)}
	next.client = chvClient(next.socket)
	reused := n.vm.standby != nil
	if reused {
		next = n.vm.standby
		n.vm.standby = nil
	}
	s := &chvSwitch{node: n, old: old, next: next, scopeCreated: reused}
	s.oldFS = &virtualMachine{node: n}
	s.oldFS.useFS(n.vm)
	s.nextFS = &virtualMachine{node: n, client: next.client, fsSocket: filepath.Join(n.dir, "standby-fs.sock"), fsGroup: filepath.Join(next.group, "virtiofs"), log: next.diagnostic}
	if api == "vmm.sock" {
		s.nextFS.fsSocket = filepath.Join(n.dir, "fs.sock")
		s.nextFS.fsGroup = filepath.Join(next.group, "virtiofs")
	}
	if l := n.network; l != nil {
		s.offline = l.policy.Load().(string) == "offline" && !l.attached
		s.oldTap = l.dev
		s.nextTap = "aux" + strconv.Itoa(l.slot)
		if s.nextTap == l.dev {
			s.nextTap = "port" + strconv.Itoa(l.slot)
		}
	}
	return s
}

func (s *chvSwitch) prepare(ctx context.Context, m *Manager, source, stage, fsSocket string) error {
	ram, err := stageCHV(source, stage, s.next.vsock, s.nextTap, s.node.ramDir, fsSocket)
	if err != nil {
		return err
	}
	s.next.ramFile = ram
	var cmd *exec.Cmd
	args := []string{"--api-socket", "path=" + s.next.socket}
	if l := s.node.network; l != nil {
		// Only this transition may use the alternate name in this task namespace.
		// Leave it disconnected from the bridge until the old machine is paused.
		s.tapCreated = true
		if l.spareTap == s.nextTap {
			l.spareTap = ""
		} else {
			commands := "tuntap add dev " + s.nextTap + " mode tap\n"
			if s.offline {
				commands += "link set " + s.nextTap + " up\n"
			}
			if err := l.task.batch(ctx, l.task.ns, commands); err != nil {
				return err
			}
		}
		args = append([]string{"netns", "exec", l.task.ns, m.cfg.CloudHypervisor}, args...)
		cmd = trustedCommand("ip", args...)
	} else {
		cmd = trustedCommand(m.cfg.CloudHypervisor, args...)
	}
	if s.next.state != nil {
		select {
		case <-s.next.state.done:
			s.next.cmd, s.next.state = nil, nil
			s.next.client.CloseIdleConnections()
		default:
			restorePhase(ctx, "empty VMM reused")
			return nil
		}
	}
	for _, path := range []string{s.next.socket, s.next.vsock} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	cmd.Stdout, cmd.Stderr = s.next.diagnostic, s.next.diagnostic
	p, err := s.node.startInGroup(cmd, s.next.group, true)
	if err != nil {
		return err
	}
	s.next.cmd, s.next.state = cmd, p
	if err := waitSocket(ctx, s.next.socket, p.done); err != nil {
		return err
	}
	restorePhase(ctx, "replacement VMM listening")
	return nil
}

func (s *chvSwitch) restoreRAM(ctx context.Context, stage string, demand bool) error {
	err := chvAPI(ctx, s.next.client, "vm.restore", restoreMemoryOptions(stage, s.next.ramFile, demand))
	restorePhase(ctx, "replacement RAM restored")
	return err
}

func (v *virtualMachine) useFS(from *virtualMachine) {
	v.fsSocket, v.fsGroup, v.fsCmd, v.fsState = from.fsSocket, from.fsGroup, from.fsCmd, from.fsState
}

func (s *chvSwitch) park(ctx context.Context) error {
	// Parking keeps the original RAM and the original virtio-fs PCI device.
	// The guest must still flush and unmount; only then may workspace entries move.
	s.detached = true
	if _, err := s.node.request(ctx, request{Op: "unmount"}); err != nil {
		var refused guestFailure
		if errors.As(err, &refused) {
			s.detached = false
		}
		return err
	}
	s.parked = true
	if err := chvAPI(ctx, s.old.client, "vm.pause", nil); err != nil {
		var reply *vmAPIError
		if errors.As(err, &reply) {
			s.parked = false
		}
		return err
	}
	return nil
}

func (s *chvSwitch) selectInstance(p *chvInstance) {
	s.node.vm.client = p.client
	s.node.vm.current.Store(p)
}

func (s *chvSwitch) activate(ctx context.Context) error {
	s.selectInstance(s.next)
	s.node.vm.useFS(s.nextFS)
	s.activated = true
	if err := chvAPI(ctx, s.next.client, "vm.resume", nil); err != nil {
		return err
	}
	// Remount is also a real guest request. It cannot succeed before vsock is
	// ready. Polling for a separate ping here adds a full round trip.
	restorePhase(ctx, "replacement vCPUs resumed")
	err := remountFilesystem(ctx, s.node.vm, true)
	restorePhase(ctx, "workspace remounted")
	return err
}

func (s *chvSwitch) stopInstance(ctx context.Context, p *chvInstance) error {
	p.client.CloseIdleConnections()
	if p.cmd == nil {
		return nil
	}
	s.node.stateMu.Lock()
	p.state.expected = true
	s.node.stateMu.Unlock()
	err := p.cmd.Process.Kill()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-p.state.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *chvSwitch) route(ctx context.Context, dev string, enable bool) error {
	l := s.node.network
	if l == nil {
		return nil
	}
	slot := l.manager.lockNetwork(s.node.spec.TaskID)
	defer l.manager.unlockNetwork(s.node.spec.TaskID, slot)
	if slot.network != l.task || l.task.links[l.dev] != l || l.retiring {
		return errors.New("restore network link is no longer active")
	}
	if s.offline {
		// Both TAPs are permanently unrouted for this transition and were
		// created up. No kernel policy changes or relay revocation are needed.
		delete(l.task.links, l.dev)
		l.dev = dev
		l.task.links[dev] = l
		return nil
	}
	if l.gateway != nil {
		l.gateway.reset()
	}
	if l.dev == dev {
		if enable {
			return l.task.in(ctx, "link", "set", dev, "up")
		}
		return l.task.in(ctx, "link", "set", dev, "down")
	}
	old, attached := l.dev, l.attached
	if err := l.task.in(ctx, "link", "set", old, "down"); err != nil {
		return err
	}
	// From here rollback must know the current logical port even if a kernel
	// command loses its acknowledgement. Both ports are fail-closed on error.
	delete(l.task.links, old)
	l.dev, l.attached = dev, false
	l.task.links[dev] = l
	policy := l.policy.Load().(string)
	if policy != "offline" {
		if err := l.task.in(ctx, "link", "set", dev, "down"); err != nil {
			return err
		}
		if err := l.preparePort(ctx); err != nil {
			return err
		}
	}
	if l.task.bridged && (attached || policy != "offline") {
		if err := l.task.nft(ctx, l.task.rules()); err != nil {
			return err
		}
	}
	if enable {
		return l.task.in(ctx, "link", "set", dev, "up")
	}
	return nil
}

func (s *chvSwitch) endCandidate(ctx context.Context) error {
	// An active filesystem server exits with its VMM connection. An unconnected
	// server after a failed add-fs is explicitly stopped in its own child group.
	if s.fsStarted {
		s.nextFS.expectFilesystemExit(true)
	}
	if err := s.stopInstance(ctx, s.next); err != nil {
		return err
	}
	if s.fsStarted {
		if err := killGroup(ctx, s.nextFS.fsGroup); err != nil {
			return err
		}
	}
	if s.activated {
		s.selectInstance(s.old)
		s.node.vm.useFS(s.oldFS)
	}
	if s.switched {
		if err := s.route(ctx, s.oldTap, true); err != nil {
			return err
		}
	}
	var err error
	if s.tapCreated {
		err = s.node.network.task.removeLink(ctx, s.nextTap)
	}
	if s.scopeCreated {
		err = errors.Join(err, killGroup(ctx, s.next.group))
	}
	return errors.Join(err, retireRAM(s.next.ramFile))
}

func (s *chvSwitch) resumeOld(ctx context.Context) error {
	if s.parked {
		err := chvAPI(ctx, s.old.client, "vm.resume", nil)
		if err != nil {
			if ping := s.node.awaitGuest(ctx); ping != nil {
				return errors.Join(err, ping)
			}
		}
	}
	if s.detached {
		if err := remountFilesystem(ctx, s.node.vm, false); err != nil {
			return err
		}
		// The restored listener has to accept a fresh connection after
		// remount. Keep guest request admission closed while it settles.
		return s.node.awaitGuest(ctx)
	}
	return nil
}

func (s *chvSwitch) checkCandidate(arm bool) error {
	s.node.stateMu.Lock()
	_, vmm := s.node.processes[s.next.cmd]
	_, fsd := s.node.processes[s.nextFS.fsCmd]
	if vmm && fsd && arm {
		s.next.state.expected = false
		s.nextFS.fsState.expected = false
	}
	s.node.stateMu.Unlock()
	if !vmm || !fsd {
		return errors.New("restored VMM or filesystem server exited")
	}
	return s.next.diagnostic.check(arm)
}

func (s *chvSwitch) retireOld(ctx context.Context) error {
	if err := s.checkCandidate(true); err != nil {
		s.node.fail(err)
		return err
	}
	s.oldFS.expectFilesystemExit(true)
	s.node.stateMu.Lock()
	s.old.state.expected = true
	s.node.stateMu.Unlock()
	// vm.delete releases the guest and devices while retaining only an empty
	// VMM listener. The standby never owns a live guest or a checkpoint.
	recycled := false
	if !s.node.vm.standbyDisabled && chvAPI(ctx, s.old.client, "vm.delete", nil) == nil {
		if err := killGroup(ctx, s.oldFS.fsGroup); err != nil {
			return err
		}
		// The node's outer cgroup still caps both generations. Only keep a
		// lightweight standby. If it cannot fit its own cap, start afresh.
		if err := os.WriteFile(filepath.Join(s.old.group, "memory.max"), []byte("33554432"), 0); err == nil {
			if total := s.node.PSS(); total != nil && *total <= 45_000_000 {
				s.old.diagnostic.park()
				s.node.vm.standby = s.old
				recycled = true
			} else {
				s.node.vm.standbyDisabled = true
			}
		}
	}
	if !recycled {
		// Both the old VMM and its namespace filesystem server live under
		// this generation. Signal them together and join both Wait calls.
		s.old.client.CloseIdleConnections()
		if err := killGroup(ctx, s.old.group); err != nil {
			return err
		}
		for _, process := range []*sandboxProcess{s.old.state, s.oldFS.fsState} {
			select {
			case <-process.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if err := retireRAM(s.old.ramFile); err != nil {
		return err
	}
	s.old.ramFile = ""
	if err := os.WriteFile(filepath.Join(s.next.group, "memory.max"), []byte("max"), 0); err != nil {
		return err
	}
	if l := s.node.network; l != nil {
		if s.offline {
			// Neither TAP has ever joined the bridge. Slot ownership lasts
			// until Node.Stop and the idle port has no attached VMM.
			l.spareTap = s.oldTap
			return nil
		}
		if err := l.task.in(ctx, "link", "set", s.nextTap, "up"); err != nil {
			s.node.fail(err)
			return err
		}
		return l.task.removeLink(ctx, s.oldTap)
	}
	return nil
}

func runParallel(count int, op func(int) error) error {
	if count == 1 {
		return op(0)
	}
	errs := make(chan error, count)
	for i := range count {
		go func() { errs <- op(i) }()
	}
	var result error
	for range count {
		result = errors.Join(result, <-errs)
	}
	return result
}

// Keep the original live VMM and RAM paused until the durable session commit.
// Preparing a target reads only immutable snapshot files and can overlap the
// old guest's unmount. All candidates are stopped before the old tree returns.
func (m *Manager) restoreParked(ctx context.Context, nodes []*Node, source, operation string, native bool, prepare, commit func() error) (err error) {
	task := nodes[0].spec.TaskID
	committed := false
	defer func() {
		if committed && err != nil {
			err = &committedRestoreError{err}
		}
	}()
	thaw, err := m.freezeAgent(ctx, task)
	if err != nil {
		return err
	}
	defer func() {
		if thaw != nil {
			err = errors.Join(err, thaw())
		}
	}()
	restorePhase(ctx, "agent frozen")
	journal, err := beginRuntimeRestore(nodes[0].spec.Workspace, operation)
	if err != nil {
		return err
	}
	restorePhase(ctx, "durable journal created")
	files := &journal.files
	metadata := filepath.Join(filepath.Dir(source), ".restore-vmm-"+journal.ID)
	if err = os.Mkdir(metadata, 0700); err != nil {
		return errors.Join(err, journal.cleanup())
	}
	switches := make([]*chvSwitch, len(nodes))
	for i, n := range nodes {
		switches[i] = newSwitch(n)
	}
	defer func() {
		recovery, end := context.WithTimeout(context.Background(), 10*time.Second)
		defer end()
		if !committed && (errors.Is(err, ErrRestoreCommitUnknown) || journal.Phase == restoreAccepted) {
			for _, n := range nodes {
				n.fail(err)
			}
			return
		}
		var clean error
		if committed {
			// The durable accept record already selected the new generation.
			// File journal disposal has no dependency on the old paused VMM:
			// its virtio-fs workspace was unmounted before journals moved.
			// Wait for both and report committed cleanup failures explicitly.
			clean = runParallel(2, func(i int) error {
				if i == 0 {
					e := runParallel(len(switches), func(i int) error { return switches[i].retireOld(recovery) })
					restorePhase(ctx, "previous VM retired")
					return e
				}
				e := errors.Join(os.RemoveAll(metadata), journal.cleanup())
				restorePhase(ctx, "journal removed")
				return e
			})
			if clean != nil {
				err = errors.Join(err, fmt.Errorf("accepted restore cleanup: %w", clean))
			}
			return
		} else {
			if thaw == nil {
				thaw, clean = m.freezeAgent(recovery, task)
			}
			if clean == nil {
				clean = runParallel(len(switches), func(i int) error { return switches[i].endCandidate(recovery) })
			}
			if clean == nil {
				clean = journal.rollback(recovery)
			}
			if clean == nil {
				clean = runParallel(len(switches), func(i int) error { return switches[i].resumeOld(recovery) })
			}
		}
		if clean != nil {
			if !committed {
				for _, n := range nodes {
					n.fail(clean)
				}
			}
			err = errors.Join(err, fmt.Errorf("restore cleanup retained %s and %s: %w", files.stage, metadata, clean))
		} else {
			err = errors.Join(err, os.RemoveAll(metadata), journal.cleanup())
			restorePhase(ctx, "journal removed")
		}
	}()
	for _, s := range switches {
		headroom, e := restoreHeadroom(s.node)
		if e != nil {
			return e
		}
		if headroom < minimumParkedBudget {
			return errors.New("insufficient memory to stage a second VMM")
		}
		if !s.scopeCreated {
			if err := os.Mkdir(s.next.group, 0755); err != nil {
				return err
			}
			s.scopeCreated = true
		}
		if err := os.WriteFile(filepath.Join(s.next.group, "memory.max"), []byte(strconv.FormatInt(headroom, 10)), 0); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(s.next.group, "memory.oom.group"), []byte("1"), 0); err != nil {
			return err
		}
	}
	// Moving an export requires every old guest to be parked. It does not
	// require the independent replacement VMMs to finish restoring RAM.
	// Candidates stay paused until both sides have completed successfully.
	err = runParallel(1+len(switches), func(i int) error {
		if i == 0 {
			err := runParallel(1+len(switches), func(j int) error {
				if j == 0 {
					err := m.prepareRestoreTree(ctx, task, filepath.Join(source, "workspace"), journal)
					restorePhase(ctx, "XFS reflink ready")
					return err
				}
				err := switches[j-1].park(ctx)
				restorePhase(ctx, "previous VM parked")
				return err
			})
			if err != nil {
				return err
			}
			err = journal.place(ctx)
			restorePhase(ctx, "durable workspace placed")
			return err
		}
		s := switches[i-1]
		stage := filepath.Join(metadata, s.node.id)
		prepareVM := func() error {
			fsSocket := ""
			if native {
				fsSocket = s.nextFS.fsSocket
			}
			if err := s.prepare(ctx, m, filepath.Join(source, s.node.id), stage, fsSocket); err != nil {
				return err
			}
			if native {
				return nil
			}
			return s.restoreRAM(ctx, stage, m.cfg.demandPaging)
		}
		if s.node.spec.SourceReadOnly {
			return prepareVM()
		}
		if err := runParallel(2, func(j int) error {
			if j == 0 {
				return prepareVM()
			}
			s.fsStarted = true
			return m.startFilesystem(ctx, s.nextFS, true)
		}); err != nil {
			return err
		}
		// The exported root inode is stable throughout a writable restore.
		// Only the device-state import needs the fully placed replacement tree.
		if native {
			return nil
		}
		err := addFilesystem(ctx, s.nextFS)
		restorePhase(ctx, "virtiofs PCI device added")
		return err
	})
	if err != nil {
		return err
	}
	if err = withSessionPreparation(prepare, func() error {
		return runParallel(len(nodes), func(i int) error {
			s := switches[i]
			if s.node.spec.SourceReadOnly {
				s.fsStarted = true
				if err := m.startFilesystem(ctx, s.nextFS, true); err != nil {
					return err
				}
				if !native {
					if err := addFilesystem(ctx, s.nextFS); err != nil {
						return err
					}
				}
			}
			if native {
				if err := s.restoreRAM(ctx, filepath.Join(metadata, s.node.id), m.cfg.demandPaging); err != nil {
					return err
				}
			}
			return s.activate(ctx)
		})
	}); err != nil {
		return err
	}
	for _, s := range switches {
		s.switched = true
		if err = s.route(ctx, s.nextTap, false); err != nil {
			return err
		}
	}
	if err = runParallel(len(nodes), func(i int) error { return switches[i].checkCandidate(false) }); err != nil {
		return err
	}
	if commit != nil {
		err = thaw()
		thaw = nil
		if err != nil {
			return err
		}
		if err = commit(); err != nil {
			return err
		}
	}
	if err = journal.accept(); err != nil {
		return err
	}
	committed = true
	restorePhase(ctx, "durable commit accepted")
	return nil
}
