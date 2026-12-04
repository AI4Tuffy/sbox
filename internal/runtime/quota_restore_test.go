//go:build sbox_hardware

package runtime

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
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
				if err := m.PrepareWorkspace(t.Context(), spec.TaskID, spec.Workspace); err != nil {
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
		t.Run("ForeignProject", testPhysicalForeignQuota)
		t.Run("AlternateRoot", testPhysicalAlternateRestoreProject)
		t.Run("DurableFallback", testPhysicalAlternateQuotaFallback)
		t.Run("LegacySymlink", testPhysicalRestoreLegacySymlink)
	})
}

func testPhysicalRestoreLegacySymlink(t *testing.T) {
	m, scene := requirePhysical(t)
	spec := physicalSpec(t, scene, "L1", "legacy-symlink")
	if err := m.PrepareWorkspace(t.Context(), spec.TaskID, spec.Workspace); err != nil {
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
	// Model a symlink that existed before recursive XFS project assignment.
	// Older xfs_quota releases skip symlink inodes while tagging a tree.
	if err := setRestoreAttributes(root, attrs.Project, false); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(spec.Workspace, "absolute")
	if err := os.Symlink("/fixture-target", symlink); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(symlink)
	if err != nil {
		t.Fatal(err)
	}
	if err := setRestoreProject(root, attrs.Project); err != nil {
		t.Fatal(err)
	}
	journal, err := beginRuntimeRestore(spec.Workspace, "")
	if err != nil {
		t.Fatal(err)
	}
	source := makeFixtureDir(t, filepath.Join(scene, "target"))
	writeFixture(t, filepath.Join(source, "witness"), "restored")
	if err := m.prepareRestoreTree(t.Context(), spec.TaskID, source, journal); err != nil {
		t.Fatal(err)
	}
	if err := journal.place(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRestoreContent(t, filepath.Join(spec.Workspace, "witness"), "restored")
	assertRestoreAbsent(t, symlink)
	if err := journal.rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := journal.cleanup(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(symlink)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("legacy symlink inode changed: %v", err)
	}
	if link, err := os.Readlink(symlink); err != nil || link != "/fixture-target" {
		t.Fatalf("legacy symlink changed: %s %v", link, err)
	}
	result, err := xfsAttrs(root)
	if err != nil || result.Project != attrs.Project || result.Flags&projectInherit == 0 {
		t.Fatalf("workspace project inheritance was not restored: %+v %v", result, err)
	}
	t.Log("legacy symlink moved through neutral XFS staging and rolled back with inode preserved and project inheritance restored")
}

func testPhysicalAlternateQuotaFallback(t *testing.T) {
	m, scene := requirePhysical(t)
	spec := physicalSpec(t, scene, "L1", "fallback")
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	require(m.PrepareWorkspace(t.Context(), spec.TaskID, spec.Workspace))
	writeAgentMountFixture(t, spec.Workspace)
	anchors := agentMountAnchors(spec.Workspace)
	require(os.Remove(filepath.Join(spec.Workspace, agentMetadataDir, agentSessionsDir, "anchor")))
	mountInodes := make([]os.FileInfo, len(anchors))
	for i, path := range anchors {
		info, err := os.Lstat(path)
		require(err)
		mountInodes[i] = info
	}
	// Exercise recovery of the shared-project layout used by older releases.
	sessions := filepath.Join(filepath.Dir(spec.Workspace), "agent-sessions")
	require(os.MkdirAll(sessions, 0700))
	root, err := openDirectory(spec.Workspace)
	require(err)
	defer root.Close()
	before, err := root.Stat()
	require(err)
	attrs, err := xfsAttrs(root)
	require(err)
	legacyDir, err := openDirectory(sessions)
	require(err)
	require(setRestoreProject(legacyDir, attrs.Project))
	require(legacyDir.Close())
	quota := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: attrs.Project, BlockHard: (16 << 20) / 512, InodeHard: 23}
	require(quotaCall(root, quotaSet, uintptr(attrs.Project), unsafe.Pointer(&quota)))
	session := filepath.Join(sessions, "seed.jsonl")
	writeFixture(t, session, "existing Pi session")
	writeFixture(t, filepath.Join(sessions, "other.jsonl"), "another Pi session")
	old := filepath.Join(spec.Workspace, "original")
	writeQuotaBlocks(t, makeFixtureDir(t, old), "original")
	oldInfo, err := os.Stat(filepath.Join(old, "payload"))
	require(err)
	source := makeFixtureDir(t, filepath.Join(scene, "source"))
	writeAgentMountFixture(t, source)
	writeQuotaBlocks(t, source, "candidate")
	writeFixture(t, filepath.Join(source, "which"), "target")
	begin := func() *restoreJournal {
		j, err := beginRuntimeRestore(spec.Workspace, interruptedRestoreID)
		require(err)
		require(m.prepareRestoreTree(t.Context(), spec.TaskID, source, j))
		if j.OriginalProject != attrs.Project || j.TargetProject == 0 || j.TargetProject == attrs.Project {
			t.Fatalf("near-cap restore did not choose an independent alternate project: %+v", j.restoreRecord)
		}
		return j
	}
	first := begin()
	alternate := first.TargetProject
	t.Cleanup(func() {
		dir, err := openDirectory(scene)
		if err != nil {
			t.Error(err)
			return
		}
		defer dir.Close()
		for _, id := range []uint32{attrs.Project, alternate} {
			clear := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: id}
			if err := quotaCall(dir, quotaSet, uintptr(id), unsafe.Pointer(&clear)); err != nil {
				t.Error(err)
			}
		}
	})
	require(first.place(t.Context()))
	assertRestoreContent(t, filepath.Join(spec.Workspace, "which"), "target")
	if info, err := os.Stat(spec.Workspace); err != nil || !os.SameFile(before, info) {
		t.Fatalf("workspace root inode changed: %v", err)
	}
	assertProject := func(path string, want uint32) {
		t.Helper()
		file, err := os.Open(path)
		require(err)
		defer file.Close()
		info, err := xfsAttrs(file)
		if err != nil || info.Project != want {
			t.Fatalf("wrong project for %s: %+v %v, want %d", path, info, err, want)
		}
		var effective diskQuota
		require(quotaCall(file, quotaGet, uintptr(want), unsafe.Pointer(&effective)))
		if effective.BlockHard != quota.BlockHard || effective.InodeHard != quota.InodeHard {
			t.Fatalf("hard quota changed for %s: %+v", path, effective)
		}
	}
	assertProject(spec.Workspace, alternate)
	assertProject(session, alternate)
	assertMounts := func(project uint32) {
		t.Helper()
		for i, path := range anchors {
			info, err := os.Lstat(path)
			if err != nil || !os.SameFile(mountInodes[i], info) {
				t.Fatalf("Agent mount anchor moved: %s: %v", path, err)
			}
			assertProject(path, project)
		}
	}
	assertMounts(alternate)
	assertProject(filepath.Join(first.files.old, "original", "payload"), attrs.Project)
	require(first.rollback(t.Context()))
	require(first.cleanup())
	require(FinalizeManagedRestore(spec.Workspace, first.ID, false))
	assertProject(spec.Workspace, attrs.Project)
	assertProject(session, attrs.Project)
	assertMounts(attrs.Project)
	second := begin()
	if second.TargetProject != alternate {
		t.Fatal("restore did not reuse its separately capped project")
	}
	makeFixtureDir(t, second.files.old)
	require(second.prepareAgentMountStaging())
	require(second.advance(restoreMovingOld))
	require(second.moveWorkspaceEntries(spec.Workspace, second.files.old, moveDirectoryEntries))
	require(second.syncWorkspaceEntries(spec.Workspace, second.files.old))
	require(second.advance(restoreProjects))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRestoreProjectCrashProcess$")
	child.Env = append(os.Environ(), "SBOX_RESTORE_XFS_CRASH_SESSION="+session, "SBOX_RESTORE_XFS_CRASH_PROJECT="+strconv.FormatUint(uint64(alternate), 10))
	out, err := child.StdoutPipe()
	require(err)
	child.Stderr = os.Stderr
	require(child.Start())
	defer func() {
		if child.ProcessState == nil {
			child.Process.Kill()
			child.Wait()
		}
	}()
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "project reassignment interrupted\n" {
		t.Fatalf("XFS process did not reach the partial reassignment: %q %v", line, err)
	}
	require(child.Process.Kill())
	if err := child.Wait(); err == nil {
		t.Fatal("quota switch process survived SIGKILL")
	}
	assertProject(session, alternate)
	assertProject(filepath.Join(sessions, "other.jsonl"), attrs.Project)
	resumed, err := loadRestoreJournal(spec.Workspace)
	require(err)
	require(resumed.recover(t.Context(), spec.TaskID, func(string, string) (bool, error) { return false, nil }))
	assertProject(spec.Workspace, attrs.Project)
	assertProject(session, attrs.Project)
	assertMounts(attrs.Project)
	assertRestoreContent(t, session, "existing Pi session")
	assertRestoreAbsent(t, journalPath(spec.Workspace))
	if info, err := os.Stat(filepath.Join(old, "payload")); err != nil || !os.SameFile(oldInfo, info) {
		t.Fatalf("rollback lost the original file inode: %v", err)
	}
	_, err = m.sessionDir(t.Context(), spec.TaskID, spec.Workspace)
	require(err)
	private, err := openDirectory(sessions)
	require(err)
	defer private.Close()
	separate, err := xfsAttrs(private)
	require(err)
	if separate.Project == attrs.Project || separate.Project == alternate || separate.Project == 0 {
		t.Fatal("Pi session project was not migrated")
	}
	assertRestoreContent(t, session, "existing Pi session")
	t.Log("production quota fallback kept the same hard limits and root/source/Agent mount inodes; SIGKILL during Pi project reassignment replayed safely")
}

func TestRestoreProjectCrashProcess(t *testing.T) {
	name := os.Getenv("SBOX_RESTORE_XFS_CRASH_SESSION")
	if name == "" {
		return
	}
	project, err := strconv.ParseUint(os.Getenv("SBOX_RESTORE_XFS_CRASH_PROJECT"), 10, 32)
	if err != nil || project == 0 || !strings.Contains(name, "/.sbox-physical-") || filepath.Base(name) != "seed.jsonl" {
		t.Fatalf("invalid disposable XFS fixture: %v", err)
	}
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := setRestoreProject(file, uint32(project)); err != nil {
		t.Fatal(err)
	}
	fmt.Println("project reassignment interrupted")
	time.Sleep(time.Minute)
	t.Fatal("expected SIGKILL in the interrupted quota-switch fixture")
}

func testPhysicalAlternateRestoreProject(t *testing.T) {
	m, scene := requirePhysical(t)
	spec := physicalSpec(t, scene, "L1", "alternate")
	if err := m.PrepareWorkspace(t.Context(), spec.TaskID, spec.Workspace); err != nil {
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
