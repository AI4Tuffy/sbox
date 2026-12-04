package control

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"sbox/internal/agent"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func l2CheckpointTask(t state.Task) bool {
	return t.Engine == "pi" && len(t.Nodes) > 0 && !slices.ContainsFunc(t.Nodes, func(n state.Node) bool { return n.Level != "L2" })
}

func activeNodes(b *live) []*rt.Node {
	nodes := make([]*rt.Node, 0, len(b.nodes))
	for _, n := range b.nodes {
		nodes = append(nodes, n)
	}
	return nodes
}

func checkpointSessionName(path string) (string, bool) {
	name, ok := strings.CutPrefix(path, sessionPrefix)
	return name, ok && filepath.IsLocal(name) && filepath.Base(name) == name && strings.HasSuffix(name, ".jsonl")
}

func checkpointPiPath(ctx context.Context, s *agent.Session, assistant int64) (string, error) {
	path, err := s.CheckpointPath(ctx)
	if errors.Is(err, agent.ErrSessionBusy) && assistant != 0 {
		// Pi's agent_end can precede the completion of automatic compaction.
		// Keep the turn admitted for its model request until Pi is quiescent.
		wait := time.NewTicker(50 * time.Millisecond)
		defer wait.Stop()
		for errors.Is(err, agent.ErrSessionBusy) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-wait.C:
				path, err = s.CheckpointPath(ctx)
			}
		}
	}
	if errors.Is(err, agent.ErrSessionBusy) {
		return "", conflict(err.Error())
	}
	if err != nil {
		return "", err
	}
	if _, ok := checkpointSessionName(path); !ok {
		return "", errors.New("unexpected Pi session location")
	}
	return path, nil
}

func (c *Core) saveCheckpoint(ctx context.Context, b *live, t state.Task, nodes []*rt.Node, path, tag, snapshotID string, assistant int64, s *agent.Session) error {
	session, ok := checkpointSessionName(path)
	if !ok {
		return errors.New("unexpected Pi session location")
	}
	root := filepath.Join(c.Data, "snapshots", t.ID)
	if !b.snapshotQuota {
		if err := c.Runtime.PrepareCheckpointQuota(ctx, t.ID, root); err != nil {
			return err
		}
		b.snapshotQuota = true
	}
	sn := state.Snapshot{ID: snapshotID, Parent: t.Branch, Session: path, Tag: tag, At: state.Now()}
	target := filepath.Join(root, sn.ID)
	if err := c.Runtime.SnapshotWithPiSession(ctx, nodes, target, session); err != nil {
		return err
	}
	var err error
	if assistant != 0 {
		sn.Leaf, err = sessionLeaf(target, sn.Session, assistant)
	}
	if assistant == 0 || errors.Is(err, errPiLeafSelection) {
		leaf, nativeErr := nativePiLeaf(ctx, s, filepath.Join(filepath.Dir(c.workspace(t.ID)), "agent-sessions"))
		if nativeErr != nil {
			return errors.Join(nativeErr, os.RemoveAll(target))
		}
		sn.Leaf, err = sessionLeaf(target, sn.Session, assistant, leaf)
	}
	if err != nil {
		return errors.Join(err, os.RemoveAll(target))
	}
	if err = ctx.Err(); err != nil {
		return errors.Join(err, os.RemoveAll(target))
	}
	if err = c.Store.RecordSnapshot(t.ID, sn, false); err != nil {
		return errors.Join(err, os.RemoveAll(target))
	}
	return nil
}

// consume reserves checkpointing before it reopens task admission. Run the work
// in a separate goroutine so the RPC reader continues draining Pi's events.
func (c *Core) saveCompletedTurn(id string, b *live, s *agent.Session, assistant int64) {
	b.op.Lock()
	defer b.op.Unlock()
	defer func() {
		b.transition.Lock()
		defer b.transition.Unlock()
		b.mu.Lock()
		b.opCancel = nil
		b.checkpointing = false
		idle := b.agent == s && b.stopping == nil && !b.running && len(b.jobs) == 0
		b.mu.Unlock()
		if idle {
			c.idleAfterTurn(id)
		}
	}()
	t, err := c.Store.Get(id)
	if err != nil {
		c.event(id, "snapshot.error", textData("could not read the completed turn: "+err.Error()))
		return
	}
	if t.State != "RUNNING" || t.Engine != "pi" {
		return
	}
	b.mu.Lock()
	if b.agent != s || b.stopping != nil || c.ctx.Err() != nil {
		b.mu.Unlock()
		return
	}
	nodes := activeNodes(b)
	l2 := l2CheckpointTask(t)
	ready := len(b.jobs) == 0 && len(nodes) == len(t.Nodes)
	ctx, end := context.WithTimeout(c.ctx, 2*time.Minute)
	defer end()
	b.opCancel = end
	b.mu.Unlock()
	var path string
	if l2 && ready {
		path, err = checkpointPiPath(ctx, s, assistant)
	} else {
		path, err = s.SessionPath(ctx)
	}
	if file, ok := checkpointSessionName(path); err == nil && ok {
		err = c.Store.SetPiSession(id, file)
	} else if err == nil {
		err = errors.New("unexpected Pi session location")
	}
	if err == nil && l2 && ready {
		err = c.saveCheckpoint(ctx, b, t, nodes, path, "Pi turn", state.ID(), assistant, s)
	}
	b.mu.Lock()
	stopping := b.stopping != nil
	b.mu.Unlock()
	if err != nil && !(errors.Is(err, context.Canceled) && (stopping || c.ctx.Err() != nil)) {
		if l2 {
			c.event(id, "snapshot.error", textData("Pi turn checkpoint failed: "+err.Error()))
		} else {
			c.event(id, "runtime.error", textData("could not persist selected Pi session: "+err.Error()))
		}
	} else if err == nil && l2 && !ready {
		c.event(id, "snapshot.error", textData("Pi turn checkpoint unavailable while a shell is open or a node is unavailable"))
	}
}

func (c *Core) checkpoint(ctx context.Context, id, tag, snapID string, create bool) error {
	if create && (strings.TrimSpace(tag) == "" || len(tag) > 100) {
		return invalid("snapshot tag is required")
	}
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	b.mu.Lock()
	s := b.agent
	nodes := activeNodes(b)
	if b.stopping != nil || len(b.jobs) > 0 || b.running || b.checkpointing {
		b.mu.Unlock()
		return conflict("checkpoint requires an idle Pi session and ready L2 nodes")
	}
	ctx, end := context.WithTimeout(ctx, 2*time.Minute)
	defer end()
	onShutdown := context.AfterFunc(c.ctx, end)
	defer onShutdown()
	b.opCancel = end
	b.checkpointing = true
	defer func() { b.mu.Lock(); b.opCancel = nil; b.checkpointing = false; b.mu.Unlock() }()
	b.mu.Unlock()
	t, e := c.Store.Get(id)
	if e != nil {
		return e
	}
	if !l2CheckpointTask(t) {
		return conflict("checkpoint requires an idle Pi session and ready L2 nodes")
	}
	root := filepath.Join(c.Data, "snapshots", id)
	if create {
		if s == nil || len(nodes) != len(t.Nodes) || t.State != "IDLE" {
			return conflict("checkpoint requires an idle Pi session and ready L2 nodes")
		}
		path, err := checkpointPiPath(ctx, s, 0)
		if err != nil {
			return err
		}
		return c.saveCheckpoint(ctx, b, t, nodes, path, tag, snapID, 0, s)
	}
	cold := s == nil || len(nodes) != len(t.Nodes) || t.State == "FAILED"
	if t.State != "IDLE" && t.State != "FAILED" {
		return conflict("restore requires an idle task or a stopped Pi task")
	}
	sn, e := c.Store.Snapshot(id, snapID)
	if e != nil {
		return e
	}
	checkpoint := filepath.Join(root, sn.ID)
	b.workspace.Lock()
	defer b.workspace.Unlock()
	if e := rt.CheckRestoreResolved(c.workspace(id)); e != nil {
		return conflict(e.Error())
	}
	if cold {
		// Check the archive before booting a new compute topology after a restart.
		file, err := archivedSession(checkpoint, sn.Session)
		if err != nil {
			return err
		}
		if err = file.Close(); err != nil {
			return err
		}
		if err = c.release(id, b, true); err != nil {
			return errors.Join(err, c.set(id, "FAILED"))
		}
		if err = c.start(ctx, t, b, true); err != nil {
			return errors.Join(err, c.release(id, b, true), c.set(id, "FAILED"))
		}
		b.mu.Lock()
		s, nodes = b.agent, activeNodes(b)
		b.mu.Unlock()
	}
	e = c.restoreCheckpoint(ctx, id, b, s, nodes, sn, checkpoint, cold)
	if cold && e != nil && !rt.RestoreCommitted(e) {
		e = errors.Join(e, c.release(id, b, true), c.set(id, "FAILED"))
	}
	return e
}

func (c *Core) restoreCheckpoint(ctx context.Context, id string, b *live, s *agent.Session, nodes []*rt.Node, sn state.Snapshot, checkpoint string, cold bool) error {
	previous, err := s.CheckpointPath(ctx)
	if errors.Is(err, agent.ErrSessionBusy) {
		return conflict(err.Error())
	}
	if err != nil {
		return err
	}
	rt.ObserveRestorePhase(ctx, "Pi previous session checked")
	operation := state.ID()
	stage, final := rt.RestoredSessionPaths(operation)
	workspace := c.workspace(id)
	sessions := filepath.Join(filepath.Dir(workspace), "agent-sessions")
	switchAttempted := false
	directPiFork := false
	prepare := func() error {
		dir, err := os.OpenRoot(sessions)
		if err != nil {
			return err
		}
		defer dir.Close()
		directPiFork, err = persistPiFork(ctx, dir, checkpoint, sn.Session, sn.Leaf, final)
		if err != nil {
			return err
		}
		if directPiFork {
			rt.ObserveRestorePhase(ctx, "Pi canonical fork published and synced")
		}
		return nil
	}
	err = c.Runtime.RestoreWithPreparation(ctx, nodes, checkpoint, operation, prepare, func() error {
		rt.ObserveRestorePhase(ctx, "Pi commit callback entered")
		if !directPiFork {
			dir, err := os.OpenRoot(sessions)
			if err != nil {
				return err
			}
			defer dir.Close()
			archive, err := stageSession(dir, stage, checkpoint, sn.Session, sn.Leaf)
			if err != nil {
				return err
			}
			rt.ObserveRestorePhase(ctx, "Pi legacy archive staged")
			switchAttempted = true
			if err := s.Switch(ctx, sessionPrefix+archive); err != nil {
				return err
			}
			rt.ObserveRestorePhase(ctx, "Pi legacy archive opened")
			if err := s.Clone(ctx); err != nil {
				return err
			}
			rt.ObserveRestorePhase(ctx, "Pi native legacy clone completed")
			path, err := s.SessionPath(ctx)
			if err != nil {
				return err
			}
			rt.ObserveRestorePhase(ctx, "Pi legacy clone path confirmed")
			if err := publishSession(dir, stage, path, final); err != nil {
				return err
			}
			rt.ObserveRestorePhase(ctx, "Pi canonical fork published and synced")
		}
		switchAttempted = true
		if err := s.Switch(ctx, sessionPrefix+final); err != nil {
			return err
		}
		rt.ObserveRestorePhase(ctx, "Pi canonical fork reopened")
		b.transition.Lock()
		defer b.transition.Unlock()
		b.mu.Lock()
		valid := b.agent == s && b.stopping == nil && len(b.nodes) == len(nodes)
		b.mu.Unlock()
		if err = ctx.Err(); err != nil {
			return err
		}
		if !valid {
			return conflict("task changed during restore")
		}
		if err := c.Store.CommitRestore(id, sn, operation, final); err != nil {
			committed, checkErr := c.Store.RestoreIsCommitted(id, operation)
			if checkErr != nil {
				return errors.Join(rt.ErrRestoreCommitUnknown, err, checkErr)
			}
			if !committed {
				return err
			}
		}
		rt.ObserveRestorePhase(ctx, "SQLite restore committed")
		return nil
	})
	if errors.Is(err, rt.ErrRestoreCommitUnknown) {
		return errors.Join(err, c.release(id, b, true), c.set(id, "FAILED"))
	}
	committed := err == nil || rt.RestoreCommitted(err)
	if !committed && switchAttempted && !cold {
		recoverCtx, end := context.WithTimeout(context.Background(), 3*time.Second)
		defer end()
		if switchErr := s.Switch(recoverCtx, previous); switchErr != nil {
			return errors.Join(err, switchErr, c.release(id, b, true), c.set(id, "FAILED"))
		}
	}
	if finishErr := rt.FinalizePreparedRestore(ctx, workspace, operation, committed, directPiFork); finishErr != nil {
		err = errors.Join(err, finishErr)
		if !committed && !cold {
			err = errors.Join(err, c.release(id, b, true), c.set(id, "FAILED"))
		}
	}
	rt.ObserveRestorePhase(ctx, "Pi restore journal finalized")
	if rt.RestoreCommitted(err) {
		c.event(id, "runtime.error", textData("restore committed with a cleanup error: "+err.Error()))
	}
	return err
}

// Only complete snapshot archives are subject to retention; live Pi sessions
// are managed separately through an explicit administrator action.
func (c *Core) retainSnapshots() {
	days := 30
	if raw := os.Getenv("SBOX_SNAPSHOT_RETENTION_DAYS"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 36500 {
			log.Printf("invalid SBOX_SNAPSHOT_RETENTION_DAYS: use 1..36500")
			return
		}
		days = value
	}
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case now := <-timer.C:
			tasks, err := c.Store.SnapshotTasks()
			if err != nil {
				log.Printf("snapshot retention: %v", err)
			}
			for _, task := range tasks {
				if c.ctx.Err() != nil {
					return
				}
				if err := c.pruneSnapshots(task, now.AddDate(0, 0, -days), ""); err != nil {
					log.Printf("task %s snapshot retention: %v", task, err)
				}
			}
			timer.Reset(time.Hour)
		}
	}
}

func (c *Core) pruneSnapshots(id string, cutoff time.Time, requested string) error {
	b := c.box(id)
	if !b.op.TryLock() {
		if requested != "" {
			return conflict("task operation in progress")
		}
		return nil
	}
	defer b.op.Unlock()
	if err := rt.CheckRestoreResolved(c.workspace(id)); err != nil {
		return err
	}
	t, err := c.Store.Get(id)
	if err != nil {
		return err
	}
	snaps, err := c.Store.Snapshots(id)
	if err != nil {
		return err
	}
	found := false
	for i, sn := range snaps {
		if requested != "" && sn.ID != requested {
			continue
		}
		found = true
		if sn.ID == t.Branch {
			if requested != "" {
				return conflict("snapshot is the current restore point")
			}
			continue
		}
		if requested == "" {
			at, err := time.Parse(time.RFC3339Nano, sn.At)
			if err != nil {
				return err
			}
			if i == len(snaps)-1 || !at.Before(cutoff) {
				continue
			}
		}
		if err := c.Store.RetireSnapshot(id, sn.ID); err != nil {
			return err
		}
	}
	retired, err := c.Store.RetiredSnapshots(id)
	if err != nil {
		return err
	}
	for _, sn := range retired {
		if !safeName.MatchString(sn) {
			return errors.New("invalid retired snapshot ID")
		}
		root := filepath.Join(c.Data, "snapshots", id)
		if err = os.RemoveAll(filepath.Join(root, sn)); err != nil {
			return err
		}
		if d, err := os.Open(root); err == nil {
			if err = errors.Join(d.Sync(), d.Close()); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = c.Store.FinishRetirement(id, sn); err != nil {
			return err
		}
		if sn == requested {
			found = true
		}
	}
	if requested != "" && !found {
		return os.ErrNotExist
	}
	return nil
}

func (c *Core) deletePiSession(id, name string) error {
	if _, ok := checkpointSessionName(sessionPrefix + name); !ok {
		return invalid("invalid Pi session name")
	}
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	b.mu.Lock()
	active := b.agent != nil || b.stopping != nil || b.checkpointing
	b.mu.Unlock()
	if active {
		return conflict("release the task before deleting a Pi session")
	}
	if err := rt.CheckRestoreResolved(c.workspace(id)); err != nil {
		return err
	}
	selected, err := c.selectedPiSession(id, c.workspace(id))
	if err != nil {
		return err
	}
	if selected == sessionPrefix+name {
		return conflict("session is selected by the task")
	}
	dir, err := os.OpenRoot(filepath.Join(filepath.Dir(c.workspace(id)), "agent-sessions"))
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return invalid("expected a regular session file")
	}
	if err = dir.Remove(name); err != nil {
		return err
	}
	return syncPiSessionDirectories(dir, ".")
}
