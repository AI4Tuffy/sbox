package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Recover exclusively claims the runtime directory and reaps command groups
// recorded there by a previous daemon. Call it before exposing the API.
func (m *Manager) Recover(ctx context.Context) error {
	return m.recover(ctx, nil)
}

// RecoverWithWorkspaces replays interrupted restores after stopping stale
// execution domains and before the daemon lets Pi or a guest open a workspace.
func (m *Manager) RecoverWithWorkspaces(ctx context.Context, data string, committed func(task, operation string) (bool, error)) error {
	if !filepath.IsAbs(data) || committed == nil {
		return errors.New("workspace recovery requires a data directory and a commit resolver")
	}
	return m.recover(ctx, func() error { return recoverWorkspaceRestores(ctx, data, committed) })
}

func (m *Manager) recover(ctx context.Context, recoverWorkspaces func() error) error {
	if os.Geteuid() != 0 {
		if recoverWorkspaces != nil {
			return recoverWorkspaces()
		}
		return nil
	}
	if err := m.stateRoot(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lease != nil {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(m.cfg.StateDir, "daemon.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return fmt.Errorf("runtime state already has an owner: %w", err)
	}
	m.lease = lock
	err = m.reapStale(ctx)
	if err == nil && recoverWorkspaces != nil {
		err = recoverWorkspaces()
	}
	if err != nil {
		m.lease = nil
		return errors.Join(err, lock.Close())
	}
	return nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lease == nil {
		return nil
	}
	file := m.lease
	m.lease = nil
	return file.Close()
}

func (m *Manager) reapStale(ctx context.Context) error {
	entries, err := os.ReadDir(m.cfg.StateDir)
	if err != nil {
		return err
	}
	var stale []string
	for _, entry := range entries {
		id := entry.Name()
		suffix, ok := strings.CutPrefix(id, "sbox-")
		if !ok || len(suffix) != 20 || !entry.IsDir() {
			continue
		}
		if _, err := hex.DecodeString(suffix); err != nil {
			continue
		}
		stale = append(stale, filepath.Join(m.cfg.StateDir, id))
		for _, parent := range []string{m.cfg.TargetsCgroup, m.cfg.AgentCgroup} {
			if !strings.HasPrefix(parent, "/sys/fs/cgroup/") || filepath.Clean(parent) != parent {
				return fmt.Errorf("invalid cgroup recovery path %q", parent)
			}
			group := filepath.Join(parent, id)
			if err := killGroup(ctx, group); err != nil {
				return err
			}
		}
	}
	// Several bundles can refer to the same task namespace. Reap every
	// recorded process group before removing shared namespace handles.
	for _, dir := range stale {
		if err := m.recoverNamespaces(ctx, dir); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}

func killGroup(ctx context.Context, group string) error {
	if _, err := os.Stat(group); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(group, &fs); err != nil || fs.Type != 0x63677270 {
		return unavailable("invalid recovery cgroup %s", group)
	}
	if err := os.WriteFile(filepath.Join(group, "cgroup.kill"), []byte("1"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(filepath.Join(group, "cgroup.events"))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "populated 0\n") {
			return removeGroupTree(group)
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), fmt.Errorf("stale cgroup %s is still populated", group))
		case <-ticker.C:
		}
	}
}

func removeGroupTree(group string) error {
	if err := syscall.Rmdir(group); err == nil || errors.Is(err, syscall.ENOENT) {
		return nil
	} else if !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EBUSY) {
		return err
	}
	entries, err := os.ReadDir(group)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err := removeGroupTree(filepath.Join(group, entry.Name())); err != nil {
				return err
			}
		}
	}
	err = os.Remove(group)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
