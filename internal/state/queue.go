package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type QueuedMessage struct {
	ID          string
	Seq         int64
	Text        string   `json:"text"`
	Attachments []string `json:"attachment_ids,omitempty"`
	Prior       string   `json:"prior"`
}

var ErrAdmission = errors.New("task cannot accept this prompt")

func slots(tx *sql.Tx) (bool, error) {
	var yes bool
	err := tx.QueryRow(`SELECT (
 SELECT count(*) FROM tasks WHERE id<>'master' AND json_extract(body,'$.state') IN ('RUNNING','INTERRUPTING')
 )+(SELECT count(*) FROM queued_prompts q JOIN tasks t ON t.id=q.task_id WHERE q.claimed=1 AND json_extract(t.body,'$.state') NOT IN ('RUNNING','INTERRUPTING'))
 <(SELECT max_concurrent_tasks FROM settings WHERE id=1)`).Scan(&yes)
	return yes, err
}
func (s *Store) Submit(q QueuedMessage) (QueuedMessage, bool, error) {
	queued := false
	err := s.transaction(q.ID, true, func(tx *sql.Tx) error {
		t, e := get(tx, q.ID)
		if e != nil {
			return e
		}
		if t.Exhausted() || t.State == "PAUSED" {
			return ErrBudget
		}
		if t.Role == "master" || t.State != "IDLE" && t.State != "FAILED" {
			return ErrAdmission
		}
		q.Prior = t.State
		var occupied, waiting bool
		if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM queued_prompts WHERE task_id=? UNION ALL SELECT 1 FROM task_deletions WHERE task_id=?), EXISTS(SELECT 1 FROM queued_prompts WHERE claimed=0)", q.ID, q.ID).Scan(&occupied, &waiting); e != nil {
			return e
		}
		if occupied {
			return ErrAdmission
		}
		free, e := slots(tx)
		if e != nil {
			return e
		}
		queued = !free || waiting
		payload, e := json.Marshal(q)
		if e != nil {
			return e
		}
		res, e := tx.Exec("INSERT INTO queued_prompts(task_id,body,claimed) VALUES(?,?,?)", q.ID, payload, !queued)
		if e != nil {
			return e
		}
		q.Seq, e = res.LastInsertId()
		if e != nil {
			return e
		}
		if queued {
			t.State = "QUEUED"
			if e = save(tx, t); e != nil {
				return e
			}
			return emit(tx, t.ID, "task.state", t)
		}
		return nil
	})
	return q, queued, err
}
func (s *Store) Claim() (QueuedMessage, bool, error) {
	var q QueuedMessage
	tx, e := s.db.Begin()
	if e != nil {
		return q, false, e
	}
	defer tx.Rollback()
	ready, e := slots(tx)
	if e != nil || !ready {
		return q, false, e
	}
	var seq int64
	var raw []byte
	var id string
	e = tx.QueryRow("SELECT seq,task_id,body FROM queued_prompts WHERE claimed=0 ORDER BY seq LIMIT 1").Scan(&seq, &id, &raw)
	if errors.Is(e, sql.ErrNoRows) {
		return q, false, nil
	}
	if e != nil {
		return q, false, e
	}
	if e = json.Unmarshal(raw, &q); e != nil {
		return q, false, e
	}
	q.ID, q.Seq = id, seq
	if _, e = tx.Exec("UPDATE queued_prompts SET claimed=1 WHERE seq=?", seq); e != nil {
		return q, false, e
	}
	e = tx.Commit()
	return q, e == nil, e
}
func (s *Store) HasClaim(id string, seq int64) (bool, error) {
	var yes bool
	e := s.reader.QueryRow("SELECT EXISTS(SELECT 1 FROM queued_prompts WHERE task_id=? AND seq=? AND claimed=1)", id, seq).Scan(&yes)
	return yes, e
}
func (s *Store) FailClaim(id string, seq int64, cause error) error {
	return s.transaction(id, true, func(tx *sql.Tx) error {
		res, e := tx.Exec("DELETE FROM queued_prompts WHERE task_id=? AND seq=?", id, seq)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil || n == 0 {
			return e
		}
		t, e := get(tx, id)
		if e != nil {
			return e
		}
		if t.State != "QUEUED" {
			return nil
		}
		if e = emit(tx, id, "runtime.error", map[string]string{"text": cause.Error()}); e != nil {
			return e
		}
		t.State = "FAILED"
		if e = save(tx, t); e != nil {
			return e
		}
		return emit(tx, id, "task.state", t)
	})
}
func (s *Store) RecordInput(id, kind string, body any, claim int64) error {
	return s.transaction(id, false, func(tx *sql.Tx) error {
		if claim != 0 {
			r, e := tx.Exec("DELETE FROM queued_prompts WHERE task_id=? AND seq=? AND claimed=1", id, claim)
			if e != nil {
				return e
			}
			n, e := r.RowsAffected()
			if e != nil {
				return e
			}
			if n != 1 {
				return ErrAdmission
			}
		}
		return emit(tx, id, "user."+kind, body)
	})
}
func (s *Store) CancelQueue(id string, pause bool) (bool, error) {
	var cancelled bool
	err := s.transaction(id, true, func(tx *sql.Tx) error {
		result, e := tx.Exec("DELETE FROM queued_prompts WHERE task_id=?", id)
		if e != nil {
			return e
		}
		n, e := result.RowsAffected()
		if e != nil || n == 0 {
			return e
		}
		t, e := get(tx, id)
		if e != nil {
			return e
		}
		if t.State == "QUEUED" {
			t.State = "IDLE"
			if pause {
				t.State = "PAUSED"
			}
			if e = save(tx, t); e != nil {
				return e
			}
			if e = emit(tx, id, "task.state", t); e != nil {
				return e
			}
			cancelled = true
		}
		return nil
	})
	return cancelled, err
}
func (s *Store) Notify() { s.signal("*") }
func (s *Store) BootOrchestration(model, masterModel, level, masterLevel string) error {
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`UPDATE tasks SET body=json_set(body,'$.role','worker','$.model_id',COALESCE(json_extract(body,'$.model_id'),?), '$.thinking_level',COALESCE(json_extract(body,'$.thinking_level'),?)) WHERE id<>'master' AND (json_extract(body,'$.role') IS NULL OR json_extract(body,'$.role')='')`, model, level); e != nil {
		return e
	}
	var settingsSQL string
	if e = tx.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='settings'").Scan(&settingsSQL); e == nil && strings.Contains(settingsSQL, "BETWEEN 1 AND 86400") {
		if _, e = tx.Exec(`CREATE TABLE settings_new (
 id INTEGER PRIMARY KEY CHECK(id=1), max_concurrent_tasks INTEGER NOT NULL CHECK(max_concurrent_tasks BETWEEN 1 AND 256),
 master_idle_timeout_sec INTEGER NOT NULL CHECK(master_idle_timeout_sec BETWEEN 0 AND 86400),
 auto_release_on_report INTEGER NOT NULL
);
INSERT INTO settings_new SELECT id,max_concurrent_tasks,master_idle_timeout_sec,auto_release_on_report FROM settings;
DROP TABLE settings;
ALTER TABLE settings_new RENAME TO settings;`); e != nil {
			return e
		}
	}
	t := Task{ID: "master", Name: "漏洞复现总控", Role: "master", Engine: "pi", Network: "offline", State: "IDLE", ModelID: masterModel, ThinkingLevel: masterLevel, TokenLimit: 0, Nodes: []Node{}}
	b, e := json.Marshal(t)
	if e != nil {
		return e
	}
	r, e := tx.Exec("INSERT OR IGNORE INTO tasks(id,body) VALUES(?,?)", t.ID, b)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if e != nil {
		return e
	}
	if n > 0 {
		if e = emit(tx, "master", "task.created", t); e != nil {
			return e
		}
	}
	if _, e = tx.Exec(`UPDATE tasks SET body=json_remove(json_set(CAST(body AS TEXT),'$.token_limit',0,'$.budget_usd',0,'$.state',CASE WHEN json_extract(body,'$.state')='PAUSED' THEN 'IDLE' ELSE json_extract(body,'$.state') END),'$.blocked_reservation') WHERE id='master'`); e != nil {
		return e
	}
	if _, e = tx.Exec(`UPDATE tasks SET body=json_set(body,'$.state','QUEUED') WHERE id IN(SELECT task_id FROM queued_prompts WHERE claimed=1);UPDATE queued_prompts SET claimed=0; UPDATE master_inbox SET batch=NULL WHERE consumed_at IS NULL`); e != nil {
		return e
	}
	if e = tx.Commit(); e == nil {
		s.generation.Add(1)
	}
	return e
}

type InboxItem struct {
	ID      int64           `json:"id"`
	Task    string          `json:"task_id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

func (s *Store) PendingInbox() (int, error) {
	var n int
	e := s.reader.QueryRow("SELECT count(*) FROM master_inbox WHERE consumed_at IS NULL").Scan(&n)
	return n, e
}
func (s *Store) TakeInbox() (string, []InboxItem, error) {
	tx, e := s.db.Begin()
	if e != nil {
		return "", nil, e
	}
	defer tx.Rollback()
	batch := ID()
	rows, e := tx.Query("SELECT id,task_id,kind,payload FROM master_inbox WHERE consumed_at IS NULL AND batch IS NULL ORDER BY id")
	if e != nil {
		return "", nil, e
	}
	out := []InboxItem{}
	size := 0
	for rows.Next() {
		var item InboxItem
		var payload []byte
		if e = rows.Scan(&item.ID, &item.Task, &item.Kind, &payload); e != nil {
			rows.Close()
			return "", nil, e
		}
		item.Payload = payload
		size += len(item.Payload) + 256
		if size > 768<<10 {
			break
		}
		out = append(out, item)
	}
	e = errors.Join(rows.Err(), rows.Close())
	if e != nil || len(out) == 0 {
		return "", nil, e
	}
	if _, e = tx.Exec("UPDATE master_inbox SET batch=? WHERE id<=? AND batch IS NULL AND consumed_at IS NULL", batch, out[len(out)-1].ID); e != nil {
		return "", nil, e
	}
	return batch, out, tx.Commit()
}
func (s *Store) FinishInbox(batch string, delivered bool) error {
	var done any
	if delivered {
		done = Now()
	}
	err := s.transaction("master", false, func(tx *sql.Tx) error {
		if _, e := tx.Exec("UPDATE master_inbox SET consumed_at=?,batch=NULL WHERE batch=?", done, batch); e != nil {
			return e
		}
		if !delivered {
			return nil
		}
		var count int
		if e := tx.QueryRow("SELECT count(*) FROM master_inbox WHERE consumed_at IS NULL").Scan(&count); e != nil {
			return e
		}
		return emit(tx, "master", "master.unread", map[string]int{"count": count})
	})
	if err == nil {
		s.Notify()
	}
	return err
}
func (s *Store) GlobalEvents(after int64) ([]Event, error) {
	rows, e := s.reader.Query("SELECT seq,task,kind,at,data FROM events WHERE seq>? AND kind IN ('task.created','task.updated','task.state','task.deleted','board.updated','master.unread','worker.report','deliverable.saved') ORDER BY seq LIMIT 128", after)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var ev Event
		var payload []byte
		if e = rows.Scan(&ev.Seq, &ev.TaskID, &ev.Kind, &ev.At, &payload); e != nil {
			return nil, e
		}
		ev.Data = payload
		out = append(out, ev)
	}
	return out, rows.Err()
}
