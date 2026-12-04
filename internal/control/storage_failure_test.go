package control

import (
	"context"
	"database/sql"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sbox/internal/agent"
	"sbox/internal/proxy"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func TestStorageFailureContainsActiveTask(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "state.sqlite")
	store, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := rt.ConfigFromEnv()
	cfg.StateDir = filepath.Join(root, "runtime")
	core := New(store, rt.New(cfg), root, "fixture-administrator", proxy.Config{})
	defer core.Close()
	create := func(name string) state.Task {
		task, err := core.create(createInput{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := core.set(task.ID, "RUNNING"); err != nil {
			t.Fatal(err)
		}
		return task
	}
	affected, peer := create("affected"), create("peer")
	box := core.box(affected.ID)
	deny := func(kind string) {
		t.Helper()
		_, err := db.Exec("CREATE TRIGGER injected_failure BEFORE INSERT ON events WHEN NEW.kind='" + kind + "' BEGIN SELECT RAISE(ABORT,'fixture storage rejection'); END")
		if err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		if _, err := db.Exec("DROP TRIGGER injected_failure"); err != nil {
			t.Fatal(err)
		}
	}

	// The runtime pointer is intentionally unusable. A rejected start must
	// never reach the guest transport or retain a command lease.
	deny("exec.started")
	box.nodes["worker"] = new(rt.Node)
	box.running = true
	_, err = core.exec(t.Context(), affected.ID, "worker", []string{"true"}, time.Second)
	delete(box.nodes, "worker")
	if err == nil || !strings.Contains(err.Error(), "fixture storage rejection") || len(box.jobs) != 0 {
		t.Fatalf("admission: %v, jobs=%d", err, len(box.jobs))
	}
	reset()

	deny("task.state")
	operation, revoke := context.WithCancel(t.Context())
	box.opCancel = revoke
	err = core.interrupt(t.Context(), affected.ID, true)
	if err == nil || operation.Err() == nil {
		t.Fatalf("storage error=%v, live operation=%v", err, operation.Err())
	}
	box.opCancel = nil
	revoke()
	reset()

	deny("agent.raw")
	life, cancel := context.WithCancel(t.Context())
	defer cancel()
	producer := agent.New(exec.CommandContext(life, "sh", "-c", "echo '{\"type\":\"message_update\"}'; exec sleep 30"), "pi")
	if err := producer.Start(); err != nil {
		t.Fatal(err)
	}
	box.agent, box.cancel = producer, cancel
	done := make(chan struct{})
	go func() { core.consume(affected.ID, box, producer); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("failed producer did not terminate")
	}
	reset()
	got, err := store.Get(affected.ID)
	if err != nil || got.State != "FAILED" || box.agent != nil {
		t.Fatalf("affected state=%s, live=%v, err=%v", got.State, box.agent != nil, err)
	}
	got, err = store.Get(peer.ID)
	if err != nil || got.State != "RUNNING" {
		t.Fatalf("peer state=%s, err=%v", got.State, err)
	}
}

func TestInterruptRevokesBeforeBlockedSQLiteWrite(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "state.sqlite")
	store, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	core := New(store, rt.New(rt.Config{StateDir: root}), root, "test", proxy.Config{})
	defer core.Close()
	task, err := core.create(createInput{Name: "durable-interrupt"})
	if err != nil {
		t.Fatal(err)
	}
	if err = core.set(task.ID, "RUNNING"); err != nil {
		t.Fatal(err)
	}
	writer, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	conn, err := writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")
	b := core.box(task.ID)
	boot, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.mu.Lock()
	b.opCancel = cancel
	j := &job{done: make(chan struct{})}
	b.jobs["finishing"] = j
	b.mu.Unlock()
	persisted := make(chan struct{})
	go func() {
		core.finishJob(task.ID, b, "finishing", j)
		close(persisted)
	}()
	<-j.done
	done := make(chan error, 1)
	go func() { done <- core.interrupt(t.Context(), task.ID, true) }()
	select {
	case <-boot.Done():
	case <-time.After(time.Second):
		t.Fatal("live startup remained admitted behind a SQLite writer")
	}
	select {
	case err := <-done:
		t.Fatalf("interrupt returned before its durable commit: %v", err)
	default:
	}
	if _, err := conn.ExecContext(t.Context(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	<-persisted
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	current, err := store.Get(task.ID)
	if err != nil || current.State != "PAUSED" {
		t.Fatalf("state=%s error=%v", current.State, err)
	}
}
