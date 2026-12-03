//go:build sbox_cloud && linux

package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sbox/internal/agent"
	"sbox/internal/proxy"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func TestCloudCascade(t *testing.T) {
	fd, err := strconv.Atoi(os.Getenv("SBOX_CLOUD_GATE"))
	if err != nil {
		t.Skip("use scripts/verify-cloud.py to provision the isolated guest")
	}
	gate := os.NewFile(uintptr(fd), "cloud-gate")
	defer gate.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 95*time.Second)
	defer cancel()
	root := t.TempDir()
	db, err := state.Open(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := rt.ConfigFromEnv()
	cfg.StateDir = filepath.Join(root, "runtime")
	core := New(db, rt.New(cfg), root, "cloud-test-administrator", proxy.Config{})
	defer core.Close()
	tokenLimit := int64(3_000_000)
	task, err := core.create(createInput{Name: "cloud-fixture", TokenLimit: &tokenLimit, Nodes: []nodeInput{{Name: "worker", Level: "L1"}}})
	if err != nil {
		t.Fatal(err)
	}
	b := core.box(task.ID)
	defer func() { b.mu.Lock(); delete(b.nodes, "worker"); b.mu.Unlock() }()
	b.nodes["worker"] = rt.QualificationNode(gate)
	// The fixture upstream streams a known response and waits for the driver's abort.
	started := make(chan struct{}, 1)
	var calls atomic.Int32
	model := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "only-inside-test-upstream" || r.URL.Path != "/v1/messages" {
			t.Error("bad upstream routing")
			http.Error(w, "invalid", 400)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"fixture\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"cloud-test\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		w.(http.Flusher).Flush()
		select {
		case started <- struct{}{}:
		case <-ctx.Done():
		}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer model.Close()
	tariff := proxy.Tariff{Model: "cloud-test", MaxInput: 32768, Input: 1, Cached: 1, CacheWrite: 1, Output: 1}
	h := proxy.Handler{Store: db, Task: task.ID, Token: "temporary-task-token", Config: proxy.Config{Origin: model.URL, Key: "only-inside-test-upstream", Tariff: tariff}, Client: model.Client(),
		Pause: func() { core.workers.Go(func() { core.pause(task.ID) }) }}
	provider := httptest.NewServer(h)
	defer provider.Close()
	modelConfig := map[string]any{"providers": map[string]any{"sbox": map[string]any{"baseUrl": provider.URL, "api": "anthropic-messages", "apiKey": "SBOX_TASK_TOKEN", "models": []any{map[string]any{"id": "cloud-test", "contextWindow": 32768, "maxTokens": 256}}}}}
	home := t.TempDir()
	data, _ := json.Marshal(modelConfig)
	if err = os.WriteFile(filepath.Join(home, "models.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	piCtx, stopPi := context.WithCancel(ctx)
	defer stopPi()
	cmd := exec.CommandContext(piCtx, os.Getenv("SBOX_PI_BIN"), "--mode", "rpc", "--no-tools", "--no-extensions", "--no-skills", "--provider", "sbox", "--model", "cloud-test", "--session-dir", filepath.Join(home, "sessions"))
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PI_CODING_AGENT_DIR=" + home, "SBOX_TASK_TOKEN=temporary-task-token", "PI_OFFLINE=1"}
	session := agent.New(cmd, "pi")
	if err = session.Start(); err != nil {
		t.Fatal(err)
	}
	b.agent, b.cancel = session, stopPi
	core.workers.Go(func() { core.consume(task.ID, b, session) })
	admin := httptest.NewServer(core.HTTP(os.DirFS(root)))
	defer admin.Close()
	local := httptest.NewServer(core.local(task.ID))
	defer local.Close()
	do := func(method, path, body string) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, method, admin.URL+"/api/v1/tasks/"+task.ID+path, strings.NewReader(body))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Authorization", "Bearer cloud-test-administrator")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		return res.StatusCode, string(raw), err
	}
	var durations []time.Duration
	const manual = 24
	for round := 0; round <= manual; round++ {
		if code, body, err := do("POST", "/prompt", `{"text":"Return one test token."}`); err != nil || code != 204 {
			t.Fatalf("prompt: %d %s %v", code, body, err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			events, _ := db.Events(task.ID, 0)
			t.Fatalf("real Pi did not reach the test origin: %v", events[len(events)-min(3, len(events)):])
		}
		jobDone := make(chan error, 1)
		go func() {
			res, err := http.Post(local.URL+"/exec", "application/json", strings.NewReader(`{"node":"worker","argv":["fixture","descendant"],"timeout_ms":6000}`))
			if err == nil {
				defer res.Body.Close()
				var v rt.Result
				err = json.NewDecoder(res.Body).Decode(&v)
				if err == nil && (!v.Cancelled || v.ExitCode != 137) {
					err = fmt.Errorf("unexpected guest execution: %+v", v)
				}
			}
			jobDone <- err
		}()
		deadline := time.Now().Add(3 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			b.mu.Lock()
			var id string
			for key := range b.jobs {
				id = key
			}
			b.mu.Unlock()
			if id != "" {
				out, _ := os.ReadFile(filepath.Join(os.Getenv("SBOX_CLOUD_ROOT"), "workspace/.sbox/logs", id+".log"))
				if strings.Contains(string(out), "group changes denied") {
					ready = true
					break
				}
			}
			time.Sleep(time.Millisecond)
		}
		if !ready {
			t.Fatal("isolated fixture did not start")
		}
		begin := time.Now()
		expect := "IDLE"
		if round < manual {
			if code, body, err := do("POST", "/interrupt", ""); err != nil || code != 204 {
				t.Fatalf("interrupt: %d %s %v", code, body, err)
			}
		} else {
			expect = "PAUSED"
			current, err := db.Get(task.ID)
			if err != nil {
				t.Fatal(err)
			}
			// Leave the active model request funded, with no space for a second one.
			limit := current.Held + current.Spent + 0.000000002
			if code, body, err := do("PATCH", "", fmt.Sprintf(`{"budget_usd":%.9f}`, limit)); err != nil || code != 200 {
				t.Fatalf("set budget: %d %s %v", code, body, err)
			}
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"cloud-test","max_tokens":1,"messages":[]}`))
			req.Header.Set("x-api-key", "temporary-task-token")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != 429 {
				t.Fatalf("quota response %d", w.Code)
			}
		}
		if err := <-jobDone; err != nil {
			t.Fatal(err)
		}
		for {
			current, err := db.Get(task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if current.State == expect && current.Held == 0 {
				break
			}
			if time.Since(begin) > 3*time.Second {
				t.Fatalf("cleanup: %+v", current)
			}
			time.Sleep(time.Millisecond)
		}
		b.mu.Lock()
		warm := b.agent == session && len(b.jobs) == 0
		b.mu.Unlock()
		if !warm {
			t.Fatal("quiescent Pi session or guest job lease did not survive cleanly")
		}
		if round < manual {
			durations = append(durations, time.Since(begin))
		}
	}
	slices.Sort(durations)
	p95 := durations[(len(durations)*95+99)/100-1]
	t.Logf("real Pi + REST + Supervisor + guest namespace: n=%d interrupt P95=%v; budget 429 -> PAUSED and descendant reaped; TLS fixture calls=%d", manual, p95, calls.Load())
	if p95 > 50*time.Millisecond {
		t.Fatalf("portable chain P95 above 50 ms: %v", p95)
	}
}
