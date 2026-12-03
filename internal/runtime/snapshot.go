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
	QuiescedFS bool     `json:"quiesced_fs,omitempty"`
	TaskID     string   `json:"task_id"`
	Nodes      []string `json:"nodes"`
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
		n.stateMu.Lock()
		unavailableNode := n.stopping || n.err != nil
		n.stateMu.Unlock()
		if unavailableNode {
			return nil, snapshotManifest{}, errors.New("snapshot node is no longer active")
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
	if _, err := os.Stat(group); errors.Is(err, os.ErrNotExist) {
		return func() error { return nil }, nil
	} else if err != nil {
		return nil, err
	}
	flag := filepath.Join(group, "cgroup.freeze")
	writeFlag := func(value string) error {
		file, err := os.OpenFile(flag, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = file.WriteString(value)
		return errors.Join(err, file.Close())
	}
	if err := writeFlag("1"); err != nil {
		return nil, err
	}
	thaw := func() error { return writeFlag("0") }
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

func unmountFilesystem(ctx context.Context, v *virtualMachine) error {
	if _, err := v.node.request(ctx, request{Op: "unmount"}); err != nil {
		var reply guestFailure
		if errors.As(err, &reply) {
			return err
		}
		// A lost acknowledgement does not tell us whether the guest unmounted.
		return errors.Join(err, v.remountAfterFailure())
	}
	return nil
}

func (m *Manager) detachFilesystem(ctx context.Context, v *virtualMachine) error {
	if err := unmountFilesystem(ctx, v); err != nil {
		return err
	}
	if !v.expectFilesystemExit(true) {
		err := errors.New("filesystem server disappeared during detach")
		v.node.fail(err)
		return err
	}
	if err := v.api(ctx, "vm.remove-device", map[string]any{"id": "workspace"}); err != nil {
		var reply *vmAPIError
		if !errors.As(err, &reply) {
			// An unacknowledged hot-unplug could still occur after a remount.
			v.node.fail(err)
			return err
		}
		v.expectFilesystemExit(false)
		return errors.Join(err, v.remountAfterFailure())
	}
	select {
	case <-v.fsState.done:
		return nil
	case <-ctx.Done():
		v.node.fail(ctx.Err())
		return ctx.Err()
	}
}

func (v *virtualMachine) remountAfterFailure() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := v.node.request(ctx, request{Op: "remount"})
	if err != nil {
		v.node.fail(err)
	}
	return err
}

func (m *Manager) attachFilesystem(ctx context.Context, v *virtualMachine) error {
	if err := m.startFilesystem(ctx, v, true); err != nil {
		return err
	}
	return attachPreparedFS(ctx, v, false)
}

func attachPreparedFS(ctx context.Context, v *virtualMachine, tentative bool) error {
	if err := addFilesystem(ctx, v); err != nil {
		return err
	}
	return remountFilesystem(ctx, v, tentative)
}

func addFilesystem(ctx context.Context, v *virtualMachine) error {
	return v.api(ctx, "vm.add-fs", map[string]any{"id": "workspace", "tag": "workspace", "socket": v.fsSocket, "num_queues": 1, "queue_size": 128})
}

func remountFilesystem(ctx context.Context, v *virtualMachine, tentative bool) error {
	delay := 250 * time.Microsecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		if _, err := v.node.request(ctx, request{Op: "remount"}); err == nil && v.expectFilesystemExit(tentative) {
			return nil
		}
		select {
		case <-v.fsState.done:
			return errors.New("filesystem server exited during remount")
		case <-ctx.Done():
			return fmt.Errorf("workspace did not remount: %w", ctx.Err())
		case <-timer.C:
			delay = min(3*time.Millisecond, 2*delay)
			timer.Reset(delay)
		}
	}
}

// Pause every VM before reading any VM memory, then resume every VM on the
// success and failure paths. An ambiguous pause must also be compensated.
func whilePaused(ctx context.Context, nodes []*Node, capture func() error) (err error) {
	paused := make([]bool, len(nodes))
	defer func() {
		err = errors.Join(err, runParallel(len(nodes), func(i int) error {
			if paused[i] {
				return nodes[i].resumeAfterSnapshot()
			}
			return nil
		}))
	}()
	err = runParallel(len(nodes), func(i int) error {
		e := nodes[i].vm.api(ctx, "vm.pause", nil)
		var reply *vmAPIError
		paused[i] = !errors.As(e, &reply)
		return e
	})
	if err != nil {
		return err
	}
	return capture()
}

func captureVM(ctx context.Context, n *Node, path string) error {
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	if err := n.vm.api(ctx, "vm.snapshot", map[string]any{"destination_url": fileURL(path)}); err != nil {
		return err
	}
	if cur := n.vm.current.Load(); cur != nil {
		return captureRAM(cur.ramFile, path)
	}
	return nil
}
func (n *Node) resumeAfterSnapshot() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := n.vm.api(ctx, "vm.resume", nil)
	if err == nil {
		return nil
	}
	// A resumed guest can answer even if the VMM acknowledgement was lost.
	probe, endProbe := context.WithTimeout(context.Background(), time.Second)
	defer endProbe()
	if heartbeat := n.awaitGuest(probe); heartbeat != nil {
		err = errors.Join(err, heartbeat)
		n.fail(err)
		return err
	}
	return nil
}

func cloneWorkspace(ctx context.Context, src, dest string) error {
	_, err := outputCommand(ctx, "cp", "-a", "--one-file-system", "--reflink=always", "--no-target-directory", "--", src, dest)
	return err
}

func (m *Manager) reattach(ctx context.Context, nodes []*Node) error {
	return runParallel(len(nodes), func(i int) error {
		n := nodes[i]
		err := m.attachFilesystem(ctx, n.vm)
		if err != nil {
			n.fail(err)
		}
		return err
	})
}

func (m *Manager) Snapshot(ctx context.Context, nodes []*Node, destination string) error {
	return m.snapshot(ctx, nodes, destination, "")
}

// SnapshotWithPiSession captures the quiescent active transcript. The
// session's entire native tree, including parent links and labels, is kept.
func (m *Manager) SnapshotWithPiSession(ctx context.Context, nodes []*Node, destination, session string) error {
	if !filepath.IsLocal(session) || filepath.Base(session) != session || !strings.HasSuffix(session, ".jsonl") {
		return errors.New("invalid active Pi session for snapshot")
	}
	return m.snapshot(ctx, nodes, destination, session)
}

func (m *Manager) snapshot(ctx context.Context, nodes []*Node, destination, session string) (err error) {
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
	manifest.QuiescedFS = !m.cfg.LegacyFSSnapshots && nodes[0].vm.current.Load() != nil && m.canTransferFS()
	reattachSnapshot := func(ctx context.Context, targets []*Node) error {
		if !manifest.QuiescedFS {
			return m.reattach(ctx, targets)
		}
		return runParallel(len(targets), func(i int) error {
			n := targets[i]
			if err := remountFilesystem(ctx, n.vm, false); err != nil {
				n.fail(err)
				return err
			}
			return nil
		})
	}
	thaw, err := m.freezeAgent(ctx, manifest.TaskID)
	if err != nil {
		return err
	}
	defer func() {
		if thaw != nil {
			err = errors.Join(err, thaw())
		}
	}()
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
		err = errors.Join(err, reattachSnapshot(recovery, detached))
	}()
	taken := make([]bool, len(nodes))
	err = runParallel(len(nodes), func(i int) error {
		var e error
		if manifest.QuiescedFS {
			e = unmountFilesystem(ctx, nodes[i].vm)
		} else {
			e = m.detachFilesystem(ctx, nodes[i].vm)
		}
		taken[i] = e == nil
		return e
	})
	for i, ok := range taken {
		if ok {
			detached = append(detached, nodes[i])
		}
	}
	if err != nil {
		return err
	}
	err = whilePaused(ctx, nodes, func() error {
		return runParallel(2+len(nodes), func(i int) error {
			if i == 0 {
				return cloneWorkspace(ctx, nodes[0].spec.Workspace, filepath.Join(staging, "workspace"))
			}
			if i == 1 {
				sessions := filepath.Join(filepath.Dir(nodes[0].spec.Workspace), "agent-sessions")
				archive := filepath.Join(staging, "sessions")
				if session != "" {
					return snapshotPiSession(ctx, sessions, archive, session)
				}
				info, e := os.Lstat(sessions)
				if errors.Is(e, os.ErrNotExist) {
					return nil
				}
				if e != nil {
					return e
				}
				if !info.IsDir() {
					return errors.New("invalid agent session directory")
				}
				return cloneWorkspace(ctx, sessions, archive)
			}
			n := nodes[i-2]
			return captureVM(ctx, n, filepath.Join(staging, n.id))
		})
	})
	if err != nil {
		return err
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), data, 0600); err != nil {
		return err
	}
	// Reattach with a fresh deadline even if the operation context expired
	// after the last capture acknowledgement.
	recovery, end := context.WithTimeout(context.Background(), 5*time.Second)
	defer end()
	reattachErr := reattachSnapshot(recovery, detached)
	detached = nil
	if err := errors.Join(ctx.Err(), reattachErr); err != nil {
		return err
	}
	if err := thaw(); err != nil {
		return err
	}
	thaw = nil
	// CHV wrote multiple files and XFS cloned a private immutable tree.
	// Flush their filesystem after guests are online, before SQLite can
	// advertise this generation. No traversal of guest-defined paths.
	if _, err := outputCommand(ctx, "sync", "-f", "--", staging); err != nil {
		return err
	}
	if err := os.Rename(staging, destination); err != nil {
		return err
	}
	if err := syncDirectories(filepath.Dir(destination)); err != nil {
		return errors.Join(err, os.RemoveAll(destination))
	}
	return nil
}

func loadCheckpoint(ctx context.Context, n *Node, source, stage string, demand, native bool) error {
	var ram string
	if cur := n.vm.current.Load(); cur != nil {
		tap := ""
		if n.network != nil {
			tap = n.network.dev
		}
		if err := retireRAM(cur.ramFile); err != nil {
			return err
		}
		cur.ramFile = ""
		var err error
		fsSocket := ""
		if native {
			fsSocket = n.vm.fsSocket
		}
		ram, err = stageCHV(source, stage, cur.vsock, tap, n.ramDir, fsSocket)
		if err != nil {
			return err
		}
		cur.ramFile = ram
		source = stage
	}
	if err := n.vm.api(ctx, "vm.restore", restoreMemoryOptions(source, ram, demand)); err != nil {
		return err
	}
	if err := n.vm.api(ctx, "vm.resume", nil); err != nil {
		return err
	}
	if native {
		return nil
	}
	return n.awaitGuest(ctx)
}

func moveDirectoryEntries(from, to string, keep ...string) error {
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if slices.Contains(keep, name) {
			continue
		}
		destination := filepath.Join(to, name)
		if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				err = fmt.Errorf("restore destination already exists: %q", name)
			}
			return err
		}
		if err := os.Rename(filepath.Join(from, name), destination); err != nil {
			return err
		}
	}
	return nil
}

type restoreWorkspace struct {
	workspace, stage, old, next string
}

type committedRestoreError struct{ err error }

func (e *committedRestoreError) Error() string {
	return fmt.Sprintf("restore committed, cleanup incomplete: %v", e.err)
}
func (e *committedRestoreError) Unwrap() error { return e.err }

// RestoreCommitted reports whether a restore committed before a subsequent cleanup error.
func RestoreCommitted(err error) bool {
	var committed *committedRestoreError
	return errors.As(err, &committed)
}

func (m *Manager) Restore(ctx context.Context, nodes []*Node, source string) error {
	return m.RestoreWithSession(ctx, nodes, source, nil)
}

// RestoreWithSession reattaches all restored nodes before invoking commitSession.
// The callback returns nil only after the agent session and its metadata commit.
// A later cleanup error carries the committed result via RestoreCommitted.
func (m *Manager) RestoreWithSession(ctx context.Context, nodes []*Node, source string, commitSession func() error) error {
	return m.restoreWithJournal(ctx, nodes, source, "", nil, commitSession)
}

// RestoreWithJournal uses the supplied operation ID as the durable SQLite
// commit identity. The caller finishes Pi recovery before retiring the journal.
func (m *Manager) RestoreWithJournal(ctx context.Context, nodes []*Node, source, operation string, commitSession func() error) error {
	return m.RestoreWithPreparation(ctx, nodes, source, operation, nil, commitSession)
}

// RestoreWithPreparation prepares private session files only after the selected
// workspace project is in place. It joins preparation before unfreezing the
// agent, invoking the commit callback, or rolling the project back.
func (m *Manager) RestoreWithPreparation(ctx context.Context, nodes []*Node, source, operation string, prepare, commitSession func() error) error {
	if !validRestoreID(operation) || commitSession == nil {
		return errors.New("invalid managed restore transaction")
	}
	return m.restoreWithJournal(ctx, nodes, source, operation, prepare, commitSession)
}

func (m *Manager) restoreWithJournal(ctx context.Context, nodes []*Node, source, operation string, prepare, commitSession func() error) (err error) {
	if err := m.checkDemandPaging(); err != nil {
		return err
	}
	if !filepath.IsAbs(source) {
		return errors.New("snapshot source must be absolute")
	}
	nodes, expect, err := snapshotLock(nodes)
	if err != nil {
		return err
	}
	defer unlockSnapshot(nodes)
	if err := validateRestoreSource(source, &expect); err != nil {
		return err
	}
	if expect.QuiescedFS && !m.canTransferFS() {
		return unavailable("checkpoint requires Cloud Hypervisor 55+ and virtiofsd device-state migration")
	}
	// Anonymous VMs need no RAM project. A node opened from a historical
	// file-backed snapshot acquires its private quota before staging any bytes.
	for _, n := range nodes {
		if n.ramDir != "" {
			continue
		}
		err := requireSnapshotEntry(filepath.Join(source, n.id, ramArchive), 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := m.prepareRAMDirectory(ctx, n); err != nil {
			return err
		}
	}
	park := !m.cfg.DiskRollback && nodes[0].vm.current.Load() != nil
	if park {
		for _, n := range nodes {
			space, e := n.stageBudget(ctx)
			if e != nil {
				return e
			}
			if _, tracing := ctx.Value(restoreTraceKey{}).(func(string)); tracing {
				restorePhase(ctx, fmt.Sprintf("candidate memory budget %s %d bytes", n.spec.Name, space))
			}
			if space < minimumParkedBudget {
				park = false
				break
			}
		}
	}
	if park {
		return m.restoreParked(ctx, nodes, source, operation, expect.QuiescedFS, prepare, commitSession)
	}
	committed := false
	defer func() {
		if committed && err != nil {
			err = &committedRestoreError{err}
		}
	}()
	thaw, err := m.freezeAgent(ctx, expect.TaskID)
	if err != nil {
		return err
	}
	restorePhase(ctx, "agent frozen")
	defer func() {
		if thaw != nil {
			err = errors.Join(err, thaw())
		}
	}()
	journal, err := beginRuntimeRestore(nodes[0].spec.Workspace, operation)
	if err != nil {
		return err
	}
	restorePhase(ctx, "durable journal created")
	files := &journal.files
	rollback := filepath.Join(filepath.Dir(source), ".rollback-"+journal.ID)
	if err = os.Mkdir(rollback, 0700); err != nil {
		return errors.Join(err, journal.cleanup())
	}
	nativeUndo := !m.cfg.LegacyFSSnapshots && nodes[0].vm.current.Load() != nil && m.canTransferFS()
	var detached, modified []*Node
	defer func() {
		if !committed {
			if errors.Is(err, ErrRestoreCommitUnknown) || journal.Phase == restoreAccepted {
				for _, n := range detached {
					n.fail(err)
				}
				return
			}
			recovery, end := context.WithTimeout(context.Background(), 10*time.Second)
			defer end()
			var rollbackErr error
			if thaw == nil {
				thaw, rollbackErr = m.freezeAgent(recovery, expect.TaskID)
			}
			if rollbackErr == nil {
				rollbackErr = m.rollbackRestore(recovery, detached, modified, journal, rollback, nativeUndo)
			}
			if rollbackErr != nil {
				for _, n := range detached {
					n.fail(rollbackErr)
				}
				err = errors.Join(err, fmt.Errorf("cannot roll back restore, retained %s and %s: %w", files.stage, rollback, rollbackErr))
				return
			}
		}
		err = errors.Join(err, os.RemoveAll(rollback), journal.cleanup())
		restorePhase(ctx, "disk rollback images and journal removed")
	}()
	taken := make([]bool, len(nodes))
	err = runParallel(len(nodes), func(i int) error {
		var e error
		if nativeUndo {
			e = unmountFilesystem(ctx, nodes[i].vm)
		} else {
			e = m.detachFilesystem(ctx, nodes[i].vm)
		}
		taken[i] = e == nil
		return e
	})
	for i, ok := range taken {
		if ok {
			detached = append(detached, nodes[i])
		}
	}
	if err != nil {
		return err
	}
	restorePhase(ctx, "previous filesystems quiesced")
	err = runParallel(2, func(i int) error {
		if i == 0 {
			err := m.prepareRestoreTree(ctx, expect.TaskID, filepath.Join(source, "workspace"), journal)
			restorePhase(ctx, "XFS reflink ready")
			return err
		}
		err := whilePaused(ctx, nodes, func() error {
			return runParallel(len(nodes), func(i int) error { n := nodes[i]; return captureVM(ctx, n, filepath.Join(rollback, n.id)) })
		})
		restorePhase(ctx, "previous VM captured for rollback")
		return err
	})
	if err != nil {
		return err
	}
	if nativeUndo {
		// Every complete undo image now contains its quiesced device. Join
		// all old servers before replacing the tree or starting new servers.
		modified = append(modified, nodes...)
		if err := runParallel(len(nodes), func(i int) error { return stopDiskGeneration(ctx, nodes[i].vm) }); err != nil {
			return err
		}
	}
	if err := journal.place(ctx); err != nil {
		return err
	}
	restorePhase(ctx, "durable workspace placed")
	if !nativeUndo {
		modified = append(modified, nodes...)
	}
	install := func() error {
		err := runParallel(len(nodes), func(i int) error {
			n := nodes[i]
			if !nativeUndo {
				if err := n.vm.delete(ctx); err != nil {
					return err
				}
			}
			if expect.QuiescedFS {
				if err := m.startFilesystem(ctx, n.vm, true); err != nil {
					return err
				}
			}
			return loadCheckpoint(ctx, n, filepath.Join(source, n.id), filepath.Join(rollback, "target-"+n.id), m.cfg.demandPaging, expect.QuiescedFS)
		})
		if err != nil {
			return err
		}
		restorePhase(ctx, "previous VM removed and selected vCPUs resumed")
		err = runParallel(len(nodes), func(i int) error {
			if expect.QuiescedFS {
				return remountFilesystem(ctx, nodes[i].vm, false)
			}
			return m.attachFilesystem(ctx, nodes[i].vm)
		})
		if err == nil {
			restorePhase(ctx, "workspace remounted")
		}
		return err
	}
	if err := withSessionPreparation(prepare, install); err != nil {
		return err
	}
	if commitSession != nil {
		err := thaw()
		thaw = nil
		if err != nil {
			return err
		}
		if err := commitSession(); err != nil {
			return err
		}
	}
	if err := journal.accept(); err != nil {
		return err
	}
	committed = true
	restorePhase(ctx, "durable commit accepted")
	return nil
}

// Neither callback may outlive rollback or the thaw that precedes Pi RPC.
func withSessionPreparation(prepare, activate func() error) error {
	if prepare == nil {
		return activate()
	}
	return runParallel(2, func(i int) error {
		if i == 0 {
			return prepare()
		}
		return activate()
	})
}

func validateRestoreSource(source string, expected *snapshotManifest) error {
	if err := requireSnapshotEntry(source, os.ModeDir); err != nil {
		return err
	}
	manifest := filepath.Join(source, "manifest.json")
	if err := requireSnapshotEntry(manifest, 0); err != nil {
		return err
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	var saved snapshotManifest
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved.TaskID != expected.TaskID || !slices.Equal(saved.Nodes, expected.Nodes) {
		return errors.New("snapshot belongs to a different task or node topology")
	}
	expected.QuiescedFS = saved.QuiescedFS
	for _, name := range append([]string{"workspace"}, expected.Nodes...) {
		if err := requireSnapshotEntry(filepath.Join(source, name), os.ModeDir); err != nil {
			return err
		}
	}
	return nil
}

func requireSnapshotEntry(path string, mode os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Type() != mode {
		return fmt.Errorf("invalid snapshot entry type: %s", filepath.Base(path))
	}
	return nil
}

// Closing CHV alone does not terminate an unconnected virtiofsd. Join its
// process before reusing the socket path and before restoring an export root.
func stopDiskGeneration(ctx context.Context, v *virtualMachine) error {
	v.expectFilesystemExit(true)
	if err := errors.Join(v.delete(ctx), killGroup(ctx, v.fsGroup)); err != nil {
		return err
	}
	select {
	case <-v.fsState.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) rollbackRestore(ctx context.Context, detached, modified []*Node, journal *restoreJournal, checkpoint string, native bool) error {
	var stopped error
	for _, n := range modified {
		stopped = errors.Join(stopped, stopDiskGeneration(ctx, n.vm))
	}
	if stopped != nil {
		return stopped
	}
	if err := journal.rollback(ctx); err != nil {
		return err
	}
	reload := func(n *Node) error {
		if slices.Contains(modified, n) {
			if native {
				if err := m.startFilesystem(ctx, n.vm, true); err != nil {
					return err
				}
			}
			if err := loadCheckpoint(ctx, n, filepath.Join(checkpoint, n.id), filepath.Join(checkpoint, "undo-"+n.id), false, native); err != nil {
				return err
			}
		}
		if native {
			return remountFilesystem(ctx, n.vm, false)
		}
		return m.attachFilesystem(ctx, n.vm)
	}
	var result error
	for _, n := range detached {
		result = errors.Join(result, reload(n))
	}
	return result
}
