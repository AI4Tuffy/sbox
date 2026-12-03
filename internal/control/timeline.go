package control

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type timelineEntry struct {
	ID     string `json:"id"`
	Parent string `json:"parent,omitempty"`
	Label  string `json:"label"`
	At     string `json:"at"`
}
type timelinePage struct {
	Entries []timelineEntry `json:"entries"`
	Next    string          `json:"next,omitempty"`
}

type piTimelineRecord struct {
	ID, Type, ParentID, Timestamp, Label, Name string
	Message                                    struct {
		Role    string
		Content json.RawMessage
	}
}

func (row piTimelineRecord) summary() (string, error) {
	label := row.Label
	if label == "" {
		label = row.Name
	}
	if label == "" {
		label = row.Message.Role
	}
	if label == "" {
		label = row.Type
	}
	raw := row.Message.Content
	var summary string
	if len(raw) <= 8192 && (label == "user" || label == "assistant") {
		switch {
		case len(raw) > 0 && raw[0] == '"':
			if err := json.Unmarshal(raw, &summary); err != nil {
				return "", err
			}
		case len(raw) > 0 && raw[0] == '[':
			// Pi may include images, tools or other non-text blocks.
			var blocks []json.RawMessage
			if err := json.Unmarshal(raw, &blocks); err != nil {
				return "", err
			}
			for _, block := range blocks {
				var item struct{ Type, Text string }
				if json.Unmarshal(block, &item) == nil && item.Type == "text" && item.Text != "" {
					summary = item.Text
					break
				}
			}
		}
	}
	if summary != "" {
		label += " · " + strings.TrimSpace(summary)
	}
	count := 0
	for index := range label {
		if count == 96 {
			return label[:index], nil
		}
		count++
	}
	return label, nil
}

// Pi stores its native sessions as flat JSONL files. Select one in lexical
// order without retaining directory entries for all the other sessions.
func nextPiFile(dir *os.Root, after string) (string, error) {
	d, err := dir.Open(".")
	if err != nil {
		return "", err
	}
	defer d.Close()
	var next string
	for {
		batch, err := d.ReadDir(128)
		for _, entry := range batch {
			name := entry.Name()
			if entry.Type().IsRegular() && strings.HasSuffix(name, ".jsonl") && name > after && (next == "" || name < next) {
				next = name
			}
		}
		if err == io.EOF {
			return next, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// A writer may be midway through appending the last JSON record. Only the
// newline commits that record. Preserve the exact byte offset for resumption.
func completePiLine(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	return 0, nil, nil
}

func paginateTimeline(dirPath, file string, offset int64) (timelinePage, error) {
	page := timelinePage{Entries: []timelineEntry{}}
	if file != "" && (filepath.Base(file) != file || !strings.HasSuffix(file, ".jsonl")) {
		return page, invalid("invalid Pi timeline cursor")
	}
	if file == "" && offset != 0 {
		return page, invalid("file required for timeline offset")
	}
	dir, err := os.OpenRoot(dirPath)
	if errors.Is(err, os.ErrNotExist) {
		return page, nil
	}
	if err != nil {
		return page, err
	}
	defer dir.Close()
	if file == "" {
		file, err = nextPiFile(dir, "")
		if err != nil || file == "" {
			return page, err
		}
	}
	info, err := dir.Lstat(file)
	if err != nil {
		return page, err
	}
	if !info.Mode().IsRegular() || offset > info.Size() {
		return page, invalid("invalid Pi timeline cursor")
	}
	f, err := dir.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return page, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return page, err
	}
	if !info.Mode().IsRegular() {
		return page, invalid("invalid Pi timeline file")
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return page, err
	}
	reader := bufio.NewScanner(io.LimitReader(f, info.Size()-offset))
	reader.Buffer(make([]byte, 32<<10), 16<<20)
	reader.Split(completePiLine)
	pos := offset
	cursor := func(name string, pos int64) string {
		return url.Values{"file": {name}, "offset": {strconv.FormatInt(pos, 10)}}.Encode()
	}
	for reader.Scan() {
		line := reader.Bytes()
		pos += int64(len(line)) + 1
		var row piTimelineRecord
		if err := json.Unmarshal(line, &row); err != nil {
			return page, err
		}
		if row.Type != "session" && row.ID != "" {

			if len(row.ID) > 128 || len(row.ParentID) > 128 || len(row.Timestamp) > 64 {
				return page, errors.New("invalid Pi timeline metadata")
			}
			label, err := row.summary()
			if err != nil {
				return page, err
			}
			page.Entries = append(page.Entries, timelineEntry{ID: row.ID, Parent: row.ParentID, Label: label, At: row.Timestamp})
		}
		if (len(page.Entries) >= 128 || pos-offset >= 1<<20) && pos < info.Size() {
			page.Next = cursor(file, pos)
			return page, nil
		}
	}
	if err := reader.Err(); err != nil {
		return page, err
	}
	next, err := nextPiFile(dir, file)
	if next != "" {
		page.Next = cursor(next, 0)
	}
	return page, err
}
