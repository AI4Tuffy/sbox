package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type snapshotManifest struct {
	TaskID string   `json:"task_id"`
	Nodes  []string `json:"nodes"`
}

func snapshotLock(nodes []*Node) ([]*Node, snapshotManifest, error) {
	if len(nodes) == 0 {
		return nil, snapshotManifest{}, errors.New("snapshot needs an active L2 node")
	}
	ordered := slices.Clone(nodes)
	for _, n := range ordered {
		if n == nil || n.spec.Level != "L2" || n.vm == nil {
			return nil, snapshotManifest{}, unavailable("VM-memory snapshots require Cloud Hypervisor")
		}
		if n.spec.TaskID != nodes[0].spec.TaskID || n.spec.Workspace != nodes[0].spec.Workspace {
			return nil, snapshotManifest{}, errors.New("snapshot nodes must share a task workspace")
		}
	}
	slices.SortFunc(ordered, func(a, b *Node) int { return strings.Compare(a.id, b.id) })
	manifest := snapshotManifest{TaskID: ordered[0].spec.TaskID}
	for i, n := range ordered {
		if !n.transition.TryLock() {
			for _, locked := range ordered[:i] {
				locked.transition.Unlock()
			}
			return nil, snapshotManifest{}, errors.New("a snapshot node has active work")
		}
		manifest.Nodes = append(manifest.Nodes, n.id)
	}
	return ordered, manifest, nil
}

func unlockSnapshot(nodes []*Node) {
	for _, n := range nodes {
		n.transition.Unlock()
	}
}

func (m *Manager) freezeAgent(ctx context.Context, task string) (func() error, error) {
	group := filepath.Join(m.cfg.AgentCgroup, key(task, "agent"))
	flag := filepath.Join(group, "cgroup.freeze")
	if _, err := os.Stat(flag); errors.Is(err, os.ErrNotExist) {
		return func() error { return nil }, nil
	} else if err != nil {
		return nil, err
	}
	if err := os.WriteFile(flag, []byte("1"), 0); err != nil {
		return nil, err
	}
	thaw := func() error { return os.WriteFile(flag, []byte("0"), 0) }
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := os.ReadFile(filepath.Join(group, "cgroup.events"))
		if err != nil {
			return nil, errors.Join(err, thaw())
		}
		if strings.Contains(string(state), "frozen 1\n") {
			return thaw, nil
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), thaw())
		case <-ticker.C:
		}
	}
}

func fileURL(path string) string { return (&url.URL{Scheme: "file", Path: path}).String() }

func (m *Manager) detachFilesystem(ctx context.Context, v *virtualMachine) error {
	if _, err := v.node.request(ctx, request{Op: "unmount"}); err != nil {
		return err
	}
	v.node.stateMu.Lock()
	v.fsState.expected = true
	v.node.stateMu.Unlock()
	if err := v.api(ctx, "vm.remove-device", map[string]any{"id": "workspace"}); err != nil {
		v.node.stateMu.Lock()
		v.fsState.expected = false
		v.node.stateMu.Unlock()
		recovery, end := context.WithTimeout(context.Background(), 2*time.Second)
		defer end()
		if _, remountErr := v.node.request(recovery, request{Op: "remount"}); remountErr != nil {
			v.node.fail(remountErr)
			return errors.Join(err, remountErr)
		}
		return err
	}
	select {
	case <-v.fsState.done:
		return nil
	case <-ctx.Done():
		v.node.fail(ctx.Err())
		return ctx.Err()
	}
}

func (m *Manager) attachFilesystem(ctx context.Context, v *virtualMachine) error {
	if err := m.startFilesystem(ctx, v); err != nil {
		return err
	}
	if err := v.api(ctx, "vm.add-fs", map[string]any{"id": "workspace", "tag": "workspace", "socket": v.fsSocket, "num_queues": 1, "queue_size": 128}); err != nil {
		return err
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := v.node.request(ctx, request{Op: "remount"}); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("workspace did not remount: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (m *Manager) snapshotVM(ctx context.Context, n *Node, path string) (err error) {
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	if err := n.vm.api(ctx, "vm.pause", nil); err != nil {
		return err
	}
	defer func() {
		recovery, end := context.WithTimeout(context.Background(), 3*time.Second)
		defer end()
		if resumeErr := n.vm.api(recovery, "vm.resume", nil); resumeErr != nil {
			n.fail(resumeErr)
			err = errors.Join(err, resumeErr)
		}
	}()
	return n.vm.api(ctx, "vm.snapshot", map[string]any{"destination_url": fileURL(path)})
}

func cloneWorkspace(ctx context.Context, src, dest string) error {
	_, err := outputCommand(ctx, "cp", "-a", "--one-file-system", "--reflink=always", "--no-target-directory", "--", src, dest)
	return err
}

func (m *Manager) reattach(ctx context.Context, nodes []*Node) error {
	var result error
	for _, n := range nodes {
		if err := m.attachFilesystem(ctx, n.vm); err != nil {
			n.fail(err)
			result = errors.Join(result, err)
		}
	}
	return result
}

func (m *Manager) Snapshot(ctx context.Context, nodes []*Node, destination string) (err error) {
	if !filepath.IsAbs(destination) {
		return errors.New("snapshot destination must be absolute")
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return os.ErrExist
	}
	nodes, manifest, err := snapshotLock(nodes)
	if err != nil {
		return err
	}
	defer unlockSnapshot(nodes)
	thaw, err := m.freezeAgent(ctx, manifest.TaskID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, thaw()) }()
	staging, err := os.MkdirTemp(filepath.Dir(destination), ".snapshot-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(staging)) }()
	detached := nodes[:0:0]
	defer func() {
		if len(detached) == 0 {
			return
		}
		recovery, end := context.WithTimeout(context.Background(), 5*time.Second)
		defer end()
		err = errors.Join(err, m.reattach(recovery, detached))
	}()
	for _, n := range nodes {
		if err := m.detachFilesystem(ctx, n.vm); err != nil {
			return err
		}
		detached = append(detached, n)
	}
	if err := cloneWorkspace(ctx, nodes[0].spec.Workspace, filepath.Join(staging, "workspace")); err != nil {
		return err
	}
	sessions := filepath.Join(filepath.Dir(nodes[0].spec.Workspace), "agent-sessions")
	if info, e := os.Lstat(sessions); e == nil && info.IsDir() {
		if e = cloneWorkspace(ctx, sessions, filepath.Join(staging, "sessions")); e != nil {
			return e
		}
	} else if e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	for _, n := range nodes {
		if err := m.snapshotVM(ctx, n, filepath.Join(staging, n.id)); err != nil {
			return err
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), data, 0600); err != nil {
		return err
	}
	if err := m.reattach(ctx, detached); err != nil {
		detached = nil
		return err
	}
	detached = nil
	return os.Rename(staging, destination)
}

func (m *Manager) restoreVM(ctx context.Context, n *Node, path string) error {
	if err := n.vm.api(ctx, "vm.delete", nil); err != nil {
		var apiErr *vmAPIError
		if !errors.As(err, &apiErr) || apiErr.code != 404 {
			return err
		}
	}
	if err := n.vm.api(ctx, "vm.restore", map[string]any{"source_url": fileURL(path)}); err != nil {
		return err
	}
	if err := n.vm.api(ctx, "vm.resume", nil); err != nil {
		return err
	}
	return n.awaitGuest(ctx)
}

func moveDirectoryEntries(from, to, skip string) ([]string, error) {
	entries, err := os.ReadDir(from)
	if err != nil {
		return nil, err
	}
	moved := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name == skip {
			continue
		}
		if err := os.Rename(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			return moved, err
		}
		moved = append(moved, name)
	}
	return moved, nil
}

func undoEntries(from, to string, moved []string) error {
	var result error
	for _, name := range moved {
		result = errors.Join(result, os.Rename(filepath.Join(from, name), filepath.Join(to, name)))
	}
	return result
}

func (m *Manager) Restore(ctx context.Context, nodes []*Node, source string) error {
	return m.RestoreWithSession(ctx, nodes, source, nil)
}
func (m *Manager) RestoreWithSession(ctx context.Context, nodes []*Node, source string, switchSession func() error) (err error) {
	if !filepath.IsAbs(source) {
		return errors.New("snapshot source must be absolute")
	}
	nodes, expect, err := snapshotLock(nodes)
	if err != nil {
		return err
	}
	defer unlockSnapshot(nodes)
	data, err := os.ReadFile(filepath.Join(source, "manifest.json"))
	if err != nil {
		return err
	}
	var saved snapshotManifest
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved.TaskID != expect.TaskID || !slices.Equal(saved.Nodes, expect.Nodes) {
		return errors.New("snapshot belongs to a different task or node topology")
	}
	for _, n := range nodes {
		if err := requireFile(filepath.Join(source, n.id), os.ModeDir); err != nil {
			return err
		}
	}
	workspace := nodes[0].spec.Workspace
	thaw, err := m.freezeAgent(ctx, expect.TaskID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, thaw()) }()
	staging, err := os.MkdirTemp(workspace, ".restore-")
	if err != nil {
		return err
	}
	rollback, err := os.MkdirTemp(filepath.Dir(source), ".rollback-")
	if err != nil {
		return errors.Join(err, os.Remove(staging))
	}
	old, next := filepath.Join(staging, "old"), filepath.Join(staging, "next")
	var detached, modified []*Node
	var removed, installed []string
	commit := false
	defer func() {
		recovery, end := context.WithTimeout(context.Background(), 10*time.Second)
		defer end()
		var rollbackErr error
		if !commit {
			rollbackErr = errors.Join(undoEntries(workspace, next, installed), undoEntries(old, workspace, removed))
			for _, n := range modified {
				if restoreErr := m.restoreVM(recovery, n, filepath.Join(rollback, n.id)); restoreErr != nil {
					n.fail(restoreErr)
					rollbackErr = errors.Join(rollbackErr, restoreErr)
				}
			}
			rollbackErr = errors.Join(rollbackErr, m.reattach(recovery, detached))
		}
		if rollbackErr == nil {
			err = errors.Join(err, os.RemoveAll(staging), os.RemoveAll(rollback))
		}
		if rollbackErr != nil {
			err = errors.Join(err, fmt.Errorf("cannot roll back restore, retained %s and %s: %w", staging, rollback, rollbackErr))
		}
	}()
	for _, n := range nodes {
		if err := m.detachFilesystem(ctx, n.vm); err != nil {
			return err
		}
		detached = append(detached, n)
	}
	if err := os.Mkdir(old, 0700); err != nil {
		return err
	}
	if err := cloneWorkspace(ctx, filepath.Join(source, "workspace"), next); err != nil {
		return err
	}
	for _, n := range nodes {
		if err := m.snapshotVM(ctx, n, filepath.Join(rollback, n.id)); err != nil {
			return err
		}
	}
	removed, err = moveDirectoryEntries(workspace, old, filepath.Base(staging))
	if err != nil {
		return err
	}
	installed, err = moveDirectoryEntries(next, workspace, "")
	if err != nil {
		return err
	}
	for _, n := range nodes {
		modified = append(modified, n)
		if err := m.restoreVM(ctx, n, filepath.Join(source, n.id)); err != nil {
			return err
		}
	}
	if switchSession != nil {
		if err := thaw(); err != nil {
			return err
		}
		switchErr := switchSession()
		freezeCtx, end := context.WithTimeout(context.Background(), 3*time.Second)
		defer end()
		thawAgain, freezeErr := m.freezeAgent(freezeCtx, expect.TaskID)
		if freezeErr != nil {
			return errors.Join(switchErr, freezeErr)
		}
		thaw = thawAgain
		if switchErr != nil {
			return switchErr
		}
	}
	// Guest RAM and files are aligned at this point. A reattachment failure
	// takes the affected node offline and preserves the restored checkpoint.
	commit = true
	return m.reattach(ctx, detached)
}
