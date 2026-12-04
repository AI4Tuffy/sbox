package control

import (
	"context"
	"os"
	"path/filepath"
	"sbox/internal/proxy"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
	"testing"
	"time"
)

func TestMasterWakeCoalescesWithoutExtendingWindow(t *testing.T) {
	first := time.Now()
	due := masterWakeDeadline(time.Time{}, first, false)
	if due.Sub(first) != 1500*time.Millisecond {
		t.Fatal(due.Sub(first))
	}
	for _, ms := range []int{100, 800, 1499} {
		if d := masterWakeDeadline(due, first.Add(time.Duration(ms)*time.Millisecond), false); d != due {
			t.Fatal("report postponed wake", ms, d)
		}
	}
	busy := first.Add(500 * time.Millisecond)
	if d := masterWakeDeadline(due, busy, true); d != busy {
		t.Fatal("running master should consume on turn completion", d)
	}
}
func TestSavedDeliverableSurvivesWorkspaceReplacement(t *testing.T) {
	xfs := os.Getenv("SBOX_HARDWARE_DIR")
	if xfs == "" {
		t.Skip("requires SBOX_HARDWARE_DIR on an XFS project-quota volume")
	}
	data, e := os.MkdirTemp(xfs, "v3-deliverable-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(data)
	cfg := rt.ConfigFromEnv()
	cfg.StateDir = filepath.Join(data, "runtime")
	cfg.QuotaRegistry = filepath.Join(data, "projects")
	db, e := state.Open(filepath.Join(data, "state.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if e = db.BootOrchestration("", "", "", ""); e != nil {
		t.Fatal(e)
	}
	c := New(db, rt.New(cfg), data, "host", proxy.Config{})
	defer c.Close()
	id := state.ID()
	if e = db.Create(state.Task{ID: id, Role: "worker", State: "IDLE"}); e != nil {
		t.Fatal(e)
	}
	defer func() {
		if e := c.deleteTask(context.Background(), id); e != nil {
			t.Error(e)
		}
	}()
	workspace := c.workspace(id)
	if e = os.MkdirAll(workspace, 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(workspace, "result.txt"), []byte("saved bytes"), 0600); e != nil {
		t.Fatal(e)
	}
	d, e := c.saveDeliverable(id, "result.txt", state.Deliverable{ID: state.ID(), Kind: "log", Name: "result.txt", Created: state.Now()})
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Rename(workspace, workspace+".prior"); e != nil {
		t.Fatal(e)
	}
	if e = os.Mkdir(workspace, 0700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(workspace, "result.txt"), []byte("restored bytes"), 0600); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(filepath.Join(filepath.Dir(workspace), "deliverables", d.ID, "payload"))
	if e != nil || string(raw) != "saved bytes" {
		t.Fatal(string(raw), e)
	}
	saved, e := db.Deliverable(id, d.ID)
	if e != nil || saved.Hash != d.Hash || saved.Size != int64(len(raw)) {
		t.Fatal(saved, e)
	}
}
