//go:build linux

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	guestRAMBytes = 128 << 20
	ramArchive    = "sbox-ram.xfs"
	ramZone       = "sbox_ram"
)

// A linked shared CHV memory zone is natively persisted by its backing file.
// The guest and vhost-user share only one live generation. The archive and
// every replacement get independent XFS inodes; the VMM never opens an archive.
func (m *Manager) prepareRAMDirectory(ctx context.Context, n *Node) error {
	parent := filepath.Join(filepath.Dir(n.spec.Workspace), ".sbox-live-ram")
	dir := filepath.Join(parent, n.id)
	for _, path := range []string{parent, dir} {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return errors.New("guest RAM requires a private host directory")
		}
	}
	root, err := openDirectory(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// Parked and candidate VMMs each need one RAM file. The guest has no
	// path to this directory, and this cap is independent of workspace limits.
	if err := m.configureQuota(ctx, n.spec.TaskID+"/ram/"+n.id, dir, root, 2*guestRAMBytes+(16<<20), 64); err != nil {
		return err
	}
	n.ramDir = dir
	return nil
}

func newGuestRAM(dir, archive string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", errors.New("guest RAM requires a quota-controlled directory")
	}
	f, err := os.CreateTemp(dir, "live-*")
	if err != nil {
		return "", err
	}
	if archive == "" {
		err = f.Truncate(guestRAMBytes)
	} else {
		err = cloneGuestRAM(archive, f)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(f.Name()))
	}
	return f.Name(), nil
}

func cloneGuestRAM(src string, dest *os.File) error {
	f, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != guestRAMBytes {
		return errors.New("invalid CHV RAM extent")
	}
	const ficlone = 0x40049409
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, dest.Fd(), ficlone, f.Fd())
	if errno != 0 {
		return fmt.Errorf("reflink guest RAM: %w", errno)
	}
	return nil
}

func captureRAM(path, dir string) error {
	if path == "" {
		return nil // Historical memfd snapshots are captured by CHV.
	}
	dest, err := os.OpenFile(filepath.Join(dir, ramArchive), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = cloneGuestRAM(path, dest)
	if err == nil {
		err = dest.Sync()
	}
	return errors.Join(err, dest.Close())
}

func retireRAM(name string) error {
	if name == "" {
		return nil
	}
	if err := os.Remove(name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func stageGuestMemory(config map[string]json.RawMessage, source, dir string) (string, error) {
	var memory map[string]json.RawMessage
	if err := json.Unmarshal(config["memory"], &memory); err != nil {
		return "", err
	}
	var zones []map[string]json.RawMessage
	if raw := memory["zones"]; raw != nil {
		if err := json.Unmarshal(raw, &zones); err != nil {
			return "", err
		}
	}
	archive := filepath.Join(source, ramArchive)
	if len(zones) == 0 {
		_, err := os.Lstat(archive)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil // Stock CHV snapshots from previous releases.
		}
		return "", errors.New("unexpected RAM file for anonymous guest memory")
	}
	if len(zones) != 1 || string(zones[0]["id"]) != `"sbox_ram"` || string(zones[0]["shared"]) != "true" {
		return "", errors.New("unrecognized guest memory zone")
	}
	path, err := newGuestRAM(dir, archive)
	if err != nil {
		return "", err
	}
	zones[0]["file"], err = json.Marshal(path)
	if err == nil {
		memory["zones"], err = json.Marshal(zones)
	}
	if err == nil {
		config["memory"], err = json.Marshal(memory)
	}
	if err != nil {
		return "", errors.Join(err, retireRAM(path))
	}
	return path, nil
}

// A linked XFS zone supplies its own RAM. Only anonymous checkpoint pages
// need a CHV memory restore mode. Disk rollback of the previous VM stays eager.
func restoreMemoryOptions(stage, ramFile string, demand bool) map[string]any {
	options := map[string]any{"source_url": fileURL(stage)}
	if demand && ramFile == "" {
		options["memory_restore_mode"] = "OnDemand"
	}
	return options
}

// Probe once per daemon. Older installations keep their unplugged checkpoint
// format. Native captures use a fresh virtiofsd for each restored generation.
func (m *Manager) canTransferFS() bool {
	m.fsCheck.Do(func() {
		ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		ver, err := outputCommand(ctx, m.cfg.CloudHypervisor, "--version")
		if err != nil || chvVersion(ver) < 55 {
			return
		}
		raw, err := outputCommand(ctx, m.cfg.Virtiofsd, "--print-capabilities")
		if err != nil {
			return
		}
		var capabilities struct{ Features []string }
		m.fsTransfer = json.Unmarshal(raw, &capabilities) == nil && slices.Contains(capabilities.Features, "migrate-precopy")
	})
	return m.fsTransfer
}

func chvVersion(raw []byte) int {
	for _, field := range strings.Fields(string(raw)) {
		if ver, ok := strings.CutPrefix(field, "v"); ok {
			n, _, _ := strings.Cut(ver, ".")
			major, _ := strconv.Atoi(n)
			return major
		}
	}
	return 0
}

// Version 54 cannot install page-fault handling for a vhost-user device.
// Check both ends before using demand-paged shared guest RAM, including when
// virtio-fs will be hotplugged after vm.restore on the new VMM.
func (m *Manager) checkDemandPaging() error {
	if !m.cfg.demandPaging {
		return nil
	}
	m.pagingCheck.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		raw, err := outputCommand(ctx, m.cfg.CloudHypervisor, "--version")
		if err != nil {
			m.pagingError = err
			return
		}
		if chvVersion(raw) < 55 {
			m.pagingError = errors.New("demand-paged shared memory requires Cloud Hypervisor 55+")
			return
		}
		raw, err = outputCommand(ctx, m.cfg.Virtiofsd, "--print-capabilities")
		if err != nil {
			m.pagingError = err
			return
		}
		var capabilities struct{ Features []string }
		if json.Unmarshal(raw, &capabilities) != nil || !slices.Contains(capabilities.Features, "migrate-postcopy") {
			m.pagingError = errors.New("demand-paged shared memory requires virtiofsd postcopy support")
		}
	})
	return m.pagingError
}
