package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

// Serial and shell can start a selected compute node independently of Pi or
// Claude. Configuration and model turns share the same admission lock.
func (c *Core) admitTerminal(ctx context.Context, id, name string, b *live, shell bool) (*rt.Node, string, *job, error) {
	b.op.Lock()
	defer b.op.Unlock()
	if err := c.ctx.Err(); err != nil {
		return nil, "", nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", nil, err
	}
	b.mu.Lock()
	t, err := c.Store.Get(id)
	if err != nil {
		b.mu.Unlock()
		return nil, "", nil, err
	}
	index := slices.IndexFunc(t.Nodes, func(node state.Node) bool { return node.Name == name })
	if index < 0 {
		b.mu.Unlock()
		return nil, "", nil, sql.ErrNoRows
	}
	if b.stopping != nil || b.checkpointing || t.State == "INTERRUPTING" || t.State == "PAUSED" || (t.Blocked != nil && !t.CanResumeBudget()) {
		b.mu.Unlock()
		return nil, "", nil, conflict("terminal unavailable while the task is paused, interrupting, or restoring")
	}
	workspace := c.workspace(id)
	if err := rt.CheckRestoreResolved(workspace); err != nil {
		b.mu.Unlock()
		return nil, "", nil, conflict(err.Error())
	}
	node := b.nodes[name]
	if node == nil {
		boot, stop := context.WithCancel(ctx)
		b.opCancel = stop
		stale := b.cleanup[name]
		b.mu.Unlock()
		node, err = c.startTerminalNode(boot, t, b, index, workspace, stale)
		stop()
		b.mu.Lock()
		b.opCancel = nil
	}
	defer b.mu.Unlock()
	if err != nil {
		return nil, "", nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", nil, err
	}
	if b.stopping != nil || b.nodes[name] != node || node.Err() != nil {
		return nil, "", nil, conflict("node is unavailable")
	}
	if !shell {
		return node, "", nil, nil
	}
	// A pending guest handshake is already cancelable by Interrupt.
	jid := state.ID()
	j := &job{node: node, done: make(chan struct{})}
	b.jobs[jid] = j
	return node, jid, j, nil
}

func (c *Core) startTerminalNode(ctx context.Context, t state.Task, b *live, index int, workspace string, stale *rt.Node) (*rt.Node, error) {
	spec := taskNodeSpec(t, index, workspace)
	if stale != nil {
		if err := c.stopNode(ctx, b, spec.Name, stale); err != nil {
			return nil, err
		}
	}
	node, err := c.Runtime.Start(ctx, spec)
	b.mu.Lock()
	if err != nil {
		defer b.mu.Unlock()
		if ctx.Err() != nil || b.stopping != nil {
			return nil, err
		}
		if b.nodeStartErrors == nil {
			b.nodeStartErrors = make(map[string]error)
		}
		b.nodeStartErrors[spec.Name] = err
		diagnostic := map[string]any{"text": fmt.Sprintf("start %s: %v", spec.Name, err), "node": spec.Name}
		return nil, errors.Join(err, c.Store.RecordNodeFailure(t.ID, spec.Name, b.agent != nil || len(b.nodes) > 0, diagnostic))
	}
	err = c.Store.Update(t.ID, "task.updated", func(task *state.Task) error {
		task.Nodes[index].State = "READY"
		if task.State == "FAILED" && b.stopping == nil {
			task.State = "IDLE"
		}
		return nil
	})
	if err == nil {
		c.trackNodeLocked(t.ID, spec.Name, b, node)
		b.mu.Unlock()
		return node, nil
	}
	b.cleanup[spec.Name] = node
	b.mu.Unlock()
	cleanup, end := context.WithTimeout(context.Background(), 5*time.Second)
	defer end()
	return nil, errors.Join(err, c.stopNode(cleanup, b, spec.Name, node))
}
