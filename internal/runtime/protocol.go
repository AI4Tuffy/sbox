package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const maxGuestRequest = 64 << 10
const maxGuestResponse = 256 << 10

type request struct {
	Op        string   `json:"op"`
	ID        string   `json:"id,omitempty"`
	Argv      []string `json:"argv,omitempty"`
	TimeoutMS int64    `json:"timeout_ms,omitempty"`
}

type guestFailure string

func (e guestFailure) Error() string { return string(e) }

type Result struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	ID         string `json:"id,omitempty"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	Bytes      int64  `json:"bytes"`
	TailOffset int64  `json:"tail_offset"`
	LogPath    string `json:"log_path,omitempty"`
	Cancelled  bool   `json:"cancelled"`
	TimedOut   bool   `json:"timed_out"`
	Truncated  bool   `json:"truncated"`
	Head       string `json:"head"`
	Tail       string `json:"tail"`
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
	if message.Op == "exec" && (result.ID != message.ID || result.Bytes < 0 || result.TailOffset < 0 || result.TailOffset > result.Bytes) {
		return Result{}, errors.New("guest execution response violated the protocol")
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

func (n *Node) Cancel(ctx context.Context, id string) error {
	if !validID(id) {
		return errors.New("invalid execution ID")
	}
	_, err := n.request(ctx, request{Op: "cancel", ID: id})
	return err
}
