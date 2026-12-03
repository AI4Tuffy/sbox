package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreMountProjectRejectsLinkedInstructionAnchor(t *testing.T) {
	workspace := makeFixtureDir(t, filepath.Join(t.TempDir(), "workspace"))
	writeAgentMountFixture(t, workspace)
	if err := os.Remove(filepath.Join(workspace, agentMetadataDir, agentSessionsDir, "anchor")); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(workspace, "ordinary-file")
	if err := os.Link(filepath.Join(workspace, piInstructions), alias); err != nil {
		t.Fatal(err)
	}
	j, err := beginRestore(workspace, interruptedRestoreID, true)
	if err != nil {
		t.Fatal(err)
	}
	var tree restoreSessionTree
	if err := j.inspectAgentMountAnchors(&tree); err == nil {
		t.Fatal("quota preparation admitted an instruction inode with a second reference")
	}
	assertRestoreContent(t, alias, "first agent instructions anchor")
	if j.Phase != restorePreparing {
		t.Fatalf("preflight allowed a workspace cut: %s", j.Phase)
	}
}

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
