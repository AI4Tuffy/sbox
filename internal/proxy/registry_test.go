package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sbox/internal/state"
	"testing"
)

func TestRegistryRotationIsHotAndHostOnly(t *testing.T) {
	dir := t.TempDir()
	db, e := state.Open(filepath.Join(dir, "state.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	r, e := NewRegistry(db, dir, Config{})
	if e != nil {
		t.Fatal(e)
	}
	p := state.ModelProfile{ID: "alpha", Name: "Primary", API: "openai-completions", BaseURL: "https://provider.invalid/v1", Upstream: "supplier", DefaultThinking: "off", Enabled: true, Worker: true, ContextWindow: 65536, MaxOutput: 12000, Input: -1, Output: -1, Cached: -1, CacheWrite: -1}
	const oldKey, newKey = "private-unit-credential-before", "private-unit-credential-after"
	if e = r.Save(p, oldKey, ""); e != nil {
		t.Fatal(e)
	}
	old, _ := r.Table().Lookup(p.ID)
	p = old.Profile
	p.MaxOutput = 15000
	if e = r.Save(p, newKey, p.Updated); e != nil {
		t.Fatal(e)
	}
	current, _ := r.Table().Lookup(p.ID)
	if old.key != oldKey || old.Profile.MaxOutput != 12000 || current.key != newKey || current.Profile.MaxOutput != 15000 {
		t.Fatal("route snapshot changed in flight")
	}
	if e = r.Save(p, "", p.Updated); !errors.Is(e, ErrModelConflict) {
		t.Fatal("stale revision accepted", e)
	}
	path := filepath.Join(dir, "credentials", "alpha.key")
	st, e := os.Stat(path)
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal("credential file permissions", e)
	}
	serialized, e := json.Marshal(r.Table().List())
	if e != nil {
		t.Fatal(e)
	}
	for _, secret := range []string{oldKey, newKey} {
		if bytes.Contains(serialized, []byte(secret)) {
			t.Fatal("key in API response")
		}
		for _, suffix := range []string{"", "-wal"} {
			raw, e := os.ReadFile(filepath.Join(dir, "state.sqlite") + suffix)
			if e != nil && !os.IsNotExist(e) {
				t.Fatal(e)
			}
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("key in database", suffix)
			}
		}
	}
	reopened, e := NewRegistry(db, dir, Config{})
	if e != nil {
		t.Fatal(e)
	}
	persisted, _ := reopened.Table().Lookup(p.ID)
	if persisted.key != newKey {
		t.Fatal("rotation lost after restart")
	}
	if e = os.Rename(path, path+".prior"); e != nil {
		t.Fatal(e)
	}
	if e = os.Symlink(path+".prior", path); e != nil {
		t.Fatal(e)
	}
	if _, e = NewRegistry(db, dir, Config{}); e == nil {
		t.Fatal("credential symlink accepted")
	}
}
