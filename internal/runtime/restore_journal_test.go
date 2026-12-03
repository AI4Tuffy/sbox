package runtime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"sbox/internal/state"
)

const interruptedRestoreID = "1234567890abcdef12345678"

func TestRestoreJournalSurvivesKilledDaemon(t *testing.T) {
	for _, phase := range []string{"partial-original", "partial-target", "during-rollback", "before-commit", "after-commit"} {
		t.Run(phase, func(t *testing.T) {
			data := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRestoreCrashProcess$")
			cmd.Env = append(os.Environ(), "SBOX_RESTORE_TEST_ROOT="+data, "SBOX_RESTORE_TEST_PHASE="+phase)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cmd.Process.Kill()
					cmd.Wait()
				}
			}()
			line, err := bufio.NewReader(out).ReadString('\n')
			if err != nil || line != "interrupted restore ready\n" {
				t.Fatalf("restore subprocess did not reach %s: %q %v", phase, line, err)
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil {
				t.Fatal("restore subprocess survived SIGKILL")
			}
			db, err := state.Open(filepath.Join(data, "state.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for range 2 {
				if err := recoverWorkspaceRestores(t.Context(), data, db.RestoreIsCommitted); err != nil {
					t.Fatal(err)
				}
			}
			taskDir := filepath.Join(data, "tasks", "task")
			workspace := filepath.Join(taskDir, "workspace")
			files := restoreFilePaths(workspace, interruptedRestoreID)
			sessions := filepath.Join(taskDir, "agent-sessions")
			piStage, piFinal := RestoredSessionPaths(interruptedRestoreID)
			archive := filepath.Join(data, "snapshots", "task", "checkpoint")
			assertRestoreContent(t, filepath.Join(archive, "immutable"), "original snapshot bytes")
			assertRestoreContent(t, filepath.Join(sessions, "existing.jsonl"), "existing Pi session")
			for _, p := range []string{files.stage, journalPath(workspace), filepath.Join(filepath.Dir(archive), ".restore-vmm-"+interruptedRestoreID)} {
				assertRestoreAbsent(t, p)
			}
			actual, err := db.Get("task")
			if err != nil || actual.UsedTokens != 42 || actual.EstimatedTokens != 7 || actual.Spent != .02 {
				t.Fatalf("billing changed during replay: %+v %v", actual, err)
			}
			active, operation, err := db.PiSession("task")
			if err != nil {
				t.Fatal(err)
			}
			if phase == "after-commit" {
				assertRestoreContent(t, filepath.Join(workspace, "shared"), "target")
				assertRestoreContent(t, filepath.Join(workspace, "target-only"), "target")
				assertRestoreContent(t, filepath.Join(sessions, piFinal), "new native Pi session")
				assertRestoreAbsent(t, filepath.Join(workspace, "old-only"))
				if actual.Branch != "checkpoint" {
					t.Fatal(actual.Branch)
				}
				if active != piFinal || operation != interruptedRestoreID {
					t.Fatalf("committed active session = %q, operation = %q", active, operation)
				}
			} else {
				assertRestoreContent(t, filepath.Join(workspace, "shared"), "original")
				assertRestoreContent(t, filepath.Join(workspace, "old-only"), "original")
				assertRestoreAbsent(t, filepath.Join(workspace, "target-only"))
				assertRestoreAbsent(t, filepath.Join(sessions, piStage))
				assertRestoreAbsent(t, filepath.Join(sessions, piFinal))
				if actual.Branch != "original" {
					t.Fatal(actual.Branch)
				}
				if active != "existing.jsonl" || operation != "" {
					t.Fatalf("rolled back active session = %q, operation = %q", active, operation)
				}
			}
			t.Logf("SIGKILL at %s: restarted twice, workspace and Pi agree with SQLite; usage preserved", phase)
		})
	}
}

func TestRestoreCrashProcess(t *testing.T) {
	data := os.Getenv("SBOX_RESTORE_TEST_ROOT")
	if data == "" {
		return
	}
	phase := os.Getenv("SBOX_RESTORE_TEST_PHASE")
	db, err := state.Open(filepath.Join(data, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Create(state.Task{ID: "task", State: "IDLE", Branch: "original", UsedTokens: 42, EstimatedTokens: 7, Spent: .02}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPiSession("task", "existing.jsonl"); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(data, "tasks", "task")
	workspace := makeFixtureDir(t, filepath.Join(taskDir, "workspace"))
	archive := makeFixtureDir(t, filepath.Join(data, "snapshots", "task", "checkpoint"))
	makeFixtureDir(t, filepath.Join(filepath.Dir(archive), ".restore-vmm-"+interruptedRestoreID))
	writeFixture(t, filepath.Join(archive, "immutable"), "original snapshot bytes")
	sessions := makeFixtureDir(t, filepath.Join(taskDir, "agent-sessions"))
	writeFixture(t, filepath.Join(sessions, "existing.jsonl"), "existing Pi session")
	piStage, piFinal := RestoredSessionPaths(interruptedRestoreID)
	makeFixtureDir(t, filepath.Join(sessions, piStage))
	writeFixture(t, filepath.Join(sessions, piStage, "archive.jsonl"), "staged archive")
	writeFixture(t, filepath.Join(sessions, piFinal), "new native Pi session")
	writeFixture(t, filepath.Join(workspace, "shared"), "original")
	writeFixture(t, filepath.Join(workspace, "old-only"), "original")
	journal, err := beginRestore(workspace, interruptedRestoreID)
	if err != nil {
		t.Fatal(err)
	}
	files := journal.files
	makeFixtureDir(t, files.next)
	writeFixture(t, filepath.Join(files.next, "shared"), "target")
	writeFixture(t, filepath.Join(files.next, "target-only"), "target")
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if phase == "before-commit" || phase == "after-commit" {
		require(journal.place(t.Context()))
		if phase == "after-commit" {
			_, file := RestoredSessionPaths(interruptedRestoreID)
			require(db.CommitRestore("task", state.Snapshot{ID: "checkpoint"}, interruptedRestoreID, file))
		}
	} else {
		makeFixtureDir(t, files.old)
		require(journal.advance(restoreMovingOld))
		require(os.Rename(filepath.Join(workspace, "shared"), filepath.Join(files.old, "shared")))
		if phase == "partial-target" || phase == "during-rollback" {
			require(os.Rename(filepath.Join(workspace, "old-only"), filepath.Join(files.old, "old-only")))
			require(syncDirectories(workspace, files.old))
			require(journal.advance(restoreInstalling))
			require(os.Rename(filepath.Join(files.next, "shared"), filepath.Join(workspace, "shared")))
		}
		if phase == "during-rollback" {
			require(os.Rename(filepath.Join(workspace, "shared"), filepath.Join(files.next, "shared")))
			require(syncDirectories(workspace, files.next))
			require(journal.advance(restoreMovingOld))
			require(os.Rename(filepath.Join(files.old, "shared"), filepath.Join(workspace, "shared")))
		}
	}
	fmt.Println("interrupted restore ready")
	time.Sleep(time.Minute)
	t.Fatal("expected the parent to kill the interrupted restore")
}

func assertRestoreContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("read %s: got %q and %v, want %q", path, got, err, want)
	}
}

func assertRestoreAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected remaining path %s: %v", path, err)
	}
}
