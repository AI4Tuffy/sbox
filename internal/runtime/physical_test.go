//go:build sbox_hardware

package runtime

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
			if err := clearPhysicalQuotas(stage); err != nil {
				t.Error(err)
				return
			}
			if err := os.RemoveAll(stage); err != nil {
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
	registry := filepath.Join(stage, "projects")
	records, err := os.ReadDir(registry)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	mount, err := openDirectory(stage)
	if err != nil {
		return err
	}
	defer mount.Close()
	for _, record := range records {
		if record.Name() == "lock" || strings.HasPrefix(record.Name(), ".project-") {
			continue
		}
		id, err := strconv.ParseUint(record.Name(), 10, 32)
		if err != nil || id == 0 {
			return errors.New("unrecognized qualification project id")
		}
		body, err := os.ReadFile(filepath.Join(registry, record.Name()))
		if err != nil {
			return err
		}
		var owned struct{ Path string }
		if err := json.Unmarshal(body, &owned); err != nil {
			return err
		}
		relative, err := filepath.Rel(stage, owned.Path)
		if err != nil || !filepath.IsLocal(relative) || relative == "." {
			return errors.New("qualification quota points outside fixture")
		}
		q := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: uint32(id)}
		if err := quotaCall(mount, quotaSet, uintptr(id), unsafe.Pointer(&q)); err != nil {
			return err
		}
	}
	return nil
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

func physicalColdStarts(t *testing.T, m *Manager, spec NodeSpec) []time.Duration {
	t.Helper()
	var samples []time.Duration
	for i := 0; i < 20; i++ {
		n, duration := startPhysical(t, m, spec)
		samples = append(samples, duration)
		stopPhysical(t, n)
	}
	return samples
}

func physicalBootPhases(t *testing.T, m *Manager, spec NodeSpec, expectedKASLR string, traceInitcalls bool) {
	t.Helper()
	spec.traceBoot = true
	spec.traceInitcalls = traceInitcalls
	node, _ := startPhysical(t, m, spec)
	for _, line := range node.Diagnostics() {
		if strings.HasPrefix(line, "SBOX profile host ") {
			t.Log(line)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	result, err := node.request(ctx, request{Op: "boot-profile"})
	if err != nil {
		// The ordinary daemon must survive even a failed diagnostic child.
		ping, pingCancel := context.WithTimeout(t.Context(), time.Second)
		defer pingCancel()
		if _, heartbeat := node.request(ping, request{Op: "ping"}); heartbeat != nil {
			err = errors.Join(err, fmt.Errorf("subsequent guest heartbeat: %w", heartbeat))
		}
		t.Fatalf("guest boot profile request: %v", err)
	}
	var guest, initcall, complete bool
	var kaslr string
	for _, line := range strings.Split(result.Head, "\n") {
		if strings.HasPrefix(line, "SBOX profile ") {
			t.Log(line)
		}
		if strings.HasPrefix(line, "SBOX profile guest PID1=") {
			var pid1, ready uint64
			_, err := fmt.Sscanf(line, "SBOX profile guest PID1=%d us, mounts/network/listener ready=%d us", &pid1, &ready)
			guest = err == nil && pid1 != 0 && ready >= pid1
		}
		initcall = initcall || strings.HasPrefix(line, "SBOX profile initcall ")
		complete = complete || line == "SBOX profile complete"
		if value, ok := strings.CutPrefix(line, "SBOX profile kernel KASLR enabled="); ok {
			kaslr = value
		}
	}
	if !guest || (traceInitcalls && !initcall) || !complete || (kaslr != "true" && kaslr != "false") {
		t.Fatalf("incomplete guest boot profile (PID 1=%t, initcalls=%t, complete=%t, KASLR=%q)", guest, initcall, complete, kaslr)
	}
	if expectedKASLR != "" && kaslr != expectedKASLR {
		t.Fatalf("guest reported KASLR=%s, expected %s", kaslr, expectedKASLR)
	}
}

func physicalKernelProtection(t *testing.T, node *Node, expectedKASLR string) {
	t.Helper()
	// Read only the x86 boot header loadflags byte. The decompressor sets bit 1
	// when it randomizes the kernel, and the guest never emits a kernel address.
	result := execPhysical(t, node, "kernel-protection-"+strconv.FormatInt(time.Now().UnixNano(), 36), "/bin/sh", "-ec", `
od -An -tu1 -j 529 -N 1 /sys/kernel/boot_params/data
cat /sys/devices/system/cpu/vulnerabilities/spec_rstack_overflow
`)
	flags, srso, ok := strings.Cut(result.Head, "\n")
	value, err := strconv.ParseUint(strings.TrimSpace(flags), 10, 8)
	if result.ExitCode != 0 || !ok || err != nil || strings.TrimSpace(srso) == "" {
		t.Fatalf("guest kernel protection status unavailable: %+v", result)
	}
	kaslr := strconv.FormatBool(value&2 != 0)
	t.Logf("ordinary KVM Guest KASLR enabled=%s, SRSO %s", kaslr, strings.TrimSpace(srso))
	if kaslr != expectedKASLR {
		t.Fatalf("guest reported KASLR=%s, expected %s", kaslr, expectedKASLR)
	}
}

func physicalSteadyL2PSS(t *testing.T, m *Manager, spec NodeSpec) {
	t.Helper()
	node, _ := startPhysical(t, m, spec)
	defer stopPhysical(t, node)
	initial := node.PSS()
	// Linux 6.8 delays the first virtio free-page report by two seconds.
	// Sample a separate idle VM after that interval. The cold VM readings
	// remain independent and keep their original gate.
	age := time.Now()
	timer := time.NewTimer(2500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	steady := node.PSS()
	if initial == nil || steady == nil {
		t.Skip("UNAVAILABLE: missing immediate or steady L2 VMM and filesystem PSS")
	}
	t.Logf("L2 idle VMM and filesystem PSS (bytes): immediate=%d, steady at %s=%d", *initial, time.Since(age), *steady)
	if *initial > 45_000_000 || *steady > 45_000_000 {
		t.Error("L2 idle PSS threshold exceeded")
	}
}

func comparePhysicalL2Compression(t *testing.T, gzip *Manager, gzipSpec NodeSpec, lz4Path string) {
	t.Helper()
	t.Setenv("SBOX_KERNEL", lz4Path)
	lz4, stage := requirePhysical(t)
	type variant struct {
		name   string
		m      *Manager
		spec   NodeSpec
		starts []time.Duration
		pss    []int64
	}
	variants := [2]variant{
		{name: "gzip", m: gzip, spec: gzipSpec},
		{name: "LZ4", m: lz4, spec: physicalSpec(t, stage, "L2", "compressed-alternate")},
	}
	for sample := 0; sample < 20; sample++ {
		// Alternate which compression runs first in each pair on this host.
		for offset := range variants {
			v := &variants[(sample+offset)%len(variants)]
			node, duration := startPhysical(t, v.m, v.spec)
			v.starts = append(v.starts, duration)
			if pss := node.PSS(); pss != nil {
				v.pss = append(v.pss, *pss)
			}
			if sample == 0 {
				t.Run(v.name+"KernelProtection", func(t *testing.T) { physicalKernelProtection(t, node, "true") })
			}
			stopPhysical(t, node)
		}
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			info, err := os.Stat(v.m.cfg.Kernel)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("L2 %s image=%d bytes; paired heartbeat samples=%v", v.name, info.Size(), v.starts)
			t.Logf("L2 %s idle VMM and filesystem PSS samples (bytes)=%v", v.name, v.pss)
			measured(t, "L2 "+v.name+" paired cold heartbeat", v.starts, 200*time.Millisecond)
			if len(v.pss) != len(v.starts) {
				t.Error("UNAVAILABLE: missing paired idle VMM and filesystem PSS")
			} else if peak := slices.Max(v.pss); peak > 45_000_000 {
				t.Errorf("L2 %s peak idle VMM and filesystem PSS=%d bytes exceeds limit=45000000", v.name, peak)
			}
			t.Run("SteadyIdlePSS", func(t *testing.T) { physicalSteadyL2PSS(t, v.m, v.spec) })
			physicalBootPhases(t, v.m, v.spec, "true", true)
		})
	}
}

func exercisePhysicalL2(t *testing.T, m *Manager, stage string) {
	spec := physicalSpec(t, stage, "L2", "cold")
	measured(t, "L2 cold heartbeat", physicalColdStarts(t, m, spec), 200*time.Millisecond)
	expectedKASLR := setting("SBOX_HARDWARE_EXPECT_KASLR", "true")
	t.Run("KernelInitcallsOnly", func(t *testing.T) {
		kernelOnly := spec
		kernelOnly.traceInitcalls = true
		node, _ := startPhysical(t, m, kernelOnly)
		physicalKernelProtection(t, node, expectedKASLR)
	})
	t.Run("GuestPhasesOnly", func(t *testing.T) {
		physicalBootPhases(t, m, spec, expectedKASLR, false)
	})
	t.Run("BootPhases", func(t *testing.T) {
		physicalBootPhases(t, m, spec, expectedKASLR, true)
	})
	if legacy := os.Getenv("SBOX_HARDWARE_L2_PVH_ELF"); legacy != "" {
		t.Run("PVHComparison", func(t *testing.T) {
			t.Setenv("SBOX_KERNEL", legacy)
			comparison, directory := requirePhysical(t)
			pvh := physicalSpec(t, directory, "L2", "pvh-comparison")
			samples := physicalColdStarts(t, comparison, pvh)
			slices.Sort(samples)
			t.Logf("L2 legacy PVH ELF cold heartbeat P95=%s, n=%d", samples[(95*len(samples)+99)/100-1], len(samples))
			node, _ := startPhysical(t, comparison, pvh)
			t.Run("KernelProtection", func(t *testing.T) { physicalKernelProtection(t, node, "false") })
			stopPhysical(t, node)
			physicalBootPhases(t, comparison, pvh, "false", true)
		})
	}
	if alternate := os.Getenv("SBOX_HARDWARE_L2_LZ4"); alternate != "" {
		t.Run("CompressionComparison", func(t *testing.T) {
			comparePhysicalL2Compression(t, m, spec, alternate)
		})
	}
	t.Run("SteadyIdlePSS", func(t *testing.T) { physicalSteadyL2PSS(t, m, spec) })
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
	t.Run("KernelProtection", func(t *testing.T) {
		physicalKernelProtection(t, n, expectedKASLR)
	})
	if r := execPhysical(t, n, "initial", "/bin/sh", "-c", "printf snapshot > checkpoint.txt && printf :ram-snapshot > /tmp/ram-marker"); r.ExitCode != 0 {
		t.Fatal(r)
	}
	path := filepath.Join(stage, "snapshot")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := m.Snapshot(ctx, []*Node{n}, path); err != nil {
		t.Fatal(err)
	}
	t.Run("RollbackSessionFailure", func(t *testing.T) {
		r := execPhysical(t, n, "rollback-input", "/bin/sh", "-c", "printf original > checkpoint.txt && printf :ram-original > /tmp/ram-marker")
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
		if r := execPhysical(t, n, "rollback-output", "cat", "checkpoint.txt", "/tmp/ram-marker"); r.ExitCode != 0 || r.Head != "original:ram-original" {
			t.Fatalf("failed callback did not restore original workspace: %+v", r)
		}
		if err := m.Snapshot(ctx, []*Node{n}, filepath.Join(stage, "after-rejected-restore")); err != nil {
			t.Fatalf("cannot checkpoint the surviving original RAM generation: %v", err)
		}
	})
	var samples []time.Duration
	for i := 0; i < 20; i++ {
		if r := execPhysical(t, n, fmt.Sprintf("change-%d", i), "/bin/sh", "-c", "printf changed > checkpoint.txt && printf :ram-modified > /tmp/ram-marker"); r.ExitCode != 0 {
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
		if r := execPhysical(t, n, fmt.Sprintf("after-%d", i), "cat", "checkpoint.txt", "/tmp/ram-marker"); r.ExitCode != 0 || r.Head != "snapshot:ram-snapshot" {
			t.Fatalf("restore filesystem mismatch: %+v", r)
		}
	}
	measured(t, "L2 reflink, VM-memory restore and virtiofs reattachment", samples, 80*time.Millisecond)
	if pss := n.PSS(); pss == nil {
		t.Error("post-restore cgroup PSS unavailable")
	} else {
		t.Logf("L2 post-restore cgroup PSS=%d bytes", *pss)
		if *pss > 45_000_000 {
			t.Error("L2 post-restore idle PSS threshold exceeded")
		}
	}
	t.Run("RestorePhases", func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, restoreTraceKey{}, func(phase string) {
			t.Logf("SBOX restore profile +%s %s", time.Since(start), phase)
		})
		if err := m.Restore(ctx, []*Node{n}, path); err != nil {
			t.Fatal(err)
		}
	})
}

type physicalRAMBranch struct {
	name string
	ram  map[string][sha256.Size]byte
}

var physicalProbeSequence atomic.Uint64

func physicalProbeID(prefix string) string {
	// Logs are exclusive workspace files shared by all nodes, and archived
	// generations can already contain earlier probe logs.
	return prefix + "-" + strconv.FormatUint(physicalProbeSequence.Add(1), 36)
}

func seedPhysicalRAMBranch(t *testing.T, nodes []*Node, name string) physicalRAMBranch {
	t.Helper()
	workspace := nodes[0].spec.Workspace
	if err := os.WriteFile(filepath.Join(workspace, "checkpoint-format"), []byte(name), 0644); err != nil {
		t.Fatal(err)
	}
	branch := physicalRAMBranch{name: name, ram: make(map[string][sha256.Size]byte, len(nodes))}
	for _, n := range nodes {
		seed := make([]byte, 8<<20)
		if _, err := rand.Read(seed); err != nil {
			t.Fatal(err)
		}
		branch.ram[n.id] = sha256.Sum256(seed)
		seedFile := filepath.Join(workspace, "out", "ram-input")
		if err := os.WriteFile(seedFile, seed, 0644); err != nil {
			t.Fatal(err)
		}
		if r := execPhysical(t, n, physicalProbeID("seed-"+name), "cp", "/workspace/out/ram-input", "/tmp/checkpoint-pages"); r.ExitCode != 0 {
			t.Fatal(r)
		}
		// The saved workspace has no copy of the expected RAM data.
		if err := os.Remove(seedFile); err != nil {
			t.Fatal(err)
		}
	}
	return branch
}

func verifyPhysicalRAMBranch(t *testing.T, nodes []*Node, branch physicalRAMBranch) {
	t.Helper()
	workspace := nodes[0].spec.Workspace
	data, err := os.ReadFile(filepath.Join(workspace, "checkpoint-format"))
	if err != nil || string(data) != branch.name {
		t.Fatalf("workspace branch=%q, want %q: %v", data, branch.name, err)
	}
	for _, n := range nodes {
		hostFile := filepath.Join(workspace, "out", "host-probe")
		if err := os.WriteFile(hostFile, []byte(n.spec.Name), 0644); err != nil {
			t.Fatal(err)
		}
		result := execPhysical(t, n, physicalProbeID("branch-probe"), "/bin/sh", "-ec", `
test "$(cat checkpoint-format)" = "$1"
test "$(cat out/host-probe)" = "$2"
printf '%s' "$2" > out/guest-probe
cp /tmp/checkpoint-pages out/ram-export
`, "probe", branch.name, n.spec.Name)
		if result.ExitCode != 0 {
			t.Fatalf("guest workspace/RAM probe failed for %s: %+v", n.spec.Name, result)
		}
		guestFile := filepath.Join(workspace, "out", "guest-probe")
		guestData, err := os.ReadFile(guestFile)
		if err != nil || string(guestData) != n.spec.Name {
			t.Fatalf("guest write for %s returned %q: %v", n.spec.Name, guestData, err)
		}
		export := filepath.Join(workspace, "out", "ram-export")
		memory, err := os.ReadFile(export)
		if err != nil || sha256.Sum256(memory) != branch.ram[n.id] {
			t.Fatalf("random RAM in %s/%s changed across restore: %v", branch.name, n.spec.Name, err)
		}
		for _, file := range []string{hostFile, guestFile, export} {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func savePhysicalRAMFormat(t *testing.T, m *Manager, nodes []*Node, path string, legacy bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := m.Snapshot(ctx, nodes, path); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(path, "manifest.json"))
	var manifest snapshotManifest
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &manifest); err != nil || manifest.QuiescedFS == legacy {
		t.Fatalf("checkpoint %s quiesced_fs=%t, want %t: %v", path, manifest.QuiescedFS, !legacy, err)
	}
	for _, n := range nodes {
		file, err := os.Lstat(filepath.Join(path, n.id, ramArchive))
		if legacy && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("anonymous legacy checkpoint contains a linked RAM archive: %v", err)
		}
		if !legacy && (err != nil || !file.Mode().IsRegular() || file.Size() != guestRAMBytes) {
			t.Fatalf("native file-backed checkpoint needs a %d-byte XFS RAM archive: %v", guestRAMBytes, err)
		}
	}
}

func testPhysicalRAMFormats(t *testing.T) {
	m, stage := requirePhysical(t)
	if !m.canTransferFS() {
		t.Skip("UNAVAILABLE: Cloud Hypervisor 55+ and a native-migration virtiofsd are required for mixed formats")
	}
	m.cfg.DiskRollback = true
	m.cfg.demandPaging = os.Getenv("SBOX_HARDWARE_COMPARE_PAGING") == "1"
	t.Logf("mixed checkpoint format qualification: demand paging=%t", m.cfg.demandPaging)
	spec := physicalSpec(t, stage, "L2", "format")
	var branches [2]physicalRAMBranch
	var paths [2]string
	for i, name := range []string{"legacy-unplug-anonymous", "native-file-backed"} {
		legacy := i == 0
		m.cfg.AnonymousRAM, m.cfg.LegacyFSSnapshots = legacy, legacy
		node, _ := startPhysical(t, m, spec)
		branches[i] = seedPhysicalRAMBranch(t, []*Node{node}, name)
		paths[i] = filepath.Join(stage, name)
		savePhysicalRAMFormat(t, m, []*Node{node}, paths[i], legacy)
		stopPhysical(t, node)
	}
	node, _ := startPhysical(t, m, spec)
	nodes := []*Node{node}
	restore := func(path string, commit func() error) error {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		return m.RestoreWithSession(ctx, nodes, path, commit)
	}
	if err := restore(paths[0], nil); err != nil {
		t.Fatalf("prepare the initial legacy generation: %v", err)
	}
	for _, next := range []int{1, 0} {
		previous := 1 - next
		m.cfg.LegacyFSSnapshots = previous == 0
		injected := errors.New("reject mixed-format commit")
		called := false
		err := restore(paths[next], func() error {
			called = true
			body, err := os.ReadFile(filepath.Join(spec.Workspace, "checkpoint-format"))
			if err != nil || string(body) != branches[next].name {
				return fmt.Errorf("mixed-format callback workspace=%q: %v", body, err)
			}
			probe, err := node.request(t.Context(), request{Op: "exec", ID: physicalProbeID("candidate-workspace"), TimeoutMS: 3000,
				Argv: []string{"cat", "/workspace/checkpoint-format"}})
			if err != nil || probe.ExitCode != 0 || probe.Head != branches[next].name {
				return fmt.Errorf("mixed-format callback guest workspace=%+v: %v", probe, err)
			}
			return injected
		})
		if !called || !errors.Is(err, injected) || RestoreCommitted(err) {
			t.Fatalf("mixed-format callback must leave original generation: %v", err)
		}
		verifyPhysicalRAMBranch(t, nodes, branches[previous])
		if err := restore(paths[next], nil); err != nil {
			t.Fatalf("restore %s from %s: %v", branches[next].name, branches[previous].name, err)
		}
		verifyPhysicalRAMBranch(t, nodes, branches[next])
		t.Logf("%s to %s: rejected commit preserved the original RAM and workspace; successful restore writes both ways", branches[previous].name, branches[next].name)
		m.cfg.LegacyFSSnapshots = next == 0
		repeated := filepath.Join(stage, "repeat-"+branches[next].name)
		savePhysicalRAMFormat(t, m, nodes, repeated, next == 0)
		if err := restore(repeated, nil); err != nil {
			t.Fatalf("restore the renewed %s checkpoint: %v", branches[next].name, err)
		}
		verifyPhysicalRAMBranch(t, nodes, branches[next])
		t.Logf("renewed %s checkpoint restored with identical RAM and workspace", branches[next].name)
	}
}

func testPhysicalNativeParkedGroup(t *testing.T) {
	m, stage := requirePhysical(t)
	if !m.canTransferFS() {
		t.Skip("UNAVAILABLE: Cloud Hypervisor 55+ and a native-migration virtiofsd are required for the parked group")
	}
	m.cfg.DiskRollback, m.cfg.AnonymousRAM, m.cfg.LegacyFSSnapshots = false, false, false
	spec := physicalSpec(t, stage, "L2", "writer")
	writer, _ := startPhysical(t, m, spec)
	spec.Name, spec.SourceReadOnly = "reader", true
	reader, _ := startPhysical(t, m, spec)
	nodes := []*Node{writer, reader}
	setSource := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(spec.Workspace, "src", "branch"), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	verifySource := func(ctx context.Context, branch string) error {
		for _, n := range nodes {
			result, err := n.request(ctx, request{Op: "exec", ID: physicalProbeID("parked-source"), TimeoutMS: 3000,
				Argv: []string{"/bin/sh", "-ec", `
test "$(cat src/branch)" = "$1"
if touch src/write-probe 2>/dev/null; then
    rm src/write-probe
    printf writable
else
    printf readonly
fi`, "probe", branch}})
			want := "writable"
			if n.spec.SourceReadOnly {
				want = "readonly"
			}
			if err != nil || result.ExitCode != 0 || result.Head != want {
				return fmt.Errorf("%s source view=%+v, want %s: %v", n.spec.Name, result, want, err)
			}
		}
		return nil
	}
	setSource("saved")
	saved := seedPhysicalRAMBranch(t, nodes, "saved")
	path := filepath.Join(stage, "native-group")
	savePhysicalRAMFormat(t, m, nodes, path, false)
	setSource("current")
	current := seedPhysicalRAMBranch(t, nodes, "current")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	old := make([]*chvInstance, len(nodes))
	for i, n := range nodes {
		old[i] = n.vm.current.Load()
		space, err := n.stageBudget(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if space < minimumParkedBudget {
			t.Skipf("UNAVAILABLE: %s has %d bytes of parked restore headroom, need %d", n.spec.Name, space, minimumParkedBudget)
		}
	}
	injected := errors.New("reject parked native group")
	called := false
	err := m.RestoreWithSession(ctx, nodes, path, func() error {
		called = true
		for i, n := range nodes {
			if n.vm.current.Load() == old[i] {
				return fmt.Errorf("%s candidate did not replace the parked generation", n.spec.Name)
			}
			select {
			case <-old[i].state.done:
				return fmt.Errorf("%s original VM exited before commit", n.spec.Name)
			default:
			}
		}
		if err := verifySource(ctx, saved.name); err != nil {
			return err
		}
		return injected
	})
	if !called || !errors.Is(err, injected) || RestoreCommitted(err) {
		t.Fatalf("native parked group rejection did not preserve the original generation: %v", err)
	}
	for i, n := range nodes {
		if n.vm.current.Load() != old[i] {
			t.Fatalf("%s did not resume the same parked VM", n.spec.Name)
		}
	}
	verifyPhysicalRAMBranch(t, nodes, current)
	if err := verifySource(ctx, current.name); err != nil {
		t.Fatal(err)
	}
	if err := m.Restore(ctx, nodes, path); err != nil {
		t.Fatal(err)
	}
	verifyPhysicalRAMBranch(t, nodes, saved)
	if err := verifySource(ctx, saved.name); err != nil {
		t.Fatal(err)
	}
	t.Log("native group commit rejection resumed both parked VMs and preserved each RAM and source-write policy; later commit restored both nodes")
}

func TestPhysicalL2RAMFormats(t *testing.T) {
	t.Run("L2", func(t *testing.T) {
		t.Run("MixedDiskRestore", testPhysicalRAMFormats)
		t.Run("NativeParkedGroup", testPhysicalNativeParkedGroup)
	})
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

func physicalL3BootFailure(t *testing.T) {
	m, stage := requirePhysical(t)
	if err := checkTools("mkfs.erofs"); err != nil {
		t.Skipf("UNAVAILABLE: %v", err)
	}
	root := t.TempDir()
	image := filepath.Join(t.TempDir(), "no-init.erofs")
	if _, err := outputCommand(t.Context(), "mkfs.erofs", image, root); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(image, 2<<20); err != nil {
		t.Fatal(err)
	}
	m.cfg.BaseImage = image
	node, err := m.Start(t.Context(), physicalSpec(t, stage, "L3", "missing-init"))
	if err == nil {
		stopPhysical(t, node)
		t.Fatal("a guest without init reached readiness")
	}
	trace := err.Error()
	for _, marker := range []string{"Kernel panic - not syncing", "Call Trace:", "</TASK>"} {
		if !strings.Contains(trace, marker) {
			t.Fatalf("L3 startup diagnosis lost %q across %d serial lines", marker, strings.Count(trace, "\n")+1)
		}
	}
	t.Logf("L3 returned the real kernel panic, stack trace and end marker in %d diagnostic lines", strings.Count(trace, "\n")+1)
}

func exercisePhysicalL3GDB(t *testing.T) {
	t.Run("DisabledByDefault", func(t *testing.T) {
		t.Setenv("SBOX_L3_GDB", "")
		m, stage := requirePhysical(t)
		if m.cfg.L3Debug {
			t.Fatal("L3 debug must be explicitly enabled")
		}
		node, _ := startPhysical(t, m, physicalSpec(t, stage, "L3", "no-debug"))
		if _, err := os.Lstat(filepath.Join(node.dir, "gdb.sock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("L3 GDB socket exists with the default configuration: %v", err)
		}
	})
	t.Run("AttachDetach", func(t *testing.T) {
		if err := checkTools("gdb"); err != nil {
			t.Skipf("UNAVAILABLE: %v", err)
		}
		t.Setenv("SBOX_L3_GDB", "1")
		m, stage := requirePhysical(t)
		node, _ := startPhysical(t, m, physicalSpec(t, stage, "L3", "debug"))
		socket := filepath.Join(node.dir, "gdb.sock")
		state, err := os.Stat(node.dir)
		if err != nil || state.Mode().Perm() != 0700 {
			t.Fatalf("L3 debug socket must be in a private host directory: %v, %v", state, err)
		}
		info, err := os.Lstat(socket)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("L3 GDB Unix socket unavailable: %v, %v", info, err)
		}
		if got := execPhysical(t, node, physicalProbeID("debug-private"), "/bin/sh", "-ec", `
test ! -e "$1"
test ! -L "$1"
matches=$(find /workspace -name gdb.sock -print -quit)
test -z "$matches"
`, "probe", socket); got.ExitCode != 0 {
			t.Fatalf("debug socket accessible to guest or workspace: %+v", got)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		output, err := outputCommand(ctx, "gdb", "--nx", "--quiet", "--batch",
			"-ex", "set auto-load off", "-ex", "set confirm off", "-ex", "set remotetimeout 3",
			"-ex", "target remote "+socket, "-ex", "detach")
		if err != nil || !bytes.Contains(output, []byte("detached")) {
			t.Fatalf("GDB batch did not attach and detach: %v", err)
		}
		if err := node.awaitGuest(ctx); err != nil {
			t.Fatalf("L3 guest heartbeat after GDB detach: %v", err)
		}
		t.Log("host GDB batch attached and detached through the private L3 Unix socket; guest heartbeat resumed")
	})
}

func TestPhysical(t *testing.T) {
	m, stage := requirePhysical(t)
	t.Run("L1", func(t *testing.T) { exercisePhysicalL1(t, m, stage) })
	t.Run("L2", func(t *testing.T) { exercisePhysicalL2(t, m, stage) })
	t.Run("L3", func(t *testing.T) {
		t.Run("GDB", exercisePhysicalL3GDB)
		t.Run("BootFailure", physicalL3BootFailure)
	})
	t.Run("DAX", func(t *testing.T) {
		daxManager, daxStage := m, stage
		if image := os.Getenv("SBOX_HARDWARE_DAX_IMAGE"); image != "" {
			t.Setenv("SBOX_RUNTIMES_IMAGE", image)
			daxManager, daxStage = requirePhysical(t)
		}
		exerciseSharedMemory(t, daxManager, daxStage)
	})
	if image, file := os.Getenv("SBOX_HARDWARE_DAX_IMAGE"), os.Getenv("SBOX_HARDWARE_DAX_FILE"); image != "" && file != "" {
		t.Run("L3RuntimeImage", func(t *testing.T) {
			t.Setenv("SBOX_RUNTIMES_IMAGE", image)
			manager, dir := requirePhysical(t)
			spec := physicalSpec(t, dir, "L3", "pmem")
			for i := 0; i < 20; i++ {
				node, _ := startPhysical(t, manager, spec)
				if got := execPhysical(t, node, fmt.Sprintf("runtime-image-%d", i), "stat", "-c", "%s", file); got.ExitCode != 0 || strings.TrimSpace(got.Head) != "1073741824" {
					t.Fatalf("L3 runtime image boot %d: %+v", i+1, got)
				}
				stopPhysical(t, node)
			}
			t.Log("20 L3 cold boots with the 1 GiB runtime image reached Guest exec")
		})
	}
}

func TestPhysicalNetworkBoundaries(t *testing.T) {
	m, stage := requirePhysical(t)
	if e := networkReady(); e != nil {
		t.Skipf("UNAVAILABLE: %v", e)
	}
	spec := physicalSpec(t, stage, "L1", "peer-a")
	spec.SourceReadOnly = true
	a, _ := startPhysical(t, m, spec)
	if a.network.task.bridged || a.network.attached {
		t.Fatal("offline L1 already attached to a bridge")
	}
	if err := a.SetNetwork(t.Context(), "lab-mesh"); err != nil {
		t.Fatal(err)
	}
	spec.Name = "peer-b"
	spec.Network = "lab-mesh"
	b, _ := startPhysical(t, m, spec)
	conntrackCount := func() string {
		raw, err := outputCommand(t.Context(), "ip", "netns", "exec", a.network.task.ns, "cat", "/proc/sys/net/netfilter/nf_conntrack_count")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	before := conntrackCount()
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		_, _ = b.Exec(t.Context(), "peer-http", []string{"python3", "-m", "http.server", "18081", "--bind", b.network.addr, "--directory", "/workspace/out"}, 20*time.Second)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = b.Cancel(ctx, "peer-http")
		select {
		case <-serverDone:
		case <-ctx.Done():
			t.Error("peer HTTP fixture did not stop")
		}
	})
	peerURL := "http://" + b.network.addr + ":18081/"
	get := []string{"curl", "--noproxy", "*", "--silent", "--show-error", "--fail", "--max-time", "2", "-o", "/dev/null"}
	if r := execPhysical(t, a, "mesh-connect", append(get, "--retry", "2", "--retry-connrefused", peerURL)...); r.ExitCode != 0 {
		t.Fatalf("mesh peer HTTP request: %+v", r)
	}
	if after := conntrackCount(); after != before {
		t.Fatalf("mesh conntrack count changed from %s to %s", before, after)
	}
	t.Logf("mesh peer HTTP succeeded; conntrack count %s -> %s", before, before)
	if e := b.SetNetwork(t.Context(), "offline"); e != nil {
		t.Fatal(e)
	}
	if r := execPhysical(t, a, "offline-peer", append(get, peerURL)...); r.ExitCode != 7 && r.ExitCode != 28 {
		t.Fatalf("offline peer expected refused or timed-out TCP connection: %+v", r)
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

func TestPhysicalVirtiofsWorkspace(t *testing.T) {
	m, stage := requirePhysical(t)
	for _, level := range []string{"L2", "L3"} {
		t.Run(level, func(t *testing.T) {
			spec := physicalSpec(t, stage, level, "paths")
			spec.SourceReadOnly = true
			private := filepath.Join(filepath.Dir(spec.Workspace), "host-only")
			if err := os.WriteFile(private, []byte("host marker"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(spec.Workspace, "public"), []byte("exported marker"), 0644); err != nil {
				t.Fatal(err)
			}
			for name, target := range map[string]string{"local": "public", "relative": "../host-only", "absolute": private} {
				if err := os.Symlink(target, filepath.Join(spec.Workspace, name)); err != nil {
					t.Fatal(err)
				}
			}
			n, _ := startPhysical(t, m, spec)
			if got := execPhysical(t, n, "local-link", "cat", "local"); got.ExitCode != 0 || got.Head != "exported marker" {
				t.Fatalf("exported relative symlink: %+v", got)
			}
			for _, name := range []string{"relative", "absolute"} {
				if got := execPhysical(t, n, name, "cat", name); got.ExitCode != 1 || strings.Contains(got.Head, "host marker") {
					t.Fatalf("host sentinel through %s: %+v", name, got)
				}
			}
			// A private read-only export must track the workspace inode chosen by
			// restore, including after a failed conversation commit.
			source := filepath.Join(spec.Workspace, "src", "revision")
			writeRevision := func(rev string) {
				t.Helper()
				if err := os.WriteFile(source, []byte(rev), 0644); err != nil {
					t.Fatal(err)
				}
			}
			checkRevision := func(rev, id string) {
				t.Helper()
				if r := execPhysical(t, n, id+"-read", "cat", "src/revision"); r.ExitCode != 0 || r.Head != rev {
					t.Fatalf("restored read-only source: %+v", r)
				}
				if r := execPhysical(t, n, id+"-write", "touch", "src/rejected"); r.ExitCode == 0 {
					t.Fatal("writable node source")
				}
				if r := execPhysical(t, n, id+"-out", "touch", "out/allowed"); r.ExitCode != 0 {
					t.Fatalf("output should remain writable: %+v", r)
				}
			}
			writeRevision("snapshot")
			checkRevision("snapshot", "before")
			if level == "L2" {
				path := filepath.Join(stage, "readonly-snapshot")
				if err := m.Snapshot(t.Context(), []*Node{n}, path); err != nil {
					t.Fatal(err)
				}
				writeRevision("live")
				rejected := errors.New("injected commit failure")
				if err := m.RestoreWithSession(t.Context(), []*Node{n}, path, func() error { return rejected }); !errors.Is(err, rejected) {
					t.Fatal(err)
				}
				checkRevision("live", "rollback")
				if err := m.Restore(t.Context(), []*Node{n}, path); err != nil {
					t.Fatal(err)
				}
				checkRevision("snapshot", "committed")
			}

		})
	}
}

func TestPhysicalInodeQuota(t *testing.T) {
	m, stage := requirePhysical(t)
	spec := physicalSpec(t, stage, "L1", "inodes")
	node, _ := startPhysical(t, m, spec)
	code := `import errno, os
os.chdir("/workspace/out")
for i in range(250001):
    try:
        os.close(os.open(str(i), os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600))
    except OSError as error:
        if error.errno not in (errno.EDQUOT, errno.ENOSPC):
            raise
        print(f"{i} empty files, errno={error.errno}")
        break
else:
    raise RuntimeError("inode limit did not stop file creation")`
	result, err := node.Exec(t.Context(), "fill-inodes", []string{"python3", "-c", code}, 3*time.Minute)
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("guest inode allocation: %+v %v", result, err)
	}
	dir, err := openDirectory(spec.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	attrs, err := xfsAttrs(dir)
	if err != nil {
		t.Fatal(err)
	}
	var quota diskQuota
	if err := quotaCall(dir, quotaGet, uintptr(attrs.Project), unsafe.Pointer(&quota)); err != nil {
		t.Fatal(err)
	}
	if quota.Inodes != quotaHardInodes || quota.InodeHard != quotaHardInodes {
		t.Fatalf("XFS project inodes=%d hard=%d", quota.Inodes, quota.InodeHard)
	}
	t.Logf("L1 %s; XFS project inodes=%d hard=%d", strings.TrimSpace(result.Head), quota.Inodes, quota.InodeHard)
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
				var out bytes.Buffer
				cmd.Cmd.Stdout = &out
				if e = cmd.Start(); e == nil {
					e = cmd.Cmd.Wait()
				}
				if e != nil || !strings.Contains(out.String(), "\"credential_matches\": 0") {
					t.Fatal("Agent Box audit failed", e)
				}
				t.Logf("Agent Box %s", out.String())
			}
		})
	}
}
