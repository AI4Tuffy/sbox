package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func (m *Manager) prepareRestoreTree(ctx context.Context, task, source string, j *restoreJournal) error {
	root, err := openDirectory(j.files.workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	attrs, err := xfsAttrs(root)
	if err != nil {
		return err
	}
	var limit diskQuota
	if err = quotaCall(root, quotaGet, uintptr(attrs.Project), unsafe.Pointer(&limit)); err != nil {
		return err
	}
	if attrs.Project == 0 || attrs.Flags&projectInherit == 0 || limit.BlockHard == 0 || limit.InodeHard == 0 || limit.BlockHard > uint64(quotaHardBytes/512) || limit.InodeHard > quotaHardInodes {
		return errors.New("existing workspace project limits are invalid")
	}
	firstErr := errors.New("workspace project has exhausted its existing quota")
	if limit.Inodes < limit.InodeHard && limit.Blocks < limit.BlockHard {
		firstErr = cloneWorkspaceInProject(ctx, source, j.files.next, attrs.Project)
		if firstErr == nil || !quotaSpaceError(firstErr) {
			return firstErr
		}
		if err = os.RemoveAll(j.files.next); err != nil {
			return errors.Join(firstErr, err)
		}
	}
	// Check the private Pi store before moving any live workspace entry. The
	// agent is frozen, so no regular session inode can acquire another alias.
	protected, err := j.sharedSessions(attrs.Project, 0)
	if err != nil {
		return errors.Join(firstErr, err)
	}
	if err := j.inspectAgentMountAnchors(&protected); err != nil {
		return errors.Join(firstErr, err)
	}
	if err := verifyRestoreProject(ctx, protected.paths, attrs.Project); err != nil {
		return errors.Join(firstErr, err)
	}
	if err = os.Mkdir(j.files.next, 0700); err != nil {
		return errors.Join(firstErr, err)
	}
	candidate, err := openDirectory(j.files.next)
	if err != nil {
		return errors.Join(firstErr, err)
	}
	defer candidate.Close()
	project, err := m.configureAlternateProject(ctx, task, j.files.workspace, candidate, attrs.Project, limit)
	if err != nil {
		return errors.Join(firstErr, err)
	}
	j.OriginalProject, j.TargetProject = attrs.Project, project
	if err = j.advance(restorePreparing); err != nil {
		return errors.Join(firstErr, err)
	}
	if err = cloneWorkspace(ctx, source, j.files.next); err != nil {
		return errors.Join(firstErr, err)
	}
	// The flat staging directory has no project inheritance. Incoming files
	// retain the candidate project, and the temporary root can be uncharged
	// before the live root is assigned that project.
	promoted := filepath.Join(j.files.stage, "candidate")
	if err := os.Mkdir(promoted, 0700); err != nil {
		return err
	}
	if err := moveDirectoryEntries(j.files.next, promoted); err != nil {
		return err
	}
	if err := syncDirectories(j.files.next, promoted); err != nil {
		return err
	}
	if err := os.Remove(j.files.next); err != nil {
		return err
	}
	j.files.next = promoted
	return nil
}

func verifyRestoreProject(ctx context.Context, paths []string, project uint32) error {
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		attrs, err := xfsAttrs(file)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		if attrs.Project != project {
			return errors.New("retained inode is outside the live workspace project")
		}
	}
	return nil
}

func quotaSpaceError(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) || strings.Contains(err.Error(), "No space left on device") || strings.Contains(err.Error(), "Disk quota exceeded")
}

func cloneWorkspaceInProject(ctx context.Context, source, destination string, project uint32) error {
	if err := os.Mkdir(destination, 0700); err != nil {
		return err
	}
	dir, err := openDirectory(destination)
	if err != nil {
		return err
	}
	if err = errors.Join(setRestoreProject(dir, project), dir.Close()); err != nil {
		return err
	}
	return cloneWorkspace(ctx, source, destination)
}

// A task may have one live and one alternate project. Both registry entries
// keep the same ownership identity and live path, so either slot can be read
// by normal startup and by older code when no restore is pending.
func (m *Manager) configureAlternateProject(ctx context.Context, task, workspace string, candidate *os.File, active uint32, limit diskQuota) (uint32, error) {
	registry := m.cfg.QuotaRegistry
	if !filepath.IsAbs(registry) {
		return 0, errors.New("quota registry requires an absolute path")
	}
	lock, err := os.OpenFile(filepath.Join(registry, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(registry)
	if err != nil {
		return 0, err
	}
	record, err := json.Marshal(struct{ TaskID, Path string }{task, workspace})
	if err != nil {
		return 0, err
	}
	var selected uint32
	maxID := uint32(100000)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		value, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil {
			continue
		}
		id := uint32(value)
		maxID = max(maxID, id)
		if id == active {
			continue
		}
		body, err := os.ReadFile(filepath.Join(registry, entry.Name()))
		if err != nil {
			return 0, err
		}
		if string(body) == string(record) {
			if selected != 0 {
				return 0, errors.New("task has multiple alternate workspace projects")
			}
			selected = id
		}
	}
	if selected == 0 {
		for selected = maxID + 1; selected != 0; selected++ {
			available, err := unusedXFSProject(candidate, selected)
			if err != nil {
				return 0, err
			}
			if available {
				break
			}
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		if selected == 0 {
			return 0, errors.New("XFS project identifiers exhausted")
		}
		path := filepath.Join(registry, strconv.FormatUint(uint64(selected), 10))
		if err := registerXFSProject(registry, path, record); err != nil {
			return 0, err
		}
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		return 0, err
	}
	quota := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: selected, BlockHard: limit.BlockHard, InodeHard: limit.InodeHard}
	if err = quotaCall(candidate, quotaSet, uintptr(selected), unsafe.Pointer(&quota)); err != nil {
		return 0, err
	}
	if err = waitForProject(ctx, candidate, selected, func(q diskQuota) bool { return q.Blocks == 0 && q.Inodes == 0 }); err != nil {
		return 0, fmt.Errorf("alternate workspace project is still charged for previous inputs: %w", err)
	}
	if err = setRestoreProject(candidate, selected); err != nil {
		return 0, err
	}
	return selected, nil
}

// XFS can update its dquot asynchronously when an unlinked inode becomes
// inactive. Reuse a slot only after its kernel counters say it is available.
func waitForProject(ctx context.Context, file *os.File, project uint32, ready func(diskQuota) bool) error {
	ctx, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var quota diskQuota
		if err := quotaCall(file, quotaGet, uintptr(project), unsafe.Pointer(&quota)); err != nil {
			return err
		}
		if ready(quota) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

type sessionInode struct {
	device uint64
	inode  uint64
}

type sessionLinkCount struct {
	seen, links uint64
}

type restoreSessionTree struct {
	paths          []string
	blocks, inodes uint64
}

// Only the known Pi store is retagged. All workspace objects, including
// symlinks and pinned read-only mounts, retain their original inodes/project.
// Reject extra aliases before changing any file's project accounting.
func inspectRestoreSessions(path string) (restoreSessionTree, error) {
	var tree restoreSessionTree
	var device uint64
	links := make(map[sessionInode]sessionLinkCount)
	err := filepath.WalkDir(path, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular entry in Pi quota tree: %s", name)
		}
		inode := info.Sys().(*syscall.Stat_t)
		if name == path {
			device = uint64(inode.Dev)
		} else if uint64(inode.Dev) != device {
			return errors.New("Pi session quota tree crosses a filesystem boundary")
		}
		tree.paths = append(tree.paths, name)
		if info.Mode().IsRegular() && inode.Nlink > 1 {
			key := sessionInode{uint64(inode.Dev), inode.Ino}
			count := links[key]
			count.seen++
			count.links = uint64(inode.Nlink)
			links[key] = count
			if count.seen != 1 {
				return nil
			}
		}
		tree.blocks += uint64(inode.Blocks)
		tree.inodes++
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		if _, rootErr := os.Lstat(path); errors.Is(rootErr, os.ErrNotExist) {
			return tree, nil
		}
	}
	if err != nil {
		return tree, err
	}
	for _, observed := range links {
		if observed.seen != observed.links {
			return tree, errors.New("Pi session inode is linked outside its quota tree")
		}
	}
	return tree, nil
}

func (j *restoreJournal) sharedSessions(original, alternate uint32) (restoreSessionTree, error) {
	path := j.sessionDirectory()
	dir, err := openDirectory(path)
	if errors.Is(err, os.ErrNotExist) {
		return restoreSessionTree{}, nil
	}
	if err != nil {
		return restoreSessionTree{}, err
	}
	defer dir.Close()
	attrs, err := xfsAttrs(dir)
	if err != nil {
		return restoreSessionTree{}, err
	}
	if attrs.Project != original && attrs.Project != alternate {
		return restoreSessionTree{}, nil
	}
	return inspectRestoreSessions(path)
}

func (j *restoreJournal) applyWorkspaceProject(ctx context.Context, project uint32) error {
	if project != j.OriginalProject && project != j.TargetProject {
		return errors.New("restore project does not match its durable journal")
	}
	workspace, err := openDirectory(j.files.workspace)
	if err != nil {
		return err
	}
	defer workspace.Close()
	sessions, err := j.sharedSessions(j.OriginalProject, j.TargetProject)
	if err != nil {
		return err
	}
	if err := j.inspectWorkspaceMounts(&sessions); err != nil {
		return err
	}
	// This is the forward switch only. A replayed rollback may find some
	// inodes already charged to the old project, and must not count them twice.
	if project == j.TargetProject {
		if err := waitForProject(ctx, workspace, project, func(q diskQuota) bool {
			return q.BlockHard > 0 && q.InodeHard > 0 && q.Blocks+sessions.blocks <= q.BlockHard && q.Inodes+sessions.inodes+1 <= q.InodeHard
		}); err != nil {
			return fmt.Errorf("selected workspace, agent mounts and current Pi history do not fit the existing project quota: %w", err)
		}
	}
	for _, path := range sessions.paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		attrs, err := xfsAttrs(f)
		if err == nil && attrs.Project != j.OriginalProject && attrs.Project != j.TargetProject {
			err = errors.New("preserved inode has an unrelated project ID")
		}
		if err == nil {
			err = setRestoreProject(f, project)
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if err := setRestoreProject(workspace, project); err != nil {
		return err
	}
	var quota diskQuota
	if err := quotaCall(workspace, quotaGet, uintptr(project), unsafe.Pointer(&quota)); err != nil {
		return err
	}
	if quota.BlockHard == 0 || quota.InodeHard == 0 || quota.Blocks > quota.BlockHard || quota.Inodes > quota.InodeHard {
		return errors.New("restored workspace project exceeds its enforced limits")
	}
	return nil
}

func (j *restoreJournal) sessionDirectory() string {
	return filepath.Join(filepath.Dir(j.files.workspace), "agent-sessions")
}
