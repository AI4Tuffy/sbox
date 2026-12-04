// Package agent speaks NDJSON to a command already wrapped in an Agent Box.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sbox/internal/launch"
	"sync"
	"time"
)

type Event struct {
	Kind                  string
	Data                  json.RawMessage
	TurnEnded, TurnFailed bool
	CheckpointTimestamp   int64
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
	cmd         *exec.Cmd
	start       func() error
	engine      string
	input       io.WriteCloser
	writer      sync.Mutex
	mu          sync.Mutex
	follow      []string
	claudeBusy  bool
	followBytes int
	pending     map[string]chan reply
	seq         uint64
	events      chan Event
	done        chan struct{}
	err         error
}
type reply struct {
	Response struct {
		ID      string `json:"request_id"`
		Subtype string
		Error   string
	} `json:"response"`
	Command string
	IsError bool            `json:"is_error"`
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

func New(cmd *exec.Cmd, engine string) *Session {
	return NewCommand(launch.Command{Cmd: cmd}, engine)
}

func NewCommand(command launch.Command, engine string) *Session {
	return &Session{cmd: command.Cmd, start: command.Start, engine: engine, pending: map[string]chan reply{}, events: make(chan Event, 64), done: make(chan struct{})}
}
func Argv(engine, model, session string) []string {
	if engine == "pi" {
		args := []string{"pi", "--mode", "rpc", "--no-extensions", "--no-skills", "--session-dir", "/workspace/.sbox/sessions"}
		if session == "" {
			args = append(args, "--continue")
		} else {
			args = append(args, "--session", session)
		}
		if model != "" {
			args = append(args, "--provider", "sbox", "--model", model)
		}
		return args
	}
	args := []string{"claude", "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--permission-mode", "bypassPermissions"}
	if model != "" {
		args = append(args, "--model", model)
	}
	return args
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
	if e = s.start(); e != nil {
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
		scanner.Buffer(make([]byte, 4096), 32<<20)
		scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
			if n := bytes.IndexByte(data, '\n'); n >= 0 {
				return n + 1, data[:n], nil
			}
			if eof && len(data) > 0 {
				return len(data), data, nil
			}
			return 0, nil, nil
		})
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var data json.RawMessage
			var ended, failed bool
			var checkpointTimestamp int64
			if kind == "agent.raw" {
				var res reply
				if e := json.Unmarshal(line, &res); e != nil {
					bad <- e
					s.cmd.Process.Kill()
					return
				}
				if s.engine == "pi" && res.Type == "message_update" {
					data = compactPiMessageUpdate(line)
				} else {
					data = append(json.RawMessage(nil), line...)
				}
				if s.engine == "claude" && res.Type == "result" {
					s.mu.Lock()
					s.claudeBusy = false
					s.mu.Unlock()
				}
				ended = res.Type == "agent_end" || res.Type == "result"
				failed = (res.Type == "result" && res.IsError) || (res.Type == "response" && res.Command == "prompt" && !res.Success)
				if s.engine == "pi" && res.Type == "agent_end" {
					checkpointTimestamp = completedPiTurn(line)
				}
				if res.Type == "control_response" {
					res.Type = "response"
					res.ID = res.Response.ID
					res.Success = res.Response.Subtype == "success"
					res.Error = res.Response.Error
				}
				if res.Type == "response" {
					s.mu.Lock()
					ch := s.pending[res.ID]
					s.mu.Unlock()
					if ch != nil {
						select {
						case ch <- res:
						default:
							bad <- errors.New("duplicate RPC acknowledgement")
							s.cmd.Process.Kill()
							return
						}
					}
					if !(!res.Success && res.Command == "prompt") {
						continue
					}
				}
			} else {
				data, _ = json.Marshal(map[string]string{"text": string(line)})
			}
			s.events <- Event{Kind: kind, Data: data, TurnEnded: ended, TurnFailed: failed, CheckpointTimestamp: checkpointTimestamp}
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

func completedPiTurn(data []byte) int64 {
	var v struct {
		Messages []struct {
			Role, StopReason string
			Timestamp        int64
		}
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return 0
	}
	for i := len(v.Messages) - 1; i >= 0; i-- {
		msg := v.Messages[i]
		if msg.Role == "assistant" {
			if msg.StopReason == "stop" || msg.StopReason == "length" {
				return msg.Timestamp
			}
			break
		}
	}
	return 0
}
// compactPiMessageUpdate strips the redundant full accumulated "message" snapshot
// that Pi attaches to every token delta, cutting persisted event size by ~50-100x
// while preserving assistantMessageEvent and type verbatim.
func compactPiMessageUpdate(line []byte) json.RawMessage {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return append(json.RawMessage(nil), line...)
	}
	if _, hasMsg := raw["message"]; !hasMsg {
		return append(json.RawMessage(nil), line...)
	}
	if _, hasAME := raw["assistantMessageEvent"]; !hasAME {
		return append(json.RawMessage(nil), line...)
	}
	delete(raw, "message")
	trimmed, err := json.Marshal(raw)
	if err != nil {
		return append(json.RawMessage(nil), line...)
	}
	return trimmed
}

func (s *Session) write(v any) error { return s.writeWithin(v, time.Second) }
func (s *Session) writeWithin(v any, timeout time.Duration) error {
	s.writer.Lock()
	defer s.writer.Unlock()
	return s.writeLocked(v, timeout)
}
func (s *Session) writeLocked(v any, timeout time.Duration) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	if f, ok := s.input.(interface{ SetWriteDeadline(time.Time) error }); ok {
		if e = f.SetWriteDeadline(time.Now().Add(timeout)); e != nil {
			return e
		}
	}
	_, e = s.input.Write(append(b, '\n'))
	return e
}
func (s *Session) send(kind, text string) error { return s.sendWithin(kind, text, time.Second) }
func (s *Session) Diagnostic(text string) error { return s.sendWithin("steer", text, 5*time.Second) }
func (s *Session) sendWithin(kind, text string, timeout time.Duration) error {
	if s.engine == "pi" {
		return s.writeWithin(map[string]string{"type": kind, "message": text}, timeout)
	}
	s.mu.Lock()
	s.claudeBusy = true
	s.mu.Unlock()
	return s.writeWithin(claudeUser(text), timeout)
}
func claudeUser(text string) any {
	return map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": text}}
}
func (s *Session) Prompt(text string) error { return s.send("prompt", text) }
func (s *Session) Steer(text string) error {
	if s.engine == "pi" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.rpcAny(ctx, "steer", map[string]any{"message": text}, 5*time.Second)
		return err
	}
	return s.send("steer", text)
}
func (s *Session) FollowUp(text string) error {
	if s.engine == "pi" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := s.rpcAny(ctx, "follow_up", map[string]any{"message": text}, 5*time.Second)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.follow) >= 64 || s.followBytes+len(text) > 2<<20 {
		return errors.New("follow-up queue is full")
	}
	s.follow = append(s.follow, text)
	s.followBytes += len(text)
	return nil
}
func (s *Session) HasFollowUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.follow) != 0
}
func (s *Session) NextFollowUp() (bool, error) {
	s.writer.Lock()
	defer s.writer.Unlock()
	s.mu.Lock()
	if len(s.follow) == 0 {
		s.mu.Unlock()
		return false, nil
	}
	text := s.follow[0]
	s.follow[0] = ""
	s.follow = s.follow[1:]
	s.followBytes -= len(text)
	s.claudeBusy = true
	s.mu.Unlock()
	return true, s.writeLocked(claudeUser(text), time.Second)
}
func (s *Session) rpc(ctx context.Context, kind string, fields map[string]string) (json.RawMessage, error) {
	anyFields := make(map[string]any, len(fields)+2)
	for k, v := range fields {
		anyFields[k] = v
	}
	return s.rpcAny(ctx, kind, anyFields, time.Second)
}

func (s *Session) rpcAny(ctx context.Context, kind string, fields map[string]any, writeTimeout time.Duration) (json.RawMessage, error) {
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("ctl-%d", s.seq)
	ch := make(chan reply, 1)
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.pending, id); s.mu.Unlock() }()
	if fields == nil {
		fields = map[string]any{}
	}
	fields["id"] = id
	fields["type"] = kind
	payload := any(fields)
	if s.engine == "claude" {
		payload = map[string]any{"type": "control_request", "request_id": id, "request": map[string]string{"subtype": kind}}
	}
	if e := s.writeWithin(payload, writeTimeout); e != nil {
		return nil, e
	}
	select {
	case res := <-ch:
		if !res.Success {
			return nil, fmt.Errorf("%s %s: %s", s.engine, kind, res.Error)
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
		s.mu.Lock()
		s.follow = nil
		s.followBytes = 0
		s.mu.Unlock()
		_, e := s.rpc(ctx, "interrupt", nil)
		return e
	}
	// abort_bash is best-effort: when Pi is thinking or streaming without an active
	// bash tool call, Pi returns an error for abort_bash which must not fail Abort.
	bash := make(chan struct{})
	go func() {
		defer close(bash)
		bashCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		defer cancel()
		_, _ = s.rpc(bashCtx, "abort_bash", nil)
	}()
	_, e := s.rpc(ctx, "abort", nil)
	select {
	case <-bash:
	case <-ctx.Done():
	}
	return e
}

type CompactResult struct {
	Summary          string `json:"summary,omitempty"`
	FirstKeptEntryID string `json:"firstKeptEntryId,omitempty"`
	TokensBefore     int64  `json:"tokensBefore,omitempty"`
}

func (s *Session) Compact(ctx context.Context, instructions string) (CompactResult, error) {
	var out CompactResult
	if s.engine != "pi" {
		return out, errors.New("context compaction requires Pi")
	}
	fields := map[string]any{}
	if instructions != "" {
		fields["customInstructions"] = instructions
	}
	data, err := s.rpcAny(ctx, "compact", fields, 5*time.Second)
	if err != nil {
		return out, err
	}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &out)
	}
	return out, nil
}
func (s *Session) SessionPath(ctx context.Context) (string, error) {
	st, e := s.piState(ctx)
	if e != nil {
		return "", e
	}
	if st.SessionFile == "" {
		return "", errors.New("Pi has no persisted session file")
	}
	return st.SessionFile, nil
}

type piState struct {
	SessionFile         string
	IsStreaming         *bool
	IsCompacting        bool
	PendingMessageCount *int
}

func (st piState) quiescent() bool {
	return st.IsStreaming != nil && !*st.IsStreaming && !st.IsCompacting && st.PendingMessageCount != nil && *st.PendingMessageCount == 0
}

func (s *Session) piState(ctx context.Context) (piState, error) {
	var st piState
	if s.engine != "pi" {
		return st, errors.New("memory checkpoint requires Pi")
	}
	data, e := s.rpc(ctx, "get_state", nil)
	if e != nil {
		return st, e
	}
	e = json.Unmarshal(data, &st)
	return st, e
}

var ErrSessionBusy = errors.New("Pi is still streaming, compacting, or processing queued messages")

func (s *Session) CheckpointPath(ctx context.Context) (string, error) {
	st, e := s.piState(ctx)
	if e != nil {
		return "", e
	}
	if !st.quiescent() {
		return "", ErrSessionBusy
	}
	if st.SessionFile == "" {
		return "", errors.New("Pi has no persisted session file")
	}
	return st.SessionFile, nil
}
func (s *Session) Switch(ctx context.Context, path string) error {
	return s.moveSession(ctx, "switch_session", map[string]string{"sessionPath": path})
}
func (s *Session) ExportHTML(ctx context.Context, path string) error {
	data, err := s.rpc(ctx, "export_html", map[string]string{"outputPath": path})
	if err != nil {
		return err
	}
	var result struct{ Path string }
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if result.Path != path {
		return errors.New("Pi exported an unexpected session path")
	}
	return nil
}

func (s *Session) Clone(ctx context.Context) error {
	return s.moveSession(ctx, "clone", nil)
}
func (s *Session) moveSession(ctx context.Context, command string, fields map[string]string) error {
	data, e := s.rpc(ctx, command, fields)
	if e != nil {
		return e
	}
	var result struct{ Cancelled bool }
	if e = json.Unmarshal(data, &result); e != nil {
		return e
	}
	if result.Cancelled {
		return fmt.Errorf("Pi cancelled %s", command)
	}
	return nil
}

func (s *Session) Quiescent(ctx context.Context) bool {
	if s.engine == "claude" {
		select {
		case <-s.done:
			return false
		default:
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.claudeBusy && len(s.follow) == 0
	}
	st, e := s.piState(ctx)
	return e == nil && st.quiescent()
}

func (s *Session) SetThinkingLevel(ctx context.Context, level string) error {
	if s.engine != "pi" {
		return errors.New("live thinking level requires Pi")
	}
	_, err := s.rpc(ctx, "set_thinking_level", map[string]string{"level": level})
	return err
}

type Image struct {
	Type string `json:"type"`
	Data string `json:"data"`
	MIME string `json:"mimeType"`
}

func (s *Session) SendImages(kind, text string, images []Image) error {
	if s.engine != "pi" {
		return errors.New("image attachments require a Pi session")
	}
	if kind == "follow-up" {
		kind = "follow_up"
	}
	if kind == "steer" || kind == "follow_up" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, err := s.rpcAny(ctx, kind, map[string]any{"message": text, "images": images}, 15*time.Second)
		return err
	}
	return s.writeWithin(map[string]any{"type": kind, "message": text, "images": images}, 15*time.Second)
}
