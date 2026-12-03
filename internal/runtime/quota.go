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

func (m *Manager) prepareWorkspace(ctx context.Context, taskID, path string) error {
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
	if err := file.Chown(sandboxRootUID, m.cfg.HostGID); err != nil {
		return err
	}
	if err := file.Chmod(os.ModeSticky | 0770); err != nil {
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
	if err := metadata.Chown(sandboxRootUID, m.cfg.HostGID); err != nil {
		return err
	}
	if err := metadata.Chmod(os.ModeSticky | 0775); err != nil {
		return err
	}
	logs, err := childDirectory(metadata, "logs")
	if err != nil {
		return err
	}
	defer logs.Close()
	if err := logs.Chown(sandboxRootUID, m.cfg.HostGID); err != nil {
		return err
	}
	if err := logs.Chmod(0755); err != nil {
		return err
	}
	m.workspaces[taskID] = path
	return nil
}

// Protect the host-managed checkpoint archive separately from guest writes.
// Existing archives are assigned to the project before adding new snapshots.
func (m *Manager) PrepareCheckpointQuota(ctx context.Context, taskID, path string) error {
	if !validID(taskID) {
		return errors.New("invalid task ID for checkpoint quota")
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
	return m.configureQuota(ctx, taskID+"/snapshots", path, file, snapshotHardBytes, snapshotHardInodes)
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
	lock, err := os.OpenFile(filepath.Join(registry, "lock"), os.O_CREATE|os.O_RDWR, 0600)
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
	sum := sha256.Sum256([]byte(taskID))
	id := uint32(100000) + binary.LittleEndian.Uint32(sum[:4])%1900000000
	if attrs.Project != 0 {
		id = attrs.Project
	}
	record, err := json.Marshal(struct{ TaskID, Path string }{taskID, path})
	if err != nil {
		return err
	}
	for {
		filePath := filepath.Join(registry, strconv.FormatUint(uint64(id), 10))
		existing, err := os.ReadFile(filePath)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.WriteFile(filePath, record, 0600); err != nil {
				return err
			}
			break
		}
		if err != nil {
			return err
		}
		if string(record) == string(existing) {
			break
		}
		if attrs.Project != 0 {
			return errors.New("quota path is assigned to another task project")
		}
		id++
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
