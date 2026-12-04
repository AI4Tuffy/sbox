package state

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
)

//go:embed migrations/003-orchestration.sql
var workSchema string

type Settings struct {
	MaxConcurrent int  `json:"max_concurrent_tasks"`
	MasterIdle    int  `json:"master_idle_timeout_sec"`
	AutoRelease   bool `json:"auto_release_on_report"`
}

func (s *Store) Settings() (Settings, error) {
	var v Settings
	e := s.reader.QueryRow("SELECT max_concurrent_tasks,master_idle_timeout_sec,auto_release_on_report FROM settings WHERE id=1").Scan(&v.MaxConcurrent, &v.MasterIdle, &v.AutoRelease)
	return v, e
}
func (s *Store) ChangeSettings(max, idle *int, release *bool) (Settings, error) {
	var v Settings
	e := s.db.QueryRow("UPDATE settings SET max_concurrent_tasks=COALESCE(?,max_concurrent_tasks), master_idle_timeout_sec=COALESCE(?,master_idle_timeout_sec), auto_release_on_report=COALESCE(?,auto_release_on_report) WHERE id=1 RETURNING max_concurrent_tasks,master_idle_timeout_sec,auto_release_on_report", max, idle, release).Scan(&v.MaxConcurrent, &v.MasterIdle, &v.AutoRelease)
	return v, e
}

type Step struct {
	Title  string `json:"title"`
	Status string `json:"status"`
}
type Board struct {
	Phase   string `json:"phase"`
	Current string `json:"current"`
	Steps   []Step `json:"steps"`
	Updated string `json:"updated_at"`
}

func (s *Store) Board(id string) (Board, error) {
	v := Board{Steps: []Step{}}
	var raw []byte
	e := s.reader.QueryRow("SELECT phase,current,steps_json,updated_at FROM task_boards WHERE task_id=?", id).Scan(&v.Phase, &v.Current, &raw, &v.Updated)
	if errors.Is(e, sql.ErrNoRows) {
		return v, nil
	}
	if e == nil {
		e = json.Unmarshal(raw, &v.Steps)
	}
	if v.Steps == nil {
		v.Steps = []Step{}
	}
	return v, e
}
func (s *Store) PutBoard(id string, b Board) error {
	b.Updated = Now()
	raw, e := json.Marshal(b.Steps)
	if e != nil {
		return e
	}
	return s.transaction(id, false, func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO task_boards VALUES(?,?,?,?,?) ON CONFLICT(task_id) DO UPDATE SET phase=excluded.phase,current=excluded.current,steps_json=excluded.steps_json,updated_at=excluded.updated_at", id, b.Phase, b.Current, raw, b.Updated); e != nil {
			return e
		}
		return emit(tx, id, "board.updated", b)
	})
}

type Deliverable struct {
	ID      string `json:"deliverable_id"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Hash    string `json:"sha256"`
	Size    int64  `json:"size_bytes"`
	Created string `json:"created_at"`
}

const deliverableCols = "id,kind,name,summary,sha256,size_bytes,created_at"

func (d *Deliverable) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&d.ID, &d.Kind, &d.Name, &d.Summary, &d.Hash, &d.Size, &d.Created)
}
func (s *Store) Deliverable(task, id string) (Deliverable, error) {
	var d Deliverable
	e := d.scan(s.reader.QueryRow("SELECT "+deliverableCols+" FROM task_deliverables WHERE task_id=? AND id=?", task, id))
	return d, e
}
func (s *Store) Deliverables(task string) ([]Deliverable, error) {
	rows, e := s.reader.Query("SELECT "+deliverableCols+" FROM task_deliverables WHERE task_id=? ORDER BY rowid", task)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Deliverable{}
	for rows.Next() {
		var d Deliverable
		if e = d.scan(rows); e != nil {
			return nil, e
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
func (s *Store) AddDeliverable(task string, d Deliverable) error {
	return s.transaction(task, false, func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO task_deliverables(id,task_id,kind,name,summary,sha256,size_bytes,created_at) VALUES(?,?,?,?,?,?,?,?)", d.ID, task, d.Kind, d.Name, d.Summary, d.Hash, d.Size, d.Created); e != nil {
			return e
		}
		return emit(tx, task, "deliverable.saved", d)
	})
}

type Report struct {
	ID      string   `json:"id"`
	Status  string   `json:"status"`
	Summary string   `json:"summary"`
	IDs     []string `json:"deliverable_ids"`
	Created string   `json:"created_at"`
}

var ErrInvalidDeliverable = errors.New("invalid deliverable ID")

func (s *Store) AddReport(task string, r Report) error {
	ids, e := json.Marshal(r.IDs)
	if e != nil {
		return e
	}
	return s.transaction(task, false, func(tx *sql.Tx) error {
		t, e := get(tx, task)
		if e != nil {
			return e
		}
		for _, id := range r.IDs {
			var one int
			if e = tx.QueryRow("SELECT 1 FROM task_deliverables WHERE task_id=? AND id=?", task, id).Scan(&one); e != nil {
				if errors.Is(e, sql.ErrNoRows) {
					return ErrInvalidDeliverable
				}
				return e
			}
		}
		if _, e = tx.Exec("INSERT INTO task_reports VALUES(?,?,?,?,?,?,(SELECT auto_release_on_report FROM settings WHERE id=1))", r.ID, task, r.Status, r.Summary, ids, r.Created); e != nil {
			return e
		}
		if t.Parent == "master" {
			b, e := json.Marshal(r)
			if e != nil {
				return e
			}
			if _, e = tx.Exec("INSERT INTO master_inbox(task_id,kind,payload,created_at) VALUES(?,?,?,?)", task, "worker.report", b, r.Created); e != nil {
				return e
			}
			var count int
			if e = tx.QueryRow("SELECT count(*) FROM master_inbox WHERE consumed_at IS NULL").Scan(&count); e != nil {
				return e
			}
			if e = emit(tx, "master", "master.unread", map[string]int{"count": count}); e != nil {
				return e
			}
		}
		return emit(tx, task, "worker.report", r)
	})
}
func (s *Store) Reports(task string) ([]Report, error) {
	rows, e := s.reader.Query("SELECT id,status,summary,deliverable_ids_json,created_at FROM task_reports WHERE task_id=? ORDER BY rowid", task)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Report{}
	for rows.Next() {
		var r Report
		var raw []byte
		if e = rows.Scan(&r.ID, &r.Status, &r.Summary, &raw, &r.Created); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(raw, &r.IDs); e != nil {
			return nil, e
		}
		if r.IDs == nil {
			r.IDs = []string{}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ReleasePending() ([]string, error) {
	return s.snapshotIDs("SELECT DISTINCT task_id FROM task_reports WHERE release_pending=1")
}
func (s *Store) ReportReleased(id string) error {
	_, e := s.db.Exec("UPDATE task_reports SET release_pending=0 WHERE task_id=? AND release_pending=1", id)
	return e
}

// WorkbenchIndex reads the initial sidebar and replay cursor from the same WAL snapshot.
func (s *Store) WorkbenchIndex() (map[string]any, error) {
	tx, e := s.reader.Begin()
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	var seq int64
	var unread int
	if e = tx.QueryRow("SELECT coalesce(max(seq),0),(SELECT count(*) FROM master_inbox WHERE consumed_at IS NULL) FROM events").Scan(&seq, &unread); e != nil {
		return nil, e
	}
	rows, e := tx.Query("SELECT task_id,phase,current,steps_json,updated_at FROM task_boards")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	boards := map[string]Board{}
	for rows.Next() {
		var id string
		var b Board
		var raw []byte
		if e = rows.Scan(&id, &b.Phase, &b.Current, &raw, &b.Updated); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(raw, &b.Steps); e != nil {
			return nil, e
		}
		if b.Steps == nil {
			b.Steps = []Step{}
		}
		boards[id] = b
	}
	return map[string]any{"seq": seq, "unread": unread, "boards": boards}, rows.Err()
}
