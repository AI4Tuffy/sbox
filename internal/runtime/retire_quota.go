package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// Call after closing all leases and removing the worker's directories.
func (m *Manager) ClearTaskQuota(task, data string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.workspaces, task)
	dir := m.cfg.QuotaRegistry
	entries, e := os.ReadDir(dir)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	lock, e := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if e != nil {
		if errors.Is(e, os.ErrNotExist) && len(entries) == 0 {
			return nil
		}
		return e
	}
	defer lock.Close()
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); e != nil {
		return e
	}
	entries, e = os.ReadDir(dir)
	if e != nil {
		return e
	}
	dataFD, e := openDirectory(data)
	if e != nil {
		return e
	}
	defer dataFD.Close()
	for _, entry := range entries {
		num, err := strconv.ParseUint(entry.Name(), 10, 32)
		if err != nil || num == 0 {
			continue
		}
		file := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var record struct{ TaskID, Path string }
		if err = json.Unmarshal(raw, &record); err != nil {
			return err
		}
		if record.TaskID != task && !strings.HasPrefix(record.TaskID, task+"/") {
			continue
		}
		taskRoot := filepath.Join(data, "tasks", task)
		snap := filepath.Join(data, "snapshots", task)
		if !strings.HasPrefix(record.Path, taskRoot+string(os.PathSeparator)) && record.Path != snap {
			return fmt.Errorf("quota %d path is outside deleted task", num)
		}
		q := diskQuota{Version: 1, Flags: quotaProject, Fields: quotaBlockHard | quotaInodeHard, ID: uint32(num)}
		if err = quotaCall(dataFD, quotaSet, uintptr(num), unsafe.Pointer(&q)); err != nil {
			return err
		}
		if err = os.Remove(file); err != nil {
			return err
		}
	}
	return syncDirectories(dir)
}
