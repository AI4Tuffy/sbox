package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	xfsMagic             = 0x58465342
	xfsGetXAttr          = 0x801c581f
	projectInherit       = 0x00000200
	quotaProject         = 2
	quotaStatus          = ('X' << 8) + 8
	quotaGet             = ('X' << 8) + 3
	quotaSet             = ('X' << 8) + 4
	quotaProjectEnforced = 0x0030
	quotaBlockHard       = 1 << 3
	quotaInodeHard       = 1 << 1
	quotaHardBytes       = int64(4 << 30)
	quotaHardInodes      = uint64(250000)
	snapshotHardBytes    = int64(8 << 30)
	snapshotHardInodes   = uint64(500000)
	quotactlFD           = 443
)

type fileXAttrs struct {
	Flags, ExtSize, Nextents, Project, CowExtSize uint32
	Pad                                           [8]byte
}
type diskQuota struct {
	Version, Flags                                             uint8
	Fields                                                     uint16
	ID                                                         uint32
	BlockHard, BlockSoft, InodeHard, InodeSoft, Blocks, Inodes uint64
	Pad                                                        [64]byte
}

func quotaCall(file *os.File, cmd, id uintptr, result unsafe.Pointer) error {
	_, _, errno := syscall.Syscall6(quotactlFD, file.Fd(), cmd<<8|quotaProject, id, uintptr(result), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func xfsAttrs(file *os.File) (fileXAttrs, error) {
	var attrs fileXAttrs
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), xfsGetXAttr, uintptr(unsafe.Pointer(&attrs)))
	if errno != 0 {
		return attrs, errno
	}
	return attrs, nil
}

func openDirectory(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func childDirectory(parent *os.File, name string) (*os.File, error) {
	if err := syscall.Mkdirat(int(parent.Fd()), name, 0755); err != nil && !errors.Is(err, syscall.EEXIST) {
		return nil, err
	}
	fd, err := syscall.Openat(int(parent.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func validateQuotaPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return errors.New("quota requires a canonical absolute path")
	}
	for _, r := range path {
		if r != '/' && r != '.' && r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return errors.New("path contains a project quota command delimiter")
		}
	}
	actual, err := filepath.EvalSymlinks(path)
	if err != nil || actual != path {
		return errors.New("quota path is missing or contains a symlink")
	}
	return nil
}

func (m *Manager) PrepareWorkspace(ctx context.Context, taskID, path string) error {
	if err := validateQuotaPath(path); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if prior := m.workspaces[taskID]; prior != "" {
		if prior != path {
			return errors.New("task workspace path changed")
		}
		return nil
	}
	for existing, prior := range m.workspaces {
		if prior == path && existing != taskID {
			return errors.New("workspace already belongs to another task")
		}
	}
	file, err := openDirectory(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := m.configureQuota(ctx, taskID, path, file, quotaHardBytes, quotaHardInodes); err != nil {
		return err
	}
	if err := file.Chown(os.Geteuid(), m.cfg.HostGID); err != nil {
		return err
	}
	if err := file.Chmod(os.ModeSticky | 0775); err != nil {
		return err
	}
	for _, name := range []string{"src", "out"} {
		sub, e := childDirectory(file, name)
		if e != nil {
			return e
		}
		e = sub.Chown(sandboxRootUID, m.cfg.HostGID)
		if e == nil {
			e = sub.Chmod(0770)
		}
		e = errors.Join(e, sub.Close())
		if e != nil {
			return e
		}
	}
	metadata, err := childDirectory(file, ".sbox")
	if err != nil {
		return err
	}
	defer metadata.Close()
	if err := metadata.Chown(os.Geteuid(), m.cfg.HostGID); err != nil {
		return err
	}
	if err := metadata.Chmod(0755); err != nil {
		return err
	}
	logs, err := childDirectory(metadata, "logs")
	if err != nil {
		return err
	}
	defer logs.Close()
	if err := protectCommandLogs(logs); err != nil {
		return err
	}
	sessions, err := childDirectory(metadata, agentSessionsDir)
	if err != nil {
		return err
	}
	if err = errors.Join(sessions.Chown(os.Geteuid(), m.cfg.HostGID), sessions.Chmod(0755), sessions.Close()); err != nil {
		return err
	}
	for _, name := range []string{piInstructions, claudeInstructions} {
		fd, err := syscall.Openat(int(file.Fd()), name, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0444)
		if err != nil {
			return err
		}
		anchor := os.NewFile(uintptr(fd), name)
		info, err := anchor.Stat()
		if err == nil && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
			err = fmt.Errorf("invalid instruction mount anchor %s", name)
		}
		if err == nil {
			err = anchor.Chown(os.Geteuid(), m.cfg.HostGID)
		}
		if err == nil {
			err = anchor.Chmod(0444)
		}
		if err = errors.Join(err, anchor.Close()); err != nil {
			return err
		}
	}
	m.workspaces[taskID] = path
	return nil
}

// Protect the host-managed checkpoint archive separately from guest writes.
// Existing archives are assigned to the project before adding new snapshots.
func (m *Manager) PrepareCheckpointQuota(ctx context.Context, taskID, path string) error {
	return m.privateQuota(ctx, taskID, "snapshots", path, snapshotHardBytes, snapshotHardInodes)
}
func (m *Manager) PrepareOutputQuota(ctx context.Context, taskID, kind, path string) error {
	if kind != "deliverables" && kind != "attachments" {
		return errors.New("invalid output quota")
	}
	return m.privateQuota(ctx, taskID, kind, path, quotaHardBytes, quotaHardInodes)
}
func (m *Manager) privateQuota(ctx context.Context, taskID, kind, path string, hardBytes int64, hardInodes uint64) error {
	if !validID(taskID) {
		return errors.New("invalid task ID for private storage quota")
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	if err := validateQuotaPath(path); err != nil {
		return err
	}
	file, err := openDirectory(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return errors.New("checkpoint quota requires a private host directory")
	}
	return m.configureQuota(ctx, taskID+"/"+kind, path, file, hardBytes, hardInodes)
}

func (m *Manager) configureQuota(ctx context.Context, taskID, path string, file *os.File, hardBytes int64, hardInodes uint64) error {
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(file.Fd()), &fs); err != nil {
		return err
	}
	if fs.Type != xfsMagic {
		return unavailable("task storage requires XFS project quotas")
	}
	var status [160]byte
	status[0] = 1
	if err := quotaCall(file, quotaStatus, 0, unsafe.Pointer(&status[0])); err != nil {
		return unavailable("cannot read XFS project quota state: %v", err)
	}
	if binary.LittleEndian.Uint16(status[2:4])&quotaProjectEnforced != quotaProjectEnforced {
		return unavailable("XFS project accounting and enforcement are required")
	}
	registry := m.cfg.QuotaRegistry
	if !filepath.IsAbs(registry) {
		return errors.New("quota registry path must be absolute")
	}
	if err := os.MkdirAll(registry, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(registry)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("project registry must be a private host-owned directory")
	}
	lock, err := os.OpenFile(filepath.Join(registry, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	attrs, err := xfsAttrs(file)
	if err != nil {
		return err
	}
	legacySessions := false
	if strings.HasSuffix(taskID, "/sessions") && attrs.Project != 0 {
		owner, err := os.ReadFile(filepath.Join(registry, strconv.FormatUint(uint64(attrs.Project), 10)))
		if err != nil {
			return err
		}
		var record struct{ TaskID, Path string }
		if err = json.Unmarshal(owner, &record); err != nil {
			return err
		}
		legacySessions = record.TaskID == strings.TrimSuffix(taskID, "/sessions") && record.Path == filepath.Join(filepath.Dir(path), "workspace")
	}
	sum := sha256.Sum256([]byte(taskID))
	id := uint32(100000) + binary.LittleEndian.Uint32(sum[:4])%1900000000
	if attrs.Project != 0 && !legacySessions {
		id = attrs.Project
	}
	record, err := json.Marshal(struct{ TaskID, Path string }{taskID, path})
	if err != nil {
		return err
	}
	for ; id != 0; id++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		filePath := filepath.Join(registry, strconv.FormatUint(uint64(id), 10))
		existing, err := os.ReadFile(filePath)
		if err == nil {
			if string(record) == string(existing) {
				break
			}
			if attrs.Project != 0 && !legacySessions {
				return errors.New("quota path is assigned to another task project")
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Project IDs are filesystem-wide. A fresh local registry must never
		// adopt a quota assigned by an administrator or another data root.
		if attrs.Project != 0 && !legacySessions {
			return errors.New("preassigned XFS project has no SBOX ownership record")
		}
		available, err := unusedXFSProject(file, id)
		if err != nil {
			return err
		}
		if !available {
			continue
		}
		if err := registerXFSProject(registry, filePath, record); err != nil {
			return err
		}
		break
	}
	if id == 0 {
		return errors.New("XFS project identifiers exhausted")
	}
	if attrs.Project != id || attrs.Flags&projectInherit == 0 {
		if err := m.assignProject(ctx, file, id); err != nil {
			return err
		}
	}
	q := diskQuota{Version: 1, Flags: 2, Fields: quotaBlockHard | quotaInodeHard, ID: id, BlockHard: uint64(hardBytes / 512), InodeHard: hardInodes}
	if err := quotaCall(file, quotaSet, uintptr(id), unsafe.Pointer(&q)); err != nil {
		return err
	}
	q = diskQuota{}
	if err := quotaCall(file, quotaGet, uintptr(id), unsafe.Pointer(&q)); err != nil {
		return err
	}
	if q.BlockHard != uint64(hardBytes/512) || q.InodeHard != hardInodes {
		return errors.New("XFS did not enforce the configured project limits")
	}
	return nil
}

func unusedXFSProject(file *os.File, id uint32) (bool, error) {
	var q diskQuota
	err := quotaCall(file, quotaGet, uintptr(id), unsafe.Pointer(&q))
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	return q.Blocks == 0 && q.Inodes == 0 && q.BlockHard == 0 && q.InodeHard == 0 && q.BlockSoft == 0 && q.InodeSoft == 0, err
}

// The caller holds the registry lock. Publish ownership durably before
// changing XFS attributes, so a restart can complete an interrupted assignment.
func registerXFSProject(registry, path string, record []byte) error {
	f, err := os.CreateTemp(registry, ".project-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(record); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDirectories(registry)
}

func (m *Manager) assignProject(ctx context.Context, dir *os.File, id uint32) error {
	// A new host-private directory has no descendant inode to retag.
	// Existing or tenant-writable workspaces still require recursive setup.
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0077 == 0 && info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid()) {
		_, err := dir.Readdirnames(1)
		if errors.Is(err, io.EOF) {
			return setRestoreProject(dir, id)
		}
		if err != nil {
			return err
		}
	}
	project := fmt.Sprintf("project -s -p %s %d", dir.Name(), id)
	output, err := outputCommand(ctx, m.cfg.XFSQuota, "-x", "-D", "/dev/null", "-P", "/dev/null", "-c", project)
	if err != nil {
		return err
	}
	attrs, err := xfsAttrs(dir)
	if err != nil {
		return err
	}
	if attrs.Project != id || attrs.Flags&projectInherit == 0 {
		return fmt.Errorf("assign XFS project %d to %s: %s", id, dir.Name(), output)
	}
	return nil
}

func (m *Manager) Quota(workspace string) (used *int64, limit *int64, err error) {
	file, err := openDirectory(workspace)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	attrs, err := xfsAttrs(file)
	if err != nil {
		return nil, nil, err
	}
	if attrs.Project == 0 || attrs.Flags&projectInherit == 0 {
		return nil, nil, unavailable("workspace project quota is not configured")
	}
	var q diskQuota
	if err := quotaCall(file, quotaGet, uintptr(attrs.Project), unsafe.Pointer(&q)); err != nil {
		return nil, nil, err
	}
	u, l := int64(q.Blocks)*512, int64(q.BlockHard)*512
	return &u, &l, nil
}
