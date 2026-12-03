package control

import (
	"context"
	"encoding/json"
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
