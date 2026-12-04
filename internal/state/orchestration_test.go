package state

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentAdmissionAndDurableFIFO(t *testing.T) {
	db, e := Open(filepath.Join(t.TempDir(), "s.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if e = db.BootOrchestration("worker", "primary", "off", "off"); e != nil {
		t.Fatal(e)
	}
	max := 1
	if _, e = db.ChangeSettings(&max, nil, nil); e != nil {
		t.Fatal(e)
	}
	const count = 10
	out := make(chan QueuedMessage, count)
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		id := ID()
		if e = db.Create(Task{ID: id, Role: "worker", State: "IDLE", TokenLimit: 100}); e != nil {
			t.Fatal(e)
		}
		wg.Go(func() {
			q, _, e := db.Submit(QueuedMessage{ID: id, Text: id})
			if e != nil {
				t.Error(e)
				return
			}
			out <- q
		})
	}
	wg.Wait()
	close(out)
	held := 0
	for q := range out {
		ok, e := db.HasClaim(q.ID, q.Seq)
		if e != nil {
			t.Fatal(e)
		}
		if ok {
			held++
		}
	}
	if held != 1 {
		t.Fatalf("launched %d at concurrency 1", held)
	}
	if e = db.BootOrchestration("worker", "primary", "off", "off"); e != nil {
		t.Fatal(e)
	}
	var seq int64
	for i := 0; i < count; i++ {
		q, ok, e := db.Claim()
		if e != nil || !ok || q.Text != q.ID || q.Seq <= seq {
			t.Fatal(i, q, ok, e)
		}
		tState, e := db.Get(q.ID)
		if e != nil || tState.State != "QUEUED" {
			t.Fatalf("launching worker appeared complete: %s, %v", tState.State, e)
		}
		seq = q.Seq
		if e = db.RecordInput(q.ID, "prompt", map[string]string{"text": q.Text}, q.Seq); e != nil {
			t.Fatal(e)
		}
	}
}
func TestOnlyOwnedWorkerReportsEnterInbox(t *testing.T) {
	db, e := Open(filepath.Join(t.TempDir(), "s.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if e = db.BootOrchestration("default", "default", "off", "off"); e != nil {
		t.Fatal(e)
	}
	for _, parent := range []string{"master", "master", ""} {
		id := ID()
		if e = db.Create(Task{ID: id, Role: "worker", Parent: parent, State: "IDLE"}); e != nil {
			t.Fatal(e)
		}
		if e = db.PutBoard(id, Board{Phase: "Work", Steps: []Step{{"Check", "active"}}}); e != nil {
			t.Fatal(e)
		}
		if e = db.AddReport(id, Report{ID: ID(), Status: "success", Summary: "done", Created: Now()}); e != nil {
			t.Fatal(e)
		}
	}
	batch, items, e := db.TakeInbox()
	if e != nil || len(items) != 2 {
		t.Fatal(items, e)
	}
	for _, item := range items {
		if item.Kind != "worker.report" || !json.Valid(item.Payload) {
			t.Fatal(item)
		}
	}
	if e = db.FinishInbox(batch, true); e != nil {
		t.Fatal(e)
	}
	if n, e := db.PendingInbox(); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	ev, e := db.GlobalEvents(0)
	if e != nil || ev[len(ev)-1].Kind != "master.unread" {
		t.Fatal(ev, e)
	}
}
