package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

func (c *Core) deleteTask(ctx context.Context, id string) error {
	if id == "master" || !objectID.MatchString(id) {
		return invalid("only worker tasks can be deleted")
	}
	if _, e := c.Store.Get(id); e != nil {
		return e
	}
	if e := c.Store.MarkDelete(id); e != nil {
		return e
	}
	return c.finishDelete(ctx, id)
}
func (c *Core) finishDelete(ctx context.Context, id string) error {
	if !objectID.MatchString(id) {
		return errors.New("invalid pending deletion ID")
	}
	if e := c.interrupt(ctx, id, false); e != nil {
		return e
	}
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	if e := c.release(id, b, true); e != nil {
		return e
	}
	b.workspace.Lock()
	defer b.workspace.Unlock()
	for _, p := range []string{filepath.Join(c.Data, "tasks", id), filepath.Join(c.Data, "snapshots", id)} {
		if e := os.RemoveAll(p); e != nil {
			return e
		}
	}
	if e := c.Runtime.ClearTaskQuota(id, c.Data); e != nil {
		return e
	}
	if e := c.Store.FinishDelete(id); e != nil {
		return e
	}
	c.mu.Lock()
	if c.lives[id] == b {
		delete(c.lives, id)
	}
	c.mu.Unlock()
	return nil
}
