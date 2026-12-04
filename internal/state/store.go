// Package state persists each transition together with its replayable event.
package state

import (
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

type Node struct {
	KernelProfile  string `json:"kernel_profile,omitempty"`
	SourceReadOnly bool   `json:"source_read_only,omitempty"`
	Name           string `json:"name"`
	Level          string `json:"level"`
	State          string `json:"state"`
	PSS            *int64 `json:"pss_bytes,omitempty"`
}
type Reservation struct {
	Tokens int64   `json:"tokens"`
	USD    float64 `json:"usd,omitempty"`
}
type Task struct {
	Role            string       `json:"role"`
	Parent          string       `json:"parent_task_id,omitempty"`
	ModelID         string       `json:"model_id,omitempty"`
	ThinkingLevel   string       `json:"thinking_level,omitempty"`
	Blocked         *Reservation `json:"blocked_reservation,omitempty"`
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	State           string       `json:"state"`
	Engine          string       `json:"engine"`
	Network         string       `json:"network"`
	Budget          float64      `json:"budget_usd,omitempty"`
	Spent           float64      `json:"spent_usd,omitempty"`
	Held            float64      `json:"reserved_usd,omitempty"`
	TokenLimit      int64        `json:"token_limit"`
	UsedTokens      int64        `json:"used_tokens"`
	HeldTokens      int64        `json:"reserved_tokens,omitempty"`
	EstimatedTokens int64        `json:"estimated_tokens,omitempty"`
	Nodes           []Node       `json:"nodes"`
	Branch          string       `json:"snapshot_id,omitempty"`
}
type PendingEvent struct {
	Kind string
	Data json.RawMessage
}
type Event struct {
	Seq    int64           `json:"seq"`
	TaskID string          `json:"task_id"`
	Kind   string          `json:"kind"`
	At     string          `json:"at"`
	Data   json.RawMessage `json:"data"`
}
type Snapshot struct {
	Leaf    string `json:"session_node_id,omitempty"`
	ID      string `json:"id"`
	Tag     string `json:"tag"`
	At      string `json:"at"`
	Session string `json:"session_path"`
	Parent  string `json:"parent_id,omitempty"`
}

func ID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func Now() string             { return time.Now().UTC().Format(time.RFC3339Nano) }
func units(v float64) int64   { return int64(math.Round(v * 1e9)) }
func dollars(v int64) float64 { return float64(v) / 1e9 }

var ErrTaskInactive = errors.New("task is not running")
var ErrBudget = errors.New("SBOX_BUDGET_EXCEEDED")

const DefaultTokenLimit int64 = 1_000_000
const MaxTokenLimit int64 = 1_000_000_000_000

func (t Task) IsMaster() bool        { return t.ID == "master" || t.Role == "master" }
func (t Task) UnlimitedBudget() bool { return t.IsMaster() || (t.TokenLimit == 0 && t.Budget == 0) }
func (t Task) AccountedTokens() int64 { return t.UsedTokens + t.EstimatedTokens }
func (t Task) Exhausted() bool {
	if t.IsMaster() {
		return false
	}
	return (t.TokenLimit > 0 && t.AccountedTokens() >= t.TokenLimit) || (t.Budget > 0 && units(t.Spent) >= units(t.Budget))
}

//go:embed migrations/001-task-token-limit.sql
var migrateTokenLimit string

type taskIndex struct {
	generation uint64
	body       []byte
}

type taskDocument struct {
	generation uint64
	id         string
	body       []byte
}

var statusHash = maphash.MakeSeed()

type Store struct {
	status       [16]atomic.Pointer[taskDocument]
	sessions     browserSessions
	indexMu      sync.Mutex
	generation   atomic.Uint64
	index        atomic.Pointer[taskIndex]
	inserts      [3]*sql.Stmt
	streamInsert *sql.Stmt
	db           *sql.DB
	reader       *sql.DB
	mu           sync.Mutex
	wake         map[string]chan struct{}
}

func Open(path string) (*Store, error) {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=1&_synchronous=FULL&_txlock=immediate"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Keep the single writer and checkpoint its WAL at a bounded page count.
	_, err = db.Exec(`PRAGMA wal_autocheckpoint=64;
 CREATE TABLE IF NOT EXISTS tasks(id TEXT PRIMARY KEY, body BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY AUTOINCREMENT, task TEXT NOT NULL REFERENCES tasks(id), kind TEXT NOT NULL, at TEXT NOT NULL, data BLOB NOT NULL);
 CREATE INDEX IF NOT EXISTS task_seq ON events(task,seq);
 DROP INDEX IF EXISTS telemetry_age;
 CREATE TABLE IF NOT EXISTS revoked_sessions(digest BLOB PRIMARY KEY, expires INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS retired_snapshots(task TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(task,id));
 CREATE TABLE IF NOT EXISTS snapshots(id TEXT PRIMARY KEY, task TEXT NOT NULL REFERENCES tasks(id), body BLOB NOT NULL);
 CREATE TABLE IF NOT EXISTS restore_commits(task TEXT PRIMARY KEY REFERENCES tasks(id), operation TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS pi_active_sessions(task TEXT PRIMARY KEY REFERENCES tasks(id), file TEXT NOT NULL);
 `)
	if err != nil {
		db.Close()
		return nil, err
	}
	store := &Store{db: db, wake: map[string]chan struct{}{}}
	for i, size := range []int{1, 8, 64} {
		// Share the task and commit timestamp parameters across all rows.
		var query strings.Builder
		query.WriteString("INSERT INTO events(task,kind,at,data) VALUES")
		for row := range size {
			if row != 0 {
				query.WriteByte(',')
			}
			fmt.Fprintf(&query, "(?1,?%d,?2,?%d)", 3+row*2, 4+row*2)
		}
		store.inserts[i], err = db.Prepare(query.String())
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	// The agent reader drains at most 64 frames. Token bursts normally
	// share one event type; bind it once across the whole sqlite3_step.
	var streamSQL strings.Builder
	streamSQL.WriteString("INSERT INTO events(task,kind,at,data) VALUES")
	for row := range 64 {
		if row != 0 {
			streamSQL.WriteByte(',')
		}
		fmt.Fprintf(&streamSQL, "(?1,?3,?2,?%d)", row+4)
	}
	store.streamInsert, err = db.Prepare(streamSQL.String())
	if err != nil {
		db.Close()
		return nil, err
	}
	if _, err = db.Exec(migrateTokenLimit, DefaultTokenLimit); err != nil {
		db.Close()
		return nil, err
	}
	if _, err = db.Exec(modelSchema + "\n" + workSchema); err != nil {
		db.Close()
		return nil, err
	}
	if err = store.sessions.load(db); err != nil {
		db.Close()
		return nil, err
	}
	// A waiting WAL writer must leave the last committed view readable.
	u.RawQuery = "mode=ro&_query_only=1&_busy_timeout=5000"
	store.reader, err = sql.Open("sqlite3", u.String())
	if err != nil {
		db.Close()
		return nil, err
	}
	store.reader.SetMaxOpenConns(1)
	if err = store.reader.Ping(); err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}
func (s *Store) Close() error { return errors.Join(s.reader.Close(), s.db.Close()) }
func (s *Store) Wait(id string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake[id] == nil {
		s.wake[id] = make(chan struct{})
	}
	return s.wake[id]
}
func (s *Store) signal(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch := s.wake[id]; ch != nil {
		close(ch)
		delete(s.wake, id)
	}
}
func (s *Store) transaction(id string, taskChanged bool, op func(*sql.Tx) error) error {
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = op(tx); e != nil {
		return e
	}
	if e = tx.Commit(); e == nil {
		if taskChanged {
			s.generation.Add(1)
			s.Notify()
		}
		s.signal(id)
	}
	return e
}
func emit(tx *sql.Tx, id, kind string, data any) error {
	b, e := json.Marshal(data)
	if e != nil {
		return e
	}
	_, e = tx.Exec("INSERT INTO events(task,kind,at,data) VALUES(?,?,?,?)", id, kind, Now(), b)
	return e
}
func save(tx *sql.Tx, t Task) error {
	b, e := json.Marshal(t)
	if e != nil {
		return e
	}
	_, e = tx.Exec("UPDATE tasks SET body=? WHERE id=?", b, t.ID)
	return e
}
func (s *Store) Create(t Task) error {
	return s.transaction(t.ID, true, func(tx *sql.Tx) error {
		b, e := json.Marshal(t)
		if e != nil {
			return e
		}
		if _, e = tx.Exec("INSERT INTO tasks(id,body) VALUES(?,?)", t.ID, b); e != nil {
			return e
		}
		return emit(tx, t.ID, "task.created", t)
	})
}

type queryer interface{ QueryRow(string, ...any) *sql.Row }

func get(q queryer, id string) (Task, error) {
	var t Task
	var b []byte
	e := q.QueryRow("SELECT body FROM tasks WHERE id=?", id).Scan(&b)
	if e == nil {
		e = json.Unmarshal(b, &t)
	}
	return t, e
}
func (s *Store) Get(id string) (Task, error) { return get(s.reader, id) }

// TaskJSON serves polling clients from a bounded cache of committed views.
// Event-only commits do not alter a Task. Business logic and all updates
// still read the authoritative typed row inside the appropriate transaction.
func (s *Store) TaskJSON(id string) ([]byte, error) {
	gen := s.generation.Load()
	slot := &s.status[maphash.String(statusHash, id)%uint64(len(s.status))]
	if doc := slot.Load(); doc != nil && doc.generation == gen && doc.id == id {
		return doc.body, nil
	}
	task, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}
	body = append(body, '\n')
	if len(body) <= 16<<10 {
		slot.Store(&taskDocument{generation: gen, id: id, body: body})
	}
	return body, nil
}

func (s *Store) List() ([]Task, error) {
	rows, e := s.reader.Query("SELECT body FROM tasks WHERE id NOT IN (SELECT task_id FROM task_deletions) ORDER BY rowid DESC")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	items := []Task{}
	for rows.Next() {
		var b []byte
		var t Task
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(b, &t); e != nil {
			return nil, e
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

// TaskIndexJSON returns an immutable response for the most recently committed task
// list. Raw events and telemetry do not change it. Limit retained heap on large installations.
func (s *Store) TaskIndexJSON() ([]byte, error) {
	gen := s.generation.Load()
	if index := s.index.Load(); index != nil && index.generation == gen {
		return index.body, nil
	}
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	gen = s.generation.Load()
	if index := s.index.Load(); index != nil && index.generation == gen {
		return index.body, nil
	}
	tasks, err := s.List()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(tasks)
	if err != nil {
		return nil, err
	}
	body = append(body, '\n')
	if len(body) <= 1<<20 {
		s.index.Store(&taskIndex{generation: gen, body: body})
	}
	return body, nil
}

func (s *Store) Update(id, kind string, f func(*Task) error) error {
	return s.transaction(id, true, func(tx *sql.Tx) error {
		t, e := get(tx, id)
		if e != nil {
			return e
		}
		if e = f(&t); e != nil {
			return e
		}
		if e = save(tx, t); e != nil {
			return e
		}
		return emit(tx, id, kind, t)
	})
}

// RecordNodeFailure publishes the serial diagnostic and failed topology
// together; a restart between them must not resurrect a READY node.
func (s *Store) RecordNodeFailure(id, node string, taskAlive bool, diagnostic any) error {
	return s.transaction(id, true, func(tx *sql.Tx) error {
		task, err := get(tx, id)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(task.Nodes, func(n Node) bool { return n.Name == node })
		if index < 0 {
			return fmt.Errorf("failed node %q absent from persisted task", node)
		}
		task.Nodes[index].State, task.Nodes[index].PSS = "FAILED", nil
		if !taskAlive && task.State != "INTERRUPTING" && task.State != "PAUSED" {
			task.State = "FAILED"
		}
		if err := save(tx, task); err != nil {
			return err
		}
		if err := emit(tx, id, "runtime.error", diagnostic); err != nil {
			return err
		}
		return emit(tx, id, "task.state", task)
	})
}

func (s *Store) Append(id, kind string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	// A standalone INSERT is already one durable SQLite transaction.
	_, err = s.inserts[0].Exec(id, Now(), kind, raw)
	if err == nil {
		s.signal(id)
	}
	return err
}

func bindEvents(args []any, batch []PendingEvent) {
	// Stream bursts often contain runs of one kind. Reuse its boxed SQL
	// parameter while keeping each raw BLOB independent and byte-exact.
	var kind any
	for j, ev := range batch {
		if j == 0 || ev.Kind != batch[j-1].Kind {
			kind = ev.Kind
		}
		args[2+2*j], args[3+2*j] = kind, []byte(ev.Data)
	}
}

// AppendBatch makes an already-buffered burst visible in one WAL commit.
func (s *Store) AppendBatch(id string, batch []PendingEvent) error {
	if len(batch) == 0 {
		return nil
	}
	at := Now()
	if len(batch) == 64 {
		same := true
		for _, ev := range batch[1:] {
			if ev.Kind != batch[0].Kind {
				same = false
				break
			}
		}
		if same {
			args := make([]any, 3+len(batch))
			args[0], args[1], args[2] = id, at, batch[0].Kind
			for i := range batch {
				args[i+3] = []byte(batch[i].Data)
			}
			_, err := s.streamInsert.Exec(args...)
			if err == nil {
				s.signal(id)
			}
			return err
		}
	}
	sizes := [...]int{64, 8, 1}
	for i, size := range sizes {
		if len(batch) == size {
			args := make([]any, 2+2*size)
			args[0], args[1] = id, at
			bindEvents(args, batch)
			_, err := s.inserts[2-i].Exec(args...)
			if err == nil {
				s.signal(id)
			}
			return err
		}
	}
	// Irregular bursts span multiple statements and commit atomically.
	return s.transaction(id, false, func(tx *sql.Tx) error {
		for i, size := range sizes {
			if len(batch) < size {
				continue
			}
			stmt := tx.Stmt(s.inserts[2-i])
			args := make([]any, 2+2*size)
			args[0], args[1] = id, at
			for len(batch) >= size {
				bindEvents(args, batch[:size])
				if _, err := stmt.Exec(args...); err != nil {
					return err
				}
				batch = batch[size:]
			}
		}
		return nil
	})
}

const replayBytes = 512 << 10

func (s *Store) Events(id string, after int64) ([]Event, error) {
	items, _, err := s.EventPage(id, after)
	return items, err
}

// An individual event can exceed the page budget and occupies its own page.
// Look ahead one row so an exact page boundary never loses a wake-up.
func (s *Store) EventPage(id string, after int64) ([]Event, bool, error) {
	rows, err := s.reader.Query("SELECT seq,task,kind,at,data FROM events WHERE task=? AND seq>? ORDER BY seq LIMIT 129", id, after)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := []Event{}
	bytes := 0
	for rows.Next() {
		if len(items) == 128 || bytes >= replayBytes {
			return items, true, nil
		}
		var ev Event
		var payload []byte
		if err = rows.Scan(&ev.Seq, &ev.TaskID, &ev.Kind, &ev.At, &payload); err != nil {
			return nil, false, err
		}
		ev.Data = payload
		if len(items) > 0 && len(ev.Data) > replayBytes-bytes {
			return items, true, nil
		}
		bytes += len(ev.Data)
		items = append(items, ev)
	}
	return items, false, rows.Err()
}

func (s *Store) EventPageBefore(id string, before int64, limit int) (items []Event, hasMore bool, err error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 512 {
		limit = 512
	}
	var rows *sql.Rows
	if before <= 0 {
		rows, err = s.reader.Query("SELECT seq,task,kind,at,data FROM events WHERE task=? ORDER BY seq DESC LIMIT ?", id, limit+1)
	} else {
		rows, err = s.reader.Query("SELECT seq,task,kind,at,data FROM events WHERE task=? AND seq<? ORDER BY seq DESC LIMIT ?", id, before, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items = []Event{}
	bytes := 0
	for rows.Next() {
		if len(items) == limit || bytes >= replayBytes {
			hasMore = true
			break
		}
		var ev Event
		var payload []byte
		if err = rows.Scan(&ev.Seq, &ev.TaskID, &ev.Kind, &ev.At, &payload); err != nil {
			return nil, false, err
		}
		ev.Data = payload
		if len(items) > 0 && len(ev.Data) > replayBytes-bytes {
			hasMore = true
			break
		}
		bytes += len(ev.Data)
		items = append(items, ev)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	slices.Reverse(items)
	return items, hasMore, nil
}

type Usage struct{ Tokens, NUSD int64 }

func (a Usage) Sub(b Usage) Usage { return Usage{Tokens: a.Tokens - b.Tokens, NUSD: a.NUSD - b.NUSD} }

func (t Task) canReserve(worst Usage) bool {
	if t.IsMaster() {
		return true
	}
	return (t.TokenLimit == 0 || t.TokenLimit-t.AccountedTokens()-t.HeldTokens >= worst.Tokens) &&
		(t.Budget == 0 || units(t.Budget)-units(t.Spent)-units(t.Held) >= worst.NUSD)
}

// A concurrent in-flight request may release its reservation after a budget
// stop. In that case the task can resume safely without increasing its limit.
func (t Task) CanResumeBudget() bool {
	if t.IsMaster() {
		return true
	}
	return !t.Exhausted() && (t.Blocked == nil || t.canReserve(Usage{Tokens: t.Blocked.Tokens, NUSD: units(t.Blocked.USD)}))
}

func (s *Store) Reserve(id string, worst Usage) error {
	denied := false
	err := s.Update(id, "task.updated", func(t *Task) error {
		if worst.NUSD < 0 || worst.Tokens < 0 {
			return errors.New("invalid reservation")
		}
		if !t.IsMaster() && t.State == "PAUSED" {
			return ErrBudget
		}
		if t.State != "RUNNING" {
			return ErrTaskInactive
		}
		// The supervisor may still be cancelling the turn. Once admission
		// fails, keep its original shortfall and reject even smaller requests
		// until the user resumes the task.
		if !t.IsMaster() {
			if t.Blocked != nil {
				return ErrBudget
			}
			if !t.canReserve(worst) {
				need := Reservation{Tokens: worst.Tokens, USD: dollars(worst.NUSD)}
				t.Blocked, denied = &need, true
				return nil
			}
		}
		t.Held = dollars(units(t.Held) + worst.NUSD)
		t.HeldTokens += worst.Tokens
		return nil
	})
	if err == nil && denied {
		return ErrBudget
	}
	return err
}

// A missing or contradictory receipt is recorded beside the conservative
// charge. Operators can reconcile it against the provider's invoice.
func (s *Store) FinishCharge(id string, held, actual Usage, basis string, reported Usage) error {
	return s.transaction(id, true, func(tx *sql.Tx) error {
		t, err := get(tx, id)
		if err != nil {
			return err
		}
		if held.NUSD < 0 || actual.NUSD < 0 || units(t.Held) < held.NUSD || actual.NUSD > math.MaxInt64-units(t.Spent) ||
			held.Tokens < 0 || actual.Tokens < 0 || t.HeldTokens < held.Tokens || actual.Tokens > math.MaxInt64-t.AccountedTokens() {
			return errors.New("invalid budget settlement")
		}
		t.Held = dollars(units(t.Held) - held.NUSD)
		t.Spent = dollars(units(t.Spent) + actual.NUSD)
		t.HeldTokens -= held.Tokens
		if basis == "" {
			t.UsedTokens += actual.Tokens
		} else {
			t.EstimatedTokens += actual.Tokens
		}
		if err = save(tx, t); err != nil {
			return err
		}
		if err = emit(tx, id, "task.updated", t); err != nil {
			return err
		}
		if basis != "" {
			return emit(tx, id, "billing.estimated", map[string]any{"reason": basis, "reported_nusd": reported.NUSD, "reserved_remainder_nusd": held.NUSD, "reported_tokens": reported.Tokens, "estimated_tokens": actual.Tokens})
		}
		return nil
	})
}

// Snapshot resolves an immutable checkpoint by its primary key while enforcing task ownership.
func (s *Store) Snapshot(task, id string) (sn Snapshot, err error) {
	var body []byte
	if err := s.reader.QueryRow("SELECT body FROM snapshots WHERE id=? AND task=?", id, task).Scan(&body); err != nil {
		return sn, err
	}
	err = json.Unmarshal(body, &sn)
	return sn, err
}

// Retire metadata before unlinking its archive. A crash leaves a retryable row.
func (s *Store) RetireSnapshot(task, id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Link surviving children to the nearest retained ancestor.
	_, err = tx.Exec(`UPDATE snapshots SET body=json_replace(body,'$.parent_id',
		COALESCE((SELECT json_extract(body,'$.parent_id') FROM snapshots WHERE task=? AND id=?),''))
		WHERE task=? AND json_extract(body,'$.parent_id')=?`, task, id, task, id)
	if err != nil {
		return err
	}
	result, err := tx.Exec("DELETE FROM snapshots WHERE task=? AND id=?", task, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return sql.ErrNoRows
	}
	if _, err = tx.Exec("INSERT INTO retired_snapshots(task,id) VALUES(?,?)", task, id); err != nil {
		return err
	}
	if err = emit(tx, task, "snapshot.deleted", map[string]string{"id": id}); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.signal(task)
	}
	return err
}
func (s *Store) SnapshotTasks() ([]string, error) {
	return s.snapshotIDs("SELECT task FROM snapshots UNION SELECT task FROM retired_snapshots")
}
func (s *Store) RetiredSnapshots(task string) ([]string, error) {
	return s.snapshotIDs("SELECT id FROM retired_snapshots WHERE task=?", task)
}
func (s *Store) snapshotIDs(query string, args ...any) ([]string, error) {
	rows, err := s.reader.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (s *Store) FinishRetirement(task, id string) error {
	_, err := s.db.Exec("DELETE FROM retired_snapshots WHERE task=? AND id=?", task, id)
	return err
}

func (s *Store) Snapshots(id string) ([]Snapshot, error) {
	rows, e := s.reader.Query("SELECT body FROM snapshots WHERE task=? ORDER BY rowid", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	items := []Snapshot{}
	for rows.Next() {
		var sn Snapshot
		var b []byte
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(b, &sn); e != nil {
			return nil, e
		}
		items = append(items, sn)
	}
	return items, rows.Err()
}
func (s *Store) RecordSnapshot(id string, sn Snapshot, restore bool) error {
	return s.recordSnapshot(id, sn, restore, "", "")
}

func (s *Store) CommitRestore(id string, sn Snapshot, operation, file string) error {
	if operation == "" || file == "" {
		return errors.New("restore commit requires an operation identifier and a Pi session file")
	}
	return s.recordSnapshot(id, sn, true, operation, file)
}

func (s *Store) RestoreIsCommitted(id, operation string) (bool, error) {
	var current string
	err := s.reader.QueryRow("SELECT operation FROM restore_commits WHERE task=?", id).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return current == operation, err
}

// PiSession returns the explicitly selected conversation, with the restore
// operation available for databases created before explicit tracking.
func (s *Store) PiSession(id string) (file, restore string, err error) {
	err = s.reader.QueryRow(`SELECT COALESCE(a.file,''),COALESCE(r.operation,'')
		FROM tasks t LEFT JOIN pi_active_sessions a ON a.task=t.id LEFT JOIN restore_commits r ON r.task=t.id
		WHERE t.id=?`, id).Scan(&file, &restore)
	return
}

func savePiSession(q interface {
	Exec(string, ...any) (sql.Result, error)
}, id, file string) error {
	_, err := q.Exec(`INSERT INTO pi_active_sessions(task,file) VALUES(?,?)
		ON CONFLICT(task) DO UPDATE SET file=excluded.file WHERE pi_active_sessions.file<>excluded.file`, id, file)
	return err
}

func (s *Store) SetPiSession(id, file string) error { return savePiSession(s.db, id, file) }

func (s *Store) recordSnapshot(id string, sn Snapshot, restore bool, operation, file string) error {
	return s.transaction(id, true, func(tx *sql.Tx) error {
		t, e := get(tx, id)
		if e != nil {
			return e
		}
		kind := "snapshot.restored"
		previousState := t.State
		if !restore {
			kind = "snapshot.created"
			b, e := json.Marshal(sn)
			if e != nil {
				return e
			}
			if _, e = tx.Exec("INSERT INTO snapshots(id,task,body) VALUES(?,?,?)", sn.ID, id, b); e != nil {
				return e
			}
		} else if t.State == "FAILED" {
			t.State = "IDLE"
			if t.Exhausted() {
				t.State = "PAUSED"
			}
		}
		t.Branch = sn.ID
		if e = save(tx, t); e != nil {
			return e
		}
		if operation != "" {
			if _, e = tx.Exec("INSERT INTO restore_commits(task,operation) VALUES(?,?) ON CONFLICT(task) DO UPDATE SET operation=excluded.operation", id, operation); e != nil {
				return e
			}
			if e = savePiSession(tx, id, file); e != nil {
				return e
			}
		}
		if t.State != previousState {
			if e = emit(tx, id, "task.state", t); e != nil {
				return e
			}
		}
		return emit(tx, id, kind, sn)
	})
}
func (s *Store) Recover() error {
	ts, e := s.List()
	if e != nil {
		return e
	}
	for _, t := range ts {
		dirty := t.State == "RUNNING" || t.State == "INTERRUPTING" || t.Held > 0 || t.HeldTokens > 0 || (t.State == "FAILED" && t.Blocked != nil) ||
			(t.IsMaster() && (t.TokenLimit != 0 || t.Budget != 0 || t.Blocked != nil || t.State == "PAUSED"))
		for _, n := range t.Nodes {
			dirty = dirty || n.State == "READY"
		}
		if !dirty {
			continue
		}
		if e = s.Update(t.ID, "task.state", func(v *Task) error {
			v.Spent = dollars(units(v.Spent) + units(v.Held))
			v.Held = 0
			v.EstimatedTokens += v.HeldTokens
			v.HeldTokens = 0
			if v.IsMaster() {
				v.TokenLimit = 0
				v.Budget = 0
				v.Blocked = nil
				if v.State == "PAUSED" {
					v.State = "IDLE"
				} else if v.State == "RUNNING" || v.State == "INTERRUPTING" {
					v.State = "FAILED"
				}
			} else if v.Blocked != nil || v.State == "PAUSED" {
				v.State = "PAUSED"
			} else {
				v.State = "FAILED"
			}
			for i := range v.Nodes {
				v.Nodes[i].State = "STOPPED"
				v.Nodes[i].PSS = nil
			}
			return nil
		}); e != nil {
			return e
		}
	}
	return nil
}
