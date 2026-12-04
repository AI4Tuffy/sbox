package control

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const importLimit int64 = 1 << 30

type importTree struct {
	root     *os.Root
	uid, gid int
	bytes    int64
	count    int
}

func safeMember(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00") && len(name) <= 4096
}
func (t *importTree) add(name string, mode fs.FileMode, src io.Reader) error {
	name = strings.TrimSuffix(name, "/")
	if !safeMember(name) {
		return invalid("archive contains an invalid relative path")
	}
	t.count++
	if t.count > 10000 {
		return invalid("archive exceeds entry limit")
	}
	if !mode.IsDir() && !mode.IsRegular() {
		return invalid("import supports regular files and directories")
	}
	dir := path.Dir(name)
	if mode.IsDir() {
		dir = name
	}
	if dir != "." {
		prefix := ""
		for _, component := range strings.Split(dir, "/") {
			prefix = path.Join(prefix, component)
			if e := t.root.Mkdir(prefix, 0770); e != nil && !errors.Is(e, os.ErrExist) {
				return e
			}
			if e := t.root.Chown(prefix, t.uid, t.gid); e != nil {
				return e
			}
			if e := t.root.Chmod(prefix, 0770); e != nil {
				return e
			}
		}
	}
	if mode.IsDir() {
		return nil
	}
	f, e := t.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	n, e := io.Copy(f, io.LimitReader(src, importLimit-t.bytes+1))
	t.bytes += n
	if t.bytes > importLimit {
		e = invalid("import exceeds 1 GiB expanded size")
	}
	if e == nil {
		e = f.Chown(t.uid, t.gid)
	}
	if e == nil {
		e = f.Chmod(0660 | mode.Perm()&0110)
	}
	if e == nil {
		e = f.Sync()
	}
	return errors.Join(e, f.Close())
}
func (t *importTree) extract(name string, f *os.File) error {
	st, e := f.Stat()
	if e != nil {
		return e
	}
	switch {
	case strings.HasSuffix(strings.ToLower(name), ".tar.gz") || strings.HasSuffix(strings.ToLower(name), ".tgz"):
		gz, e := gzip.NewReader(f)
		if e != nil {
			return invalid("invalid gzip archive")
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				return nil
			}
			if e != nil {
				return invalid("invalid tar archive")
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA && h.Typeflag != tar.TypeDir {
				return invalid("archive links and special files are unsupported")
			}
			n := strings.TrimPrefix(h.Name, "./")
			if (n == "" || n == ".") && h.Typeflag == tar.TypeDir {
				continue
			}
			if e = t.add(n, h.FileInfo().Mode(), tr); e != nil {
				return e
			}
		}
	case strings.HasSuffix(strings.ToLower(name), ".zip"):
		z, e := zip.NewReader(f, st.Size())
		if e != nil {
			return invalid("invalid ZIP archive")
		}
		for _, item := range z.File {
			r, e := item.Open()
			if e != nil {
				return e
			}
			e = errors.Join(t.add(item.Name, item.Mode(), r), r.Close())
			if e != nil {
				return e
			}
		}
		return nil
	default:
		return t.add(name, st.Mode(), f)
	}
}
func (c *Core) importWorkspace(ctx context.Context, id string, fill func(*importTree) error) (map[string]any, error) {
	return c.importWorkspaceMode(ctx, id, false, fill)
}
func (c *Core) importWorkspaceMode(ctx context.Context, id string, overwrite bool, fill func(*importTree) error) (map[string]any, error) {
	b := c.box(id)
	b.op.Lock()
	defer b.op.Unlock()
	b.workspace.Lock()
	defer b.workspace.Unlock()
	if _, e := c.Store.Get(id); e != nil {
		return nil, e
	}
	workspace := c.workspace(id)
	if e := c.Runtime.PrepareWorkspace(ctx, id, workspace); e != nil {
		return nil, e
	}
	dest, e := os.OpenFile(filepath.Join(workspace, "src"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if e != nil {
		return nil, e
	}
	defer dest.Close()
	target := fmt.Sprintf("/proc/self/fd/%d", dest.Fd())
	st, e := dest.Stat()
	if e != nil {
		return nil, e
	}
	owner := st.Sys().(*syscall.Stat_t)
	staging, e := os.MkdirTemp(workspace, ".import-")
	if e != nil {
		return nil, e
	}
	defer os.RemoveAll(staging)
	root, e := os.OpenRoot(staging)
	if e != nil {
		return nil, e
	}
	defer root.Close()
	tree := importTree{root: root, uid: int(owner.Uid), gid: int(owner.Gid)}
	if e = fill(&tree); e != nil {
		return nil, e
	}
	tops, e := os.ReadDir(staging)
	if e != nil {
		return nil, e
	}
	if len(tops) == 0 {
		return nil, invalid("empty import")
	}
	// Rename within the quota project; reject collisions unless overwrite is explicitly requested.
	moved := []string{}
	for _, entry := range tops {
		name := entry.Name()
		if overwrite {
			e = replaceEntry(staging, name, target)
		} else {
			e = renameExclusive(staging, name, target)
		}
		if e != nil {
			if !overwrite {
				for i := len(moved) - 1; i >= 0; i-- {
					e = errors.Join(e, renameExclusive(target, moved[i], staging))
				}
			}
			return nil, fmt.Errorf("publish import %q: %w", name, e)
		}
		moved = append(moved, name)
	}
	if e = dest.Sync(); e != nil {
		return nil, e
	}
	return map[string]any{"paths": moved, "size_bytes": tree.bytes}, nil
}
func renameExclusive(from, name, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, filepath.Join(from, name), unix.AT_FDCWD, filepath.Join(to, name), unix.RENAME_NOREPLACE)
}
func replaceEntry(from, name, to string) error {
	src := filepath.Join(from, name)
	dst := filepath.Join(to, name)
	if err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return os.Rename(src, dst)
}
func (c *Core) uploadSource(w http.ResponseWriter, r *http.Request, id string) error {
	r.Body = http.MaxBytesReader(w, r.Body, importLimit+(1<<20))
	reader, e := r.MultipartReader()
	if e != nil {
		return invalid("expected multipart file upload")
	}
	dir := filepath.Dir(c.workspace(id))
	type uploadFile struct {
		name string
		file *os.File
	}
	var uploads []uploadFile
	defer func() {
		for _, u := range uploads {
			name := u.file.Name()
			u.file.Close()
			os.Remove(name)
		}
	}()
	var total int64
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return invalid("invalid multipart upload")
		}
		_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil {
			part.Close()
			return invalid("invalid file header")
		}
		name, hasFile := params["filename"]
		if !hasFile {
			part.Close()
			continue
		}
		if !safeMember(name) || path.Base(name) != name {
			part.Close()
			return invalid("invalid upload filename")
		}
		// This private spool supports ZIP's seekable central directory and is removed after publication.
		f, err := os.CreateTemp(dir, ".upload-")
		if err != nil {
			part.Close()
			return err
		}
		n, err := io.Copy(f, io.LimitReader(part, importLimit-total+1))
		part.Close()
		if err != nil {
			f.Close()
			os.Remove(f.Name())
			return err
		}
		total += n
		if total > importLimit {
			f.Close()
			os.Remove(f.Name())
			return invalid("upload exceeds 1 GiB")
		}
		if _, err = f.Seek(0, 0); err != nil {
			f.Close()
			os.Remove(f.Name())
			return err
		}
		uploads = append(uploads, uploadFile{name: name, file: f})
	}
	if len(uploads) == 0 {
		return invalid("missing upload file")
	}
	overwrite := r.URL.Query().Get("overwrite") == "1"
	v, e := c.importWorkspaceMode(r.Context(), id, overwrite, func(t *importTree) error {
		for _, u := range uploads {
			if err := t.extract(u.name, u.file); err != nil {
				return err
			}
		}
		return nil
	})
	if e == nil {
		jsonOut(w, 201, v)
	}
	return e
}
func (c *Core) listFiles(w http.ResponseWriter, r *http.Request, id string) error {
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "."
	}
	if p != "." && !safeMember(p) {
		return invalid("invalid directory")
	}
	workspace := c.workspace(id)
	unlock, e := c.readWorkspace(id, workspace)
	if e != nil {
		return e
	}
	defer unlock()
	root, e := os.OpenRoot(workspace)
	if e != nil {
		return e
	}
	defer root.Close()
	dir, e := root.OpenFile(p, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return e
	}
	defer dir.Close()
	items, e := dir.ReadDir(-1)
	if e != nil {
		return e
	}
	type item struct {
		Name      string `json:"name"`
		Directory bool   `json:"directory"`
		Size      int64  `json:"size_bytes"`
	}
	out := []item{}
	for _, v := range items {
		if v.Type()&os.ModeSymlink != 0 || strings.HasPrefix(v.Name(), ".import-") || v.Name() == ".sbox" {
			continue
		}
		st, e := v.Info()
		if e != nil {
			return e
		}
		if st.IsDir() || st.Mode().IsRegular() {
			out = append(out, item{v.Name(), st.IsDir(), st.Size()})
		}
	}
	slices.SortFunc(out, func(a, b item) int {
		if a.Directory != b.Directory {
			if a.Directory {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	jsonOut(w, 200, out)
	return nil
}
