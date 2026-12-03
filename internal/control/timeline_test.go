package control

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestPiTreePaginationAndIsolation(t *testing.T) {
	dir := t.TempDir()
	var content strings.Builder
	content.WriteString("{\"type\":\"session\",\"id\":\"file-header\"}\n")
	for i := range 129 {
		fmt.Fprintf(&content, "{\"type\":\"message\",\"id\":\"e%d\",\"parentId\":\"e%d\",\"message\":{\"role\":\"user\",\"content\":\"原生会话\"}}\n", i, i-1)
	}
	content.WriteString("{\"type\":")
	name := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(name, []byte(content.String()), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.jsonl"), []byte("{\"id\":\"branch\",\"parentId\":\"e11\",\"type\":\"label\",\"label\":\"Fork\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "c.jsonl")); err != nil {
		t.Fatal(err)
	}
	page, err := paginateTimeline(dir, "", 0)
	if err != nil || len(page.Entries) != 128 || page.Entries[0].Label != "user · 原生会话" {
		t.Fatal(page, err)
	}
	resume := func(next string) timelinePage {
		t.Helper()
		q, err := url.ParseQuery(next)
		if err != nil {
			t.Fatal(err)
		}
		offset, err := strconv.ParseInt(q.Get("offset"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		nextPage, err := paginateTimeline(dir, q.Get("file"), offset)
		if err != nil {
			t.Fatal(err)
		}
		return nextPage
	}
	second := resume(page.Next)
	if len(second.Entries) != 1 || second.Entries[0].ID != "e128" {
		t.Fatal(second)
	}
	last := resume(second.Next)
	if len(last.Entries) != 1 || last.Entries[0].Parent != "e11" || last.Next != "" {
		t.Fatal(last)
	}
	for _, invalid := range []string{"../a.jsonl", "c.jsonl"} {
		if _, err := paginateTimeline(dir, invalid, 0); err == nil {
			t.Fatal(invalid)
		}
	}
}
