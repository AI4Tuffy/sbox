package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sbox/internal/control"
	"sbox/internal/proxy"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
	"testing"
)

func TestOrchestrationToolsUseTaskScopedREST(t *testing.T) {
	data := t.TempDir()
	db, e := state.Open(filepath.Join(data, "test.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	cfg := rt.ConfigFromEnv()
	cfg.StateDir = filepath.Join(data, "run")
	cfg.QuotaRegistry = filepath.Join(data, "quota")
	c := control.New(db, rt.New(cfg), data, "test-token", proxy.Config{})
	defer c.Close()
	if e = db.BootOrchestration("", "", "", ""); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(c.HTTP(os.DirFS(data)))
	defer server.Close()
	id := state.ID()
	if e = db.Create(state.Task{ID: id, Role: "worker", State: "IDLE", TokenLimit: 100}); e != nil {
		t.Fatal(e)
	}
	d := state.Deliverable{ID: state.ID(), Kind: "report", Name: "sample", Size: 4, Created: state.Now()}
	dir := filepath.Join(data, "tasks", id, "deliverables", d.ID)
	if e = os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "payload"), []byte("ABCD"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = db.AddDeliverable(id, d); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"model_list", "task_board", "task_report", "task_events", "deliverable_list", "deliverable_read", "task_delete"} {
		args := map[string]any{"task_id": id}
		if name == "task_events" {
			args["since_seq"] = float64(0)
		}
		if name == "deliverable_read" {
			args["deliverable_id"] = d.ID
			args["offset"] = float64(1)
			args["limit"] = float64(2)
		}
		res, e := call(context.Background(), server.URL, "test-token", name, args)
		if e != nil {
			t.Fatal(name, e)
		}
		v := res.(map[string]any)
		if v["isError"] == true {
			t.Fatal(name, v)
		}
		if name == "deliverable_read" && v["content"].([]any)[0].(map[string]any)["text"] != "BC" {
			t.Fatal(v)
		}
	}
	if _, e = db.Get(id); e == nil {
		t.Fatal("deleted task still listed")
	}
}
