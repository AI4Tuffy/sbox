package proxy

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sbox/internal/state"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExplicitFreeTariff(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"usage":{"prompt_tokens":17,"completion_tokens":3}}`)
	}))
	defer up.Close()
	db, err := state.Open(filepath.Join(t.TempDir(), "billing"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Create(state.Task{ID: "free", TokenLimit: 42, State: "RUNNING"}); err != nil {
		t.Fatal(err)
	}
	pauses := 0
	h := Handler{Store: db, Task: "free", Token: "fixture", Config: Config{Origin: up.URL, Key: "key", Tariff: Tariff{Model: "free", MaxInput: 17}}, Client: up.Client(), Pause: func() { pauses++ }}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"free","max_tokens":5}`))
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	task, err := db.Get("free")
	if err != nil || w.Code != 200 || task.Held != 0 || task.Spent != 0 || task.UsedTokens != 20 || task.HeldTokens != 0 {
		t.Fatal(err, w.Code, task)
	}
	h.Config.Tariff.Input = -1
	if h.Config.Check() == nil {
		t.Fatal("missing price was accepted")
	}
	h.Config.Tariff.Output, h.Config.Tariff.Cached, h.Config.Tariff.CacheWrite = -1, -1, -1
	for _, want := range []int{200, 429} {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"free","max_tokens":5}`))
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("unpriced request returned %d, want %d", w.Code, want)
		}
	}
	task, err = db.Get("free")
	if err != nil || task.UsedTokens != 40 || task.HeldTokens != 0 || task.EstimatedTokens != 0 || pauses != 1 {
		t.Fatal(err, task, pauses)
	}
	t.Logf("limit=%d confirmed=%d reserved=%d next_http=429 pauses=%d", task.TokenLimit, task.UsedTokens, task.HeldTokens, pauses)
}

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

func TestReceiptsSurviveFragmentationAndAmbiguity(t *testing.T) {
	tariff := Tariff{Model: "fixture", MaxInput: 10, Input: 3, Output: 5, Cached: 1, CacheWrite: 4}
	tests := []struct {
		name, path, stream string
		want               int64
	}{
		{"multiline-openai", "/v1/chat/completions", "\ufeff: ping\r\ndata: {\"usage\":\r\ndata: {\"prompt_tokens\":5,\"completion_tokens\":2,\"prompt_tokens_details\":{\"cached_tokens\":2}}}\r\n\r\ndata: [DONE]\r\n\r\n", 21},
		{"messages-delta", "/v1/messages", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":0}}}\r\rdata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\r\rdata: {\"type\":\"message_stop\"}\r\r", 21},
		{"missing-final-usage", "/v1/messages", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\ndata: {\"type\":\"message_stop\"}\n\n", 65},
		{"missing-done", "/v1/chat/completions", "data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n", 65},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, err := state.Open(filepath.Join(t.TempDir(), "db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = db.Create(state.Task{ID: "t", Budget: 1, State: "RUNNING"}); err != nil {
				t.Fatal(err)
			}
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, b := range []byte(tc.stream) {
					w.Write([]byte{b})
					w.(http.Flusher).Flush()
				}
			}))
			defer up.Close()
			h := Handler{Store: db, Task: "t", Token: "temporary", Config: Config{Origin: up.URL, Key: "fixture-key", Tariff: tariff}, Pause: func() { t.Error("unexpected pause") }, Client: up.Client()}
			r := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"model":"fixture","max_tokens":5,"stream":true,"stream_options":{"include_usage":true}}`))
			r.Header.Set("Authorization", "Bearer temporary")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			v, err := db.Get("t")
			if err != nil || w.Code != 200 || w.Body.String() != tc.stream || v.Held != 0 || v.Spent != float64(tc.want)/1e9 {
				t.Fatalf("status=%d spent=%v held=%v %v", w.Code, v.Spent, v.Held, err)
			}
			events, err := db.Events("t", 0)
			if err != nil {
				t.Fatal(err)
			}
			estimated := events[len(events)-1].Kind == "billing.estimated"
			if estimated != (tc.want == 65) {
				t.Fatal("receipt classification", estimated, tc.want)
			}

		})
	}
}
func TestReceiptLimitsAndInactiveAdmission(t *testing.T) {
	p := Tariff{Input: 5, Cached: 1, CacheWrite: 4, Output: 3}
	for _, data := range []string{`{"usage":{"prompt_tokens":2,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":3}}}`, `{"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`, `{"usage":{"prompt_tokens":1,"completion_tokens":-1}}`} {
		m := meter{}
		if err := m.observe([]byte(data), p, false); err == nil {
			t.Fatal("invalid receipt accepted")
		}
	}
	db, err := state.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Create(state.Task{ID: "t", State: "IDLE", Budget: 1}); err != nil {
		t.Fatal(err)
	}
	h := Handler{Store: db, Task: "t", Token: "fixture", Config: Config{Origin: "https://example.invalid", Key: "fixture", Tariff: Tariff{Model: "m", MaxInput: 1, Input: 1, Cached: 1, CacheWrite: 1, Output: 1}}, Pause: func() { t.Fatal("inactive task was paused") }}
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":1}`))
	r.Header.Set("x-api-key", "fixture")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
}

func TestOverCeilingReceiptRecordsDiscrepancyWithoutOverflow(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"usage":{"input_tokens":1,"output_tokens":9007199254740991}}`)
	}))
	defer up.Close()
	db, err := state.Open(filepath.Join(t.TempDir(), "billing"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Create(state.Task{ID: "t", Budget: 0.05, State: "RUNNING"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	h := Handler{Store: db, Task: "t", Token: "t", Config: Config{Origin: up.URL, Key: "fixture", Tariff: Tariff{Model: "m", MaxInput: 2, Input: 1, Output: 1, Cached: 1, CacheWrite: 1}}, Pause: func() { calls++ }, Client: up.Client()}
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","max_tokens":1}`))
	r.Header.Set("x-api-key", "t")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	v, err := db.Get("t")
	if err != nil || w.Code != 429 || calls != 1 || v.Held != 0 || v.Spent != 0.000000003 {
		t.Fatal(w.Code, calls, v, err)
	}
	events, err := db.Events("t", 0)
	if err != nil {
		t.Fatal(err)
	}
	record := events[len(events)-1]
	if record.Kind != "billing.estimated" || !strings.Contains(string(record.Data), "9007199254740992") {
		t.Fatal(string(record.Data))
	}
}

func TestProviderFailureChargesOnlyAmbiguousDelivery(t *testing.T) {
	calls := 0
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			w.Header().Set("Retry-After", "17")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			fmt.Fprint(w, `{"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
		case 3:
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		}
	}))
	defer up.Close()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Create(state.Task{ID: "one", TokenLimit: 100, State: "RUNNING"}); err != nil {
		t.Fatal(err)
	}
	h := Handler{Store: db, Task: "one", Token: "fixture", Config: Config{Origin: up.URL, Key: "key", Tariff: Tariff{Model: "model", MaxInput: 15}},
		Client: up.Client(), Pause: func() { t.Error("provider failure paused a funded task") }}
	request := func(code, confirmed, estimate int) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"model","max_tokens":5}`))
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		task, err := db.Get("one")
		if err != nil || w.Code != code || task.UsedTokens != int64(confirmed) || task.EstimatedTokens != int64(estimate) || task.HeldTokens != 0 || task.State != "RUNNING" {
			t.Fatal(w.Code, task, err)
		}
		return w
	}
	w := request(429, 0, 0)
	if w.Header().Get("Retry-After") != "17" || !strings.Contains(w.Body.String(), "MODEL_RATE_LIMITED") {
		t.Fatal(w.Header(), w.Body)
	}
	request(200, 5, 0)
	request(502, 5, 20) // The provider received the whole body but dropped the connection.
	up.Close()
	request(502, 5, 20) // The new connection was refused before any request bytes could leave.
}

type flushReceipt struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
}

func (w *flushReceipt) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.flushed) })
}

func TestSettlementRejectionKeepsReservation(t *testing.T) {
	for _, mode := range []string{"synchronous", "first-stream-receipt", "after-stream-prefix"} {
		t.Run(mode, func(t *testing.T) {
			streaming := mode != "synchronous"
			out := &flushReceipt{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
			path := filepath.Join(t.TempDir(), "ledger")
			store, err := state.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if err := store.Create(state.Task{ID: "failed", State: "RUNNING", TokenLimit: 100}); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				// The initial reservation has committed before the provider is contacted.
				if _, err := db.Exec("CREATE TRIGGER block_receipt BEFORE INSERT ON events WHEN NEW.kind='task.updated' BEGIN SELECT RAISE(ABORT,'receipt unavailable'); END"); err != nil {
					t.Error(err)
				}
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "after-stream-prefix" {
						fmt.Fprint(w, "data: {}\n\n")
						w.(http.Flusher).Flush()
						select {
						case <-out.flushed:
						case <-time.After(3 * time.Second):
							t.Error("stream prefix did not reach client")
							return
						}
					}
					fmt.Fprint(w, "data: {\"usage\":{\"prompt_tokens\":17,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
					return
				}
				fmt.Fprint(w, `{"usage":{"prompt_tokens":17,"completion_tokens":3}}`)
			}))
			defer up.Close()
			pauses := 0
			h := Handler{Store: store, Task: "failed", Token: "fixture", Config: Config{Origin: up.URL, Key: "test", Tariff: Tariff{Model: "free", MaxInput: 17}}, Client: up.Client(), Pause: func() { pauses++ }}
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"free","max_tokens":5,"stream":%t,"stream_options":{"include_usage":true}}`, streaming)))
			req.Header.Set("Authorization", "Bearer fixture")
			h.ServeHTTP(out, req)
			task, err := store.Get("failed")
			status, marker := 503, "accounting unavailable"
			if mode == "after-stream-prefix" {
				status, marker = 200, "SBOX_ACCOUNTING_UNAVAILABLE"
			}
			if err != nil || out.Code != status || !strings.Contains(out.Body.String(), marker) || task.HeldTokens != 22 || task.UsedTokens != 0 || pauses != 1 {
				t.Fatalf("response=%d %s, task=%+v, pauses=%d, err=%v", out.Code, out.Body, task, pauses, err)
			}
		})
	}
}

func TestPlainTextReservationAndUnknownContent(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int64
	}{
		{`{"messages":[{"content":"hi"}]}`, 744},
		{`{"messages":[{"content":[{"type":"text","text":"hi"}]}]}`, 744},
		{`{"messages":[{"content":[{"type":"image_url"}]}]}`, 200000},
		{`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"type":"function","function":{"name":"bash","arguments":"{}"}}]},{"role":"tool","content":"ok"}]}`, 776},
		{`{"messages":[{"role":"assistant","tool_calls":[{"type":"function"}]}]}`, 744},
		{`{"messages":[{"role":"assistant","tool_calls":[{"type":"unknown"}]}]}`, 200000},
		{`{"messages":[{"content":[{"type":"tool_use","input":{"cmd":"pwd"}}]},{"content":[{"type":"tool_result","content":[{"type":"text","text":"ok"}]}]}]}`, 776},
		{`{"messages":[{"content":[{"type":"tool_result","content":[{"type":"image"}]}]}]}`, 200000},
	} {
		var in request
		if err := json.Unmarshal([]byte(tc.body), &in); err != nil {
			t.Fatal(err)
		}
		got, err := in.inputReservation(100, 200000, true)
		if strings.Contains(tc.body, "\"type\":\"image") {
			if err == nil {
				t.Fatal("malformed image admitted")
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("reserveInput(%s)=%d, want %d", tc.body, got, tc.want)
		}
	}
}
