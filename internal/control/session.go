package control

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sbox/internal/state"
	"strings"
	"syscall"
)

const sessionPrefix = "/workspace/.sbox/sessions/"

func archivedSession(checkpoint, path string) (*os.File, error) {
	rel, ok := strings.CutPrefix(path, sessionPrefix)
	if !ok || !filepath.IsLocal(rel) || !strings.HasSuffix(rel, ".jsonl") {
		return nil, errors.New("invalid Pi session path")
	}
	root, e := os.OpenRoot(filepath.Join(checkpoint, "sessions"))
	if e != nil {
		return nil, e
	}
	defer root.Close()
	file, e := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, e
	}
	st, e := file.Stat()
	if e != nil || !st.Mode().IsRegular() {
		file.Close()
		return nil, errors.New("invalid archived Pi session")
	}
	return file, nil
}
func sessionLeaf(checkpoint, path string) (string, error) {
	f, e := archivedSession(checkpoint, path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 32<<10), 16<<20)
	var leaf string
	for scan.Scan() {
		var row struct{ Type, ID string }
		if e = json.Unmarshal(scan.Bytes(), &row); e != nil {
			return "", e
		}
		if row.Type != "session" && row.ID != "" {
			leaf = row.ID
		}
	}
	if e = scan.Err(); e != nil {
		return "", e
	}
	if leaf == "" {
		return "", errors.New("no persisted Pi conversation entry")
	}
	return leaf, nil
}
func copySession(checkpoint, taskDir, path string) (string, error) {
	from, e := archivedSession(checkpoint, path)
	if e != nil {
		return "", e
	}
	defer from.Close()
	st, e := from.Stat()
	if e != nil {
		return "", e
	}
	dir, e := os.OpenRoot(filepath.Join(taskDir, "agent-sessions"))
	if e != nil {
		return "", e
	}
	defer dir.Close()
	name := "restore-" + state.ID() + ".jsonl"
	dst, e := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return "", e
	}
	_, e = io.Copy(dst, from)
	owner := st.Sys().(*syscall.Stat_t)
	if e == nil {
		e = dst.Chown(int(owner.Uid), int(owner.Gid))
	}
	if e == nil {
		e = dst.Sync()
	}
	e = errors.Join(e, dst.Close())
	if e != nil {
		return "", errors.Join(e, dir.Remove(name))
	}
	return name, nil
}
