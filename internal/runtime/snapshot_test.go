package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func makeFixtureDir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRestoreWorkspaceRollsBackPartialInstall(t *testing.T) {
	workspace := t.TempDir()
	stage := makeFixtureDir(t, filepath.Join(workspace, ".restore"))
	files := restoreWorkspace{
		workspace: workspace, stage: stage,
		old:  makeFixtureDir(t, filepath.Join(stage, "old")),
		next: makeFixtureDir(t, filepath.Join(stage, "next")),
	}
	writeFixture(t, filepath.Join(workspace, "original"), "before")
	writeFixture(t, filepath.Join(files.next, "!installed-first"), "after")
	writeFixture(t, filepath.Join(files.next, ".restore"), "reserved name collides with staging")

	if err := files.place(); err == nil {
		t.Fatal("expected a conflict installing the reserved staging name")
	}
	if !slices.Equal(files.removed, []string{"original"}) || !slices.Equal(files.installed, []string{"!installed-first"}) {
		t.Fatalf("unexpected partial changes: old=%v new=%v", files.removed, files.installed)
	}
	if err := files.rollback(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "original")); err != nil || string(data) != "before" {
		t.Fatalf("original did not return: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "!installed-first")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partially restored file remained visible: %v", err)
	}
}

func TestRestoreRejectsIncompleteWorkspaceBeforeQuiescing(t *testing.T) {
	source := t.TempDir()
	writeFixture(t, filepath.Join(source, "manifest.json"), `{"task_id":"task","nodes":["node"]}`)
	makeFixtureDir(t, filepath.Join(source, "node"))
	writeFixture(t, filepath.Join(source, "workspace"), "not a workspace directory")
	n := &Node{id: "node", spec: NodeSpec{TaskID: "task", Level: "L2"}}
	n.vm = &virtualMachine{node: n}
	if err := New(Config{}).Restore(t.Context(), []*Node{n}, source); err == nil || !strings.Contains(err.Error(), "snapshot entry type") {
		t.Fatalf("unexpected restore error: %v", err)
	}
	if !n.transition.TryLock() {
		t.Fatal("failed restore left the node locked")
	}
	n.transition.Unlock()
}

type fakeVMMTransport func(*http.Request) (*http.Response, error)

func (f fakeVMMTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func statusVMM(code int) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(""))}
}

func TestSnapshotResumesAfterLostPauseAcknowledgement(t *testing.T) {
	var calls []string
	n := &Node{}
	n.vm = &virtualMachine{node: n, client: &http.Client{Transport: fakeVMMTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, filepath.Base(r.URL.Path))
		if len(calls) == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return statusVMM(http.StatusNoContent), nil
	})}}
	if err := whilePaused(t.Context(), []*Node{n}, func() error { t.Fatal("captured after ambiguous pause"); return nil }); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("unexpected snapshot result: %v", err)
	}
	if !slices.Equal(calls, []string{"vm.pause", "vm.resume"}) {
		t.Fatalf("VMM calls: %v", calls)
	}
}

func TestDetachMountRecoversAfterLostUnmountAcknowledgement(t *testing.T) {
	operations := make(chan string, 4)
	n := &Node{done: make(chan struct{}), transport: func(_ context.Context) (net.Conn, error) {
		host, guest := net.Pipe()
		go func() {
			defer guest.Close()
			line, err := bufio.NewReader(guest).ReadBytes('\n')
			if err != nil {
				return
			}
			var req request
			if err := json.Unmarshal(line, &req); err != nil {
				return
			}
			operations <- req.Op
			if req.Op == "remount" {
				fmt.Fprintln(guest, `{"ok":true}`)
			}
		}()
		return host, nil
	}}
	v := &virtualMachine{node: n}
	if err := New(Config{}).detachFilesystem(t.Context(), v); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected detach result: %v", err)
	}
	if first, second := <-operations, <-operations; first != "unmount" || second != "remount" {
		t.Fatalf("guest operations: %s, %s", first, second)
	}
	select {
	case <-n.Done():
		t.Fatal("a successfully remounted guest was marked failed")
	default:
	}
}

func TestRestoreRollbackQuiescesEveryModifiedVMBeforeWorkspaceSwap(t *testing.T) {
	root := t.TempDir()
	workspace := makeFixtureDir(t, filepath.Join(root, "workspace"))
	stage := makeFixtureDir(t, filepath.Join(workspace, ".restore"))
	files := restoreWorkspace{
		workspace: workspace, stage: stage,
		old:     makeFixtureDir(t, filepath.Join(stage, "old")),
		next:    makeFixtureDir(t, filepath.Join(stage, "next")),
		removed: []string{"marker"}, installed: []string{"marker"},
	}
	writeFixture(t, filepath.Join(files.old, "marker"), "original")
	writeFixture(t, filepath.Join(workspace, "marker"), "target")

	var nodes []*Node
	var calls []string
	for _, id := range []string{"first", "second"} {
		fileExit := make(chan struct{})
		close(fileExit)
		n := &Node{id: id, done: make(chan struct{})}
		n.vm = &virtualMachine{
			node: n, fsGroup: filepath.Join(root, id), fsState: &sandboxProcess{done: fileExit},
			client: &http.Client{Transport: fakeVMMTransport(func(r *http.Request) (*http.Response, error) {
				call := filepath.Base(r.URL.Path)
				marker, err := os.ReadFile(filepath.Join(workspace, "marker"))
				if err != nil {
					return nil, err
				}
				calls = append(calls, id+":"+call+":"+string(marker))
				if call == "vm.delete" {
					return statusVMM(http.StatusNoContent), nil
				}
				return statusVMM(http.StatusServiceUnavailable), nil
			})},
		}
		nodes = append(nodes, n)
	}
	if err := New(Config{}).rollbackRestore(t.Context(), nodes, nodes, &files, root); err == nil {
		t.Fatal("expected an error reloading the rollback checkpoint")
	}
	want := []string{"first:vm.delete:target", "second:vm.delete:target", "first:vm.restore:original", "second:vm.restore:original"}
	if !slices.Equal(calls, want) {
		t.Fatalf("got %v, want %v", calls, want)
	}
}
