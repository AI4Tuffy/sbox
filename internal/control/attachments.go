package control

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sbox/internal/agent"
	"sbox/internal/media"
	"sbox/internal/state"
	"strings"
	"syscall"
	"time"
)

var objectID = regexp.MustCompile(`^[a-f0-9]{24}$`)

func (c *Core) attachmentDir(id string) string {
	return filepath.Join(filepath.Dir(c.workspace(id)), "attachments")
}
func (c *Core) uploadAttachment(w http.ResponseWriter, r *http.Request, id string) error {
	var raw []byte
	var e error
	if ct := r.Header.Get("Content-Type"); strings.HasPrefix(strings.ToLower(ct), "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, media.MaxImage+(1<<20))
		reader, err := r.MultipartReader()
		if err != nil {
			return invalid("invalid multipart image upload")
		}
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return invalid("image exceeds 10 MiB or could not be read")
			}
			if part.FileName() == "" && part.FormName() != "file" && part.FormName() != "image" {
				part.Close()
				continue
			}
			raw, e = io.ReadAll(io.LimitReader(part, media.MaxImage+1))
			part.Close()
			if e != nil || int64(len(raw)) > media.MaxImage {
				return invalid("image exceeds 10 MiB or could not be read")
			}
			break
		}
		if len(raw) == 0 {
			return invalid("missing image upload")
		}
	} else {
		raw, e = io.ReadAll(http.MaxBytesReader(w, r.Body, media.MaxImage))
		if e != nil {
			return invalid("image exceeds 10 MiB or could not be read")
		}
	}
	mime, width, height, e := media.Dimensions(raw[:min(len(raw), 4096)])
	if e != nil {
		return invalid(e.Error())
	}
	b := c.box(id)
	b.workspace.RLock()
	defer b.workspace.RUnlock()
	if _, e := c.Store.Get(id); e != nil {
		return e
	}
	if deleting, e := c.Store.Deleting(id); e != nil {
		return e
	} else if deleting {
		return conflict("task deletion in progress")
	}
	dir := c.attachmentDir(id)
	if e = c.Runtime.PrepareOutputQuota(r.Context(), id, "attachments", dir); e != nil {
		return e
	}
	aid := state.ID()
	path := filepath.Join(dir, aid)
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if e != nil {
		return e
	}
	if _, e = f.Write(raw); e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return errors.Join(e, os.Remove(path))
	}
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer d.Close()
	if e = d.Sync(); e != nil {
		return e
	}
	jsonOut(w, 201, map[string]any{"id": aid, "mime_type": mime, "width": width, "height": height, "size_bytes": len(raw)})
	return nil
}
func (c *Core) openAttachment(id, aid string) (*os.File, error) {
	if !objectID.MatchString(aid) {
		return nil, invalid("invalid attachment ID")
	}
	f, e := os.OpenFile(filepath.Join(c.attachmentDir(id), aid), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Size() > media.MaxImage {
		f.Close()
		return nil, invalid("invalid attachment file")
	}
	return f, nil
}
func (c *Core) serveAttachment(w http.ResponseWriter, r *http.Request, id, aid string) error {
	f, e := c.openAttachment(id, aid)
	if e != nil {
		return e
	}
	defer f.Close()
	var header [4096]byte
	n, e := f.ReadAt(header[:], 0)
	if e != nil && e != io.EOF {
		return e
	}
	mime, _, _, e := media.Dimensions(header[:n])
	if e != nil {
		return e
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, aid, time.Time{}, f)
	return nil
}
func (c *Core) promptImages(t state.Task, ids []string) ([]agent.Image, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if c.Registry == nil || t.Engine != "pi" {
		return nil, invalid("image attachments require a Pi vision model")
	}
	model := t.ModelID
	if model == "" {
		model = c.Registry.Table().Default(t.ID == "master")
	}
	route, ok := c.Registry.Table().Lookup(model)
	if !ok || !route.Profile.Enabled || !route.Profile.Vision {
		return nil, invalid("selected model does not support image input")
	}
	out := make([]agent.Image, 0, len(ids))
	var total int
	for _, id := range ids {
		f, err := c.openAttachment(t.ID, id)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(f, media.MaxImage+1))
		f.Close()
		if err != nil {
			return nil, err
		}
		total += len(raw)
		if total > 30<<20 {
			return nil, invalid("images exceed the model request size")
		}
		mime, _, _, err := media.Dimensions(raw[:min(len(raw), 4096)])
		if err != nil {
			return nil, invalid(err.Error())
		}
		out = append(out, agent.Image{Type: "image", Data: base64.StdEncoding.EncodeToString(raw), MIME: mime})
	}
	return out, nil
}
