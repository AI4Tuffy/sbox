package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// Keep writable conversation history outside the compute export, on the
// independently capped session project.
func (m *Manager) sessionDir(ctx context.Context, task, workspace string) (string, error) {
	path := filepath.Join(filepath.Dir(workspace), "agent-sessions")
	if e := os.Mkdir(path, 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return "", e
	}
	dir, e := openDirectory(path)
	if e != nil {
		return "", e
	}
	defer dir.Close()
	if _, e := inspectRestoreSessions(path); e != nil {
		return "", e
	}
	if e = m.configureQuota(ctx, task+"/sessions", path, dir, quotaHardBytes, quotaHardInodes); e != nil {
		return "", e
	}
	if e = dir.Chown(m.cfg.HostUID, m.cfg.HostGID); e != nil {
		return "", e
	}
	return path, dir.Chmod(0700)
}

func snapshotPiSession(ctx context.Context, sessions, archive, name string) error {
	if err := requireSnapshotEntry(sessions, os.ModeDir); err != nil {
		return err
	}
	source := filepath.Join(sessions, name)
	if err := requireSnapshotEntry(source, 0); err != nil {
		return err
	}
	if err := os.Mkdir(archive, 0700); err != nil {
		return err
	}
	// The Agent Box is frozen here, so the verified active file cannot be
	// replaced during the reflink and its owner is retained in the archive.
	return cloneWorkspace(ctx, source, filepath.Join(archive, name))
}
