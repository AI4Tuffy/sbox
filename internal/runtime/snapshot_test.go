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

func TestRestoreStagingIsOutsideWorkspace(t *testing.T) {
	workspace := makeFixtureDir(t, filepath.Join(t.TempDir(), "workspace"))
	journal, err := beginRestore(workspace, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(journal.files.stage) != filepath.Dir(workspace) {
		t.Fatalf("restore staging is inside the exported workspace: %s", journal.files.stage)
	}
	makeFixtureDir(t, journal.files.next)
	name := filepath.Base(journal.files.stage)
	writeFixture(t, filepath.Join(workspace, name), "original user file")
	writeFixture(t, filepath.Join(journal.files.next, name), "snapshot user file")
	if err := journal.place(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRestoreContent(t, filepath.Join(workspace, name), "snapshot user file")
	if err := journal.rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRestoreContent(t, filepath.Join(workspace, name), "original user file")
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
	journal, err := beginRestore(workspace, "", false)
	if err != nil {
		t.Fatal(err)
	}
	makeFixtureDir(t, journal.files.next)
	writeFixture(t, filepath.Join(workspace, "marker"), "original")
	writeFixture(t, filepath.Join(journal.files.next, "marker"), "target")
	if err := journal.place(t.Context()); err != nil {
		t.Fatal(err)
	}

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
	if err := New(Config{}).rollbackRestore(t.Context(), nodes, nodes, journal, root, false); err == nil {
		t.Fatal("expected an error reloading the rollback checkpoint")
	}
	want := []string{"first:vm.delete:target", "second:vm.delete:target", "first:vm.restore:original", "second:vm.restore:original"}
	if !slices.Equal(calls, want) {
		t.Fatalf("got %v, want %v", calls, want)
	}
}

func TestRestoreMemoryMode(t *testing.T) {
	for _, tc := range []struct {
		ram              string
		demand, onDemand bool
	}{{"", false, false}, {"", true, true}, {"/private/ram", true, false}, {"/private/ram", false, false}} {
		options := restoreMemoryOptions("/checkpoint", tc.ram, tc.demand)
		if options["source_url"] != fileURL("/checkpoint") || (options["memory_restore_mode"] == "OnDemand") != tc.onDemand {
			t.Errorf("RAM file %q demand %t: %v", tc.ram, tc.demand, options)
		}
	}
}

func TestStageFilesystemBindsOnlyManagedWorkspace(t *testing.T) {
	const old = `[{"id":"workspace","tag":"workspace","socket":"/stale/socket","num_queues":1}]`
	const private = "/run/sbox/next/private.sock"
	for _, tc := range []struct {
		config, socket string
		ok             bool
	}{
		{old, private, true}, {"null", "", true}, {"[]", "", true},
		{old, "", false}, {"[]", private, false}, {old, "relative", false},
		{strings.Replace(old, `"tag":"workspace"`, `"tag":"foreign"`, 1), private, false},
		{"[" + old[1:len(old)-1] + "," + old[1:], private, false},
	} {
		config := map[string]json.RawMessage{"fs": json.RawMessage(tc.config)}
		err := stageFilesystem(config, tc.socket)
		if (err == nil) != tc.ok {
			t.Fatalf("stageFilesystem(%s,%q): %v", tc.config, tc.socket, err)
		}
		if err == nil && tc.socket != "" {
			var fs []struct {
				Socket string
				Queues int `json:"num_queues"`
			}
			if err := json.Unmarshal(config["fs"], &fs); err != nil || fs[0].Socket != private || fs[0].Queues != 1 {
				t.Fatalf("invalid rewritten device: %s (%v)", config["fs"], err)
			}
		}
	}
}
