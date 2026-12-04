package control

import (
	"bytes"
	"context"
	"encoding/json"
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
	"sbox/internal/proxy"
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
	sibling := `{"type":"message","id":"sibling","parentId":"first","message":{"role":"assistant","timestamp":11}}` + "\n"
	if err := os.WriteFile(path, []byte(archive+sibling), 0600); err != nil {
		t.Fatal(err)
	}
	if leaf, err := sessionLeaf(root, sessionPrefix+name, 9, "compacted"); err != nil || leaf != "compacted" {
		t.Fatalf("active branch shadowed by a later sibling: %s %v", leaf, err)
	}
	if _, err := sessionLeaf(root, sessionPrefix+name, 11, "compacted"); err == nil {
		t.Fatal("accepted the sibling's turn")
	}
	if err := os.WriteFile(path, []byte(archive+"{\"type\":"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionLeaf(root, sessionPrefix+name, 9); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial archive was accepted: %v", err)
	}
}

func TestLegacyColdPiSelectionSkipsTornNewestTranscript(t *testing.T) {
	dir := t.TempDir()
	row := `{"type":"session","id":"one","version":3}` + "\n"
	for i, file := range []struct{ name, data string }{{"older.jsonl", row}, {"newest.jsonl", row + "{"}} {
		path := filepath.Join(dir, file.name)
		if err := os.WriteFile(path, []byte(file.data), 0600); err != nil {
			t.Fatal(err)
		}
		at := time.Unix(int64(i), 0)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := latestPiSession(dir); err != nil || got != sessionPrefix+"older.jsonl" {
		t.Fatalf("legacy cold selection %q: %v", got, err)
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
	const abandonedPrompt = "This turn belongs only to the abandoned branch."
	const fastPrompt = "Continue the restored branch with a new turn."
	const restartPrompt = "Confirm the restored conversation."
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "test-task-token" {
			t.Error("unexpected request from Pi")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		transcript := string(body)
		restoring := strings.Contains(transcript, fastPrompt) || strings.Contains(transcript, restartPrompt)
		if err != nil || restoring && (!strings.Contains(transcript, originalPrompt) || strings.Contains(transcript, abandonedPrompt)) ||
			strings.Contains(transcript, restartPrompt) && !strings.Contains(transcript, fastPrompt) {
			t.Error("real Pi did not send the expected independent branch in its provider request")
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
			originalBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			checkpoint := t.TempDir()
			archivedDir := filepath.Join(checkpoint, "sessions")
			if err := os.Mkdir(archivedDir, 0700); err != nil {
				t.Fatal(err)
			}
			originalName := filepath.Base(path)
			archiveFile := filepath.Join(archivedDir, originalName)
			if err := os.WriteFile(archiveFile, originalBytes, 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Prompt(abandonedPrompt); err != nil {
				t.Fatal(err)
			}
			awaitPiFixtureTurn(t, ctx, s)
			abandonedBytes, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(abandonedBytes, []byte(abandonedPrompt)) {
				t.Fatalf("original native session did not record its abandoned turn: %v", err)
			}
			stage, final := rt.RestoredSessionPaths("abcdef1234567890abcdef12")
			dir, err := os.OpenRoot(sessions)
			if err != nil {
				t.Fatal(err)
			}
			defer dir.Close()
			segment := time.Now()
			staged, err := stageSession(dir, stage, checkpoint, sessionPrefix+originalName)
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
			const legacy = "migration.jsonl"
			legacyBytes := bytes.Replace(originalBytes, []byte(`"version":3`), []byte(`"version":2`), 1)
			if bytes.Equal(legacyBytes, originalBytes) {
				t.Fatal("installed Pi did not create the expected v3 archive")
			}
			if err := os.WriteFile(filepath.Join(archivedDir, legacy), legacyBytes, 0600); err != nil {
				t.Fatal(err)
			}
			assertRealPiMigratesArchive(t, ctx, s, dir, checkpoint, legacy, archive, event.CheckpointTimestamp)
			if err := s.Switch(ctx, path); err != nil {
				t.Fatal(err)
			}
			const rejected = "restored-rejected.jsonl"
			ready, err := persistPiFork(ctx, dir, checkpoint, sessionPrefix+originalName, archive, rejected)
			if err != nil || !ready {
				t.Fatalf("could not stage the rejected Pi fork: %v", err)
			}
			if err := s.Switch(ctx, filepath.Join(sessions, rejected)); err != nil {
				t.Fatal(err)
			}
			if err := s.Switch(ctx, path); err != nil {
				t.Fatal(err)
			}
			if actual, err := s.SessionPath(ctx); err != nil || actual != path {
				t.Fatalf("Pi could not resume the live branch after rejecting a staged fork: %q %v", actual, err)
			}
			if err := dir.Remove(rejected); err != nil {
				t.Fatal(err)
			}
			const fast = "restored-fast.jsonl"
			segment = time.Now()
			published, err := persistPiFork(ctx, dir, checkpoint, sessionPrefix+originalName, archive, fast)
			if err != nil || !published {
				t.Fatalf("could not directly publish a compatible Pi fork: %t %v", published, err)
			}
			fastPublish := time.Since(segment)
			assertPiForkEquivalent(t, dir, final, fast, sessionPrefix+originalName)
			canonical := filepath.Join(sessions, fast)
			segment = time.Now()
			if err := s.Switch(ctx, canonical); err != nil {
				t.Fatal(err)
			}
			t.Logf("Pi direct native restore segments: publish=%s switch=%s", fastPublish, time.Since(segment))
			if err := s.Prompt(fastPrompt); err != nil {
				t.Fatal(err)
			}
			awaitPiFixtureTurn(t, ctx, s)
			for file, want := range map[string][]byte{path: abandonedBytes, archiveFile: originalBytes} {
				if actual, err := os.ReadFile(file); err != nil || !bytes.Equal(actual, want) {
					t.Fatalf("new Pi turn changed its original or immutable archive %s: %v", file, err)
				}
			}
			later := time.Now().Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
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
			awaitPiFixtureTurn(t, ctx, reopened)
			t.Log("real reopened Pi preserved the committed branch and later turns despite the abandoned session's newer modification time")
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func awaitPiFixtureTurn(t *testing.T, ctx context.Context, s *agent.Session) {
	t.Helper()
	for {
		select {
		case event, ok := <-s.Events():
			if !ok || event.TurnFailed {
				t.Fatalf("Pi did not complete its real provider request: %s", event.Data)
			}
			if event.TurnEnded {
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func assertPiForkEquivalent(t *testing.T, root *os.Root, native, direct, source string) {
	t.Helper()
	headers := make(map[string]piForkHeader, 2)
	bodies := make(map[string][]byte, 2)
	for _, name := range []string{native, direct} {
		raw, err := root.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		header, body, ok := bytes.Cut(raw, []byte{'\n'})
		var parsed piForkHeader
		if err := json.Unmarshal(header, &parsed); !ok || err != nil {
			t.Fatalf("invalid native header for %s: %v", name, err)
		}
		headers[name], bodies[name] = parsed, body
	}
	newHeader, oldHeader := headers[direct], headers[native]
	if newHeader.ID == oldHeader.ID || len(newHeader.ID) != 36 || newHeader.ID[14] != '7' || newHeader.Type != oldHeader.Type ||
		newHeader.Version != oldHeader.Version || newHeader.Cwd != oldHeader.Cwd || newHeader.ParentSession != source || !bytes.Equal(bodies[direct], bodies[native]) {
		t.Fatalf("direct fork differs from native Pi lineage or entries: direct=%+v native=%+v", newHeader, oldHeader)
	}
}

func assertRealPiMigratesArchive(t *testing.T, ctx context.Context, s *agent.Session, dir *os.Root, checkpoint, legacy, leaf string, timestamp int64) {
	t.Helper()
	stage, final := rt.RestoredSessionPaths("abcdef1234567890abcdef13")
	if fast, err := persistPiFork(ctx, dir, checkpoint, sessionPrefix+legacy, leaf, final); err != nil || fast {
		t.Fatalf("v2 Pi archive did not select native migration: %t %v", fast, err)
	}
	staged, err := stageSession(dir, stage, checkpoint, sessionPrefix+legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Switch(ctx, filepath.Join(dir.Name(), staged)); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone(ctx); err != nil {
		t.Fatal(err)
	}
	native, err := s.SessionPath(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishSession(dir, stage, sessionPrefix+stage+"/"+filepath.Base(native), final); err != nil {
		t.Fatal(err)
	}
	defer dir.RemoveAll(stage)
	if err := s.Switch(ctx, filepath.Join(dir.Name(), final)); err != nil {
		t.Fatal(err)
	}
	if got, err := sessionLeaf(filepath.Dir(dir.Name()), sessionPrefix+final, timestamp); err != nil || got != leaf {
		t.Fatalf("real Pi migration lost the archived leaf: %s %v", got, err)
	}
	migrated, err := dir.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := bytes.Cut(migrated, []byte{'\n'})
	var header piForkHeader
	if err := json.Unmarshal(line, &header); err != nil || header.Version != piForkVersion {
		t.Fatalf("real Pi did not publish a v3 fork: %+v %v", header, err)
	}
	archived, err := os.ReadFile(filepath.Join(checkpoint, "sessions", legacy))
	if err != nil || !bytes.Contains(archived, []byte(`"version":2`)) {
		t.Fatalf("Pi migration modified the immutable source: %v", err)
	}
	t.Log("real Pi opened a migrated v2 archive as an independent v3 session")
}

func TestSnapshotRetentionPreservesPiAndRestoredBranch(t *testing.T) {
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := New(db, rt.New(rt.ConfigFromEnv()), dir, "test", proxy.Config{})
	defer c.Close()
	task, err := c.create(createInput{Name: "retention"})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "snapshots", task.ID)
	old := time.Now().AddDate(0, 0, -32).Format(time.RFC3339Nano)
	for _, id := range []string{"first", "second", "third", "latest"} {
		if err := os.MkdirAll(filepath.Join(root, id), 0700); err != nil {
			t.Fatal(err)
		}
		if err := db.RecordSnapshot(task.ID, state.Snapshot{ID: id, At: old}, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordSnapshot(task.ID, state.Snapshot{ID: "second", At: old}, true); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(filepath.Dir(c.workspace(task.ID)), "agent-sessions")
	if err := os.Mkdir(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sessions, "user.jsonl")
	if err := os.WriteFile(file, []byte("Pi"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.RetireSnapshot(task.ID, "first"); err != nil {
		t.Fatal(err)
	} // crash before unlink
	if err := c.pruneSnapshots(task.ID, time.Now().AddDate(0, 0, -30), ""); err != nil {
		t.Fatal(err)
	}
	points, err := db.Snapshots(task.ID)
	if err != nil || len(points) != 2 || points[0].ID != "second" || points[1].ID != "latest" {
		t.Fatalf("points %v %v", points, err)
	}
	for _, id := range []string{"first", "third"} {
		if _, err := os.Stat(filepath.Join(root, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(id, err)
		}
	}
	if err := c.pruneSnapshots(task.ID, time.Time{}, "second"); err == nil {
		t.Fatal("retired selected snapshot")
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "Pi" {
		t.Fatal("automated cleanup changed the Pi file")
	}
	if err := c.deletePiSession(task.ID, "user.jsonl"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
