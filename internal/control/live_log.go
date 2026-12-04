package control

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const liveLogBytes = 32 << 10
const liveLogChunk = 8 << 10
const pathOnly = 0x200000 // Linux O_PATH, inspect the inode before opening for I/O.

func fdPath(file *os.File) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10)
}

func openLogChild(parent *os.File, name string, flags int) (*os.File, error) {
	fd, err := syscall.Openat(int(parent.Fd()), name, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openLogDirectory(workspace string) (*os.File, error) {
	const flags = syscall.O_RDONLY | syscall.O_DIRECTORY
	root, err := os.OpenFile(workspace, flags|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	metadata, err := openLogChild(root, ".sbox", flags)
	if err != nil {
		return nil, err
	}
	defer metadata.Close()
	return openLogChild(metadata, "logs", flags)
}

func openLiveLog(dir *os.File, name string) (*os.File, error) {
	entry, err := openLogChild(dir, name, pathOnly)
	if err != nil {
		return nil, err
	}
	defer entry.Close()
	st, err := entry.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, invalid("command log must be a regular file")
	}
	return os.OpenFile(fdPath(entry), os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func (c *Core) readCommandLog(w http.ResponseWriter, r *http.Request, id, execution string) error {
	return c.readRange(w, r, id, func(workspace string) (*os.File, error) {
		dir, err := openLogDirectory(workspace)
		if err != nil {
			return nil, err
		}
		defer dir.Close()
		return openLiveLog(dir, execution+".log")
	})
}

func watchLiveLog(dir *os.File, name string) (<-chan struct{}, func(), error) {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), "sbox-log-watch")
	const events = syscall.IN_CREATE | syscall.IN_MODIFY | syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_TO |
		syscall.IN_MOVE_SELF | syscall.IN_DELETE_SELF | syscall.IN_ONLYDIR
	if _, err := syscall.InotifyAddWatch(fd, fdPath(dir), events); err != nil {
		file.Close()
		return nil, nil, err
	}
	changes := make(chan struct{}, 1)
	go func() {
		defer close(changes)
		var buffer [4096]byte
		for {
			n, err := file.Read(buffer[:])
			if err != nil || n == 0 {
				return
			}
			remaining := buffer[:n]
			for len(remaining) >= syscall.SizeofInotifyEvent {
				mask := binary.NativeEndian.Uint32(remaining[4:8])
				length := int(binary.NativeEndian.Uint32(remaining[12:16]))
				if length > len(remaining)-syscall.SizeofInotifyEvent || mask&(syscall.IN_MOVE_SELF|syscall.IN_DELETE_SELF|syscall.IN_IGNORED) != 0 {
					return
				}
				end := syscall.SizeofInotifyEvent + length
				entry, _, _ := bytes.Cut(remaining[syscall.SizeofInotifyEvent:end], []byte{0})
				if mask&syscall.IN_Q_OVERFLOW != 0 || string(entry) == name {
					select {
					case changes <- struct{}{}:
					default:
					}
				}
				remaining = remaining[end:]
			}
		}
	}()
	return changes, func() { file.Close() }, nil
}

func (c *Core) liveLog(w http.ResponseWriter, r *http.Request) {
	id, execution := r.PathValue("id"), r.PathValue("exec")
	if !websocket.IsWebSocketUpgrade(r) || !safeName.MatchString(execution) {
		fail(w, invalid("invalid live log subscription"))
		return
	}
	if _, err := c.Store.Get(id); err != nil {
		fail(w, err)
		return
	}
	offset, err := integer(r, "offset", -1, 0, 1<<60)
	if err != nil {
		fail(w, err)
		return
	}
	workspace := c.workspace(id)
	unlock, err := c.readWorkspace(id, workspace)
	if err != nil {
		fail(w, err)
		return
	}
	b := c.box(id)
	b.mu.Lock()
	var finished <-chan struct{}
	if entry := b.jobs[execution]; entry != nil && entry.log {
		finished = entry.done
	}
	b.mu.Unlock()
	dir, err := openLogDirectory(workspace)
	if errors.Is(err, os.ErrNotExist) && finished != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
	wait:
		for errors.Is(err, os.ErrNotExist) {
			select {
			case <-tick.C:
				dir, err = openLogDirectory(workspace)
			case <-finished:
				dir, err = openLogDirectory(workspace)
				break wait
			case <-ctx.Done():
				break wait
			}
		}
	}
	if err != nil {
		unlock()
		fail(w, fmt.Errorf("open command log directory: %w", err))
		return
	}
	defer dir.Close()
	name := execution + ".log"
	var changes <-chan struct{}
	if finished != nil {
		var stop func()
		changes, stop, err = watchLiveLog(dir, name)
		if err != nil {
			unlock()
			fail(w, err)
			return
		}
		defer stop()
	}
	file, err := openLiveLog(dir, name)
	unlock()
	if err != nil && !(errors.Is(err, os.ErrNotExist) && finished != nil) {
		fail(w, err)
		return
	}
	defer func() {
		if file != nil {
			file.Close()
		}
	}()
	ws, err := upgrade.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	peer := watchPeer(ctx, ws, nil, nil)
	closePeer := context.AfterFunc(peer, func() { ws.Close() })
	defer closePeer()
	keep := time.NewTicker(20 * time.Second)
	defer keep.Stop()
	started := false
	for {
		if peer.Err() != nil {
			return
		}
		if file == nil {
			file, err = openLiveLog(dir, name)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return
			}
		}
		if file != nil {
			if err := sendLogWindow(peer, ws, file, &offset, !started); err != nil {
				return
			}
			started = true
		}
		if finished == nil {
			ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "command finished"), time.Now().Add(time.Second))
			return
		}
		select {
		case <-peer.Done():
			return
		case <-finished:
			finished = nil // Send any final append before closing.
		case _, ok := <-changes:
			if !ok {
				return
			}
		case <-keep.C:
			if err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
				return
			}
		}
	}
}

func sendLogWindow(ctx context.Context, ws *websocket.Conn, file *os.File, offset *int64, initial bool) error {
	st, err := file.Stat()
	if err != nil {
		return err
	}
	size := st.Size()
	start := max(0, size-liveLogBytes)
	if *offset < start || *offset > size {
		*offset, initial = start, true
	}
	if initial {
		anchor, err := json.Marshal(struct {
			Offset int64 `json:"offset"`
		}{*offset})
		if err != nil {
			return err
		}
		if err := ws.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return err
		}
		if err := ws.WriteMessage(websocket.TextMessage, anchor); err != nil {
			return err
		}
	}
	var buffer [liveLogChunk]byte
	for *offset < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := file.ReadAt(buffer[:min(int64(len(buffer)), size-*offset)], *offset)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n == 0 {
			return nil
		}
		if err := ws.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return err
		}
		if err := ws.WriteMessage(websocket.BinaryMessage, buffer[:n]); err != nil {
			return err
		}
		*offset += int64(n)
	}
	return nil
}
