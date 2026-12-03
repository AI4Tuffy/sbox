//go:build sbox_hardware

package runtime

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"
)

func testPhysicalForeignQuota(t *testing.T) {
	m, stage := requirePhysical(t)
	foreignCfg := m.cfg
	foreignCfg.QuotaRegistry = filepath.Join(stage, "foreign-registry")
	foreign := New(foreignCfg)
	create := func(name string) *os.File {
		t.Helper()
		path := filepath.Join(stage, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		f, err := openDirectory(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		})
		return f
	}
	old, next := create("administrator-owned"), create("new-generation")
	// Deliberately choose an identical hashing input in a separate registry.
	task := filepath.Base(stage)
	if err := foreign.configureQuota(t.Context(), task, old.Name(), old, 8<<20, 1024); err != nil {
		t.Fatal(err)
	}
	attrs, err := xfsAttrs(old)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		q := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: attrs.Project}
		if err := quotaCall(old, quotaSet, uintptr(attrs.Project), unsafe.Pointer(&q)); err != nil {
			t.Error(err)
		}
	})
	if err := m.configureQuota(t.Context(), task, old.Name(), old, 16<<20, 2048); err == nil {
		t.Fatal("adopted a preexisting foreign quota")
	}
	if err := m.configureQuota(t.Context(), task, next.Name(), next, 16<<20, 2048); err != nil {
		t.Fatal(err)
	}
	other, err := xfsAttrs(next)
	if err != nil || other.Project == attrs.Project {
		t.Fatal("foreign project id collision", other, attrs, err)
	}
	var q diskQuota
	if err := quotaCall(old, quotaGet, uintptr(attrs.Project), unsafe.Pointer(&q)); err != nil || q.BlockHard != (8<<20)/512 || q.InodeHard != 1024 {
		t.Fatal("foreign limits changed", q, err)
	}
	t.Log("preserved existing administrator quotas and allocated a different XFS project despite a forced ID collision")
}
