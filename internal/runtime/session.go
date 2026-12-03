package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Keep writable conversation history outside the compute export, on the
// same XFS project account as the workspace.
func (m *Manager) sessionDir(ctx context.Context, workspace string) (string, error) {
	path := filepath.Join(filepath.Dir(workspace), "agent-sessions")
	if e := os.Mkdir(path, 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return "", e
	}
	root, e := openDirectory(workspace)
	if e != nil {
		return "", e
	}
	defer root.Close()
	attrs, e := xfsAttrs(root)
	if e != nil || attrs.Project == 0 {
		return "", errors.Join(e, errors.New("missing workspace project"))
	}
	dir, e := openDirectory(path)
	if e != nil {
		return "", e
	}
	defer dir.Close()
	current, e := xfsAttrs(dir)
	if e != nil {
		return "", e
	}
	if current.Project != attrs.Project || current.Flags&projectInherit == 0 {
		if _, e = outputCommand(ctx, m.cfg.XFSQuota, "-x", "-c", fmt.Sprintf("project -s -p %s %d", path, attrs.Project), path); e != nil {
			return "", e
		}
		current, e = xfsAttrs(dir)
		if e != nil || current.Project != attrs.Project || current.Flags&projectInherit == 0 {
			return "", errors.Join(e, errors.New("session quota assignment failed"))
		}
	}
	if e = dir.Chown(m.cfg.HostUID, m.cfg.HostGID); e != nil {
		return "", e
	}
	return path, dir.Chmod(0700)
}
