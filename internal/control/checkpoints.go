package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

func (c *Core) saveCheckpoint(ctx context.Context, b *live, t state.Task, nodes []*rt.Node, path, tag string, assistant int64) error {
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
	sn := state.Snapshot{ID: state.ID(), Parent: t.Branch, Session: path, Tag: tag, At: state.Now()}
	target := filepath.Join(root, sn.ID)
	if err := c.Runtime.SnapshotWithPiSession(ctx, nodes, target, session); err != nil {
		return err
	}
	var err error
	sn.Leaf, err = sessionLeaf(target, sn.Session, assistant)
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
	b.mu.Lock()
	defer func() {
		b.opCancel = nil
		b.checkpointing = false
		if b.agent == s && b.stopping == nil && !b.running && len(b.jobs) == 0 {
			c.idleAfterTurn(id)
		}
		b.mu.Unlock()
	}()
	if b.agent != s || b.stopping != nil || c.ctx.Err() != nil {
		return
	}
	t, err := c.Store.Get(id)
	if err != nil {
		c.event(id, "snapshot.error", textData("could not read the completed turn: "+err.Error()))
		return
	}
	if t.State != "RUNNING" || t.Engine != "pi" {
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
		err = c.saveCheckpoint(ctx, b, t, nodes, path, "Pi turn", assistant)
	}
	b.mu.Lock()
	if err != nil && !(errors.Is(err, context.Canceled) && (b.stopping != nil || c.ctx.Err() != nil)) {
		if l2 {
			c.event(id, "snapshot.error", textData("Pi turn checkpoint failed: "+err.Error()))
		} else {
			c.event(id, "runtime.error", textData("could not persist selected Pi session: "+err.Error()))
		}
	} else if err == nil && l2 && !ready {
		c.event(id, "snapshot.error", textData("Pi turn checkpoint unavailable while a shell is open or a node is unavailable"))
	}
}

func (c *Core) checkpoint(ctx context.Context, id, tag, snapID string) error {
	if snapID == "" && (strings.TrimSpace(tag) == "" || len(tag) > 100) {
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
	if snapID == "" {
		if s == nil || len(nodes) != len(t.Nodes) || t.State != "IDLE" {
			return conflict("checkpoint requires an idle Pi session and ready L2 nodes")
		}
		path, err := checkpointPiPath(ctx, s, 0)
		if err != nil {
			return err
		}
		return c.saveCheckpoint(ctx, b, t, nodes, path, tag, 0)
	}
	cold := s == nil && len(nodes) == 0 && (t.State == "IDLE" || t.State == "FAILED")
	if !cold && (s == nil || len(nodes) != len(t.Nodes) || t.State != "IDLE") {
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
			archive, err := stageSession(dir, stage, checkpoint, sn.Session)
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
		b.mu.Lock()
		defer b.mu.Unlock()
		if err = ctx.Err(); err != nil {
			return err
		}
		if b.agent != s || b.stopping != nil || len(b.nodes) != len(nodes) {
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
