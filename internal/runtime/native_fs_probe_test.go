//go:build sbox_hardware

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Check whether this specific frontend/backend pair can preserve an enumerated
// but cleanly unmounted device across a fresh filesystem-server process.
func TestPhysicalQuiescedFS(t *testing.T) {
	m, stage := requirePhysical(t)
	spec := physicalSpec(t, stage, "L2", "quiesced-fs")
	n, _ := startPhysical(t, m, spec)
	v := n.vm
	ctx, stop := context.WithTimeout(t.Context(), 60*time.Second)
	defer stop()
	cmd := func(id, script string) {
		t.Helper()
		if r := execPhysical(t, n, id, "/bin/sh", "-ec", script); r.ExitCode != 0 {
			t.Fatalf("guest %s: %+v", id, r)
		}
	}
	unmount := func() {
		t.Helper()
		if _, err := n.request(ctx, request{Op: "unmount"}); err != nil {
			t.Fatal(err)
		}
	}
	cmd("seed", "printf original > out/marker && printf in-guest-RAM > /tmp/marker")
	unmount()
	snap := filepath.Join(stage, "native-quiesced")
	if err := whilePaused(ctx, []*Node{n}, func() error { return captureVM(ctx, n, snap) }); err != nil {
		t.Fatal(err)
	}
	if err := remountFilesystem(ctx, v, false); err != nil {
		t.Fatal(err)
	}
	cmd("mutate", "printf abandoned > out/marker && printf mutated > /tmp/marker")
	for i := 0; i < 3; i++ {
		unmount()
		v.expectFilesystemExit(true)
		if err := v.delete(ctx); err != nil {
			t.Fatal(err)
		}
		if err := killGroup(ctx, v.fsGroup); err != nil {
			t.Fatal(err)
		}
		select {
		case <-v.fsState.done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		out := filepath.Join(spec.Workspace, "out", "marker")
		if err := os.Remove(out); err != nil {
			t.Fatal(err)
		}
		value := fmt.Sprintf("restored-%d", i)
		if err := os.WriteFile(out, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
		if err := m.startFilesystem(ctx, v, true); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := v.api(ctx, "vm.restore", map[string]any{"source_url": fileURL(snap)}); err != nil {
			t.Fatal(err)
		}
		loaded := time.Since(start)
		if err := v.api(ctx, "vm.resume", nil); err != nil {
			t.Fatal(err)
		}
		if err := remountFilesystem(ctx, v, false); err != nil {
			t.Fatal(err)
		}
		t.Logf("quiesced device native restore: RAM=%s through guest remount=%s", loaded, time.Since(start))
		cmd(fmt.Sprintf("read-%d", i), "test \"$(cat out/marker)\" = "+value+" && test \"$(cat /tmp/marker)\" = in-guest-RAM && printf fresh > out/probe")
		outData, err := os.ReadFile(filepath.Join(spec.Workspace, "out", "probe"))
		if err != nil || string(outData) != "fresh" {
			t.Fatal(errors.Join(err, fmt.Errorf("unexpected output %q", outData)))
		}
	}
}
