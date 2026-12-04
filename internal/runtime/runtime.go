//go:build linux

// Package runtime owns the privileged sandbox adapters. It does not execute
// task commands directly on the host.
package runtime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sbox/internal/launch"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	guestPort = 1024
	execUID   = 1000
	maxID     = 80
)

var ErrUnavailable = errors.New("sandbox prerequisite unavailable")

type Config struct {
	StateDir, Crun, CloudHypervisor, QEMU, Virtiofsd    string
	Guest, SBX, RootFS, AgentRootFS, RuntimesDir        string
	Kernel, L3Kernel, BaseImage, RuntimesImage          string
	TargetsCgroup, AgentCgroup, XFSQuota, QuotaRegistry string
	HostUID, HostGID                                    int
	BootTimeout                                         time.Duration
	L3Debug                                             bool
	DiskRollback, AnonymousRAM, LegacyFSSnapshots       bool
	demandPaging                                        bool // Hardware comparison only, pending end-to-end vhost-user negotiation.
}

func ConfigFromEnv() Config {
	return Config{
		StateDir: setting("SBOX_RUNTIME_STATE", "/run/sbox/runtime"),
		Crun:     setting("SBOX_CRUN", "crun"), CloudHypervisor: setting("SBOX_CLOUD_HYPERVISOR", "cloud-hypervisor"),
		QEMU: setting("SBOX_QEMU", "qemu-system-x86_64"), Virtiofsd: setting("SBOX_VIRTIOFSD", "virtiofsd"),
		Guest: setting("SBOX_GUEST", "/opt/sbox/bin/sbox-guest"), SBX: setting("SBOX_SBX", "/opt/sbox/bin/sbx"),
		RootFS: setting("SBOX_ROOTFS", "/opt/sbox/rootfs"), AgentRootFS: setting("SBOX_AGENT_ROOTFS", "/opt/sbox/agent-rootfs"),
		RuntimesDir: os.Getenv("SBOX_RUNTIMES_DIR"), BaseImage: setting("SBOX_BASE_IMAGE", "/opt/sbox/base.erofs"),
		Kernel: setting("SBOX_KERNEL", "/opt/sbox/l2-bzImage"), L3Kernel: setting("SBOX_L3_KERNEL", "/opt/sbox/bzImage"),
		RuntimesImage: os.Getenv("SBOX_RUNTIMES_IMAGE"),
		TargetsCgroup: setting("SBOX_TARGETS_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-targets.slice"),
		AgentCgroup:   setting("SBOX_AGENT_CGROUP", "/sys/fs/cgroup/sbox.slice/sbox-control.slice"),
		XFSQuota:      setting("SBOX_XFS_QUOTA", "xfs_quota"), QuotaRegistry: setting("SBOX_QUOTA_REGISTRY", "/var/lib/sbox/project-ids"),
		HostUID: 166000, HostGID: 166000, BootTimeout: 10 * time.Second, L3Debug: os.Getenv("SBOX_L3_GDB") == "1", DiskRollback: os.Getenv("SBOX_DISK_ROLLBACK") == "1", LegacyFSSnapshots: os.Getenv("SBOX_CHV_UNPLUG_FS") == "1", AnonymousRAM: os.Getenv("SBOX_CHV_FILE_RAM") != "1",
	}
}

func setting(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

type NodeSpec struct {
	// Qualification-only diagnostics outside the timed distribution.
	traceBoot, traceInitcalls bool
	// NetworkSlot fixes the address to the node ordinal when a topology boots in parallel.
	// Zero selects the next unused slot for standalone runtime callers.
	NetworkSlot                             int
	SourceReadOnly                          bool
	TaskID, Name, Level, Workspace, Network string
	// Kernel overrides the trusted L3 kernel. Do not populate from untrusted requests.
	Kernel        string
	KernelProfile string
}

type AgentSpec struct {
	TaskID, Workspace, ControlSocket, ModelSocket string
	Argv, Env                                     []string
}

type Manager struct {
	fsCheck     sync.Once
	fsTransfer  bool
	pagingCheck sync.Once
	pagingError error
	netMu       sync.Mutex
	networks    map[string]*networkSlot
	cfg         Config
	mu          sync.Mutex
	nextCID     uint32
	workspaces  map[string]string
	lease       *os.File
}

func New(cfg Config) *Manager {
	if cfg.BootTimeout <= 0 {
		cfg.BootTimeout = 10 * time.Second
	}
	return &Manager{cfg: cfg, nextCID: 2, workspaces: make(map[string]string)}
}

func validID(id string) bool {
	if id == "" || len(id) > maxID {
		return false
	}
	for _, ch := range id {
		if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

func key(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return fmt.Sprintf("sbox-%x", sum[:10])
}

func unavailable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnavailable, fmt.Sprintf(format, args...))
}

func checkTools(paths ...string) error {
	for _, path := range paths {
		if _, err := exec.LookPath(path); err != nil {
			return unavailable("executable %q is required", path)
		}
	}
	return nil
}

func requireFile(path string, mode os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil || info.Mode()&os.ModeType != mode {
		return unavailable("invalid or missing host prerequisite %q", path)
	}
	return nil
}

func requireReadOnly(path string) error {
	if err := requireFile(path, os.ModeDir); err != nil {
		return err
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil || fs.Flags&1 == 0 {
		return unavailable("rootfs or runtime layer must be mounted read-only: %s", path)
	}
	return nil
}

func (m *Manager) prerequisites(level string) error {
	c := m.cfg
	switch level {
	case "L1":
		if err := checkTools(c.Crun, c.Guest); err != nil {
			return err
		}
		if err := requireReadOnly(c.RootFS); err != nil {
			return err
		}
		if c.RuntimesDir != "" {
			if err := requireReadOnly(c.RuntimesDir); err != nil {
				return err
			}
		}
	case "agent":
		if err := checkTools(c.Crun, c.Guest, c.SBX); err != nil {
			return err
		}
		if err := requireReadOnly(c.AgentRootFS); err != nil {
			return err
		}
	case "L2", "L3":
		hypervisor, kernel := c.CloudHypervisor, c.Kernel
		if level == "L3" {
			hypervisor, kernel = c.QEMU, c.L3Kernel
		}
		if err := checkTools(hypervisor, c.Virtiofsd); err != nil {
			return err
		}
		if err := requireFile("/dev/kvm", os.ModeDevice|os.ModeCharDevice); err != nil {
			return err
		}
		if level == "L3" {
			if err := requireFile("/dev/vhost-vsock", os.ModeDevice|os.ModeCharDevice); err != nil {
				return err
			}
		}
		if level == "L2" || kernel != "" {
			if err := requireFile(kernel, 0); err != nil {
				return err
			}
		}
		if err := requireFile(c.BaseImage, 0); err != nil {
			return err
		}
		if c.RuntimesImage != "" {
			if err := requireFile(c.RuntimesImage, 0); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported isolation level %q", level)
	}
	if os.Geteuid() != 0 {
		return unavailable("the privileged runtime requires UID 0 on the host")
	}
	group := c.TargetsCgroup
	if level == "agent" {
		group = c.AgentCgroup
	}
	for _, controller := range []string{"cgroup.controllers", "cpu.max", "memory.max", "memory.swap.max", "pids.max"} {
		if err := requireFile(filepath.Join(group, controller), 0); err != nil {
			return err
		}
	}
	return checkTools(c.XFSQuota)
}

func (m *Manager) Capabilities() map[string]string {
	result := make(map[string]string, 7)
	for _, level := range []string{"L1", "L2", "L3", "agent"} {
		if err := m.prerequisites(level); err != nil {
			result[level] = err.Error()
		} else {
			result[level] = "configured"
		}
	}
	result["offline"] = "configured"
	for _, name := range []string{"lab-mesh", "pull-only", "audited"} {
		if e := networkReady(); e != nil {
			result[name] = e.Error()
		} else {
			result[name] = "configured"
		}
	}
	return result
}

type Node struct {
	meter          usageMeter
	bootStart      time.Time
	network        *link
	spec           NodeSpec
	dir, id, group string
	ramDir         string
	stateMu        sync.Mutex
	transition     sync.RWMutex
	processes      map[*exec.Cmd]*sandboxProcess
	transport      func(context.Context) (net.Conn, error)
	vm             *virtualMachine
	done           chan struct{}
	err            error
	stopping       bool
	stopped        bool
	doneOnce       sync.Once
	stopMu         sync.Mutex
	diagnostics    lines
}

func (n *Node) bootPhase(name string) {
	if !n.bootStart.IsZero() {
		fmt.Fprintf(&n.diagnostics, "SBOX profile host %s: %s since Start\n", name, time.Since(n.bootStart))
	}
}

func (n *Node) Done() <-chan struct{} { return n.done }

func (n *Node) Err() error {
	n.stateMu.Lock()
	defer n.stateMu.Unlock()
	return n.err
}

func (n *Node) Diagnostics() []string { return n.diagnostics.list() }

func (n *Node) PSS() *int64 {
	pids, err := groupPIDs(n.group)
	if err != nil || len(pids) == 0 {
		return nil
	}
	var total int64
	var storage [512]byte
	for _, text := range pids {
		pid, err := strconv.Atoi(text)
		if err != nil || pid <= 0 {
			return nil
		}
		f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/smaps_rollup")
		if err != nil {
			return nil
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(storage[:], 4096)
		found := false
		for scanner.Scan() {
			value, ok := bytes.CutPrefix(scanner.Bytes(), []byte("Pss:"))
			if !ok {
				continue
			}
			if value, ok = bytes.CutSuffix(value, []byte(" kB")); ok {
				num, err := strconv.ParseInt(string(bytes.TrimSpace(value)), 10, 64)
				if err == nil && num >= 0 {
					total += num * 1024
					found = true
				}
			}
			break
		}
		if err := f.Close(); err != nil || !found {
			return nil
		}
	}
	return &total
}

func groupPIDs(group string) ([]string, error) {
	var pids []string
	var visit func(string) error
	visit = func(path string) error {
		data, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			return err
		}
		pids = append(pids, strings.Fields(string(data))...)
		// Controller pseudo-files dominate a leaf directory. The kernel's
		// subtree count allows a leaf sample without enumerating any of them.
		stat, err := os.ReadFile(filepath.Join(path, "cgroup.stat"))
		if err == nil && bytes.HasPrefix(stat, []byte("nr_descendants 0\n")) {
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				if err := visit(filepath.Join(path, entry.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit(group)
	return pids, err
}

func (m *Manager) Start(ctx context.Context, spec NodeSpec) (*Node, error) {
	var started time.Time
	if spec.traceBoot || spec.traceInitcalls {
		started = time.Now()
	}
	if spec.KernelProfile != "" {
		if !validID(spec.KernelProfile) || spec.Level != "L3" {
			return nil, errors.New("kernel profiles require an L3 node and a valid profile name")
		}
		spec.Kernel = os.Getenv("SBOX_L3_PROFILE_" + spec.KernelProfile)
		if !filepath.IsAbs(spec.Kernel) {
			return nil, fmt.Errorf("configure an absolute kernel path for profile %q", spec.KernelProfile)
		}
	}
	if spec.NetworkSlot != 0 && (spec.NetworkSlot < 2 || spec.NetworkSlot >= 255) {
		return nil, errors.New("invalid task network slot")
	}
	if !validID(spec.TaskID) || !validID(spec.Name) {
		return nil, errors.New("invalid task ID or node name")
	}
	if spec.Network != "" && !policyValid(spec.Network) {
		return nil, unavailable("network policy %q has no verified adapter", spec.Network)
	}
	if err := m.prerequisites(spec.Level); err != nil {
		return nil, err
	}
	if err := m.PrepareWorkspace(ctx, spec.TaskID, spec.Workspace); err != nil {
		return nil, err
	}
	id := key(spec.TaskID, spec.Name, spec.Level)
	dir, err := m.createStateDir(id)
	if err != nil {
		return nil, err
	}
	n := &Node{spec: spec, bootStart: started, dir: dir, id: id, done: make(chan struct{}), processes: make(map[*exec.Cmd]*sandboxProcess)}
	if n.group, err = createGroup(m.cfg.TargetsCgroup, id, false); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	n.bootPhase("workspace + resource domain")
	boot, cancel := context.WithTimeout(ctx, m.cfg.BootTimeout)
	defer cancel()
	if spec.Level == "L2" {
		err = n.initVMMemoryDomain()
	}
	if err == nil {
		if spec.Level == "L1" {
			if err = m.attachNetwork(boot, n); err == nil {
				err = m.startOCI(n)
			}
		} else {
			err = m.startVM(boot, n)
		}
	}
	if err == nil {
		err = n.awaitGuest(boot)
		if err == nil {
			n.bootPhase("guest heartbeat")
		}
	}
	if err != nil {
		stop, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		stopErr := n.Stop(stop)
		if tail := n.Diagnostics(); len(tail) > 0 {
			if spec.traceBoot || spec.traceInitcalls {
				tail = slices.DeleteFunc(tail, func(line string) bool { return strings.Contains(line, "Kernel Offset:") })
			}
			if spec.Level != "L3" {
				tail = tail[max(0, len(tail)-8):]
			}
			err = errors.Join(err, fmt.Errorf("sandbox diagnostics: %s", strings.Join(tail, "\n")))
		}
		return nil, errors.Join(err, stopErr)
	}
	return n, nil
}

func (m *Manager) createStateDir(id string) (string, error) {
	if err := m.stateRoot(); err != nil {
		return "", err
	}
	dir := filepath.Join(m.cfg.StateDir, id)
	if len(filepath.Join(dir, "run", "guest.sock")) >= 104 {
		return "", errors.New("runtime state directory is too long for Unix sockets")
	}
	return dir, os.Mkdir(dir, 0700)
}

func (m *Manager) stateRoot() error {
	if !filepath.IsAbs(m.cfg.StateDir) || strings.ContainsAny(m.cfg.StateDir, ",\n\r") {
		return errors.New("runtime state directory requires a safe absolute path")
	}
	if err := os.MkdirAll(m.cfg.StateDir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(m.cfg.StateDir)
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || owner.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return errors.New("runtime state directory is not private to the host daemon")
	}
	return nil
}

func createGroup(parent, id string, agent bool) (string, error) {
	if !filepath.IsAbs(parent) || filepath.Clean(parent) != parent || !strings.HasPrefix(parent, "/sys/fs/cgroup/") {
		return "", unavailable("cgroup path is outside the privileged cgroup hierarchy")
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(parent, &fs); err != nil || fs.Type != 0x63677270 {
		return "", unavailable("a cgroups v2 resource boundary is required at %s", parent)
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0); err != nil {
		return "", unavailable("enable child controllers at %s: %v", parent, err)
	}
	path := filepath.Join(parent, id)
	if err := os.Mkdir(path, 0755); err != nil {
		return "", err
	}
	memory := "536870912"
	if agent {
		memory = "805306368"
	}
	// Keep the same one-core ceiling. A shorter CFS period prevents a VMM
	// and its I/O threads from spending a 100 ms allowance on several
	// cores and then stalling guest control until the next period.
	for _, limit := range []struct{ name, value string }{
		{"cpu.max", "10000 10000"}, {"memory.max", memory}, {"memory.swap.max", "0"}, {"pids.max", "256"}, {"memory.oom.group", "1"},
	} {
		if err := os.WriteFile(filepath.Join(path, limit.name), []byte(limit.value), 0); err != nil {
			return "", errors.Join(unavailable("cannot configure %s: %v", limit.name, err), os.Remove(path))
		}
	}
	return path, nil
}

func trustedCommand(binary string, args ...string) *exec.Cmd {
	cmd := exec.Command(binary, args...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	return cmd
}

func processStart(group string, cmd *exec.Cmd) error {
	return (launch.Command{Cmd: cmd, Group: group}).Start()
}

type sandboxProcess struct {
	done     chan struct{}
	expected bool
}

func (n *Node) start(cmd *exec.Cmd) (*sandboxProcess, error) {
	group := n.group
	if n.spec.Level == "L2" {
		group = filepath.Join(group, "services")
	}
	return n.startInGroup(cmd, group, false)
}

func (n *Node) startInGroup(cmd *exec.Cmd, group string, expectedExit bool) (*sandboxProcess, error) {
	p := &sandboxProcess{done: make(chan struct{}), expected: expectedExit}
	if err := processStart(group, cmd); err != nil {
		return nil, err
	}
	n.stateMu.Lock()
	n.processes[cmd] = p
	n.stateMu.Unlock()
	go func() {
		err := cmd.Wait()
		n.stateMu.Lock()
		delete(n.processes, cmd)
		unexpected := !n.stopping && !p.expected
		n.stateMu.Unlock()
		close(p.done)
		if unexpected {
			if err == nil {
				err = errors.New("sandbox process exited")
			}
			n.fail(fmt.Errorf("%s: %w", filepath.Base(cmd.Path), err))
		}
	}()
	return p, nil
}

func (n *Node) fail(err error) {
	n.failAfterSerialDrain(err, 0)
}

func (n *Node) failAfterSerialDrain(err error, drain time.Duration) {
	n.stopMu.Lock()
	defer n.stopMu.Unlock()
	if n.stopped {
		return
	}
	n.stateMu.Lock()
	n.err = errors.Join(n.err, err)
	n.stateMu.Unlock()
	if drain > 0 {
		// Failed diagnostic boots have no user session. Leave the device alive
		// briefly so a split UART write retains the kernel's panic reason.
		time.Sleep(drain)
	}
	n.doneOnce.Do(func() { close(n.done) })
	killErr := os.WriteFile(filepath.Join(n.group, "cgroup.kill"), []byte("1"), 0)
	if killErr != nil && !errors.Is(killErr, os.ErrNotExist) {
		n.stateMu.Lock()
		n.err = errors.Join(n.err, killErr)
		n.stateMu.Unlock()
	}
}

func (n *Node) Stop(ctx context.Context) error {
	n.stopMu.Lock()
	if n.stopped {
		n.stopMu.Unlock()
		return nil
	}
	n.stateMu.Lock()
	n.stopping = true
	n.stateMu.Unlock()
	killErr := os.WriteFile(filepath.Join(n.group, "cgroup.kill"), []byte("1"), 0)
	n.stopMu.Unlock()
	if killErr != nil && !errors.Is(killErr, os.ErrNotExist) {
		return killErr
	}

	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for !n.transition.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	defer n.transition.Unlock()
	n.stopMu.Lock()
	defer n.stopMu.Unlock()
	if n.stopped {
		return nil
	}
	n.stateMu.Lock()
	processes := make([]*sandboxProcess, 0, len(n.processes))
	for _, p := range n.processes {
		processes = append(processes, p)
	}
	n.stateMu.Unlock()
	for _, p := range processes {
		select {
		case <-p.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	n.doneOnce.Do(func() { close(n.done) })
	n.meter.close()
	if err := killGroup(ctx, n.group); err != nil {
		return err
	}
	if n.network != nil {
		if err := n.network.close(ctx, n.spec.TaskID); err != nil {
			return err
		}
	}
	if n.ramDir != "" {
		if err := os.RemoveAll(n.ramDir); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(n.dir); err != nil {
		return err
	}
	n.stopped = true
	return nil
}

func (n *Node) awaitGuest(ctx context.Context) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		ping, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		_, last = n.request(ping, request{Op: "ping"})
		cancel()
		if last == nil {
			return nil
		}
		select {
		case <-n.done:
			return errors.Join(n.Err(), last)
		case <-ctx.Done():
			return fmt.Errorf("guest did not answer ping: %w", errors.Join(ctx.Err(), last))
		case <-ticker.C:
		}
	}
}

func dialUnix(path string) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}
}

type lines struct {
	mu            sync.Mutex
	ring          [200][]byte
	count         uint64
	pending       []byte
	subscribers   map[chan []byte]struct{}
	panicked      bool
	fatalPrefixes [len(fatalMarkers)]int
	l3            bool
	onPanic       func(string)
}

var fatalMarkers = [...]string{
	"Kernel panic - not syncing",
	"Oops:",
	"Out of memory: Killed process",
	"kernel BUG at ",
	"BUG: unable to handle",
	"WARNING: CPU:",
}

// Keep only a prefix length for markers split across serial writes.
func (l *lines) detectPanic(p []byte) {
	if l.panicked {
		return
	}
	for i, marker := range fatalMarkers {
		if i != 0 && !l.l3 {
			continue
		}
		for _, b := range p {
			prefix := l.fatalPrefixes[i]
			if b == marker[prefix] {
				prefix++
			} else if b == marker[0] {
				prefix = 1
			} else {
				prefix = 0
			}
			if prefix == len(marker) {
				l.panicked = true
				if l.onPanic != nil {
					go l.onPanic(marker)
				}
				return
			}
			l.fatalPrefixes[i] = prefix
		}
	}
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.subscribers) > 0 {
		batch := append([]byte(nil), p...)
		for ch := range l.subscribers {
			select {
			case ch <- batch:
			default:
				delete(l.subscribers, ch)
				close(ch)
			}
		}
	}
	l.detectPanic(p)
	for rest := p; len(rest) > 0; {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			l.pending = append(l.pending, rest[:min(len(rest), 4096-len(l.pending))]...)
			break
		}
		part := rest[:min(end, 4096-len(l.pending))]
		index := l.count % uint64(len(l.ring))
		line := l.ring[index][:0]
		// Release previously large slots after short output has displaced them.
		if cap(line) > 1024 && 4*(len(l.pending)+len(part)) < cap(line) {
			line = nil
		}
		line = append(line, l.pending...)
		line = append(line, part...)
		l.ring[index] = bytes.TrimSuffix(line, []byte{'\r'})
		l.count++
		l.pending = l.pending[:0]
		rest = rest[end+1:]
	}
	return len(p), nil
}

func (l *lines) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.listLocked()
}

func (l *lines) listLocked() []string {
	count := l.count
	if l.pending != nil && len(l.pending) > 0 {
		count++
	}
	length := min(count, uint64(len(l.ring)))
	out := make([]string, 0, length)
	for i := count - length; i < l.count; i++ {
		out = append(out, string(l.ring[i%uint64(len(l.ring))]))
	}
	if count > l.count {
		out = append(out, string(l.pending))
	}
	return out
}

func (l *lines) subscribe(ctx context.Context, done <-chan struct{}) <-chan []byte {
	ch := make(chan []byte, 16)
	l.mu.Lock()
	if l.subscribers == nil {
		l.subscribers = make(map[chan []byte]struct{})
	}
	replay := l.listLocked()
	if len(replay) > 0 {
		output := strings.Join(replay, "\r\n")
		if len(l.pending) == 0 {
			output += "\r\n"
		}
		ch <- []byte(output)
	}
	l.subscribers[ch] = struct{}{}
	l.mu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		l.mu.Lock()
		if _, ok := l.subscribers[ch]; ok {
			delete(l.subscribers, ch)
			close(ch)
		}
		l.mu.Unlock()
	}()
	return ch
}

func outputCommand(ctx context.Context, program string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(program), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func waitSocket(ctx context.Context, path string, done <-chan struct{}) error {
	ready := func() bool { info, err := os.Stat(path); return err == nil && info.Mode()&os.ModeSocket != 0 }
	if ready() {
		return nil
	}
	// inotify wakes on socket creation without paying a fixed polling interval.
	// The second probe closes the initial stat/watch race.
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err == nil {
		watch := os.NewFile(uintptr(fd), "socket-ready")
		defer watch.Close()
		_, err = syscall.InotifyAddWatch(fd, filepath.Dir(path), syscall.IN_CREATE|syscall.IN_MOVED_TO)
		if err == nil {
			if ready() {
				return nil
			}
			events := make(chan error, 1)
			go func() {
				var buf [4096]byte
				for {
					if _, e := watch.Read(buf[:]); e != nil {
						events <- e
						return
					}
					if ready() {
						events <- nil
						return
					}
				}
			}()
			select {
			case err = <-events:
				if err == nil {
					return nil
				}
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				return fmt.Errorf("process exited before opening %s", filepath.Base(path))
			}
		}
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ready() {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", filepath.Base(path), ctx.Err())
		case <-done:
			return fmt.Errorf("process exited before opening %s", filepath.Base(path))
		case <-ticker.C:
		}
	}
}

var _ io.Writer = (*lines)(nil)
