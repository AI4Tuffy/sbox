// Package agent speaks NDJSON to a command already wrapped in an Agent Box.
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

type Event struct {
	Kind string
	Data json.RawMessage
}
type Driver interface {
	Start() error
	Prompt(string) error
	Steer(string) error
	FollowUp(string) error
	Abort(context.Context) error
	Events() <-chan Event
}
type Session struct {
	cmd     *exec.Cmd
	engine  string
	input   io.WriteCloser
	mu      sync.Mutex
	pending map[string]chan reply
	seq     uint64
	events  chan Event
	done    chan struct{}
	err     error
}
type reply struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

func New(cmd *exec.Cmd, engine string) *Session {
	return &Session{cmd: cmd, engine: engine, pending: map[string]chan reply{}, events: make(chan Event, 64), done: make(chan struct{})}
}
func Argv(engine string) []string {
	if engine == "pi" {
		return []string{"pi", "--mode", "rpc", "--session-dir", "/workspace/.sbox/sessions"}
	}
	return []string{"claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--permission-mode", "bypassPermissions"}
}
func (s *Session) Events() <-chan Event  { return s.events }
func (s *Session) Done() <-chan struct{} { return s.done }
func (s *Session) Err() error            { <-s.done; return s.err }
func (s *Session) Start() error {
	in, e := s.cmd.StdinPipe()
	if e != nil {
		return e
	}
	s.input = in
	// Cmd-owned writer goroutines drain stdout and stderr independently; Wait
	// joins both before the event stream is closed.
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	s.cmd.Stdout = outW
	s.cmd.Stderr = errW
	if e = s.cmd.Start(); e != nil {
		in.Close()
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return e
	}
	var readers sync.WaitGroup
	bad := make(chan error, 2)
	drain := func(r *io.PipeReader, kind string) {
		defer readers.Done()
		defer r.Close()
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 4096), 4<<20)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var data json.RawMessage
			if kind == "agent.raw" {
				if !json.Valid(line) {
					bad <- errors.New("agent emitted invalid NDJSON")
					s.cmd.Process.Kill()
					return
				}
				data = append(json.RawMessage(nil), line...)
				var res reply
				if e := json.Unmarshal(data, &res); e != nil {
					bad <- e
					s.cmd.Process.Kill()
					return
				}
				if res.Type == "response" {
					s.mu.Lock()
					ch := s.pending[res.ID]
					s.mu.Unlock()
					if ch != nil {
						ch <- res
					}
				}
			} else {
				data, _ = json.Marshal(map[string]string{"text": string(line)})
			}
			s.events <- Event{kind, data}
		}
		if e := scanner.Err(); e != nil {
			bad <- e
			s.cmd.Process.Kill()
		}
	}
	readers.Add(2)
	go drain(outR, "agent.raw")
	go drain(errR, "agent.stderr")
	go func() {
		e := s.cmd.Wait()
		outW.Close()
		errW.Close()
		readers.Wait()
		close(bad)
		for badErr := range bad {
			e = errors.Join(e, badErr)
		}
		in.Close()
		s.err = e
		close(s.done)
		close(s.events)
	}()
	return nil
}
func (s *Session) write(v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e = s.input.Write(append(b, '\n'))
	return e
}
func (s *Session) send(kind, text string) error {
	if s.engine == "pi" {
		return s.write(map[string]string{"type": kind, "message": text})
	}
	return s.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
}
func (s *Session) Prompt(text string) error   { return s.send("prompt", text) }
func (s *Session) Steer(text string) error    { return s.send("steer", text) }
func (s *Session) FollowUp(text string) error { return s.send("follow_up", text) }
func (s *Session) rpc(ctx context.Context, kind string, fields map[string]string) (json.RawMessage, error) {
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("ctl-%d", s.seq)
	ch := make(chan reply, 1)
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.pending, id); s.mu.Unlock() }()
	if fields == nil {
		fields = map[string]string{}
	}
	fields["id"] = id
	fields["type"] = kind
	if e := s.write(fields); e != nil {
		return nil, e
	}
	select {
	case res := <-ch:
		if !res.Success {
			return nil, fmt.Errorf("Pi %s: %s", kind, res.Error)
		}
		return res.Data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, errors.New("agent has exited")
	}
}
func (s *Session) Abort(ctx context.Context) error {
	if s.engine == "claude" {
		return s.write(map[string]any{"type": "control_request", "request_id": fmt.Sprint(time.Now().UnixNano()), "request": map[string]string{"subtype": "interrupt"}})
	}
	_, e := s.rpc(ctx, "abort", nil)
	_, b := s.rpc(ctx, "abort_bash", nil)
	return errors.Join(e, b)
}
func (s *Session) SessionPath(ctx context.Context) (string, error) {
	if s.engine != "pi" {
		return "", errors.New("memory checkpoint requires Pi")
	}
	data, e := s.rpc(ctx, "get_state", nil)
	if e != nil {
		return "", e
	}
	var v struct{ SessionFile string }
	if e = json.Unmarshal(data, &v); e != nil {
		return "", e
	}
	if v.SessionFile == "" {
		return "", errors.New("Pi has no persisted session file")
	}
	return v.SessionFile, nil
}
func (s *Session) Switch(ctx context.Context, path string) error {
	data, e := s.rpc(ctx, "switch_session", map[string]string{"sessionPath": path})
	if e != nil {
		return e
	}
	var result struct{ Cancelled bool }
	if e = json.Unmarshal(data, &result); e != nil {
		return e
	}
	if result.Cancelled {
		return errors.New("Pi cancelled session switch")
	}
	return nil
}
