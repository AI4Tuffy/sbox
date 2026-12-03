package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sbox/internal/state"
	"strings"
	"testing"
)

func TestStreamBudgetPrefixAndCredentialBoundary(t *testing.T) {
	const raw = "{ \"model\":\"fixture\", \"max_tokens\":1, \"stream\":true, \"messages\":[{\"role\":\"user\",\"content\":\"α\\u2028z\"}] }"
	calls := 0
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, _ := io.ReadAll(r.Body)
		if string(b) != raw || r.Header.Get("x-api-key") != "host-only" || r.Header.Get("Cookie") != "" {
			t.Error("request body or credentials changed")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"cache_read_input_tokens\":1}}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer up.Close()
	db, e := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if e = db.Create(state.Task{ID: "one", Budget: .05, State: "RUNNING"}); e != nil {
		t.Fatal(e)
	}
	pauses := 0
	h := Handler{Store: db, Task: "one", Token: "task-only", Config: Config{Origin: up.URL, Key: "host-only", Tariff: Tariff{Model: "fixture", MaxInput: 2, Input: 5000000, Cached: 1000000, CacheWrite: 5000000, Output: 2000000}}, Pause: func() { pauses++ }, Client: up.Client()}
	var code int
	for range 8 {
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(raw))
		r.Header.Set("x-api-key", "task-only")
		r.Header.Set("cookie", "sensitive")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		code = w.Code
		if code == 429 {
			break
		}
		if code != 200 || !strings.Contains(w.Body.String(), "message_stop") {
			t.Fatal(w.Body.String())
		}
	}
	v, e := db.Get("one")
	if e != nil || code != 429 || v.Spent != .04 || v.Held != 0 || calls != 5 || pauses != 1 {
		t.Fatalf("state=%+v code=%d calls=%d pauses=%d err=%v", v, code, calls, pauses, e)
	}
	t.Logf("budget=$%.2f upstream_calls=%d accounted=$%.3f next_http=%d pauses=%d", v.Budget, calls, v.Spent, code, pauses)
}
