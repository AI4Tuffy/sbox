package runtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	restorePreparing  = "preparing"
	restoreMovingOld  = "moving_original"
	restoreProjects   = "switching_projects"
	restoreInstalling = "installing"
	restoreAccepted   = "committed"
)

type restoreRecord struct {
	ID              string `json:"id"`
	Phase           string `json:"phase"`
	Managed         bool   `json:"managed,omitempty"`
	AgentMounts     bool   `json:"agent_mounts,omitempty"`
	OriginalProject uint32 `json:"original_project,omitempty"`
	TargetProject   uint32 `json:"target_project,omitempty"`
}

type restoreJournal struct {
	path  string
	files restoreWorkspace
	restoreRecord
}

var ErrRestoreCommitUnknown = errors.New("restore commit outcome could not be read")

// RestoredSessionPaths names the private native fork directory and its final
// top-level Pi session. Names are deterministic so dead-daemon recovery can
// remove a whole fork, even if Pi never acknowledged the native clone.
func RestoredSessionPaths(id string) (stage, file string) {
	if !validRestoreID(id) {
		panic("invalid restore operation identifier")
	}
	return ".restore-" + id, "restored-" + id + ".jsonl"
}

func validRestoreID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 24 && strings.ToLower(id) == id && err == nil
}

func journalPath(workspace string) string {
	return filepath.Join(filepath.Dir(workspace), ".sbox-restore-"+filepath.Base(workspace)+".json")
}

// CheckRestoreResolved prevents reopening a workspace retained after an
// unsuccessful live rollback. Startup replay runs before admitting new work.
func CheckRestoreResolved(workspace string) error {
	if _, err := os.Lstat(journalPath(workspace)); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return errors.New("previous workspace restore must finish recovery first")
	}
	return nil
}

func restoreFilePaths(workspace, id string) restoreWorkspace {
	stage := filepath.Join(filepath.Dir(workspace), ".restore-"+id)
	return restoreWorkspace{workspace: workspace, stage: stage, old: filepath.Join(stage, "old"), next: filepath.Join(stage, "next")}
}

func beginRestore(workspace, id string, agentMounts bool) (*restoreJournal, error) {
	managed := id != ""
	if !managed {
		var random [12]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, err
		}
		id = hex.EncodeToString(random[:])
	}
	if !validRestoreID(id) {
		return nil, errors.New("invalid restore operation identifier")
	}
	if err := CheckRestoreResolved(workspace); err != nil {
		return nil, err
	}
	j := &restoreJournal{path: journalPath(workspace), files: restoreFilePaths(workspace, id), restoreRecord: restoreRecord{ID: id, Managed: managed, AgentMounts: agentMounts}}
	if err := j.advance(restorePreparing); err != nil {
		return nil, err
	}
	if err := os.Mkdir(j.files.stage, 0700); err != nil {
		return nil, errors.Join(err, j.remove())
	}
	return j, nil
}

func beginRuntimeRestore(workspace, id string) (*restoreJournal, error) {
	if id != "" {
		if err := validateAgentMounts(workspace); err != nil {
			return nil, err
		}
	}
	j, err := beginRestore(workspace, id, id != "")
	if err != nil {
		return nil, err
	}
	stage, err := openDirectory(j.files.stage)
	if err != nil {
		return nil, errors.Join(err, j.cleanup())
	}
	attrs, err := xfsAttrs(stage)
	if err = errors.Join(err, stage.Close()); err != nil {
		return nil, errors.Join(err, j.cleanup())
	}
	if attrs.Project != 0 || attrs.Flags&projectInherit != 0 {
		return nil, errors.Join(errors.New("restore staging requires a neutral XFS project outside the workspace"), j.cleanup())
	}
	return j, nil
}

// The staging root lives outside the guest export but shares its existing XFS
// limits. Set inheritance before creating any of its workspace entries.
func inheritRestoreProject(workspace, stage string) error {
	root, err := openDirectory(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	attrs, err := xfsAttrs(root)
	if err != nil || attrs.Project == 0 || attrs.Flags&projectInherit == 0 {
		return errors.Join(err, errors.New("workspace restore requires its existing enforced project quota"))
	}
	dir, err := openDirectory(stage)
	if err != nil {
		return err
	}
	defer dir.Close()
	return setRestoreProject(dir, attrs.Project)
}

func setRestoreProject(file *os.File, project uint32) error {
	return setRestoreAttributes(file, project, true)
}

func setRestoreAttributes(file *os.File, project uint32, inherit bool) error {
	staging, err := xfsAttrs(file)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	flags := staging.Flags
	if info.IsDir() {
		if inherit {
			flags |= projectInherit
		} else {
			flags &^= projectInherit
		}
	}
	if staging.Project == project && staging.Flags == flags {
		return nil
	}
	staging.Project, staging.Flags = project, flags
	const xfsSetXAttr = 0x401c5820
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), xfsSetXAttr, uintptr(unsafe.Pointer(&staging))); errno != 0 {
		return errno
	}
	current, err := xfsAttrs(file)
	if err != nil || current.Project != project || (info.IsDir() && (current.Flags&projectInherit != 0) != inherit) {
		return errors.Join(err, errors.New("restore inode did not acquire the selected project"))
	}
	return file.Sync()
}

func (j *restoreJournal) advance(phase string) error {
	next := j.restoreRecord
	next.Phase = phase
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	temporary := j.path + ".new"
	if err = os.Remove(temporary); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(temporary, j.path); err != nil {
		return err
	}
	j.restoreRecord = next
	return syncDirectories(filepath.Dir(j.path))
}

func syncDirectories(paths ...string) error {
	// Each set is a single durability barrier. No rename or journal phase
	// change occurs until every directory has reached stable storage.
	return runParallel(len(paths), func(i int) error {
		f, err := openDirectory(paths[i])
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	})
}

func (j *restoreJournal) place(ctx context.Context) error {
	w := &j.files
	if err := os.Mkdir(w.old, 0700); err != nil {
		return err
	}
	if err := j.prepareAgentMountStaging(); err != nil {
		return err
	}
	if err := syncDirectories(w.stage); err != nil {
		return err
	}
	if err := j.syncWorkspaceEntries(w.workspace, w.old, w.next); err != nil {
		return err
	}
	if err := j.advance(restoreMovingOld); err != nil {
		return err
	}
	if err := j.moveWorkspaceEntries(w.workspace, w.old, moveDirectoryEntries); err != nil {
		return err
	}
	if err := j.syncWorkspaceEntries(w.workspace, w.old); err != nil {
		return err
	}
	if j.TargetProject != 0 {
		if err := j.advance(restoreProjects); err != nil {
			return err
		}
		if err := j.applyWorkspaceProject(ctx, j.TargetProject); err != nil {
			return err
		}
	}
	if err := j.advance(restoreInstalling); err != nil {
		return err
	}
	if err := j.moveWorkspaceEntries(w.next, w.workspace, moveDirectoryEntries); err != nil {
		return err
	}
	if j.AgentMounts {
		logs, err := openDirectory(filepath.Join(w.workspace, agentMetadataDir, "logs"))
		if err == nil {
			if err = errors.Join(protectCommandLogs(logs), logs.Close()); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return j.syncWorkspaceEntries(w.workspace, w.next)
}

func (j *restoreJournal) rollback(ctx context.Context) error {
	w := &j.files
	if j.Phase == restoreInstalling {
		// Once installation began, every live entry is from the candidate.
		// After clearing it, durably mark the reverse-move phase before
		// moving the first original back. A second crash can repeat either phase.
		if err := j.moveWorkspaceEntries(w.workspace, w.next, moveDirectoryEntries); err != nil {
			return err
		}
		if err := j.syncWorkspaceEntries(w.workspace, w.next); err != nil {
			return err
		}
		phase := restoreMovingOld
		if j.TargetProject != 0 {
			phase = restoreProjects
		}
		if err := j.advance(phase); err != nil {
			return err
		}
	}
	if j.Phase == restoreProjects {
		if j.Managed {
			if err := j.finishPi(false); err != nil {
				return err
			}
		}
		if err := j.applyWorkspaceProject(ctx, j.OriginalProject); err != nil {
			return err
		}
		if err := j.advance(restoreMovingOld); err != nil {
			return err
		}
	}
	if j.Phase == restoreMovingOld {
		if err := j.moveWorkspaceEntries(w.old, w.workspace, restoreOriginalEntries); err != nil {
			return err
		}
		if err := j.syncWorkspaceEntries(w.workspace, w.old); err != nil {
			return err
		}
		return j.advance(restorePreparing)
	}
	return nil
}

// Earlier xfs_quota versions skipped existing symlinks when assigning a
// project. A legacy inode can be moved out into neutral staging, but XFS will
// reject moving it back into an inheriting root. Restore its original inode
// while all writers are stopped, then re-enable inheritance before admitting
// new work. Replaying this phase also re-enables it after an interrupted retry.
func restoreOriginalEntries(old, workspace string, keep ...string) (err error) {
	root, err := openDirectory(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(root.Fd()), &fs); err != nil {
		return err
	}
	if fs.Type != xfsMagic {
		return moveDirectoryEntries(old, workspace, keep...)
	}
	attrs, err := xfsAttrs(root)
	if err != nil {
		return err
	}
	if attrs.Project == 0 {
		return errors.New("cannot restore an XFS workspace without its project ID")
	}
	defer func() { err = errors.Join(err, setRestoreProject(root, attrs.Project)) }()
	if err := moveDirectoryEntries(old, workspace, keep...); !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := setRestoreAttributes(root, attrs.Project, false); err != nil {
		return err
	}
	return moveDirectoryEntries(old, workspace, keep...)
}

func (j *restoreJournal) accept() error {
	if j.Managed {
		return nil // SQLite has already committed the uniquely identified restore.
	}
	return j.advance(restoreAccepted)
}

func (j *restoreJournal) cleanup() error {
	if err := os.RemoveAll(j.files.stage); err != nil {
		return err
	}
	if err := syncDirectories(filepath.Dir(j.files.stage)); err != nil {
		return err
	}
	if j.Managed {
		return nil // The controller must finish the Pi switch before removing the journal.
	}
	return j.remove()
}

func (j *restoreJournal) removeManagedVMMStages() error {
	task := filepath.Dir(j.files.workspace)
	archives := filepath.Join(filepath.Dir(filepath.Dir(task)), "snapshots")
	root := filepath.Join(archives, filepath.Base(task))
	for _, path := range []string{archives, root} {
		if err := requireSnapshotEntry(path, os.ModeDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
	}
	for _, prefix := range []string{".restore-vmm-", ".rollback-"} {
		if err := os.RemoveAll(filepath.Join(root, prefix+j.ID)); err != nil {
			return err
		}
	}
	return syncDirectories(root)
}

func (j *restoreJournal) remove() error {
	if err := os.Remove(j.path + ".new"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(j.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDirectories(filepath.Dir(j.path))
}

func loadRestoreJournal(workspace string) (*restoreJournal, error) {
	path := journalPath(workspace)
	if err := requireSnapshotEntry(path, 0); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var record restoreRecord
	if err = json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	if !validRestoreID(record.ID) {
		return nil, errors.New("invalid persisted restore operation identifier")
	}
	if record.AgentMounts && !record.Managed {
		return nil, errors.New("unexpected agent mount anchors in an unmanaged restore journal")
	}
	switch record.Phase {
	case restorePreparing, restoreMovingOld, restoreProjects, restoreInstalling, restoreAccepted:
	default:
		return nil, fmt.Errorf("invalid persisted restore phase %q", record.Phase)
	}
	if (record.OriginalProject == 0) != (record.TargetProject == 0) ||
		(record.OriginalProject != 0 && record.OriginalProject == record.TargetProject) ||
		(record.Phase == restoreProjects && record.TargetProject == 0) {
		return nil, errors.New("invalid persisted restore project pair")
	}
	files := restoreFilePaths(workspace, record.ID)
	if record.TargetProject != 0 {
		files.next = filepath.Join(files.stage, "candidate")
	}
	return &restoreJournal{path: path, files: files, restoreRecord: record}, nil
}

func (j *restoreJournal) finishPi(committed bool) error {
	return j.finishPreparedPi(committed, false)
}

func (j *restoreJournal) finishPreparedPi(committed, syncedDirect bool) error {
	sessions := filepath.Join(filepath.Dir(j.files.workspace), "agent-sessions")
	if err := requireSnapshotEntry(sessions, os.ModeDir); err != nil {
		if errors.Is(err, os.ErrNotExist) && !committed {
			return nil
		}
		return err
	}
	root, err := os.OpenRoot(sessions)
	if err != nil {
		return err
	}
	defer root.Close()
	staging, final := RestoredSessionPaths(j.ID)
	if committed {
		entry, err := root.Lstat(final)
		if err != nil {
			return err
		}
		if !entry.Mode().IsRegular() {
			return errors.New("committed Pi session is not a regular file")
		}
		if syncedDirect {
			if _, err := root.Lstat(staging); errors.Is(err, os.ErrNotExist) {
				// Direct publication already synced the file and its directory.
				// No legacy staging entry changed since that durable publication.
				return nil
			} else if err != nil {
				return err
			}
		}
	} else if err := root.Remove(final); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Pi's native fork has its own complete transcript. The immutable
	// snapshot already holds the original, so release the temporary copy
	// from the live workspace project's quota after either outcome.
	if err := root.RemoveAll(staging); err != nil {
		return err
	}
	return syncDirectories(root.Name())
}

// FinalizeManagedRestore retires metadata only after the runtime restored a
// consistent workspace and the controller finished the Pi switch. On error the
// startup replay can still determine the selected side from SQLite.
func FinalizeManagedRestore(workspace, id string, committed bool) error {
	return FinalizePreparedRestore(context.Background(), workspace, id, committed, false)
}

func FinalizePreparedRestore(ctx context.Context, workspace, id string, committed, directPiFork bool) (err error) {
	defer func() {
		if committed && err != nil {
			err = &committedRestoreError{err}
		}
	}()
	j, err := loadRestoreJournal(workspace)
	if errors.Is(err, os.ErrNotExist) && !committed {
		return nil
	}
	if err != nil {
		return err
	}
	if j.ID != id || !j.Managed {
		return errors.New("restore journal does not belong to this operation")
	}
	if err := requireSnapshotEntry(j.files.stage, os.ModeDir); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(errors.New("incomplete workspace restore retained for startup recovery"), err)
	}
	if err := j.finishPreparedPi(committed, directPiFork); err != nil {
		return err
	}
	restorePhase(ctx, "Pi final file and staging verified")
	if err := j.removeManagedVMMStages(); err != nil {
		return err
	}
	restorePhase(ctx, "VM archive staging finalized")
	err = j.remove()
	if err == nil {
		restorePhase(ctx, "restore journal unlinked and synced")
	}
	return err
}

func recoverWorkspaceRestores(ctx context.Context, data string, committed func(task, operation string) (bool, error)) error {
	tasks := filepath.Join(data, "tasks")
	if err := requireSnapshotEntry(tasks, os.ModeDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := os.ReadDir(tasks)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() || !validID(entry.Name()) {
			continue
		}
		// Every stale VMM has been reaped before opening task storage.
		if os.Geteuid() == 0 {
			if err := os.RemoveAll(filepath.Join(tasks, entry.Name(), ".sbox-live-ram")); err != nil {
				return err
			}
		}
		workspace := filepath.Join(tasks, entry.Name(), "workspace")
		j, err := loadRestoreJournal(workspace)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Remove(journalPath(workspace) + ".new"); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("read restore journal for %s: %w", entry.Name(), err)
		}
		if err := j.recover(ctx, entry.Name(), committed); err != nil {
			return fmt.Errorf("recover workspace restore for %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func (j *restoreJournal) recover(ctx context.Context, task string, committed func(task, operation string) (bool, error)) error {
	if err := requireSnapshotEntry(j.files.workspace, os.ModeDir); err != nil {
		return err
	}
	if err := requireSnapshotEntry(j.files.stage, os.ModeDir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	keep := j.Phase == restoreAccepted
	if j.Managed {
		var err error
		keep, err = committed(task, j.ID)
		if err != nil {
			return err
		}
		if err := j.finishPi(keep); err != nil {
			return err
		}
		if err := j.removeManagedVMMStages(); err != nil {
			return err
		}
	}
	if !keep {
		if err := j.rollback(ctx); err != nil {
			return err
		}
	}
	if err := j.cleanup(); err != nil {
		return err
	}
	return j.remove()
}
