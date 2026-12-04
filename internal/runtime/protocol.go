package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const maxGuestRequest = 64 << 10
const maxGuestResponse = 256 << 10

type BackgroundCommand struct {
	Name    string `json:"name,omitempty"`
	Stage   bool   `json:"stage_bin,omitempty"`
	Offset  int64  `json:"offset,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	FromEnd bool   `json:"tail,omitempty"`
}
type BackgroundReply struct {
	Name     string            `json:"name,omitempty"`
	Status   string            `json:"status,omitempty"`
	Services map[string]string `json:"services,omitempty"`
	Offset   int64             `json:"offset,omitempty"`
	Size     int64             `json:"size,omitempty"`
	Data     []byte            `json:"data,omitempty"`
}
type request struct {
	BackgroundCommand
	Cols      uint16   `json:"cols,omitempty"`
	Rows      uint16   `json:"rows,omitempty"`
	Op        string   `json:"op"`
	ID        string   `json:"id,omitempty"`
	Argv      []string `json:"argv,omitempty"`
	TimeoutMS int64    `json:"timeout_ms,omitempty"`
}

type guestFailure string

func (e guestFailure) Error() string { return string(e) }

type Result struct {
	BackgroundReply
	OK           bool   `json:"ok"`
	Error        string `json:"error,omitempty"`
	ID           string `json:"id,omitempty"`
	ExitCode     int    `json:"exit_code"`
	DurationMS   int64  `json:"duration_ms"`
	Bytes        int64  `json:"bytes"`
	TailOffset   int64  `json:"tail_offset"`
	LogTruncated bool   `json:"log_truncated,omitempty"`
	LogPath      string `json:"log_path,omitempty"`
	Cancelled    bool   `json:"cancelled"`
	TimedOut     bool   `json:"timed_out"`
	Truncated    bool   `json:"truncated"`
	Head         string `json:"head"`
	Tail         string `json:"tail"`
}

// Most control replies fit in one small read. A noisy command can still return
// its full bounded preview without charging every heartbeat for that capacity.
func guestLine(conn io.Reader) ([]byte, error) {
	r := bufio.NewReaderSize(conn, 512)
	line, err := r.ReadSlice('\n')
	if err != bufio.ErrBufferFull {
		return line, err
	}
	out := make([]byte, 0, len(line)*2)
	for {
		if len(out)+len(line) > maxGuestResponse {
			return nil, bufio.ErrBufferFull
		}
		out = append(out, line...)
		if err != bufio.ErrBufferFull {
			return out, err
		}
		line, err = r.ReadSlice('\n')
	}
}

var pingFrame = []byte("{\"op\":\"ping\"}\n")

func (n *Node) request(ctx context.Context, message request) (Result, error) {
	if n.spec.Workspace != "" {
		switch message.Op {
		case "exec":
			return n.loggedExec(ctx, message)
		case "cancel", "resize":
			message.ID = n.guestJobID(message.ID)
		}
	}
	return n.exchange(ctx, message, nil)
}
func (n *Node) exchange(ctx context.Context, message request, logFile *os.File) (Result, error) {
	var result Result
	select {
	case <-n.done:
		return result, errors.Join(errors.New("guest is unavailable"), n.Err())
	default:
	}
	var frame []byte
	if message.Op == "ping" && message.ID == "" && len(message.Argv) == 0 && message.TimeoutMS == 0 {
		frame = pingFrame
	} else {
		body, err := json.Marshal(message)
		if err != nil {
			return result, err
		}
		if len(body)+1 > maxGuestRequest {
			return result, errors.New("guest request too large")
		}
		frame = append(body, '\n')
	}
	conn, err := n.transport(ctx)
	if err != nil {
		return result, fmt.Errorf("connect to guest for %s: %w", message.Op, err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return result, err
		}
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if _, err := conn.Write(frame); err != nil {
		return result, fmt.Errorf("send guest %s request: %w", message.Op, err)
	}
	var saved int64
	if logFile != nil {
		var header [4]byte
		const maxFrame = 32 << 10
		var buf []byte
		for {
			if _, err := io.ReadFull(conn, header[:]); err != nil {
				return result, fmt.Errorf("read command log header: %w", err)
			}
			if string(header[:]) == "{\"ok" {
				reply, err := guestLine(io.MultiReader(bytes.NewReader(header[:]), conn))
				var rejected Result
				if err == nil && json.Unmarshal(reply, &rejected) == nil && !rejected.OK && rejected.Error == "invalid operation or arguments" {
					return result, errLegacyLog
				}
				return result, errors.New("unexpected guest log protocol response")
			}
			size := int64(binary.BigEndian.Uint32(header[:]))
			if size == 0 {
				break
			}
			if size > maxFrame || saved+size > 64<<20 {
				return result, errors.New("invalid guest log frame: the base image must support exec-stream")
			}
			if size > int64(len(buf)) {
				buf = make([]byte, min(maxFrame, max(size, 2*int64(len(buf)))))
			}
			if _, err := io.ReadFull(conn, buf[:size]); err != nil {
				return result, err
			}
			if _, err := logFile.Write(buf[:size]); err != nil {
				return result, err
			}
			saved += size
		}
	}
	line, err := guestLine(conn)
	if err != nil {
		return result, fmt.Errorf("read guest %s response: %w", message.Op, err)
	}
	// The static Rust guest uses this complete, literal frame for control acks.
	if message.Op != "exec" && bytes.Equal(line, []byte("{\"ok\":true}\n")) {
		return Result{OK: true}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return Result{}, fmt.Errorf("invalid guest response: %w", err)
	}
	if len(bytes.TrimSpace(line[decoder.InputOffset():])) != 0 {
		return Result{}, errors.New("trailing data in guest response")
	}
	if !result.OK {
		if result.Error == "" {
			return result, errors.New("guest failed without an error")
		}
		return result, guestFailure(result.Error)
	}
	if (message.Op == "exec" || message.Op == "exec-stream") && (result.ID != message.ID || result.Bytes < 0 || result.TailOffset < 0 || result.TailOffset > result.Bytes) {
		return Result{}, errors.New("guest execution response violated the protocol")
	}
	if logFile != nil && saved != min(result.Bytes, 64<<20) {
		return Result{}, errors.New("host log size differs from guest receipt")
	}
	return result, nil
}

func (n *Node) Exec(ctx context.Context, id string, argv []string, timeout time.Duration) (Result, error) {
	if !validID(id) || len(argv) == 0 || len(argv) > 256 || argv[0] == "" || timeout < 0 || timeout > 24*time.Hour {
		return Result{}, errors.New("invalid execution request")
	}
	for _, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return Result{}, errors.New("command arguments cannot contain NUL")
		}
	}
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	n.transition.RLock()
	defer n.transition.RUnlock()
	requestCtx, end := context.WithTimeout(ctx, timeout+3*time.Second)
	defer end()
	result, err := n.request(requestCtx, request{Op: "exec", ID: id, Argv: argv, TimeoutMS: max(1, timeout.Milliseconds())})
	if err != nil && requestCtx.Err() != nil {
		cancel, endCancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		defer endCancel()
		return result, errors.Join(requestCtx.Err(), n.Cancel(cancel, id))
	}
	return result, err
}

func (n *Node) Background(ctx context.Context, op string, svc BackgroundCommand, argv []string) (BackgroundReply, error) {
	n.transition.RLock()
	defer n.transition.RUnlock()
	short, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	result, err := n.request(short, request{Op: op, BackgroundCommand: svc, Argv: argv})
	// A restored pre-registry guest has never admitted a managed service.
	if op == "bg-stop-all" && errors.Is(err, guestFailure("invalid operation or arguments")) {
		err = nil
	}
	return result.BackgroundReply, err
}
func (n *Node) Cancel(ctx context.Context, id string) error {
	if !validID(id) {
		return errors.New("invalid execution ID")
	}
	_, err := n.request(ctx, request{Op: "cancel", ID: id})
	return err
}
