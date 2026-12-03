package runtime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

func killGroup(ctx context.Context, group string, known ...*sandboxProcess) error {
	waitKnown := func() error {
		for _, p := range known {
			select {
			case <-p.done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	if _, err := os.Stat(group); errors.Is(err, os.ErrNotExist) {
		return waitKnown()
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
	// Join supervised processes via Wait notifications before checking for
	// remaining descendants. Repeated cgroup reads during VMM teardown
	// charge both the allocator and the control CPU.
	if err := waitKnown(); err != nil {
		return err
	}
	if err := waitCgroupState(ctx, group, "populated 0"); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("waiting for empty cgroup %s: %w", group, err)
	}
	return removeGroupTree(group)
}

// cgroup.events notifications can be kernel-coalesced for 10 ms. Read the
// live kernfs value immediately and back off on slow transitions without
// allocating or reopening the file on each check.
func waitCgroupState(ctx context.Context, group, field string) error {
	events, err := os.Open(filepath.Join(group, "cgroup.events"))
	if err != nil {
		return err
	}
	defer events.Close()
	var storage [256]byte
	ready := func() (bool, error) {
		n, err := events.ReadAt(storage[:], 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		for line := range bytes.Lines(storage[:n]) {
			if bytes.Equal(bytes.TrimSpace(line), []byte(field)) {
				return true, nil
			}
		}
		return false, nil
	}
	if ok, err := ready(); ok || err != nil {
		return err
	}
	delay := 150 * time.Microsecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if ok, err := ready(); ok || err != nil {
				return err
			}
			delay = min(2*time.Millisecond, delay*2)
			timer.Reset(delay)
		}
	}
}

func removeGroupTree(group string) error {
	// Controller pseudo-files do not prevent rmdir. Most groups are leaves.
	if err := os.Remove(group); err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	} else if !errors.Is(err, syscall.EBUSY) && !errors.Is(err, syscall.ENOTEMPTY) {
		return err
	}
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
