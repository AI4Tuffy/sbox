package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Existing archives may contain logs owned by the old mapped supervisor.
func protectCommandLogs(dir *os.File) error {
	st, err := dir.Stat()
	if err != nil {
		return err
	}
	oldOwner := st.Sys().(*syscall.Stat_t).Uid
	if oldOwner == uint32(os.Geteuid()) && st.Sys().(*syscall.Stat_t).Gid == sandboxRootUID &&
		(st.Mode().Perm() == 0755 || (st.Mode().Perm() == 0775 && st.Mode()&os.ModeSticky != 0)) {
		return nil
	}
	if oldOwner != uint32(os.Geteuid()) && oldOwner != sandboxRootUID {
		return errors.New("unexpected command log directory owner")
	}
	if err = dir.Chown(os.Geteuid(), sandboxRootUID); err != nil {
		return err
	}
	// Keep an incomplete migration distinguishable across restarts.
	if err = dir.Chmod(0700); err != nil {
		return err
	}
	for {
		entries, err := dir.ReadDir(128)
		if err != nil && err != io.EOF {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".log" {
				continue
			}
			fd, e := syscall.Openat(int(dir.Fd()), entry.Name(), syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if e != nil {
				return e
			}
			file := os.NewFile(uintptr(fd), entry.Name())
			info, e := file.Stat()
			if e == nil && info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1 && info.Sys().(*syscall.Stat_t).Uid == sandboxRootUID {
				e = file.Chown(os.Geteuid(), sandboxRootUID)
				if e == nil {
					e = file.Chmod(0444)
				}
			}
			if e = errors.Join(e, file.Close()); e != nil {
				return e
			}
		}
		if err == io.EOF {
			break
		}
	}
	if err = dir.Chmod(0755); err != nil {
		return err
	}
	return dir.Sync()
}

var errLegacyLog = errors.New("guest uses file-based execution logs")

func (n *Node) guestJobID(id string) string {
	if n.spec.Workspace == "" {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "compat-" + hex.EncodeToString(sum[:16])
}

func (n *Node) loggedExec(ctx context.Context, message request) (Result, error) {
	id := message.ID
	directory := filepath.Join(n.spec.Workspace, ".sbox", "logs")
	path := filepath.Join(directory, id+".log")
	log, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0444)
	if err != nil {
		return Result{}, fmt.Errorf("create host command log %s: %w", id, err)
	}
	defer log.Close()
	if err := log.Chmod(0444); err != nil {
		return Result{}, err
	}
	message.ID = n.guestJobID(id)
	message.Op = "exec-stream"
	result, err := n.exchange(ctx, message, log)
	if errors.Is(err, errLegacyLog) {
		// Only a definitive unsupported-operation reply permits another dispatch.
		message.Op = "exec"
		result, err = n.legacyExec(ctx, message, directory, log)
	}
	if err == nil {
		result.ID = id
		result.LogPath = "/workspace/.sbox/logs/" + id + ".log"
	}
	return result, err
}

func (n *Node) legacyExec(ctx context.Context, message request, directory string, dst *os.File) (Result, error) {
	dir, err := openDirectory(directory)
	if err != nil {
		return Result{}, err
	}
	defer dir.Close()
	if err = dir.Chmod(os.ModeSticky | 0775); err != nil {
		return Result{}, err
	}
	name := message.ID + ".log"
	path := filepath.Join(directory, name)
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return Result{}, errors.New("legacy guest log name is already occupied")
	}
	type reply struct {
		result Result
		err    error
	}
	done := make(chan reply, 1)
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { result, err := n.exchange(callCtx, message, nil); done <- reply{result, err} }()
	var input *os.File
	var saved int64
	defer func() {
		if input != nil {
			input.Close()
			os.Remove(path)
		}
	}()
	collect := func() error {
		if input == nil {
			fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			f := os.NewFile(uintptr(fd), name)
			st, err := f.Stat()
			if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 || st.Sys().(*syscall.Stat_t).Uid != sandboxRootUID {
				f.Close()
				return errors.New("invalid legacy guest output file")
			}
			input = f
		}
		if saved >= 64<<20 {
			return nil
		}
		count, err := io.Copy(dst, io.LimitReader(input, 64<<20-saved))
		saved += count
		return err
	}
	tick := time.NewTicker(4 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case outcome := <-done:
			if outcome.err != nil {
				return Result{}, outcome.err
			}
			if err = collect(); err != nil {
				return Result{}, err
			}
			if saved != min(outcome.result.Bytes, 64<<20) {
				return Result{}, errors.New("legacy log differs from guest receipt")
			}
			outcome.result.LogTruncated = outcome.result.Bytes > 64<<20
			return outcome.result, nil
		case <-tick.C:
			if err = collect(); err != nil {
				return Result{}, err
			}
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	}
}
