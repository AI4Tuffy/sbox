package control

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"sbox/internal/state"
)

func (c *Core) StartOrchestration() error {
	table := c.Registry.Table()
	worker, _ := table.Lookup(table.Default(false))
	master, _ := table.Lookup(table.Default(true))
	if e := os.MkdirAll(c.workspace("master"), 0700); e != nil {
		return e
	}
	masterThinking := master.Profile.DefaultThinking
	if masterThinking == "high" || masterThinking == "xhigh" {
		masterThinking = "low"
	}
	if e := c.Store.BootOrchestration(worker.Profile.ID, master.Profile.ID, worker.Profile.DefaultThinking, masterThinking); e != nil {
		return e
	}
	deletions, e := c.Store.Deletions()
	if e != nil {
		return e
	}
	for _, id := range deletions {
		if e = c.finishDelete(c.ctx, id); e != nil {
			return e
		}
	}
	c.workers.Go(c.schedule)
	return nil
}
func (c *Core) dispatch(ctx context.Context, id, kind, msg string, files []string) (bool, error) {
	if kind != "prompt" || id == "master" {
		return false, c.messageWithFiles(ctx, id, kind, msg, files)
	}
	if strings.TrimSpace(msg) == "" || len(msg) > 1<<20 {
		return false, invalid("message must be 1 byte to 1 MiB")
	}
	t, e := c.Store.Get(id)
	if e != nil {
		return false, e
	}
	if len(files) > 0 {
		if _, e = c.promptImages(t, files); e != nil {
			return false, e
		}
	}
	q, queued, e := c.Store.Submit(state.QueuedMessage{ID: id, Text: msg, Attachments: files})
	if errors.Is(e, state.ErrAdmission) {
		return false, conflict(e.Error())
	}
	if e != nil || queued {
		return queued, e
	}
	return false, c.runClaim(ctx, q)
}
func (c *Core) runClaim(ctx context.Context, q state.QueuedMessage) error {
	err := c.admitMessage(ctx, q.ID, "prompt", q.Text, q.Attachments, q.Seq)
	if err != nil {
		return errors.Join(err, c.Store.FailClaim(q.ID, q.Seq, err))
	}
	return nil
}

// An active master consumes pending reports immediately after its current turn.
func masterWakeDeadline(first, now time.Time, running bool) time.Time {
	if running {
		return now
	}
	if first.IsZero() {
		return now.Add(1500 * time.Millisecond)
	}
	return first
}
func (c *Core) schedule() {
	var wakeAt, idleSince, retry time.Time
	var finish <-chan error
	for c.ctx.Err() == nil {
		changed := c.Store.Wait("*")
		cfg, err := c.Store.Settings()
		if err != nil {
			log.Printf("read scheduler settings: %v", err)
			return
		}
		for {
			q, ok, e := c.Store.Claim()
			if e != nil {
				log.Printf("claim queued prompt: %v", e)
				break
			}
			if !ok {
				break
			}
			c.workers.Go(func() {
				if e := c.runClaim(c.ctx, q); e != nil {
					c.event(q.ID, "runtime.error", textData(e.Error()))
				}
			})
		}
		if err = c.releaseReported(); err != nil {
			log.Printf("release reported task: %v", err)
		}
		t, e := c.Store.Get("master")
		if e != nil {
			log.Printf("read master: %v", e)
			return
		}
		pending, e := c.Store.PendingInbox()
		if e != nil {
			log.Printf("read master inbox: %v", e)
			return
		}
		now := time.Now()
		next := now.Add(24 * time.Hour)
		b := c.box("master")
		b.mu.Lock()
		hot := b.agent != nil
		busy := b.running || b.checkpointing || b.stopping != nil
		b.mu.Unlock()
		if pending == 0 {
			wakeAt = time.Time{}
		}
		if pending > 0 {
			idleSince = time.Time{}
			wakeAt = masterWakeDeadline(wakeAt, now, busy || t.State == "RUNNING")
			if !busy && finish == nil && (t.State == "IDLE" || t.State == "FAILED") {
				due := wakeAt
				if retry.After(due) {
					due = retry
				}
				if !due.After(now) {
					done := make(chan error, 1)
					finish = done
					c.workers.Go(func() { done <- c.deliverInbox() })
				} else {
					next = due
				}
			}
		} else if cfg.MasterIdle > 0 && hot && !busy && t.State == "IDLE" {
			if idleSince.IsZero() {
				idleSince = now
			}
			due := idleSince.Add(time.Duration(cfg.MasterIdle) * time.Second)
			if !due.After(now) {
				b.op.Lock()
				b.mu.Lock()
				idle := !b.running && !b.checkpointing && b.stopping == nil
				b.mu.Unlock()
				count, e := c.Store.PendingInbox()
				if e == nil && idle && count == 0 {
					e = c.release("master", b, false)
				}
				b.op.Unlock()
				if e != nil {
					log.Printf("release idle master: %v", e)
				}
				idleSince = time.Time{}
			} else {
				next = due
			}
		} else {
			idleSince = time.Time{}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return
		case <-changed:
		case <-timer.C:
		case err := <-finish:
			finish = nil
			if err != nil {
				log.Printf("deliver master inbox: %v", err)
				retry = time.Now().Add(15 * time.Second)
			} else {
				retry = time.Time{}
			}
		}
		timer.Stop()
	}
}
func (c *Core) deliverInbox() error {
	batch, items, e := c.Store.TakeInbox()
	if e != nil || len(items) == 0 {
		return e
	}
	data, e := json.Marshal(items)
	if e == nil {
		e = c.message(c.ctx, "master", "prompt", "[SYSTEM WAKEUP]\n"+string(data))
	}
	return errors.Join(e, c.Store.FinishInbox(batch, e == nil))
}
func (c *Core) releaseReported() error {
	ids, e := c.Store.ReleasePending()
	if e != nil {
		return e
	}
	for _, id := range ids {
		b := c.box(id)
		b.op.Lock()
		b.mu.Lock()
		idle := !b.running && b.stopping == nil && !b.checkpointing && len(b.jobs) == 0
		b.mu.Unlock()
		if idle {
			e = c.release(id, b, true)
			if e == nil {
				e = c.Store.ReportReleased(id)
			}
		}
		b.op.Unlock()
		if e != nil {
			return e
		}
	}
	return nil
}
func (c *Core) settings(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		v, e := c.Store.Settings()
		if e != nil {
			fail(w, e)
			return
		}
		jsonOut(w, 200, v)
		return
	}
	var in struct {
		Max     *int  `json:"max_concurrent_tasks"`
		Idle    *int  `json:"master_idle_timeout_sec"`
		Release *bool `json:"auto_release_on_report"`
	}
	if e := body(w, r, &in); e != nil {
		fail(w, e)
		return
	}
	if in.Max != nil && (*in.Max < 1 || *in.Max > 256) || in.Idle != nil && (*in.Idle < 0 || *in.Idle > 86400) {
		fail(w, invalid("invalid concurrency or idle timeout"))
		return
	}
	v, e := c.Store.ChangeSettings(in.Max, in.Idle, in.Release)
	if e != nil {
		fail(w, e)
		return
	}
	c.Store.Notify()
	jsonOut(w, 200, v)
}
func (c *Core) globalEvents(w http.ResponseWriter, r *http.Request) {
	after, e := integer(r, "since_seq", 0, 0, 1<<62)
	if e != nil {
		fail(w, e)
		return
	}
	ws, e := upgrade.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(time.Minute))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(time.Minute)) })
	ctx := watchPeer(r.Context(), ws, nil, nil)
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		wake := c.Store.Wait("*")
		rows, e := c.Store.GlobalEvents(after)
		if e != nil {
			return
		}
		if len(rows) > 0 {
			b, e := json.Marshal(rows)
			if e != nil || cwrite(ws, websocket.TextMessage, b) != nil {
				return
			}
			after = rows[len(rows)-1].Seq
			if len(rows) == 128 {
				continue
			}
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return
		case <-c.ctx.Done():
			return
		case <-heartbeat.C:
			if cwrite(ws, websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}
