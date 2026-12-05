package runtime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"sbox/internal/egress"
)

// Registry access is brief. Kernel operations in unrelated network namespaces
// may proceed independently, while each task serializes its policy changes.
type networkSlot struct {
	mu      sync.Mutex
	users   int
	network *taskNetwork
}

func (m *Manager) lockNetwork(id string) *networkSlot {
	m.netMu.Lock()
	if m.networks == nil {
		m.networks = make(map[string]*networkSlot)
	}
	slot := m.networks[id]
	if slot == nil {
		slot = &networkSlot{}
		m.networks[id] = slot
	}
	slot.users++
	m.netMu.Unlock()
	slot.mu.Lock()
	return slot
}

func (m *Manager) unlockNetwork(id string, slot *networkSlot) {
	m.netMu.Lock()
	slot.users--
	if slot.users == 0 && slot.network == nil {
		delete(m.networks, id)
	}
	m.netMu.Unlock()
	slot.mu.Unlock()
}

// A task has its own network namespace, bridge, ARP domain and no uplink.
// A trusted Unix socket is the only interface between its proxy and the host.
type taskNetwork struct {
	limits    egress.TaskLimits
	ns, group string
	links     map[string]*link
	bridged   bool
}
type link struct {
	manager                *Manager
	task                   *taskNetwork
	dev, peerNS, addr, mac string
	spareTap               string // Unbridged peer kept for the next restore under the node transition lock.
	slot                   int
	policy                 atomic.Value
	gateway                *gateway
	hasDev, hasPeer        bool
	retiring               bool
	attached               bool
}

func MeshAddress(slot int) string { return fmt.Sprintf("10.82.0.%d", slot) }

func (l *link) port() string { return strconv.Itoa(8100 + l.slot) }
func networkReady() error {
	if os.Getenv("SBOX_NETWORK_ENABLED") != "1" {
		return unavailable("set SBOX_NETWORK_ENABLED=1 on a prepared network host")
	}
	if os.Geteuid() != 0 {
		return unavailable("network namespaces require host root")
	}
	return checkTools("ip", "bridge", "nft", "socat", "tc", "ss")
}
func policyValid(p string) bool {
	return p == "offline" || p == "lab-mesh" || p == "pull-only" || p == "audited"
}

// Run network administration in the task's compute-side infrastructure cgroup.
// Kernel allocation charges follow the helper at creation, including netns,
// veth, bridge and qdisc objects. The group survives individual node failures.
func (t *taskNetwork) command(ctx context.Context, input string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ip", args...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "HOME=/"}
	if t.group != "" {
		fd, err := os.Open(t.group)
		if err != nil {
			return nil, err
		}
		defer fd.Close()
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(fd.Fd())}
	}
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ip %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}
func (t *taskNetwork) ip(ctx context.Context, args ...string) error {
	_, e := t.command(ctx, "", args...)
	return e
}
func (t *taskNetwork) in(ctx context.Context, args ...string) error {
	return t.ip(ctx, append([]string{"-n", t.ns}, args...)...)
}
func (t *taskNetwork) batch(ctx context.Context, ns, commands string) error {
	_, e := t.command(ctx, commands, "-n", ns, "-batch", "-")
	return e
}
func (t *taskNetwork) nft(ctx context.Context, rules string) error {
	_, e := t.command(ctx, rules, "netns", "exec", t.ns, "nft", "-f", "-")
	return e
}

// The chains and per-port meters live for the lifetime of the bridge. A policy
// change replaces the membership sets atomically without resetting the traffic
// limits on other ports. Each packet validates its complete ingress identity
// with a single concatenated-set lookup, independent of task size.
const bridgePolicy = `table bridge sbox {
 counter mesh_forward { }
 map members_v4 { type iface_index . ether_addr . ipv4_addr : verdict; }
 map members_arp { type iface_index . ether_addr . ipv4_addr . ether_addr : verdict; }
 set mesh_ports { type iface_index; }
 set proxy_ports { type iface_index; }
 set proxy_tcp { type iface_index . inet_service; }
 chain audit_rate {
  meter audited_packets size 512 { iifname limit rate over 2000/second burst 64 packets } drop
  meter audited_bytes size 512 { iifname limit rate over 2 mbytes/second } drop
 }
 chain allow_ipv4 { notrack accept; }
 chain audit_ipv4 { jump audit_rate; notrack accept; }
 chain audit_arp { jump audit_rate; accept; }
 chain raw { type filter hook prerouting priority -310; policy drop;
  ether type ip meta iif . ether saddr . ip saddr vmap @members_v4
  ether type arp meta iif . ether saddr . arp saddr ip . arp saddr ether vmap @members_arp
 }
 chain forward { type filter hook forward priority -210; policy drop;
  meta iif @mesh_ports meta oif @mesh_ports counter name mesh_forward accept
 }
 chain input { type filter hook input priority -210; policy drop;
  meta iif @proxy_ports ether type arp arp daddr ip 10.82.0.1 accept
  ip daddr 10.82.0.1 meta l4proto tcp meta iif . tcp dport @proxy_tcp accept
 }
}
table inet sboxraw {
 chain raw { type filter hook prerouting priority raw; iifname "br-lab" notrack; }
 chain out { type filter hook output priority raw; oifname "br-lab" notrack; }
}
`

func (t *taskNetwork) rules() string {
	links := make([]*link, 0, len(t.links))
	for _, port := range t.links {
		links = append(links, port)
	}
	sort.Slice(links, func(i, j int) bool { return links[i].dev < links[j].dev })
	return membershipRules(links, true)
}

func membershipRules(links []*link, replace bool) string {
	var ipv4, arp, mesh, proxies, tcp []string
	for _, l := range links {
		policy := l.policy.Load().(string)
		if policy == "offline" {
			continue
		}
		// nft resolves this managed name to its kernel ifindex inside
		// the task namespace while applying this transaction.
		name := strconv.Quote(l.dev)
		identity := name + " . " + l.mac + " . " + l.addr
		ipVerdict, arpVerdict := "goto allow_ipv4", "accept"
		if policy == "audited" {
			ipVerdict, arpVerdict = "goto audit_ipv4", "goto audit_arp"
		}
		ipv4 = append(ipv4, identity+" : "+ipVerdict)
		arp = append(arp, identity+" . "+l.mac+" : "+arpVerdict)
		if policy == "lab-mesh" {
			mesh = append(mesh, name)
		} else {
			proxies = append(proxies, name)
			tcp = append(tcp, name+" . "+l.port())
		}
	}
	var b strings.Builder
	for _, set := range []struct {
		kind, name string
		elements   []string
	}{{"map", "members_v4", ipv4}, {"map", "members_arp", arp}, {"set", "mesh_ports", mesh}, {"set", "proxy_ports", proxies}, {"set", "proxy_tcp", tcp}} {
		if replace {
			fmt.Fprintf(&b, "flush %s bridge sbox %s\n", set.kind, set.name)
		}
		if len(set.elements) != 0 {
			fmt.Fprintf(&b, "add element bridge sbox %s { %s }\n", set.name, strings.Join(set.elements, ", "))
		}
	}
	return b.String()
}

func (t *taskNetwork) allocateSlot(preferred int) (int, error) {
	var occupied [255]bool
	for _, l := range t.links {
		occupied[l.slot] = true
	}
	if preferred != 0 {
		if preferred < 2 || preferred >= len(occupied) || occupied[preferred] {
			return 0, errors.New("task network slot unavailable")
		}
		return preferred, nil
	}
	for slot := 2; slot < len(occupied); slot++ {
		if !occupied[slot] {
			return slot, nil
		}
	}
	return 0, errors.New("task subnet full")
}

func (m *Manager) attachNetwork(ctx context.Context, n *Node) error {
	if os.Getenv("SBOX_NETWORK_ENABLED") != "1" {
		if n.spec.Network == "offline" || n.spec.Network == "" {
			return nil
		}
		return networkReady()
	}
	if e := networkReady(); e != nil {
		return e
	}
	slotState := m.lockNetwork(n.spec.TaskID)
	defer m.unlockNetwork(n.spec.TaskID, slotState)
	taskNS := key(n.spec.TaskID, "network")
	peerNS := ""
	if n.spec.Level == "L1" {
		peerNS = key(n.spec.TaskID, n.spec.Name, "netns")
	}
	for _, ns := range []string{taskNS, peerNS} {
		if ns == "" || (ns == taskNS && slotState.network != nil) {
			continue
		}
		if _, e := os.Stat(filepath.Join("/run/netns", ns)); e == nil {
			return unavailable("network namespace already exists: %s", ns)
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	encoded, e := json.Marshal([]string{peerNS, taskNS})
	if e != nil {
		return e
	}
	if e = os.WriteFile(filepath.Join(n.dir, "namespaces.json"), encoded, 0600); e != nil {
		return e
	}
	t := slotState.network
	fresh := t == nil
	if fresh {
		t = &taskNetwork{ns: taskNS, links: map[string]*link{}}
		if _, err := t.allocateSlot(n.spec.NetworkSlot); err != nil {
			return err
		}
		group, err := createGroup(m.cfg.TargetsCgroup, taskNS, false)
		if err != nil {
			return err
		}
		t.group = group
		slotState.network = t
	}
	slot, err := t.allocateSlot(n.spec.NetworkSlot)
	if err != nil {
		return err
	}
	l := &link{manager: m, task: t, dev: fmt.Sprintf("port%d", slot), slot: slot, addr: MeshAddress(slot), mac: fmt.Sprintf("02:82:00:00:00:%02x", slot)}
	p := n.spec.Network
	if p == "" {
		p = "offline"
	}
	l.policy.Store(p)
	t.links[l.dev] = l
	n.network = l
	// Reserve ownership before starting each operation. A command can create
	// the object and lose its acknowledgement if its context expires.
	if fresh {
		if e := t.ip(ctx, "netns", "add", t.ns); e != nil {
			return e
		}
	}
	if n.spec.Level == "L1" {
		l.peerNS = peerNS
		l.hasPeer = true
		if e := t.ip(ctx, "netns", "add", l.peerNS); e != nil {
			return e
		}
		l.hasDev = true
		if e := t.in(ctx, "link", "add", l.dev, "type", "veth", "peer", "name", "eth0", "netns", l.peerNS); e != nil {
			return e
		}
		if e := t.batch(ctx, l.peerNS, fmt.Sprintf("link set eth0 address %s up\naddr add %s/24 dev eth0\nlink set lo up\n", l.mac, l.addr)); e != nil {
			return e
		}
	} else {
		l.hasDev = true
		if p == "offline" {
			return t.batch(ctx, t.ns, "tuntap add dev "+l.dev+" mode tap\nlink set "+l.dev+" up\n")
		}
		if e := t.in(ctx, "tuntap", "add", "dev", l.dev, "mode", "tap"); e != nil {
			return e
		}
	}
	if p == "offline" {
		// Leave the offline L1 peer disconnected from every bridge.
		return nil
	}
	if e := l.preparePort(ctx); e != nil {
		return e
	}
	if e := t.nft(ctx, membershipRules([]*link{l}, false)); e != nil {
		return e
	}
	if e := t.in(ctx, "link", "set", l.dev, "up"); e != nil {
		return e
	}
	return l.ensureGateway(ctx, n, p)
}

func (l *link) preparePort(ctx context.Context) error {
	if l.attached {
		return nil
	}
	t := l.task
	if !t.bridged {
		err := t.batch(ctx, t.ns, "link add br-lab type bridge\naddr add 10.82.0.1/24 dev br-lab\nlink set br-lab up\nlink set lo up\n")
		if err == nil {
			err = t.nft(ctx, bridgePolicy)
		}
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return errors.Join(err, t.removeLink(cleanup, "br-lab"))
		}
		t.bridged = true
	}
	// The ingress firewall admits just one MAC per port. Install its
	// unicast destination once instead of relearning it on every frame.
	if err := t.batch(ctx, t.ns, "link set "+l.dev+" master br-lab\nlink set "+l.dev+" type bridge_slave learning off\n"); err != nil {
		return err
	}
	if err := t.ip(ctx, "netns", "exec", t.ns, "bridge", "fdb", "replace", l.mac, "dev", l.dev, "master", "static"); err != nil {
		return err
	}
	if err := t.ip(ctx, "netns", "exec", t.ns, "tc", "qdisc", "replace", "dev", l.dev, "root", "tbf", "rate", "16mbit", "burst", "32kb", "latency", "40ms"); err != nil {
		return err
	}
	if err := t.ip(ctx, "netns", "exec", t.ns, "tc", "qdisc", "replace", "dev", l.dev, "clsact"); err != nil {
		return err
	}
	if err := t.ip(ctx, "netns", "exec", t.ns, "tc", "filter", "replace", "dev", l.dev, "ingress", "pref", "1", "protocol", "all", "matchall", "action", "police", "rate", "16mbit", "burst", "32kb", "conform-exceed", "drop/ok"); err != nil {
		return err
	}
	l.attached = true
	return nil
}

var defaultPullHosts = []string{
	"github.com",
	"api.github.com",
	"raw.githubusercontent.com",
	"codeload.github.com",
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
	"pypi.org",
	"files.pythonhosted.org",
	"registry.npmjs.org",
	"deb.debian.org",
	"security.debian.org",
	"archive.ubuntu.com",
	"security.ubuntu.com",
	"proxy.golang.org",
	"sum.golang.org",
	"crates.io",
	"static.crates.io",
	"index.crates.io",
	"cdn.kernel.org",
	"ftp.gnu.org",
	"dl-cdn.alpinelinux.org",
}

func pullAllowlist() []string {
	raw := strings.TrimSpace(os.Getenv("SBOX_PULL_HOSTS"))
	if raw == "" {
		return defaultPullHosts
	}
	if strings.HasPrefix(raw, "+") {
		extra := strings.Split(strings.TrimPrefix(raw, "+"), ",")
		return append(append([]string(nil), defaultPullHosts...), extra...)
	}
	return strings.Split(raw, ",")
}

func (l *link) ensureGateway(ctx context.Context, n *Node, policy string) error {
	if l.gateway != nil || (policy != "pull-only" && policy != "audited") {
		return nil
	}
	cacheRoot := filepath.Join(filepath.Dir(n.spec.Workspace), "pull-cache")
	cache := filepath.Join(cacheRoot, n.spec.Name)
	if e := os.MkdirAll(cache, 0700); e != nil {
		return e
	}
	sock := filepath.Join(n.dir, "egress.sock")
	dir, e := openDirectory(cacheRoot)
	if e != nil {
		return e
	}
	e = errors.Join(l.manager.configureQuota(ctx, n.spec.TaskID+"/pull-cache", cacheRoot, dir, 256<<20, 8192), dir.Close())
	if e != nil {
		return e
	}
	handler := egress.New(n.spec.TaskID, n.spec.Name, cache, pullAllowlist(), func() string { return l.policy.Load().(string) })
	handler.Limits = &l.task.limits
	g, e := newGateway(sock, handler)
	if e != nil {
		return e
	}
	relay := trustedCommand("ip", "netns", "exec", l.task.ns, "socat", "TCP4-LISTEN:"+l.port()+",bind=10.82.0.1,reuseaddr,fork,max-children=16", "UNIX-CONNECT:"+sock)
	relay.Stderr = &n.diagnostics
	process, e := n.start(relay)
	if e != nil {
		return errors.Join(e, g.close())
	}
	// A policy switch can be followed immediately by a request to this port.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		listeners, err := l.task.command(ctx, "", "netns", "exec", l.task.ns, "ss", "-H", "-ltn", "sport", "=", ":"+l.port())
		if err == nil && len(strings.TrimSpace(string(listeners))) > 0 {
			break
		}
		if err != nil || ctx.Err() != nil {
			_ = relay.Process.Kill()
			return errors.Join(err, ctx.Err(), g.close())
		}
		select {
		case <-process.done:
			return errors.Join(errors.New("egress relay exited before listening"), g.close())
		case <-ticker.C:
		}
	}
	l.gateway = g
	return nil
}
func (l *link) close(ctx context.Context, taskID string) error {
	m := l.manager
	slot := m.lockNetwork(taskID)
	defer m.unlockNetwork(taskID, slot)
	if slot.network != l.task || l.task.links[l.dev] != l {
		return nil
	}
	l.retiring = true
	l.policy.Store("offline")
	if l.gateway != nil {
		if err := l.gateway.close(); err != nil {
			return err
		}
		l.gateway = nil
	}
	// Revoke the interface index while the port is still owned. A later
	// kernel interface cannot inherit permissions even if an index is reused.
	if l.task.bridged && len(l.task.links) > 1 {
		if err := l.task.nft(ctx, l.task.rules()); err != nil {
			return err
		}
	}
	if l.hasPeer {
		if err := l.task.removeNamespace(ctx, l.peerNS); err != nil {
			return err
		}
		l.hasPeer = false
	}
	if len(l.task.links) == 1 {
		if err := l.task.removeNamespace(ctx, l.task.ns); err != nil {
			return err
		}
		if err := killGroup(ctx, l.task.group); err != nil {
			return err
		}
		slot.network = nil
	} else {
		if l.spareTap != "" {
			if err := l.task.removeLink(ctx, l.spareTap); err != nil {
				return err
			}
			l.spareTap = ""
		}
		if l.hasDev {
			if err := l.task.removeLink(ctx, l.dev); err != nil {
				return err
			}
			l.hasDev = false
		}

	}
	delete(l.task.links, l.dev)
	return nil
}

func (t *taskNetwork) removeNamespace(ctx context.Context, name string) error {
	path := filepath.Join("/run/netns", name)
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	err := t.ip(ctx, "netns", "del", name)
	if err != nil {
		if _, check := os.Lstat(path); errors.Is(check, os.ErrNotExist) {
			return nil
		}
	}
	return err
}

func (t *taskNetwork) removeLink(ctx context.Context, device string) error {
	err := t.in(ctx, "link", "del", device)
	if err == nil {
		return nil
	}
	// Deleting the peer namespace may already have removed a veth. Query the
	// current namespace before treating a failed deletion as incomplete.
	data, probeErr := t.command(ctx, "", "-n", t.ns, "-j", "link", "show")
	if probeErr != nil {
		return errors.Join(err, probeErr)
	}
	var links []struct {
		Name string `json:"ifname"`
	}
	if probeErr := json.Unmarshal(data, &links); probeErr != nil {
		return errors.Join(err, probeErr)
	}
	for _, link := range links {
		if link.Name == device {
			return err
		}
	}
	return nil
}

func (n *Node) SetNetwork(ctx context.Context, p string) error {
	if !n.transition.TryRLock() {
		return errors.New("node is changing its snapshot state")
	}
	defer n.transition.RUnlock()
	if !policyValid(p) {
		return errors.New("invalid network policy")
	}
	l := n.network
	if l == nil {
		if p == "offline" {
			return nil
		}
		return unavailable("node started without a managed network interface")
	}
	slot := l.manager.lockNetwork(n.spec.TaskID)
	defer l.manager.unlockNetwork(n.spec.TaskID, slot)
	if slot.network != l.task || l.task.links[l.dev] != l || l.retiring {
		return unavailable("node network link is being removed")
	}
	old := l.policy.Load().(string)
	if old == p {
		return nil
	}
	// Revoke existing CONNECT streams and enter the closed policy before
	// preparing the next one. An nft error leaves the interface administratively down.
	if e := l.task.in(ctx, "link", "set", l.dev, "down"); e != nil {
		return e
	}
	l.policy.Store("offline")
	if l.gateway != nil {
		l.gateway.reset()
	}
	if e := l.preparePort(ctx); e != nil {
		return e
	}
	if e := l.ensureGateway(ctx, n, p); e != nil {
		return e
	}
	l.policy.Store(p)
	if e := l.task.nft(ctx, l.task.rules()); e != nil {
		l.policy.Store("offline")
		return e
	}
	if e := l.task.in(ctx, "link", "set", l.dev, "up"); e != nil {
		l.policy.Store("offline")
		return e
	}
	return nil
}

// Track accepted Unix connections, including hijacked CONNECT connections,
// so switching policy terminates every active transfer.
type gateway struct {
	*net.UnixListener
	mu     sync.Mutex
	active map[*tracked]bool
	srv    *http.Server
}
type tracked struct {
	net.Conn
	g *gateway
}

func (t *tracked) Close() error {
	e := t.Conn.Close()
	t.g.mu.Lock()
	delete(t.g.active, t)
	t.g.mu.Unlock()
	return e
}
func (g *gateway) Accept() (net.Conn, error) {
	c, e := g.UnixListener.Accept()
	if e != nil {
		return nil, e
	}
	t := &tracked{c, g}
	g.mu.Lock()
	g.active[t] = true
	g.mu.Unlock()
	return t, nil
}
func (g *gateway) reset() {
	g.mu.Lock()
	for c := range g.active {
		c.Conn.Close()
	}
	g.mu.Unlock()
}
func (g *gateway) close() error { e := g.srv.Close(); g.reset(); return e }
func newGateway(path string, h http.Handler) (*gateway, error) {
	ln, e := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if e != nil {
		return nil, e
	}
	g := &gateway{UnixListener: ln, active: map[*tracked]bool{}, srv: &http.Server{Handler: h, ReadHeaderTimeout: 4 * time.Second, IdleTimeout: 12 * time.Second, MaxHeaderBytes: 8192}}
	go func() { _ = g.srv.Serve(g) }()
	return g, nil
}

func (m *Manager) recoverNamespaces(ctx context.Context, dir string) error {
	raw, e := os.ReadFile(filepath.Join(dir, "namespaces.json"))
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	var names []string
	if e = json.Unmarshal(raw, &names); e != nil {
		return e
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		hexID, ok := strings.CutPrefix(name, "sbox-")
		if !ok || len(hexID) != 20 {
			return errors.New("invalid saved network namespace")
		}
		if _, e = hex.DecodeString(hexID); e != nil {
			return e
		}
	}
	if len(names) != 2 || names[1] == "" {
		return errors.New("invalid saved task network")
	}
	t := &taskNetwork{ns: names[1], group: filepath.Join(m.cfg.TargetsCgroup, names[1])}
	// An older bundle, or a previous recovery pass, may have no helper cgroup.
	if _, err := os.Stat(t.group); errors.Is(err, os.ErrNotExist) {
		t.group = ""
	} else if err != nil {
		return err
	}
	for _, name := range names {
		if name != "" {
			if err := t.removeNamespace(ctx, name); err != nil {
				return err
			}
		}
	}
	if t.group != "" {
		return killGroup(ctx, t.group)
	}
	return nil
}
