package state

import (
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestReservationSurvivesCrashAndSerializesConcurrentRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	task := Task{ID: "one", State: "RUNNING", Budget: 0.05}
	if e = s.Create(task); e != nil {
		t.Fatal(e)
	}
	var successes atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := s.Reserve("one", 10_000_000)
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
	if e != nil || len(events) != 6 {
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
	if e != nil || v.Held != 0 || v.Spent != .05 || v.State != "FAILED" {
		t.Fatalf("%+v %v", v, e)
	}
}
