//go:build sbox_hardware

package runtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

func requirePhysical(t *testing.T) (*Manager, string) {
	t.Helper()
	data := os.Getenv("SBOX_HARDWARE_DIR")
	if data == "" || os.Geteuid() != 0 {
		t.Skip("UNAVAILABLE: SBOX_HARDWARE_DIR on XFS with project quotas and host root required")
	}
	data, err := filepath.EvalSymlinks(data)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := os.MkdirTemp(data, ".sbox-physical-")
	if err != nil {
		t.Fatal(err)
	}
	keepWorkspace := false
	t.Cleanup(func() {
		if !keepWorkspace {
			if err := errors.Join(clearPhysicalQuotas(stage), os.RemoveAll(stage)); err != nil {
				t.Error(err)
			}
		}
	})
	state, err := os.MkdirTemp("/run", "sbox-probe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		entries, err := os.ReadDir(state)
		if err != nil {
			keepWorkspace = true
			t.Error(err)
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				keepWorkspace = true
				t.Errorf("physical fixture cleanup incomplete; retained runtime state %s and workspace %s", state, stage)
				return
			}
		}
		if err := os.RemoveAll(state); err != nil {
			t.Error(err)
		}
	})
	cfg := ConfigFromEnv()
	cfg.StateDir = state
	cfg.QuotaRegistry = filepath.Join(stage, "projects")
	m := New(cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m, stage
}

func physicalSpec(t *testing.T, stage, level, name string) NodeSpec {
	t.Helper()
	workspace := filepath.Join(stage, level, "workspace")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	return NodeSpec{TaskID: key(filepath.Join(stage, level)), Name: name, Level: level, Workspace: workspace, Network: "offline"}
}

func clearPhysicalQuotas(stage string) error {
	var result error
	for _, level := range []string{"L1", "L2", "L3"} {
		file, err := openDirectory(filepath.Join(stage, level, "workspace"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		attrs, err := xfsAttrs(file)
		if err == nil && attrs.Project != 0 {
			q := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: attrs.Project}
			err = quotaCall(file, quotaSet, uintptr(attrs.Project), unsafe.Pointer(&q))
		}
		result = errors.Join(result, err, file.Close())
	}
	return result
}

func stopPhysical(t *testing.T, n *Node) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := n.Stop(ctx); err != nil {
		t.Error(err)
	}
}

func measured(t *testing.T, name string, values []time.Duration, threshold time.Duration) {
	t.Helper()
	slices.Sort(values)
	p95 := values[(95*len(values)+99)/100-1]
	t.Logf("%s P95=%s, n=%d, limit=%s", name, p95, len(values), threshold)
	if p95 > threshold {
		t.Errorf("%s threshold exceeded", name)
	}
}

func startPhysical(t *testing.T, m *Manager, spec NodeSpec) (*Node, time.Duration) {
	t.Helper()
	start := time.Now()
	n, err := m.Start(t.Context(), spec)
	elapsed := time.Since(start)
	if errors.Is(err, ErrUnavailable) {
		t.Skipf("UNAVAILABLE: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopPhysical(t, n) })
	return n, elapsed
}

func execPhysical(t *testing.T, n *Node, id string, args ...string) Result {
	t.Helper()
	r, err := n.Exec(t.Context(), id, args, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func exercisePhysicalL1(t *testing.T, m *Manager, stage string) {
	spec := physicalSpec(t, stage, "L1", "cold")
	var samples []time.Duration
	for i := 0; i < 20; i++ {
		n, duration := startPhysical(t, m, spec)
		samples = append(samples, duration)
		stopPhysical(t, n)
	}
	measured(t, "L1 cold guest-ready", samples, 60*time.Millisecond)
	n, _ := startPhysical(t, m, spec)
	if used, limit, err := m.Quota(spec.Workspace); err != nil || used == nil || limit == nil || *limit != 4<<30 {
		t.Fatalf("no enforced 4 GiB quota: %v", err)
	}
	quotatest := execPhysical(t, n, "quota", "fallocate", "-l", "4352M", "quota-fixture")
	if quotatest.ExitCode == 0 || (!strings.Contains(quotatest.Head, "quota exceeded") && !strings.Contains(quotatest.Head, "No space left")) {
		t.Errorf("quota write did not fail with a quota errno: %+v", quotatest)
	}
	if cleanup := execPhysical(t, n, "quota-clean", "rm", "-f", "quota-fixture"); cleanup.ExitCode != 0 {
		t.Errorf("quota fixture cleanup: %+v", cleanup)
	}
	if err := os.WriteFile(filepath.Join(stage, "host-only-sentinel"), []byte("private host fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(stage, "host-only-sentinel"), filepath.Join(spec.Workspace, "host-symlink")); err != nil {
		t.Fatal(err)
	}
	if read := execPhysical(t, n, "symlink", "cat", "host-symlink"); read.ExitCode == 0 {
		t.Errorf("host-only object exposed through workspace symlink")
	}
	routes := execPhysical(t, n, "offline", "cat", "/proc/net/route")
	if routes.ExitCode != 0 {
		t.Errorf("cannot inspect guest routes: %+v", routes)
	}
	for _, line := range strings.Split(routes.Head, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && fields[1] == "00000000" {
			t.Errorf("offline node has a default route: %s", line)
		}
	}
	samples = nil
	for i := 0; i < 24; i++ {
		id := fmt.Sprintf("cancel-%d", i)
		job := make(chan error, 1)
		go func() {
			result, err := n.Exec(t.Context(), id, []string{"/bin/sh", "-c", "sleep 2 & p=$!; printf 'ready\\n'; wait \"$p\""}, 3*time.Second)
			if err == nil && (!result.Cancelled || result.ExitCode != 137) {
				err = fmt.Errorf("unexpected cancellation result: %+v", result)
			}
			job <- err
		}()
		deadline := time.Now().Add(time.Second)
		log := filepath.Join(spec.Workspace, ".sbox", "logs", id+".log")
		for {
			if info, err := os.Stat(log); err == nil && info.Size() > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("guest cancellation fixture did not start")
			}
			time.Sleep(time.Millisecond)
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		err := n.Cancel(ctx, id)
		cancel()
		samples = append(samples, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		if err := <-job; err != nil {
			t.Fatal(err)
		}
	}
	measured(t, "L1 guest interrupt", samples, 50*time.Millisecond)
}

func exercisePhysicalL2(t *testing.T, m *Manager, stage string) {
	spec := physicalSpec(t, stage, "L2", "cold")
	var samples []time.Duration
	for i := 0; i < 20; i++ {
		n, duration := startPhysical(t, m, spec)
		samples = append(samples, duration)
		stopPhysical(t, n)
	}
	measured(t, "L2 cold heartbeat", samples, 200*time.Millisecond)
	n, _ := startPhysical(t, m, spec)
	t.Run("IdlePSS", func(t *testing.T) {
		pss := n.PSS()
		if pss == nil {
			t.Skip("UNAVAILABLE: cannot read L2 cgroup PSS")
		}
		t.Logf("L2 idle VMM and filesystem PSS=%d bytes", *pss)
		if *pss > 45_000_000 {
			t.Error("L2 idle PSS threshold exceeded")
		}
	})
	if r := execPhysical(t, n, "initial", "/bin/sh", "-c", "printf snapshot > checkpoint.txt"); r.ExitCode != 0 {
		t.Fatal(r)
	}
	path := filepath.Join(stage, "snapshot")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := m.Snapshot(ctx, []*Node{n}, path); err != nil {
		t.Fatal(err)
	}
	t.Run("RollbackSessionFailure", func(t *testing.T) {
		r := execPhysical(t, n, "rollback-input", "/bin/sh", "-c", "printf original > checkpoint.txt")
		if r.ExitCode != 0 {
			t.Fatal(r)
		}
		injected := errors.New("verification rejected the session change")
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		called := false
		err := m.RestoreWithSession(ctx, []*Node{n}, path, func() error {
			called = true
			if _, err := n.request(ctx, request{Op: "sync"}); err != nil {
				return fmt.Errorf("workspace unavailable to guest at the session commit point: %w", err)
			}
			file, err := os.ReadFile(filepath.Join(spec.Workspace, "checkpoint.txt"))
			if err != nil || string(file) != "snapshot" {
				return fmt.Errorf("unexpected callback workspace data %q: %v", file, err)
			}
			return injected
		})
		if !called || !errors.Is(err, injected) || RestoreCommitted(err) {
			t.Fatalf("failed callback must leave restore uncommitted: %v", err)
		}
		if r := execPhysical(t, n, "rollback-output", "cat", "checkpoint.txt"); r.ExitCode != 0 || r.Head != "original" {
			t.Fatalf("failed callback did not restore original workspace: %+v", r)
		}
	})
	samples = nil
	for i := 0; i < 20; i++ {
		if r := execPhysical(t, n, fmt.Sprintf("change-%d", i), "/bin/sh", "-c", "printf changed > checkpoint.txt"); r.ExitCode != 0 {
			t.Fatal(r)
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		err := m.Restore(ctx, []*Node{n}, path)
		cancel()
		samples = append(samples, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		if r := execPhysical(t, n, fmt.Sprintf("after-%d", i), "cat", "checkpoint.txt"); r.ExitCode != 0 || r.Head != "snapshot" {
			t.Fatalf("restore filesystem mismatch: %+v", r)
		}
	}
	measured(t, "L2 reflink, VM-memory restore and virtiofs reattachment", samples, 80*time.Millisecond)
}

func memAvailable() (int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "MemAvailable:" {
			n, err := strconv.ParseInt(fields[1], 10, 64)
			return n * 1024, err
		}
	}
	return 0, errors.New("MemAvailable unavailable")
}

func exerciseSharedMemory(t *testing.T, m *Manager, stage string) {
	path := os.Getenv("SBOX_HARDWARE_DAX_FILE")
	if !strings.HasPrefix(path, "/opt/runtimes/") || m.cfg.RuntimesImage == "" {
		t.Skip("UNAVAILABLE: SBOX_HARDWARE_DAX_FILE must name a 1 GiB file in the shared pmem runtime image")
	}
	spec := physicalSpec(t, stage, "L2", "dax-a")
	var nodes []*Node
	for i := 0; i < 5; i++ {
		spec.Name = fmt.Sprintf("dax-%d", i)
		n, _ := startPhysical(t, m, spec)
		nodes = append(nodes, n)
	}
	baseline, err := memAvailable()
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	results := make(chan error, 5)
	for i, n := range nodes {
		workers.Add(1)
		go func() {
			defer workers.Done()
			r, err := n.Exec(t.Context(), fmt.Sprintf("reader-%d", i), []string{"dd", "if=" + path, "of=/dev/null", "bs=1M", "count=1024"}, 30*time.Second)
			if err == nil && (r.ExitCode != 0 || !strings.Contains(r.Head+r.Tail, "1073741824 bytes")) {
				err = fmt.Errorf("shared read did not complete: %+v", r)
			}
			results <- err
		}()
	}
	go func() { workers.Wait(); close(results) }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	var peak int64
	for {
		select {
		case err, open := <-results:
			if !open {
				t.Logf("5 L2 readers of 1 GiB, peak host MemAvailable decrease=%d bytes", peak)
				if peak > 250_000_000 {
					t.Error("shared memory threshold exceeded")
				}
				return
			}
			if err != nil {
				t.Error(err)
			}
		case <-ticker.C:
			free, err := memAvailable()
			if err != nil {
				t.Fatal(err)
			}
			peak = max(peak, baseline-free)
		}
	}
}

func TestPhysical(t *testing.T) {
	m, stage := requirePhysical(t)
	t.Run("L1", func(t *testing.T) { exercisePhysicalL1(t, m, stage) })
	t.Run("L2", func(t *testing.T) { exercisePhysicalL2(t, m, stage) })
	t.Run("DAX", func(t *testing.T) { exerciseSharedMemory(t, m, stage) })
}

func TestPhysicalNetworkBoundaries(t *testing.T) {
	m, stage := requirePhysical(t)
	if e := networkReady(); e != nil {
		t.Skipf("UNAVAILABLE: %v", e)
	}
	spec := physicalSpec(t, stage, "L1", "peer-a")
	spec.Network = "lab-mesh"
	spec.SourceReadOnly = true
	a, _ := startPhysical(t, m, spec)
	spec.Name = "peer-b"
	b, _ := startPhysical(t, m, spec)
	ping := func(n *Node, tag, addr string) bool {
		r := execPhysical(t, n, tag, "ping", "-c", "1", "-w", "1", addr)
		if r.ExitCode == 127 {
			t.Fatal("physical network fixture requires ping in rootfs")
		}
		return r.ExitCode == 0
	}
	// Some images restrict unprivileged echo sockets. TCP on an explicit peer
	// listener is an alternative for such deployments.
	if !ping(a, "mesh-connect", b.network.addr) {
		t.Fatal("same-task mesh peer unreachable")
	}
	if e := b.SetNetwork(t.Context(), "offline"); e != nil {
		t.Fatal(e)
	}
	if ping(a, "offline-peer", b.network.addr) {
		t.Fatal("offline peer accepted mesh traffic")
	}
	if r := execPhysical(t, a, "src-lock", "sh", "-c", "touch /workspace/src/rejected"); r.ExitCode == 0 {
		t.Fatal("source mount accepted write")
	}
	if r := execPhysical(t, a, "out-write", "touch", "/workspace/out/allowed"); r.ExitCode != 0 {
		t.Fatal("output write failed", r)
	}
	if e := a.SetNetwork(t.Context(), "pull-only"); e != nil {
		t.Fatal(e)
	}
	for i, method := range []string{"GET", "POST"} {
		uri := "http://10.82.0.1:" + a.network.port() + "/sbox-test.invalid/pkg"
		r := execPhysical(t, a, fmt.Sprintf("deny-%d", i), "curl", "--noproxy", "*", "--max-time", "2", "-s", "-o", "/dev/null", "-w", "%{http_code}", "-X", method, uri)
		if r.ExitCode != 0 || r.Head != "403" {
			t.Fatalf("pull policy %s: %+v", method, r)
		}
	}
}

func TestPhysicalCredentialCanary(t *testing.T) {
	m, stage := requirePhysical(t)
	data := make([]byte, 24)
	if _, e := rand.Read(data); e != nil {
		t.Fatal(e)
	}
	marker := "sbox-canary-" + hex.EncodeToString(data)
	t.Setenv("SBOX_MODEL_KEY", marker)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(marker)))
	code, e := os.ReadFile("testdata/audit_credentials.py")
	if e != nil {
		t.Fatal(e)
	}
	for _, level := range []string{"L1", "L2", "L3"} {
		t.Run(level, func(t *testing.T) {
			spec := physicalSpec(t, stage, level, "canary")
			n, _ := startPhysical(t, m, spec)
			file := filepath.Join(spec.Workspace, "audit.py")
			if e := os.WriteFile(file, code, 0444); e != nil {
				t.Fatal(e)
			}
			argv := []string{"/usr/bin/python3", "/workspace/audit.py", digest}
			r, e := n.Exec(t.Context(), "audit", argv, 4*time.Minute)
			if e != nil || r.ExitCode != 0 || !strings.Contains(r.Head, "\"credential_matches\": 0") {
				t.Fatalf("guest audit failed: exit %d, %v", r.ExitCode, e)
			}
			t.Logf("%s compute %s", level, r.Head)
			if level == "L1" {
				if e := os.WriteFile(filepath.Join(filepath.Dir(spec.Workspace), "instructions.md"), []byte("# SBOX verification\n"), 0444); e != nil {
					t.Fatal(e)
				}
				cmd, e := m.AgentCommand(t.Context(), AgentSpec{TaskID: spec.TaskID, Workspace: spec.Workspace, Argv: argv, Env: []string{"ANTHROPIC_API_KEY=task-scoped-fixture"}})
				if e != nil {
					t.Fatal(e)
				}
				t.Cleanup(func() {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					if e := m.CleanupAgent(cleanupCtx, spec.TaskID); e != nil {
						t.Error(e)
					}
				})
				out, e := cmd.Output()
				if e != nil || !strings.Contains(string(out), "\"credential_matches\": 0") {
					t.Fatal("Agent Box audit failed", e)
				}
				t.Logf("Agent Box %s", out)
			}
		})
	}
}
