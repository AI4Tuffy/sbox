package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreProjectRejectsExternalPiHardlink(t *testing.T) {
	root := t.TempDir()
	sessions := makeFixtureDir(t, filepath.Join(root, "agent-sessions"))
	session := filepath.Join(sessions, "same.jsonl")
	writeFixture(t, session, "session")
	inside := filepath.Join(sessions, "same-copy.jsonl")
	if err := os.Link(session, inside); err != nil {
		t.Fatal(err)
	}
	tree, err := inspectRestoreSessions(sessions)
	if err != nil || len(tree.paths) != 3 || tree.inodes != 2 {
		t.Fatalf("internal alias should count one file inode: %+v %v", tree, err)
	}
	if err := os.Link(session, filepath.Join(root, "unrelated.jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectRestoreSessions(sessions); err == nil || !strings.Contains(err.Error(), "linked outside") {
		t.Fatalf("external inode alias was accepted for project reassignment: %v", err)
	}
}
