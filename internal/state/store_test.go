package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReservationSurvivesCrashAndSerializesConcurrentRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	task := Task{ID: "one", State: "RUNNING", Budget: 0.05, TokenLimit: 500}
	if e = s.Create(task); e != nil {
		t.Fatal(e)
	}
	var successes atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := s.Reserve("one", Usage{Tokens: 100, NUSD: 10_000_000})
			if e == nil {
				successes.Add(1)
			} else if !errors.Is(e, ErrBudget) {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 5 {
		t.Fatal(successes.Load())
	}
	events, e := s.Events("one", 0)
	if e != nil || len(events) != 7 {
		t.Fatalf("events=%d err=%v", len(events), e)
	}
	for i := 1; i < len(events); i++ {
		if events[i].Seq <= events[i-1].Seq {
			t.Fatal("event order")
		}
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.Recover(); e != nil {
		t.Fatal(e)
	}
	v, e := s.Get("one")
	if e != nil || v.Blocked == nil || *v.Blocked != (Reservation{Tokens: 100, USD: .01}) || v.Held != 0 || v.Spent != .05 || v.HeldTokens != 0 || v.UsedTokens != 0 || v.EstimatedTokens != 500 || v.State != "PAUSED" {
		t.Fatalf("%+v %v", v, e)
	}
}

func TestLegacyTaskTokenMigrationAndConcurrentUnpricedLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO tasks VALUES('old', '{"id":"old","state":"RUNNING","budget_usd":2,"spent_usd":0.25}')`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	task, err := s.Get("old")
	if err != nil || task.TokenLimit != DefaultTokenLimit || task.Spent != .25 || task.UsedTokens != 0 {
		t.Fatal(task, err)
	}
	if err := s.Create(Task{ID: "new", State: "RUNNING", TokenLimit: 100}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Reserve("new", Usage{Tokens: 25}); err == nil {
				accepted.Add(1)
			} else if !errors.Is(err, ErrBudget) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	task, err = s.Get("new")
	if err != nil || accepted.Load() != 4 || task.HeldTokens != 100 || task.Spent != 0 {
		t.Fatal(accepted.Load(), task, err)
	}
}

func TestBatchCommitsAndWakesOnce(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Create(Task{ID: "task"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("CREATE TRIGGER invalid_event BEFORE INSERT ON events WHEN NEW.kind='reject' BEGIN SELECT RAISE(ABORT,'fixture error'); END;"); err != nil {
		t.Fatal(err)
	}
	wake := s.Wait("task")
	batch := []PendingEvent{{Kind: "agent.raw", Data: []byte(`{"text":"first"}`)}, {Kind: "reject", Data: []byte("null")}}
	if err := s.AppendBatch("task", batch); err == nil {
		t.Fatal("partial batch committed")
	}
	select {
	case <-wake:
		t.Fatal("partial transaction woke reader")
	default:
	}
	batch[1].Kind = "agent.end"
	if err := s.AppendBatch("task", batch); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("reader missed commit")
	}
	ev, err := s.Events("task", 0)
	if err != nil || len(ev) != 3 || ev[1].Kind != "agent.raw" || ev[2].Kind != "agent.end" {
		t.Fatal(ev, err)
	}
}

func BenchmarkPersistBurst(b *testing.B) {
	for _, name := range []string{"individual", "batch64"} {
		b.Run(name, func(b *testing.B) {
			s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close()
			if err = s.Create(Task{ID: "task"}); err != nil {
				b.Fatal(err)
			}
			batch := make([]PendingEvent, 64)
			for i := range batch {
				batch[i] = PendingEvent{Kind: "agent.raw", Data: []byte(`{"type":"text_delta","delta":"token"}`)}
			}
			b.ResetTimer()
			for range b.N {
				if name == "individual" {
					for _, ev := range batch {
						if err := s.Append("task", ev.Kind, ev.Data); err != nil {
							b.Fatal(err)
						}
					}
				} else if err := s.AppendBatch("task", batch); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.N*len(batch))/b.Elapsed().Seconds(), "events/s")
		})
	}
}

func TestReplayPagesPreserveLargeEventsAndExactBoundary(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Create(Task{ID: "task"}); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{300 << 10, 300 << 10, 600 << 10, 1, 1} {
		data := strings.Repeat("a", size)
		if err = s.Append("task", "message", data); err != nil {
			t.Fatal(err)
		}
	}
	var cursor int64
	for i, want := range []int{2, 1, 1, 2} {
		items, more, err := s.EventPage("task", cursor)
		if err != nil || len(items) != want || more != (i != 3) {
			t.Fatal(i, want, len(items), more, err)
		}
		for _, v := range items {
			if v.Seq != cursor+1 {
				t.Fatal("missing event")
			}
			cursor = v.Seq
		}
	}
}

func TestUpgradeExistingWALPreservesBillingAndSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "previous.db")
	legacy, err := sql.Open("sqlite3", path+"?_journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	const schema = `CREATE TABLE tasks(id TEXT PRIMARY KEY,body BLOB NOT NULL);
CREATE TABLE events(seq INTEGER PRIMARY KEY AUTOINCREMENT, task TEXT NOT NULL REFERENCES tasks(id), kind TEXT NOT NULL, at TEXT NOT NULL, data BLOB NOT NULL);
CREATE INDEX task_seq ON events(task,seq);
CREATE TABLE snapshots(id TEXT PRIMARY KEY,task TEXT NOT NULL REFERENCES tasks(id),body BLOB NOT NULL);
INSERT INTO tasks VALUES('legacy','{"id":"legacy","name":"Upgrade","state":"RUNNING","budget_usd":0.05,"spent_usd":0.02,"reserved_usd":0.01,"snapshot_id":"saved","nodes":[]}');
INSERT INTO events VALUES(41,'legacy','user.prompt','2026-01-01','{"text":"keep me"}');
INSERT INTO snapshots VALUES('saved','legacy','{"id":"saved","tag":"baseline"}');`
	if _, err = legacy.Exec(schema); err != nil {
		t.Fatal(err)
	}
	defer legacy.Close() // The old connection keeps a real WAL present during migration.
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Recover(); err != nil {
		t.Fatal(err)
	}
	v, err := s.Get("legacy")
	if err != nil || v.Spent != .03 || v.Held != 0 || v.State != "FAILED" || v.Branch != "saved" {
		t.Fatal(v, err)
	}
	ev, err := s.Events("legacy", 40)
	if err != nil || len(ev) != 2 || ev[0].Seq != 41 || ev[1].Seq != 42 {
		t.Fatal(ev, err)
	}
	ss, err := s.Snapshots("legacy")
	if err != nil || len(ss) != 1 || ss[0].Tag != "baseline" {
		t.Fatal(ss, err)
	}
	if err = s.RevokeSession("fixture", time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
}

func TestTaskIndexReflectsCommittedLimitsAndSurvivesReplay(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Create(Task{ID: "first", State: "RUNNING"}); err != nil {
		t.Fatal(err)
	}
	before, err := db.TaskIndexJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Append("first", "agent.raw", "text"); err != nil {
		t.Fatal(err)
	}
	same, err := db.TaskIndexJSON()
	if err != nil || &same[0] != &before[0] {
		t.Fatal("raw replay invalidated the index", err)
	}
	if err = db.Reserve("first", Usage{Tokens: 300}); err != nil {
		t.Fatal(err)
	}
	held, err := db.TaskIndexJSON()
	if err != nil || !strings.Contains(string(held), `"reserved_tokens":300`) {
		t.Fatal(string(held), err)
	}
	if err = db.FinishCharge("first", Usage{Tokens: 300}, Usage{Tokens: 200}, "", Usage{}); err != nil {
		t.Fatal(err)
	}
	after, err := db.TaskIndexJSON()
	if err != nil || !strings.Contains(string(after), `"used_tokens":200`) || strings.Contains(string(after), "reserved_tokens") {
		t.Fatal(string(after), err)
	}
	if strings.Contains(string(before), "reserved_tokens") || strings.Contains(string(before), `"used_tokens":200`) {
		t.Fatal("published index changed in place")
	}
}

func TestNodeFailureCommitsDiagnosticsAndStateTogether(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	task := Task{ID: "failure", State: "RUNNING", Nodes: []Node{{Name: "worker", State: "READY"}, {Name: "peer", State: "READY"}}}
	if err := s.Create(task); err != nil {
		t.Fatal(err)
	}
	// A serialization error occurs after saving the failed node in the tx.
	if err := s.RecordNodeFailure(task.ID, "worker", true, make(chan int)); err == nil {
		t.Fatal("invalid diagnostic committed")
	}
	before, err := s.Get(task.ID)
	if err != nil || before.Nodes[0].State != "READY" {
		t.Fatal(before, err)
	}
	if err := s.RecordNodeFailure(task.ID, "worker", true, "oom"); err != nil {
		t.Fatal(err)
	}
	after, err := s.Get(task.ID)
	if err != nil || after.Nodes[0].State != "FAILED" || after.Nodes[1].State != "READY" || after.State != "RUNNING" {
		t.Fatal(after, err)
	}
	events, err := s.Events(task.ID, 0)
	if err != nil || len(events) != 3 || events[1].Kind != "runtime.error" || events[2].Kind != "task.state" {
		t.Fatal(events, err)
	}
}

func TestRejectedReservationClosesAdmissionBeforeAsynchronousPause(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "admission.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Create(Task{ID: "task", State: "RUNNING", TokenLimit: 50}); err != nil {
		t.Fatal(err)
	}
	for _, tokens := range []int64{100, 1, 200} {
		if err := s.Reserve("task", Usage{Tokens: tokens}); !errors.Is(err, ErrBudget) {
			t.Fatalf("reserve %d after denial: %v", tokens, err)
		}
	}
	if err := s.Recover(); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("task")
	if err != nil || got.Blocked == nil || got.Blocked.Tokens != 100 || got.HeldTokens != 0 || got.State != "PAUSED" {
		t.Fatalf("lost the original reservation after restart: %+v %v", got, err)
	}
}

func TestTaskStatusTracksCommittedBudgetsAndDistinctIDs(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "status.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ids []string
	for i := 0; i < 48; i++ {
		id := fmt.Sprintf("status-%d", i)
		ids = append(ids, id)
		if err := s.Create(Task{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string, tokens int64) {
		t.Helper()
		raw, err := s.TaskJSON(id)
		var task Task
		if err != nil || json.Unmarshal(raw, &task) != nil || task.ID != id || task.UsedTokens != tokens {
			t.Fatalf("unexpected committed status for %s: %q, %v", id, raw, err)
		}
	}
	for _, id := range ids {
		check(id, 0)
	}
	if err := s.Update(ids[0], "test.usage", func(task *Task) error { task.UsedTokens = 123; return nil }); err != nil {
		t.Fatal(err)
	}
	check(ids[0], 123)
	for _, id := range ids[1:] {
		check(id, 0)
	}
	check(ids[0], 123)
	if _, err := s.TaskJSON("missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing task: %v", err)
	}
}
