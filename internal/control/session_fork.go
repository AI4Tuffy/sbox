package control

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	rt "sbox/internal/runtime"
)

const piForkVersion = 3
const maxPiForkEntries = 128 << 10

var errPiForkFormat = errors.New("Pi archive requires native migration or label resolution")

type piForkHeader struct {
	Type          string `json:"type"`
	Version       int    `json:"version"`
	ID            string `json:"id"`
	Timestamp     string `json:"timestamp"`
	Cwd           string `json:"cwd"`
	ParentSession string `json:"parentSession"`
}

type piArchiveEntry struct {
	start, end int64
	parent     string
	assistant  bool
}

func archivePiScanner(file *os.File) *bufio.Scanner {
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 32<<10), 16<<20)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, line, err := completePiLine(data, atEOF)
		if atEOF && advance == 0 && len(data) != 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return advance, line, err
	})
	return scan
}

func indexPiArchiveFork(ctx context.Context, archive *os.File, leaf string) (string, []piArchiveEntry, error) {
	scan := archivePiScanner(archive)
	if !scan.Scan() {
		return "", nil, errors.Join(errors.New("missing Pi archive header"), scan.Err())
	}
	var header piForkHeader
	if err := json.Unmarshal(scan.Bytes(), &header); err != nil {
		return "", nil, err
	}
	if header.Type != "session" || header.Version != piForkVersion || !filepath.IsAbs(header.Cwd) {
		return "", nil, errPiForkFormat
	}
	entries := make(map[string]piArchiveEntry)
	var last string
	offset := int64(len(scan.Bytes()) + 1)
	for scan.Scan() {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		var row struct {
			Type, ID string
			ParentID string `json:"parentId"`
			Message  struct{ Role string }
		}
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			return "", nil, err
		}
		if row.Type == "label" || len(entries) == maxPiForkEntries {
			return "", nil, errPiForkFormat
		}
		if _, exists := entries[row.ID]; row.ID == "" || row.Type == "session" || exists {
			return "", nil, errors.New("invalid Pi archive entry identity")
		}
		end := offset + int64(len(scan.Bytes())+1)
		entries[row.ID] = piArchiveEntry{offset, end, row.ParentID, row.Type == "message" && row.Message.Role == "assistant"}
		offset, last = end, row.ID
	}
	if err := scan.Err(); err != nil {
		return "", nil, err
	}
	if leaf == "" {
		leaf = last
	}
	var branch []piArchiveEntry
	assistant := false
	for leaf != "" {
		entry, ok := entries[leaf]
		if !ok || entry.end > offset {
			return "", nil, errors.New("Pi archive branch has an invalid parent")
		}
		branch = append(branch, entry)
		assistant = assistant || entry.assistant
		offset, leaf = entry.start, entry.parent
	}
	if !assistant {
		return "", nil, errors.New("selected Pi branch has no persisted assistant reply")
	}
	slices.Reverse(branch)
	return header.Cwd, branch, nil
}

func piForkSessionID(now time.Time) (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	// Pi v3 uses UUIDv7 for the session header and preserves native entry IDs.
	stamp := uint64(now.UnixMilli())<<16 | 0x7000 | uint64(binary.BigEndian.Uint16(id[6:8])&0x0fff)
	binary.BigEndian.PutUint64(id[:8], stamp)
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}

func writePiFork(ctx context.Context, dst, archive *os.File, header piForkHeader, branch []piArchiveEntry) error {
	if err := json.NewEncoder(dst).Encode(header); err != nil {
		return err
	}
	for i := 0; i < len(branch); {
		if err := ctx.Err(); err != nil {
			return err
		}
		start, end := branch[i].start, branch[i].end
		i++
		for i < len(branch) && branch[i].start == end {
			end = branch[i].end
			i++
		}
		if _, err := archive.Seek(start, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, archive, end-start); err != nil {
			return err
		}
	}
	return nil
}

// Pi's v3 archive already contains the native tree. Publish its selected
// parent-linked path under a new session ID and let Pi open it once.
func persistPiFork(ctx context.Context, dir *os.Root, checkpoint, source, leaf, final string) (bool, error) {
	archive, err := archivedSession(checkpoint, source)
	if err != nil {
		return false, err
	}
	defer archive.Close()
	rt.ObserveRestorePhase(ctx, "Pi archive opened")
	cwd, branch, err := indexPiArchiveFork(ctx, archive, leaf)
	if errors.Is(err, errPiForkFormat) || errors.Is(err, bufio.ErrTooLong) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rt.ObserveRestorePhase(ctx, "Pi archive branch indexed")
	info, err := archive.Stat()
	if err != nil {
		return false, err
	}
	now := time.Now().UTC()
	id, err := piForkSessionID(now)
	if err != nil {
		return false, err
	}
	header := piForkHeader{"session", piForkVersion, id, now.Format("2006-01-02T15:04:05.000Z"), cwd, source}
	dst, err := dir.OpenFile(final, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	if err = writePiFork(ctx, dst, archive, header, branch); err == nil {
		owner := info.Sys().(*syscall.Stat_t)
		err = dst.Chown(int(owner.Uid), int(owner.Gid))
	}
	if err == nil {
		rt.ObserveRestorePhase(ctx, "Pi canonical fork data written")
		err = dst.Sync()
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		return false, err
	}
	rt.ObserveRestorePhase(ctx, "Pi canonical file synced")
	return true, syncPiSessionDirectories(dir, ".")
}
