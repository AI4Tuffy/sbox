package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sbox/internal/agent"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func TestArchivedPiLeafCannotBindToAnEarlierTurn(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := "real-pi.jsonl"
	archive := "{\"type\":\"session\",\"id\":\"archive\"}\n" +
		"{\"type\":\"message\",\"id\":\"first\",\"message\":{\"role\":\"assistant\",\"timestamp\":7}}\n" +
		"{\"type\":\"message\",\"id\":\"second\",\"parentId\":\"first\",\"message\":{\"role\":\"assistant\",\"timestamp\":9}}\n" +
		"{\"type\":\"compaction\",\"id\":\"compacted\",\"parentId\":\"second\"}\n"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(archive), 0600); err != nil {
		t.Fatal(err)
	}
	for _, stamp := range []int64{0, 9} {
		if leaf, err := sessionLeaf(root, sessionPrefix+name, stamp); err != nil || leaf != "compacted" {
			t.Fatalf("archive leaf = %q, err = %v", leaf, err)
		}
	}
	if _, err := sessionLeaf(root, sessionPrefix+name, 7); err == nil {
		t.Fatal("a stale turn was bound to newer archived state")
	}
	if err := os.WriteFile(path, []byte(archive+"{\"type\":"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionLeaf(root, sessionPrefix+name, 9); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial archive was accepted: %v", err)
	}
}

func TestColdPiRestoreKeepsAccounting(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "sbox.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		id, want string
		limit    int64
	}{{"funded", "IDLE", 1000}, {"exhausted", "PAUSED", 47}} {
		t.Run(tc.id, func(t *testing.T) {
			task := state.Task{ID: tc.id, Engine: "pi", State: "IDLE", Nodes: []state.Node{{Name: "worker", Level: "L2", State: "READY"}}, TokenLimit: tc.limit, UsedTokens: 35, EstimatedTokens: 12, Budget: 0.05, Spent: 0.02}
			if err := db.Create(task); err != nil {
				t.Fatal(err)
			}
			checkpoint := state.Snapshot{ID: "checkpoint-" + tc.id, Leaf: "pi-leaf", Tag: "Saved"}
			if err := db.RecordSnapshot(task.ID, checkpoint, false); err != nil {
				t.Fatal(err)
			}
			if err := db.Recover(); err != nil {
				t.Fatal(err)
			}
			recovered, err := db.Get(task.ID)
			if err != nil || recovered.State != "FAILED" {
				t.Fatalf("recovered task = %+v, error = %v", recovered, err)
			}
			if err := db.RecordSnapshot(task.ID, checkpoint, true); err != nil {
				t.Fatal(err)
			}
			actual, err := db.Get(task.ID)
			if err != nil || actual.State != tc.want || actual.Branch != checkpoint.ID || actual.TokenLimit != task.TokenLimit || actual.UsedTokens != task.UsedTokens || actual.EstimatedTokens != task.EstimatedTokens || actual.Budget != task.Budget || actual.Spent != task.Spent {
				t.Fatalf("restored task = %+v, error = %v", actual, err)
			}
		})
	}
}

func TestSelectedPiSessionCanAdvanceAfterRestore(t *testing.T) {
	root := t.TempDir()
	db, err := state.Open(filepath.Join(root, "sbox.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := &Core{Data: root, Store: db}
	id := "task"
	if err := db.Create(state.Task{ID: id, Engine: "pi", State: "IDLE"}); err != nil {
		t.Fatal(err)
	}
	workspace := c.workspace(id)
	sessions := filepath.Join(filepath.Dir(workspace), "agent-sessions")
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	assertSelected := func(want string) {
		t.Helper()
		if got, err := c.selectedPiSession(id, workspace); err != nil || got != want {
			t.Fatalf("selected Pi session = %q, error %v, want %q", got, err, want)
		}
	}
	assertSelected("")
	operation := state.ID()
	_, fork := rt.RestoredSessionPaths(operation)
	for _, file := range []string{fork, "later-native.jsonl"} {
		if err := os.WriteFile(filepath.Join(sessions, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CommitRestore(id, state.Snapshot{ID: "checkpoint"}, operation, fork); err != nil {
		t.Fatal(err)
	}
	assertSelected(sessionPrefix + fork)
	if err := db.SetPiSession(id, "later-native.jsonl"); err != nil {
		t.Fatal(err)
	}
	assertSelected(sessionPrefix + "later-native.jsonl")
	if err := os.Remove(filepath.Join(sessions, "later-native.jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.selectedPiSession(id, workspace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing selection silently fell back to another Pi conversation: %v", err)
	}
}

func TestRealPiCompletedTurnMatchesArchivedLeaf(t *testing.T) {
	pi := os.Getenv("SBOX_PI_BIN")
	if pi == "" {
		t.Skip("SBOX_PI_BIN is required for the real Pi protocol check")
	}
	const originalPrompt = "Return a short confirmation."
	const restartPrompt = "Confirm the restored conversation."
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "test-task-token" {
			t.Error("unexpected request from Pi")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || strings.Contains(string(body), restartPrompt) && !strings.Contains(string(body), originalPrompt) {
			t.Error("restarted Pi did not send the archived conversation in its provider request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"fixture\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"fixture\",\"content\":[],\"usage\":{\"input_tokens\":17,\"output_tokens\":0}}}\n\n",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Saved turn.\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer model.Close()
	root := t.TempDir()
	sessions := filepath.Join(root, "sessions")
	config := fmt.Sprintf("{\"providers\":{\"sbox\":{\"baseUrl\":%q,\"api\":\"anthropic-messages\",\"apiKey\":\"SBOX_TASK_TOKEN\",\"models\":[{\"id\":\"fixture\",\"contextWindow\":32768,\"maxTokens\":256}]}}}", model.URL)
	if err := os.WriteFile(filepath.Join(root, "models.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, pi, "--mode", "rpc", "--no-tools", "--no-extensions", "--no-skills", "--provider", "sbox", "--model", "fixture", "--session-dir", sessions)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "PI_CODING_AGENT_DIR=" + root, "PI_OFFLINE=1", "SBOX_TASK_TOKEN=test-task-token"}
	s := agent.New(cmd, "pi")
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		for range s.Events() {
		}
	}()
	if err := s.Prompt(originalPrompt); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case event, ok := <-s.Events():
			if !ok || event.TurnFailed {
				t.Fatalf("Pi exited or rejected the turn: %s", event.Data)
			}
			if !event.TurnEnded {
				continue
			}
			if event.CheckpointTimestamp <= 0 {
				t.Fatalf("successful turn has no checkpoint timestamp: %s", event.Data)
			}
			path, err := s.SessionPath(ctx)
			if err != nil {
				t.Fatal(err)
			}
			archive, err := sessionLeaf(root, sessionPrefix+filepath.Base(path), event.CheckpointTimestamp)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("real Pi turn %d matches persisted entry %s", event.CheckpointTimestamp, archive)
			stage, final := rt.RestoredSessionPaths("abcdef1234567890abcdef12")
			dir, err := os.OpenRoot(sessions)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			segment := time.Now()
			staged, err := stageSession(dir, stage, root, sessionPrefix+filepath.Base(path))
			if err != nil {
				t.Fatal(err)
			}
			stageTime := time.Since(segment)
			segment = time.Now()
			if err := s.Switch(ctx, filepath.Join(sessions, staged)); err != nil {
				t.Fatal(err)
			}
			firstSwitch := time.Since(segment)
			segment = time.Now()
			if err := s.Clone(ctx); err != nil {
				t.Fatal(err)
			}
			cloneTime := time.Since(segment)
			segment = time.Now()
			fork, err := s.SessionPath(ctx)
			if err != nil || filepath.Dir(fork) != filepath.Join(sessions, stage) {
				t.Fatalf("Pi fork escaped the staged directory: %q %v", fork, err)
			}
			pathTime := time.Since(segment)
			segment = time.Now()
			if err := publishSession(dir, stage, sessionPrefix+stage+"/"+filepath.Base(fork), final); err != nil {
				t.Fatal(err)
			}
			publishTime := time.Since(segment)
			segment = time.Now()
			if err := s.Switch(ctx, filepath.Join(sessions, final)); err != nil {
				t.Fatal(err)
			}
			t.Logf("Pi native restore segments: stage=%s switchArchive=%s clone=%s sessionPath=%s publish=%s switchFork=%s", stageTime, firstSwitch, cloneTime, pathTime, publishTime, time.Since(segment))
			if actual, err := s.SessionPath(ctx); err != nil || actual != filepath.Join(sessions, final) {
				t.Fatalf("Pi did not reopen the published fork: %q %v", actual, err)
			}
			if actual, err := sessionLeaf(root, sessionPrefix+final, event.CheckpointTimestamp); err != nil || actual != archive {
				t.Fatalf("published Pi fork lost the archived leaf: %q %v", actual, err)
			}
			t.Log("real Pi cloned inside the staged directory and reopened the synced canonical fork")
			if err := dir.RemoveAll(stage); err != nil {
				t.Fatal(err)
			}
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
			canonical := filepath.Join(sessions, final)
			args := agent.Argv("pi", "fixture", canonical)
			restart, stop := context.WithCancel(ctx)
			relaunch := exec.CommandContext(restart, pi, append(args[1:], "--no-tools", "--session-dir", sessions)...)
			relaunch.Dir, relaunch.Env = cmd.Dir, cmd.Env
			reopened := agent.New(relaunch, "pi")
			defer stop()
			if err := reopened.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				stop()
				for range reopened.Events() {
				}
			}()
			if actual, err := reopened.SessionPath(ctx); err != nil || actual != canonical {
				t.Fatalf("restarted Pi opened %q, expected committed fork %q: %v", actual, canonical, err)
			}
			if err := reopened.Prompt(restartPrompt); err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case restarted, ok := <-reopened.Events():
					if !ok || restarted.TurnFailed {
						t.Fatalf("restarted Pi did not complete its real provider request: %s", restarted.Data)
					}
					if restarted.TurnEnded {
						t.Log("real restarted Pi resumed the committed transcript after temporary archive cleanup and despite the abandoned session's newer modification time")
						return
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
