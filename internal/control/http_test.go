package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gorilla/websocket"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sbox/internal/proxy"
	"sbox/internal/runtime"
	"sbox/internal/state"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestHTTPBoundaryReplayAndNodeFailure(t *testing.T) {
	root := t.TempDir()
	db, e := state.Open(filepath.Join(root, "db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	cfg := runtime.ConfigFromEnv()
	cfg.Crun = filepath.Join(root, "absent")
	cfg.StateDir = filepath.Join(root, "runtime")
	core := New(db, runtime.New(cfg), root, "test-administrator", proxy.Config{})
	defer core.Close()
	srv := httptest.NewServer(core.HTTP(fstest.MapFS{"index.html": {Data: []byte("workbench")}}))
	defer srv.Close()
	req := func(method, path, body string, auth bool, origin string) (int, []byte) {
		r, e := http.NewRequest(method, srv.URL+"/api/v1"+path, strings.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		if auth {
			r.Header.Set("Authorization", "Bearer test-administrator")
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		res, e := http.DefaultClient.Do(r)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, e := io.ReadAll(res.Body)
		if e != nil {
			t.Fatal(e)
		}
		return res.StatusCode, b
	}
	if c, _ := req("GET", "/tasks", "", false, ""); c != 401 {
		t.Fatal(c)
	}
	if c, _ := req("POST", "/tasks", "{}", true, "https://other.invalid"); c != 403 {
		t.Fatal(c)
	}
	code, b := req("POST", "/tasks", `{"name":"test","nodes":[{"name":"a","level":"L1"}]}`, true, "")
	var task state.Task
	if code != 201 || json.Unmarshal(b, &task) != nil {
		t.Fatal(code, string(b))
	}
	path := "/tasks/" + task.ID
	wsURL, _ := url.Parse(srv.URL)
	wsURL.Scheme = "ws"
	wsURL.Path = "/api/v1" + path + "/stream"
	ws, _, e := websocket.DefaultDialer.Dial(wsURL.String(), http.Header{"Authorization": {"Bearer test-administrator"}})
	if e != nil {
		t.Fatal(e)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(4 * time.Second))
	var first state.Event
	if e := ws.ReadJSON(&first); e != nil || first.Kind != "task.created" {
		t.Fatal(first, e)
	}
	if c, b := req("PATCH", path, `{"budget_usd":3}`, true, ""); c != 200 {
		t.Fatal(c, string(b))
	}
	var next state.Event
	if e := ws.ReadJSON(&next); e != nil || next.Seq <= first.Seq {
		t.Fatal(next, e)
	}
	if c, b := req("POST", path+"/prompt", `{"text":"test"}`, true, ""); c != 503 {
		t.Fatal(c, string(b))
	}
	v, e := db.Get(task.ID)
	if e != nil || v.State != "FAILED" {
		t.Fatal(v, e)
	}
	events, e := db.Events(task.ID, 0)
	if e != nil {
		t.Fatal(e)
	}
	for _, event := range events {
		if event.Kind == "task.state" {
			var published state.Task
			if err := json.Unmarshal(event.Data, &published); err != nil {
				t.Fatal(err)
			}
			if published.State == "RUNNING" {
				t.Fatal("unavailable runtime published a running lease")
			}
		}
	}
	workspace := core.workspace(task.ID)
	if e = os.WriteFile(filepath.Join(workspace, "result"), []byte("abcdef"), 0600); e != nil {
		t.Fatal(e)
	}
	if c, b := req("GET", path+"/artifacts/result?offset=2&limit=3", "", true, ""); c != 206 || string(b) != "cde" {
		t.Fatal(c, string(b))
	}
	if e = os.Symlink(filepath.Join(root, "db"), filepath.Join(workspace, "outside")); e != nil {
		t.Fatal(e)
	}
	if c, _ := req("GET", path+"/artifacts/outside", "", true, ""); c != 404 {
		t.Fatal(c)
	}
	if c, _ := req("POST", path+"/interrupt", "", true, ""); c != 204 {
		t.Fatal(c)
	}
	v, _ = db.Get(task.ID)
	if v.State != "IDLE" {
		t.Fatal(v)
	}
	if e := core.interrupt(context.Background(), v.ID, true); e != nil {
		t.Fatal(e)
	}
	if c, _ := req("PATCH", path, `{"budget_usd":4}`, true, ""); c != 200 {
		t.Fatal(c)
	}
	v, _ = db.Get(v.ID)
	if v.State != "IDLE" {
		t.Fatal(v)
	}
}

func TestInterruptedCallerAndConcurrentBudgetPauseShareCleanup(t *testing.T) {
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	core := New(db, runtime.New(runtime.Config{StateDir: dir}), dir, "token", proxy.Config{})
	defer core.Close()
	task, err := core.create(createInput{Name: "coalesced"})
	if err != nil {
		t.Fatal(err)
	}
	b := core.box(task.ID)
	b.op.Lock() // Hold cleanup at a deterministic admission barrier.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = core.interrupt(ctx, task.ID, false); !errors.Is(err, context.Canceled) {
		b.op.Unlock()
		t.Fatal(err)
	}
	if err = core.interrupt(ctx, task.ID, true); !errors.Is(err, context.Canceled) {
		b.op.Unlock()
		t.Fatal(err)
	}
	b.op.Unlock()
	if err = core.interrupt(t.Context(), task.ID, true); err != nil {
		t.Fatal(err)
	}
	current, err := db.Get(task.ID)
	if err != nil || current.State != "PAUSED" {
		t.Fatal(current, err)
	}
	all, err := db.Events(task.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var changes []string
	for _, v := range all {
		if v.Kind == "task.state" {
			var task state.Task
			if err = json.Unmarshal(v.Data, &task); err != nil {
				t.Fatal(err)
			}
			changes = append(changes, task.State)
		}
	}
	if strings.Join(changes, ",") != "INTERRUPTING,PAUSED" {
		t.Fatal(changes)
	}
}

func TestLogoutRevokesOnlyThisBrowserAndDisconnectsStream(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	core := New(db, runtime.New(runtime.Config{StateDir: dir}), dir, "fixture-operator-token", proxy.Config{})
	srv := httptest.NewServer(core.HTTP(fstest.MapFS{}))
	defer srv.Close()
	t.Cleanup(func() { core.Close(); db.Close() })
	login := func() *http.Cookie {
		resp, err := http.Post(srv.URL+"/api/v1/login", "application/json", strings.NewReader(`{"token":"fixture-operator-token"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 204 || len(resp.Cookies()) != 1 {
			t.Fatal(resp.Status)
		}
		return resp.Cookies()[0]
	}
	first, second := login(), login()
	if first.Value == second.Value {
		t.Fatal("sessions issued within the same second must differ")
	}
	task, err := core.create(createInput{Name: "scope"})
	if err != nil {
		t.Fatal(err)
	}
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/tasks/" + task.ID + "/stream"
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Cookie": []string{first.Name + "=" + first.Value}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err = ws.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	request := func(cookie *http.Cookie, method, path string) int {
		req, err := http.NewRequest(method, srv.URL+"/api/v1/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(cookie)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode
	}
	if request(first, "POST", "logout") != 204 || request(first, "GET", "tasks") != 401 || request(second, "GET", "tasks") != 200 {
		t.Fatal("session revocation scope")
	}
	if _, _, err = ws.ReadMessage(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("live stream did not close on logout: %v", err)
	}
	reopened, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.SessionRevoked(first.Value) || reopened.SessionRevoked(second.Value) {
		t.Fatal("revocation failed to persist")
	}
}

func TestRejectedReservationCanResumeAfterOtherRequestSettles(t *testing.T) {
	root := t.TempDir()
	db, err := state.Open(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	core := New(db, runtime.New(runtime.Config{}), root, "administrator", proxy.Config{})
	defer core.Close()
	task := state.Task{ID: "test", State: "RUNNING", Engine: "pi", Network: "offline", TokenLimit: 100}
	if err := db.Create(task); err != nil {
		t.Fatal(err)
	}
	if err := db.Reserve(task.ID, state.Usage{Tokens: 80}); err != nil {
		t.Fatal(err)
	}
	if err := db.Reserve(task.ID, state.Usage{Tokens: 50}); !errors.Is(err, state.ErrBudget) {
		t.Fatal(err)
	}
	if err := db.Update(task.ID, "task.state", func(t *state.Task) error { t.State = "PAUSED"; return nil }); err != nil {
		t.Fatal(err)
	}
	patch := func(body string) error {
		req := httptest.NewRequest("PATCH", "/api/v1/tasks/test", strings.NewReader(body))
		return core.patch(httptest.NewRecorder(), req, task)
	}
	if err := patch(`{"resume":true}`); !errors.Is(err, errConflict) {
		t.Fatal(err)
	}
	if err := patch(`{"token_limit":110}`); err != nil {
		t.Fatal(err)
	}
	paused, err := db.Get(task.ID)
	if err != nil || paused.State != "PAUSED" || paused.Blocked == nil || paused.Blocked.Tokens != 50 || paused.HeldTokens != 80 {
		t.Fatal(paused, err)
	}
	if err := db.FinishCharge(task.ID, state.Usage{Tokens: 80}, state.Usage{Tokens: 15}, "", state.Usage{}); err != nil {
		t.Fatal(err)
	}
	if err := patch(`{"resume":true}`); err != nil {
		t.Fatal(err)
	}
	active, err := db.Get(task.ID)
	if err != nil || active.State != "IDLE" || active.Blocked != nil || active.UsedTokens != 15 || active.HeldTokens != 0 || active.TokenLimit != 110 {
		t.Fatal(active, err)
	}
}

func TestOptionalEventFramesResumeAcrossPageBoundary(t *testing.T) {
	root := t.TempDir()
	db, err := state.Open(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	core := New(db, runtime.New(runtime.ConfigFromEnv()), root, "test-administrator", proxy.Config{})
	defer core.Close()
	task, err := core.create(createInput{Name: "frames"})
	if err != nil {
		t.Fatal(err)
	}
	batch := make([]state.PendingEvent, 130)
	for i := range batch {
		batch[i] = state.PendingEvent{Kind: "stream", Data: json.RawMessage(`{"text":"hello"}`)}
	}
	if err := db.AppendBatch(task.ID, batch); err != nil {
		t.Fatal(err)
	}
	rows, _, err := db.EventPage(task.ID, 0)
	if err != nil || len(rows) != 128 {
		t.Fatal(len(rows), err)
	}
	server := httptest.NewServer(core.HTTP(fstest.MapFS{}))
	defer server.Close()
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/api/v1/tasks/" + task.ID + "/stream?"
	read := func(query string, v any) {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial(endpoint+query, http.Header{"Authorization": []string{"Bearer test-administrator"}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := conn.ReadJSON(v); err != nil {
			t.Fatal(err)
		}
	}
	var first state.Event
	read("since_seq=0", &first)
	if first.Seq != rows[0].Seq {
		t.Fatal(first.Seq, rows[0].Seq)
	}
	var page []state.Event
	read("format=batch-v1&since_seq=0", &page)
	if len(page) != len(rows) {
		t.Fatal(len(page), len(rows))
	}
	for i := range page {
		if page[i].Seq != rows[i].Seq || !bytes.Equal(rows[i].Data, page[i].Data) {
			t.Fatalf("changed event at %d", i)
		}
	}
	tail := page[len(page)-1].Seq
	read(fmt.Sprintf("format=batch-v1&since_seq=%d", tail), &page)
	if len(page) != 3 || page[0].Seq != tail+1 || page[2].Seq != tail+3 {
		t.Fatal(tail, page)
	}
}
