package control

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gorilla/websocket"
	"sbox/internal/proxy"
	"sbox/internal/runtime"
	"sbox/internal/state"
)

func TestLiveLogFollowsTaskFileAndRevokesSession(t *testing.T) {
	root := t.TempDir()
	db, err := state.Open(filepath.Join(root, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const token = "live-log-test-administrator"
	core := New(db, runtime.New(runtime.Config{StateDir: filepath.Join(root, "runtime")}), root, token, proxy.Config{})
	defer core.Close()
	server := httptest.NewServer(core.HTTP(fstest.MapFS{}))
	defer server.Close()
	newTask := func(name string) (string, string) {
		t.Helper()
		task, err := core.create(createInput{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		logs := filepath.Join(core.workspace(task.ID), ".sbox", "logs")
		if err := os.MkdirAll(logs, 0700); err != nil {
			t.Fatal(err)
		}
		return task.ID, logs
	}
	id, logs := newTask("owner")
	other, _ := newTask("unrelated")
	login := liveLogTestLogin(t, server.URL, token)
	address := strings.Replace(server.URL, "http", "ws", 1) + "/api/v1/tasks/"
	connect := func(task, log, cursor string, authenticated bool, status int) *websocket.Conn {
		t.Helper()
		headers := make(http.Header)
		if authenticated {
			headers.Set("Cookie", login.Name+"="+login.Value)
		}
		conn, response, err := websocket.DefaultDialer.Dial(address+task+"/logs/"+log+"/stream"+cursor, headers)
		if err != nil && response != nil {
			defer response.Body.Close()
		}
		if status != http.StatusSwitchingProtocols {
			if conn != nil || response == nil || response.StatusCode != status {
				t.Fatalf("expected log upgrade rejection %d, got %v %v", status, response, err)
			}
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	const execution = "actual-command"
	box := core.box(id)
	registered := &job{done: make(chan struct{}), log: true}
	box.mu.Lock()
	box.jobs[execution] = registered
	box.mu.Unlock()
	connect(id, execution, "", false, http.StatusUnauthorized)
	connect(other, execution, "", true, http.StatusNotFound)
	conn := connect(id, execution, "", true, http.StatusSwitchingProtocols)
	name := filepath.Join(logs, execution+".log")
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	appendLog := func(text string) {
		t.Helper()
		if _, err := file.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	appendLog("start\n")
	readLogAnchor(t, conn, 0)
	readLogChunk(t, conn, "start\n")
	appendLog("middle\n")
	readLogChunk(t, conn, "middle\n")
	conn.Close()
	appendLog("after reconnect\n")
	resumed := connect(id, execution, "?offset=13", true, http.StatusSwitchingProtocols)
	readLogAnchor(t, resumed, 13)
	readLogChunk(t, resumed, "after reconnect\n")
	appendLog("done\n")
	core.finishJob(id, box, execution, registered)
	readLogChunk(t, resumed, "done\n")
	if _, _, err := resumed.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("finished command did not close the log: %v", err)
	}
	if err := os.Symlink(name, filepath.Join(logs, "symbolic.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(logs, "directory.log"), 0700); err != nil {
		t.Fatal(err)
	}
	connect(id, "symbolic", "", true, http.StatusBadRequest)
	connect(id, "directory", "", true, http.StatusBadRequest)
	for _, check := range []struct {
		resource string
		status   int
		text     string
	}{
		{execution + "?offset=1&limit=4", http.StatusPartialContent, "tart"},
		{"symbolic?offset=0", http.StatusBadRequest, ""},
	} {
		request, err := http.NewRequest(http.MethodGet, server.URL+"/api/v1/tasks/"+id+"/logs/"+check.resource, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.AddCookie(login)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != check.status || (check.text != "" && string(body) != check.text) {
			t.Fatalf("full log request %s returned %s %q: %v", check.resource, response.Status, body, err)
		}
	}
	large := bytes.Repeat([]byte{'x'}, liveLogBytes+10)
	if err := os.WriteFile(filepath.Join(logs, "large.log"), large, 0600); err != nil {
		t.Fatal(err)
	}
	tail := connect(id, "large", "?offset=0", true, http.StatusSwitchingProtocols)
	readLogAnchor(t, tail, 10)
	var show int
	for {
		kind, chunk, err := tail.ReadMessage()
		if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			break
		}
		if err != nil || kind != websocket.BinaryMessage || len(chunk) > liveLogChunk {
			t.Fatalf("invalid bounded preview chunk of %d bytes: %v", len(chunk), err)
		}
		show += len(chunk)
	}
	if show != liveLogBytes {
		t.Fatalf("live preview sent %d bytes, want %d", show, liveLogBytes)
	}
	const staying = "until-logout"
	box.mu.Lock()
	unsettled := &job{done: make(chan struct{}), log: true}
	box.jobs[staying] = unsettled
	box.mu.Unlock()
	defer core.finishJob(id, box, staying, unsettled)
	if err := os.WriteFile(filepath.Join(logs, staying+".log"), []byte("visible\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stream := connect(id, staying, "", true, http.StatusSwitchingProtocols)
	readLogAnchor(t, stream, 0)
	readLogChunk(t, stream, "visible\n")
	request, err := http.NewRequest(http.MethodPost, server.URL+"/api/v1/logout", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(login)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal(response.Status)
	}
	if _, _, err := stream.ReadMessage(); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("logout did not revoke the existing log socket promptly: %v", err)
	}
	connect(id, staying, "", true, http.StatusUnauthorized)
}

func liveLogTestLogin(t *testing.T, address, token string) *http.Cookie {
	t.Helper()
	body, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(address+"/api/v1/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent || len(response.Cookies()) != 1 {
		message, _ := io.ReadAll(response.Body)
		t.Fatalf("live log test login: %s %s", response.Status, message)
	}
	return response.Cookies()[0]
}

func readLogAnchor(t *testing.T, conn *websocket.Conn, offset int) {
	t.Helper()
	var anchor struct{ Offset int }
	if err := conn.ReadJSON(&anchor); err != nil || anchor.Offset != offset {
		t.Fatalf("live log anchor = %d, want %d: %v", anchor.Offset, offset, err)
	}
}

func readLogChunk(t *testing.T, conn *websocket.Conn, expected string) {
	t.Helper()
	for expected != "" {
		kind, chunk, err := conn.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || !strings.HasPrefix(expected, string(chunk)) {
			t.Fatalf("live log chunk = %q, want prefix of %q: %v", chunk, expected, err)
		}
		expected = expected[len(chunk):]
	}
}
