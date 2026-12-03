package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
)

const (
	agentMetadataDir   = ".sbox"
	agentSessionsDir   = "sessions"
	piInstructions     = "AGENTS.md"
	claudeInstructions = "CLAUDE.md"
)

var agentRootMounts = []string{agentMetadataDir, piInstructions, claudeInstructions}

func agentMountAnchors(workspace string) []string {
	metadata := filepath.Join(workspace, agentMetadataDir)
	return []string{metadata, filepath.Join(metadata, agentSessionsDir), filepath.Join(workspace, piInstructions), filepath.Join(workspace, claudeInstructions)}
}

func validateAgentMounts(workspace string) error {
	for i, path := range agentMountAnchors(workspace) {
		var mode os.FileMode
		if i < 2 {
			mode = os.ModeDir
		}
		if err := requireSnapshotEntry(path, mode); err != nil {
			return fmt.Errorf("agent mount anchor %s: %w", path, err)
		}
	}
	return nil
}

func (j *restoreJournal) prepareAgentMountStaging() error {
	if !j.AgentMounts {
		return nil
	}
	old := filepath.Join(j.files.old, agentMetadataDir)
	next := filepath.Join(j.files.next, agentMetadataDir)
	if err := os.Mkdir(old, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(next, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := requireSnapshotEntry(next, os.ModeDir); err != nil {
		return err
	}
	// The captured placeholders must never replace a live mount's dentry.
	// Drop only their staged copies and retain the source snapshot untouched.
	for _, path := range []string{filepath.Join(j.files.next, piInstructions), filepath.Join(j.files.next, claudeInstructions), filepath.Join(next, agentSessionsDir)} {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if j.TargetProject == 0 {
		return nil
	}
	// This wrapper lives only in staging. Free its reference from the
	// target project so the preserved live directory can take its place.
	dir, err := openDirectory(next)
	if err != nil {
		return err
	}
	return errors.Join(setRestoreAttributes(dir, 0, false), dir.Close())
}

func (j *restoreJournal) moveWorkspaceEntries(from, to string, move func(string, string, ...string) error) error {
	if !j.AgentMounts {
		return move(from, to)
	}
	if err := move(from, to, agentRootMounts...); err != nil {
		return err
	}
	return move(filepath.Join(from, agentMetadataDir), filepath.Join(to, agentMetadataDir), agentSessionsDir)
}

func (j *restoreJournal) syncWorkspaceEntries(paths ...string) error {
	if j.AgentMounts {
		for _, path := range paths {
			paths = append(paths, filepath.Join(path, agentMetadataDir))
		}
	}
	return syncDirectories(paths...)
}

func hasOnlyAgentMounts(path string, anchors []string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !slices.Contains(anchors, entry.Name()) {
			return false, nil
		}
	}
	return true, nil
}

func (j *restoreJournal) inspectWorkspaceMounts(tree *restoreSessionTree) error {
	workspace := j.files.workspace
	var rootMounts []string
	if j.AgentMounts {
		rootMounts = agentRootMounts
	}
	if only, err := hasOnlyAgentMounts(workspace, rootMounts); err != nil || !only {
		return errors.Join(err, errors.New("workspace entries remain before the project switch"))
	}
	if !j.AgentMounts {
		return nil
	}
	metadata := filepath.Join(workspace, agentMetadataDir)
	if err := requireSnapshotEntry(metadata, os.ModeDir); err != nil {
		return err
	}
	if only, err := hasOnlyAgentMounts(metadata, []string{agentSessionsDir}); err != nil || !only {
		return errors.Join(err, errors.New("workspace metadata entries remain before the project switch"))
	}
	return j.inspectAgentMountAnchors(tree)
}

func (j *restoreJournal) inspectAgentMountAnchors(tree *restoreSessionTree) error {
	if !j.AgentMounts {
		return nil
	}
	workspace := j.files.workspace
	if err := validateAgentMounts(workspace); err != nil {
		return err
	}
	metadata := filepath.Join(workspace, agentMetadataDir)
	if only, err := hasOnlyAgentMounts(filepath.Join(metadata, agentSessionsDir), nil); err != nil || !only {
		return errors.Join(err, errors.New("agent session mount placeholder is not empty"))
	}
	base, err := os.Stat(workspace)
	if err != nil {
		return err
	}
	device := base.Sys().(*syscall.Stat_t).Dev
	for _, path := range agentMountAnchors(workspace) {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		inode := info.Sys().(*syscall.Stat_t)
		if inode.Dev != device || (info.Mode().IsRegular() && inode.Nlink != 1) {
			return errors.New("workspace mount anchor is linked outside its quota project")
		}
		tree.paths = append(tree.paths, path)
		tree.blocks += uint64(inode.Blocks)
		tree.inodes++
	}
	return nil
}
