package control

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirectPiForkRetainsOnlySelectedNativeAncestry(t *testing.T) {
	checkpoint, active := t.TempDir(), t.TempDir()
	archives := filepath.Join(checkpoint, "sessions")
	if err := os.Mkdir(archives, 0700); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"session","version":3,"id":"original","cwd":"/workspace"}`
	saved := []string{
		`{"type":"message","id":"seed","parentId":null,"message":{"role":"assistant","content":[{"type":"text","text":"seed"}]}}`,
		`{"type":"compaction","id":"summary","parentId":"seed","firstKeptEntryId":"seed","summary":"retained"}`,
		`{"type":"message","id":"chosen","parentId":"summary","message":{"role":"assistant"}}`,
	}
	abandoned := `{"type":"message","id":"abandoned","parentId":"seed","message":{"role":"assistant"}}`
	writeArchive := func(name, prefix string, entries ...string) {
		t.Helper()
		body := prefix + "\n" + strings.Join(entries, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(archives, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeArchive("tree.jsonl", header, saved[0], abandoned, saved[1], saved[2])
	root, err := os.OpenRoot(active)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if ready, err := persistPiFork(t.Context(), root, checkpoint, sessionPrefix+"tree.jsonl", "chosen", "fork.jsonl"); err != nil || !ready {
		t.Fatalf("fast fork: %t %v", ready, err)
	}
	raw, err := root.ReadFile("fork.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := bytes.Cut(raw, []byte{'\n'})
	if string(body) != strings.Join(saved, "\n")+"\n" {
		t.Fatalf("fork records differ from selected native ancestry: %s", body)
	}
	writeArchive("legacy.jsonl", strings.Replace(header, `"version":3`, `"version":2`, 1), saved...)
	if ready, err := persistPiFork(t.Context(), root, checkpoint, sessionPrefix+"legacy.jsonl", "chosen", "legacy-fork.jsonl"); err != nil || ready {
		t.Fatalf("legacy history should use Pi's own migration: %t %v", ready, err)
	}
	label := `{"type":"label","id":"label-entry","parentId":"chosen","targetId":"chosen","label":"saved"}`
	writeArchive("labels.jsonl", header, append(saved, label)...)
	if ready, err := persistPiFork(t.Context(), root, checkpoint, sessionPrefix+"labels.jsonl", "label-entry", "labels-fork.jsonl"); err != nil || ready {
		t.Fatalf("labeled history should use Pi's own clone: %t %v", ready, err)
	}
}
