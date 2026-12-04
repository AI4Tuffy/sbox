package control

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"maps"
	rt "sbox/internal/runtime"
	"sbox/internal/state"
)

func (c *Core) workerOperation(w http.ResponseWriter, r *http.Request, id, op string, local bool) (bool, error) {
	switch r.Method + " " + op {
	case "POST bg-list", "POST bg-start", "POST bg-stop", "POST bg-logs":
		if !local {
			return false, nil
		}
		var in struct {
			rt.BackgroundCommand
			Node string
			Argv []string
		}
		if e := body(w, r, &in); e != nil {
			return true, e
		}
		b := c.box(id)
		b.op.Lock()
		defer b.op.Unlock()
		b.mu.Lock()
		nodes := maps.Clone(b.nodes)
		stopping := b.stopping != nil
		b.mu.Unlock()
		if stopping {
			return true, conflict("task is stopping")
		}
		if op == "bg-list" && in.Node == "" {
			all := map[string]map[string]string{}
			for name, n := range nodes {
				res, e := n.Background(r.Context(), op, in.BackgroundCommand, nil)
				if e != nil {
					return true, e
				}
				all[name] = res.Services
			}
			jsonOut(w, 200, all)
			return true, nil
		}
		n := nodes[in.Node]
		if n == nil {
			return true, invalid("select a running task node")
		}
		if in.Limit < 0 || in.Limit > 32768 || in.Offset < 0 {
			return true, invalid("invalid log byte range")
		}
		if in.Limit == 0 {
			in.Limit = 8192
		}
		res, e := n.Background(r.Context(), op, in.BackgroundCommand, in.Argv)
		if e != nil {
			return true, e
		}
		if op == "bg-logs" {
			jsonOut(w, 200, map[string]any{"text": string(res.Data), "offset": res.Offset, "size": res.Size})
		} else if op == "bg-list" {
			jsonOut(w, 200, res.Services)
		} else {
			jsonOut(w, 200, res)
		}
		return true, nil
	case "GET files":
		return true, c.listFiles(w, r, id)
	case "POST import":
		if local {
			return false, nil
		}
		return true, c.uploadSource(w, r, id)
	case "GET board":
		v, e := c.Store.Board(id)
		if e == nil {
			jsonOut(w, 200, v)
		}
		return true, e
	case "GET deliverables":
		v, e := c.Store.Deliverables(id)
		if e == nil {
			jsonOut(w, 200, v)
		}
		return true, e
	case "GET reports":
		v, e := c.Store.Reports(id)
		if e == nil {
			jsonOut(w, 200, v)
		}
		return true, e
	case "POST board":
		if !local {
			return false, nil
		}
		var b state.Board
		if e := body(w, r, &b); e != nil {
			return true, e
		}
		if strings.TrimSpace(b.Phase) == "" || len(b.Phase) > 120 || len(b.Current) > 1000 || len(b.Steps) > 32 {
			return true, invalid("invalid board phase, current step or step count")
		}
		for _, s := range b.Steps {
			if strings.TrimSpace(s.Title) == "" || len(s.Title) > 300 || !slices.Contains([]string{"pending", "active", "done", "blocked"}, s.Status) {
				return true, invalid("each board step needs a title and a pending, active, done or blocked status")
			}
		}
		if b.Steps == nil {
			b.Steps = []state.Step{}
		}
		if e := c.Store.PutBoard(id, b); e != nil {
			return true, e
		}
		c.Store.Notify()
		v, e := c.Store.Board(id)
		if e == nil {
			jsonOut(w, 200, v)
		}
		return true, e
	case "POST save":
		if !local {
			return false, nil
		}
		var in struct{ Kind, Name, Path, Summary string }
		if e := body(w, r, &in); e != nil {
			return true, e
		}
		if len(in.Name) == 0 || len(in.Name) > 255 || strings.ContainsAny(in.Name, "/\r\n\x00") || len(in.Summary) > 4096 || !slices.Contains([]string{"script", "report", "log", "binary"}, in.Kind) {
			return true, invalid("invalid deliverable kind, name or summary")
		}
		rel := strings.TrimPrefix(in.Path, "/workspace/")
		if rel == in.Path || !fs.ValidPath(rel) || rel == "." {
			return true, invalid("expected a file inside /workspace")
		}
		d, e := c.saveDeliverable(id, rel, state.Deliverable{ID: state.ID(), Kind: in.Kind, Name: in.Name, Summary: in.Summary, Created: state.Now()})
		if e == nil {
			jsonOut(w, 201, d)
		}
		return true, e
	case "POST report":
		if !local {
			return false, nil
		}
		var v state.Report
		if e := body(w, r, &v); e != nil {
			return true, e
		}
		if !slices.Contains([]string{"success", "partial", "blocked", "failed"}, v.Status) || strings.TrimSpace(v.Summary) == "" || len(v.Summary) > 8192 || len(v.IDs) > 128 {
			return true, invalid("invalid report status, summary or deliverable IDs")
		}
		v.ID = state.ID()
		v.Created = state.Now()
		if v.IDs == nil {
			v.IDs = []string{}
		}
		if e := c.Store.AddReport(id, v); e != nil {
			if errors.Is(e, state.ErrInvalidDeliverable) {
				return true, invalid(e.Error())
			}
			return true, e
		}
		c.Store.Notify()
		jsonOut(w, 201, v)
		return true, nil
	}
	if did, ok := strings.CutPrefix(op, "deliverables/"); ok && r.Method == "GET" {
		return true, c.readDeliverable(w, r, id, did)
	}
	return false, nil
}

func (c *Core) saveDeliverable(task, rel string, d state.Deliverable) (state.Deliverable, error) {
	workspace := c.workspace(task)
	unlock, e := c.readWorkspace(task, workspace)
	if e != nil {
		return d, e
	}
	defer unlock()
	root, e := os.OpenRoot(workspace)
	if e != nil {
		return d, e
	}
	defer root.Close()
	src, e := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return d, e
	}
	defer src.Close()
	st, e := src.Stat()
	if e != nil {
		return d, e
	}
	if !st.Mode().IsRegular() {
		return d, invalid("deliverable must be a regular file")
	}
	parent := filepath.Join(filepath.Dir(workspace), "deliverables")
	if e = c.Runtime.PrepareOutputQuota(c.ctx, task, "deliverables", parent); e != nil {
		return d, e
	}
	dir := filepath.Join(parent, d.ID)
	if e = os.Mkdir(dir, 0700); e != nil {
		return d, e
	}
	committed := false
	defer func() {
		if !committed {
			os.RemoveAll(dir)
		}
	}()
	dst, e := os.OpenFile(filepath.Join(dir, "payload"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if e != nil {
		return d, e
	}
	h := sha256.New()
	d.Size, e = io.Copy(io.MultiWriter(dst, h), src)
	if e == nil {
		e = dst.Sync()
	}
	e = errors.Join(e, dst.Close())
	if e != nil {
		return d, e
	}
	d.Hash = hex.EncodeToString(h.Sum(nil))
	for _, path := range []string{dir, parent, filepath.Dir(parent)} {
		if e = syncDir(path); e != nil {
			return d, e
		}
	}
	if e = c.Store.AddDeliverable(task, d); e != nil {
		return d, e
	}
	c.Store.Notify()
	committed = true
	return d, nil
}
func syncDir(path string) error {
	d, e := os.Open(path)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func (c *Core) readDeliverable(w http.ResponseWriter, r *http.Request, id, did string) error {
	if !objectID.MatchString(did) {
		return invalid("invalid deliverable ID")
	}
	d, e := c.Store.Deliverable(id, did)
	if e != nil {
		return e
	}
	path := filepath.Join(filepath.Dir(c.workspace(id)), "deliverables", did, "payload")
	open := func(string) (*os.File, error) { return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) }
	w.Header().Set("ETag", fmt.Sprintf("%q", d.Hash))
	if r.URL.Query().Get("download") == "1" || r.Header.Get("Range") != "" {
		f, e := open("")
		if e != nil {
			return e
		}
		defer f.Close()
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.Name}))
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, d.Name, time.Time{}, f)
		return nil
	}
	return c.readRange(w, r, id, open)
}
