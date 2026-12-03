//go:build sbox_hardware

package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestPhysicalRestoreQuotaAccounting(t *testing.T) {
	t.Run("L1", func(t *testing.T) {
		for _, test := range []struct {
			name, witness  string
			blocks, inodes uint64
			fill           func(*testing.T, string, string)
		}{
			{"Blocks", "payload", (16 << 20) / 512, 250000, writeQuotaBlocks},
			{"Inodes", "payload-1", (4 << 30) / 512, 23, writeQuotaInodes},
		} {
			t.Run(test.name, func(t *testing.T) {
				m, scene := requirePhysical(t)
				spec := physicalSpec(t, scene, "L1", "proof")
				if err := m.prepareWorkspace(t.Context(), spec.TaskID, spec.Workspace); err != nil {
					t.Fatal(err)
				}
				root, err := openDirectory(spec.Workspace)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				attrs, err := xfsAttrs(root)
				if err != nil {
					t.Fatal(err)
				}
				quota := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: attrs.Project, BlockHard: test.blocks, InodeHard: test.inodes}
				if err := quotaCall(root, quotaSet, uintptr(attrs.Project), unsafe.Pointer(&quota)); err != nil {
					t.Fatal(err)
				}
				original := makeFixtureDir(t, filepath.Join(spec.Workspace, "original"))
				source := makeFixtureDir(t, filepath.Join(scene, "snapshot"))
				candidate := filepath.Join(spec.Workspace, "candidate")
				test.fill(t, original, "original")
				test.fill(t, source, "snapshot")
				var live diskQuota
				if err := quotaCall(root, quotaGet, uintptr(attrs.Project), unsafe.Pointer(&live)); err != nil {
					t.Fatal(err)
				}
				var fs syscall.Statfs_t
				if err := syscall.Statfs(scene, &fs); err != nil || fs.Bavail*uint64(fs.Bsize) < 64<<20 || fs.Ffree < 1024 {
					t.Fatalf("need available space outside the constrained project: %+v %v", fs, err)
				}
				cloneErr := cloneWorkspace(t.Context(), source, candidate)
				if cloneErr == nil || !(strings.Contains(cloneErr.Error(), "Disk quota exceeded") || strings.Contains(cloneErr.Error(), "No space left on device")) {
					t.Fatalf("expected XFS to refuse two individually funded reflink trees, got %v (blocks=%d/%d, inodes=%d/%d)", cloneErr, live.Blocks, live.BlockHard, live.Inodes, live.InodeHard)
				}
				t.Logf("real XFS rejected holding both versions with free physical space: %v; original blocks=%d/%d inodes=%d/%d", cloneErr, live.Blocks, live.BlockHard, live.Inodes, live.InodeHard)
				control := makeFixtureDir(t, filepath.Join(scene, "single-tree-project"))
				controlDir, err := openDirectory(control)
				if err != nil {
					t.Fatal(err)
				}
				defer controlDir.Close()
				if err := m.configureQuota(t.Context(), spec.TaskID+"-control", control, controlDir, int64(test.blocks*512), test.inodes); err != nil {
					t.Fatal(err)
				}
				controlAttrs, err := xfsAttrs(controlDir)
				if err != nil || controlAttrs.Project == attrs.Project {
					t.Fatalf("control is not a fresh quota project: %+v %v", controlAttrs, err)
				}
				defer func() {
					quota := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: controlAttrs.Project}
					if err := quotaCall(controlDir, quotaSet, uintptr(controlAttrs.Project), unsafe.Pointer(&quota)); err != nil {
						t.Error(err)
					}
				}()
				if err := cloneWorkspace(t.Context(), source, filepath.Join(control, "candidate")); err != nil {
					t.Fatalf("the target alone should fit in a fresh project with equal limits: %v", err)
				}
				if _, err := os.Stat(filepath.Join(source, test.witness)); err != nil {
					t.Fatalf("the immutable source was lost: %v", err)
				}
				t.Log("the candidate alone reflinks successfully under identical hard limits in a fresh project")
			})
		}
		t.Run("AlternateRoot", testPhysicalAlternateRestoreProject)
	})
}

func testPhysicalAlternateRestoreProject(t *testing.T) {
	m, scene := requirePhysical(t)
	spec := physicalSpec(t, scene, "L1", "alternate")
	if err := m.prepareWorkspace(t.Context(), spec.TaskID, spec.Workspace); err != nil {
		t.Fatal(err)
	}
	stage := makeFixtureDir(t, filepath.Join(scene, "original-stage"))
	alternate := makeFixtureDir(t, filepath.Join(scene, "candidate-stage"))
	if err := inheritRestoreProject(spec.Workspace, stage); err != nil {
		t.Fatal(err)
	}
	alt, err := openDirectory(alternate)
	if err != nil {
		t.Fatal(err)
	}
	defer alt.Close()
	if err := m.configureQuota(t.Context(), spec.TaskID+"-alternate", alternate, alt, 16<<20, 23); err != nil {
		t.Fatal(err)
	}
	projectOf := func(path string) uint32 {
		t.Helper()
		dir, err := openDirectory(path)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		attrs, err := xfsAttrs(dir)
		if err != nil {
			t.Fatal(err)
		}
		return attrs.Project
	}
	currentID, alternateID := projectOf(stage), projectOf(alternate)
	for _, id := range []uint32{currentID, alternateID} {
		t.Cleanup(func() {
			dir, err := openDirectory(scene)
			if err != nil {
				t.Error(err)
				return
			}
			defer dir.Close()
			quota := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: id}
			if err := quotaCall(dir, quotaSet, uintptr(id), unsafe.Pointer(&quota)); err != nil {
				t.Error(err)
			}
		})
	}
	if currentID == alternateID {
		t.Fatal("qualification projects must be distinct")
	}
	root, err := openDirectory(spec.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rootBefore, err := root.Stat()
	if err != nil {
		t.Fatal(err)
	}
	oldSource := filepath.Join(spec.Workspace, "src")
	src, err := os.Stat(oldSource)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(oldSource, "witness"), "original")
	makeFixtureDir(t, filepath.Join(alternate, "src"))
	writeFixture(t, filepath.Join(alternate, "src", "witness"), "target")
	for _, step := range []func() error{
		func() error { return moveDirectoryEntries(spec.Workspace, stage) },
		func() error { return inheritRestoreProject(alternate, spec.Workspace) },
		func() error { return moveDirectoryEntries(alternate, spec.Workspace) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	assertRestoreContent(t, filepath.Join(root.Name(), "src", "witness"), "target")
	assertRestoreContent(t, filepath.Join(stage, "src", "witness"), "original")
	if actual, err := os.Stat(spec.Workspace); err != nil || !os.SameFile(rootBefore, actual) || projectOf(spec.Workspace) != alternateID {
		t.Fatalf("project switch replaced the live root inode or missed the alternate project: %v", err)
	}
	for _, step := range []func() error{
		func() error { return moveDirectoryEntries(spec.Workspace, alternate) },
		func() error { return inheritRestoreProject(stage, spec.Workspace) },
		func() error { return moveDirectoryEntries(stage, spec.Workspace) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	assertRestoreContent(t, filepath.Join(oldSource, "witness"), "original")
	if actual, err := os.Stat(oldSource); err != nil || !os.SameFile(src, actual) || projectOf(spec.Workspace) != currentID {
		t.Fatalf("rollback replaced the original src inode or missed the original project: %v", err)
	}
	t.Log("XFS exchanged independently capped workspace trees and kept both the mounted root inode and the original src inode")
}

func writeQuotaBlocks(t *testing.T, directory, version string) {
	t.Helper()
	file, err := os.Create(filepath.Join(directory, "payload"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	chunk := make([]byte, 1<<20)
	copy(chunk, version)
	for range 10 {
		if _, err := file.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
}

func writeQuotaInodes(t *testing.T, directory, version string) {
	t.Helper()
	for _, name := range []string{"payload-1", "payload-2", "payload-3", "payload-4", "payload-5", "payload-6", "payload-7", "payload-8", "payload-9", "payload-10"} {
		writeFixture(t, filepath.Join(directory, name), version)
	}
}
