package control

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gorilla/websocket"

	"sbox/internal/proxy"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func TestColdTerminalFailurePreservesPeerAndModelQuota(t *testing.T) {
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := rt.ConfigFromEnv()
	cfg.StateDir, cfg.Crun = filepath.Join(dir, "runtime"), filepath.Join(dir, "missing-crun")
	core := New(db, rt.New(cfg), dir, "terminal-token", proxy.Config{})
	defer core.Close()
	task, err := core.create(createInput{Name: "cold terminal", Nodes: []nodeInput{{Name: "first", Level: "L1"}, {Name: "second", Level: "L1"}}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(core.HTTP(fstest.MapFS{}))
	defer srv.Close()
	path := "/api/v1/tasks/" + task.ID + "/terminal?mode=shell&node=second"
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + path
	authorization := http.Header{"Authorization": {"Bearer terminal-token"}}
	checkFailure := func(header http.Header, code int) string {
		t.Helper()
		conn, response, err := websocket.DefaultDialer.Dial(url, header)
		if conn != nil {
			conn.Close()
		}
		if err == nil || response == nil || response.StatusCode != code {
			t.Fatalf("terminal status=%v, error=%v, want %d", response, err, code)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	probe := func(code int) string {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header = authorization
		response, err := srv.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if response.StatusCode != code || err != nil {
			t.Fatalf("diagnostic status=%d, body=%s, error=%v", response.StatusCode, body, err)
		}
		return string(body)
	}
	checkFailure(nil, http.StatusUnauthorized)
	probe(http.StatusBadRequest)
	if current, err := db.Get(task.ID); err != nil || current.Nodes[1].State != "STOPPED" {
		t.Fatalf("an unauthorized or diagnostic request attempted to boot a node: %+v %v", current, err)
	}
	if err := db.Update(task.ID, "task.state", func(current *state.Task) error {
		current.State = "PAUSED"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkFailure(authorization, http.StatusConflict)
	if current, err := db.Get(task.ID); err != nil || current.Nodes[1].State != "STOPPED" || current.State != "PAUSED" {
		t.Fatalf("a paused task attempted to start a node: %+v %v", current, err)
	}
	if err := db.Update(task.ID, "task.state", func(current *state.Task) error {
		current.State = "IDLE"
		current.UsedTokens = current.TokenLimit
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkFailure(authorization, http.StatusConflict)
	if err := db.Update(task.ID, "task.state", func(current *state.Task) error {
		current.UsedTokens = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkFailure(authorization, http.StatusServiceUnavailable)
	if got := probe(http.StatusServiceUnavailable); !strings.Contains(got, rt.ErrUnavailable.Error()) {
		t.Fatalf("browser's diagnostic GET lost the startup diagnostic: %s", got)
	}
	current, err := db.Get(task.ID)
	if err != nil || current.State != "FAILED" || current.Nodes[0].State != "STOPPED" || current.Nodes[1].State != "FAILED" || current.AccountedTokens() != 0 {
		t.Fatalf("unexpected durable task after cold shell boot failure: %+v %v", current, err)
	}
	for _, name := range []string{"control.sock", "model.sock", "agent-sessions"} {
		if _, err := os.Stat(filepath.Join(dir, "tasks", task.ID, name)); !os.IsNotExist(err) {
			t.Fatalf("shell touched Agent path %s: %v", name, err)
		}
	}
}
