package control

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	rt "sbox/internal/runtime"
)

const sessionPrefix = "/workspace/.sbox/sessions/"

func (c *Core) selectedPiSession(id, workspace string) (string, error) {
	file, restored, err := c.Store.PiSession(id)
	if err != nil {
		return "", err
	}
	if file == "" && restored != "" {
		_, file = rt.RestoredSessionPaths(restored)
	}
	if file == "" {
		return "", nil
	}
	path := sessionPrefix + file
	if _, ok := checkpointSessionName(path); !ok {
		return "", errors.New("invalid selected Pi session")
	}
	info, err := os.Lstat(filepath.Join(filepath.Dir(workspace), "agent-sessions", file))
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.Join(errors.New("selected Pi session is unavailable"), err)
	}
	return path, nil
}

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
	file, e := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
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
func sessionLeaf(checkpoint, path string, expectedAssistant int64) (string, error) {
	f, e := archivedSession(checkpoint, path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	scan := archivePiScanner(f)
	var leaf string
	var assistant int64
	for scan.Scan() {
		var row struct {
			Type, ID string
			Message  struct {
				Role      string
				Timestamp int64
			}
		}
		if e = json.Unmarshal(scan.Bytes(), &row); e != nil {
			return "", e
		}
		if row.Type != "session" && row.ID != "" {
			leaf = row.ID
		}
		if row.Type == "message" && row.Message.Role == "assistant" {
			assistant = row.Message.Timestamp
		}
	}
	if e = scan.Err(); e != nil {
		return "", e
	}
	if leaf == "" {
		return "", errors.New("no persisted Pi conversation entry")
	}
	if expectedAssistant != 0 && assistant != expectedAssistant {
		return "", errors.New("archived Pi session does not match the completed turn")
	}
	return leaf, nil
}
func stageSession(dir *os.Root, stage, checkpoint, path string, leaf ...string) (string, error) {
	from, err := archivedSession(checkpoint, path)
	if err != nil {
		return "", err
	}
	defer from.Close()
	st, err := from.Stat()
	if err != nil {
		return "", err
	}
	if err = dir.Mkdir(stage, 0700); err != nil {
		return "", err
	}
	owner := st.Sys().(*syscall.Stat_t)
	if err = dir.Chown(stage, int(owner.Uid), int(owner.Gid)); err != nil {
		return "", err
	}
	name := filepath.Join(stage, "archive.jsonl")
	dst, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	if len(leaf) > 0 && leaf[0] != "" {
		scan := archivePiScanner(from)
		found := false
		for scan.Scan() {
			line := scan.Bytes()
			var row struct{ Type, ID string }
			if err = json.Unmarshal(line, &row); err != nil {
				break
			}
			if _, err = dst.Write(append(line, '\n')); err != nil {
				break
			}
			if row.Type != "session" && row.ID == leaf[0] {
				found = true
				break
			}
		}
		if err == nil {
			err = scan.Err()
		}
		if err == nil && !found {
			err = errors.New("snapshot leaf missing in legacy session")
		}
	} else {
		_, err = io.Copy(dst, from)
	}
	if err == nil {
		err = dst.Chown(int(owner.Uid), int(owner.Gid))
	}
	if err == nil {
		err = dst.Sync()
	}
	return name, errors.Join(err, dst.Close())
}

func publishSession(dir *os.Root, stage, native, final string) error {
	prefix := sessionPrefix + stage + "/"
	name, ok := strings.CutPrefix(native, prefix)
	if !ok || !filepath.IsLocal(name) || filepath.Base(name) != name || name == "archive.jsonl" || !strings.HasSuffix(name, ".jsonl") {
		return errors.New("Pi clone did not create an independent staged session")
	}
	from := filepath.Join(stage, name)
	file, err := dir.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.Join(errors.New("invalid Pi clone file"), err, file.Close())
	}
	if err = errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err = dir.Link(from, final); err != nil {
		return err
	}
	if err = dir.Remove(from); err != nil {
		return err
	}
	return syncPiSessionDirectories(dir, stage, ".")
}

func syncPiSessionDirectories(dir *os.Root, names ...string) error {
	for _, name := range names {
		f, err := dir.Open(name)
		if err != nil {
			return err
		}
		if err = errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}
