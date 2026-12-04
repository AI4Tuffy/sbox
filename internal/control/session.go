package control

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"sbox/internal/agent"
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

// A legacy task may predate the persisted selection. Only its newest complete
// native transcript can be handed to Pi; an explicit selection stays binding.
func latestPiSession(directory string) (string, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".jsonl") {
			info, err := entry.Info()
			if err != nil {
				return "", err
			}
			files = append(files, info)
		}
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int {
		if order := b.ModTime().Compare(a.ModTime()); order != 0 {
			return order
		}
		return strings.Compare(b.Name(), a.Name())
	})
	var invalid error
	for _, entry := range files {
		file, err := os.OpenFile(filepath.Join(directory, entry.Name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return "", err
		}
		scan := archivePiScanner(file)
		var header piForkHeader
		valid := scan.Scan() && json.Unmarshal(scan.Bytes(), &header) == nil && header.Type == "session" && header.ID != ""
		for valid && scan.Scan() {
			valid = json.Valid(scan.Bytes())
		}
		scanErr := scan.Err()
		if err := file.Close(); err != nil {
			return "", err
		}
		if valid && scanErr == nil {
			return sessionPrefix + entry.Name(), nil
		}
		invalid = fmt.Errorf("invalid native Pi session %s", entry.Name())
	}
	return "", invalid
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

// Pi's public HTML export serializes its live SessionManager leaf even when
// the active entry is an interior node or a sibling was appended more recently.
func nativePiLeaf(ctx context.Context, s *agent.Session, sessions string) (leaf string, err error) {
	file, err := os.CreateTemp(sessions, ".sbox-leaf-*")
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close(), os.Remove(file.Name())) }()
	dir, err := os.Stat(sessions)
	if err != nil {
		return "", err
	}
	owner := dir.Sys().(*syscall.Stat_t)
	if err = file.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
		return "", err
	}
	if err = s.ExportHTML(ctx, sessionPrefix+filepath.Base(file.Name())); err != nil {
		return "", err
	}
	return exportedPiLeaf(ctx, file)
}

func exportedPiLeaf(ctx context.Context, file io.Reader) (string, error) {
	reader := bufio.NewReader(file)
	const tag = `script id="session-data" type="application/json">`
	for {
		_, err := reader.ReadSlice('<')
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("Pi export session data: %w", err)
		}
		prefix, err := reader.Peek(len(tag))
		if err != nil {
			return "", err
		}
		if string(prefix) == tag {
			reader.Discard(len(tag))
			break
		}
	}
	decoder := json.NewDecoder(base64.NewDecoder(base64.StdEncoding, reader))
	depth := 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		token, err := decoder.Token()
		if err != nil {
			return "", fmt.Errorf("Pi export leaf: %w", err)
		}
		if delimiter, ok := token.(json.Delim); ok {
			switch delimiter {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
			if depth == 0 {
				return "", errors.New("Pi export contains no leaf")
			}
		} else if depth == 1 && token == "leafId" {
			var leaf string
			if err := decoder.Decode(&leaf); err != nil || leaf == "" || len(leaf) > 128 {
				return "", errors.Join(errors.New("invalid active Pi leaf"), err)
			}
			return leaf, nil
		}
	}
}

var errPiLeafSelection = errors.New("active Pi entry or its completed turn is absent from the archive")

func sessionLeaf(checkpoint, path string, expectedAssistant int64, selected ...string) (string, error) {
	f, err := archivedSession(checkpoint, path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	scan := archivePiScanner(f)
	assistants := make(map[string]int64)
	tips := make(map[string]bool)
	for scan.Scan() {
		var row struct {
			Type, ID, ParentID string
			Message            struct {
				Role      string
				Timestamp int64
			}
		}
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			return "", err
		}
		if row.Type == "session" || row.ID == "" {
			continue
		}
		stamp := assistants[row.ParentID]
		if row.Type == "message" && row.Message.Role == "assistant" {
			stamp = row.Message.Timestamp
		}
		assistants[row.ID] = stamp
		tips[row.ID] = true
		delete(tips, row.ParentID)
	}
	if err := scan.Err(); err != nil {
		return "", err
	}
	var leaf string
	if len(selected) > 0 {
		leaf = selected[0]
	} else if len(tips) == 1 {
		for leaf = range tips {
		}
	}
	stamp, exists := assistants[leaf]
	if !exists || (expectedAssistant != 0 && stamp != expectedAssistant) {
		return "", errPiLeafSelection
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
