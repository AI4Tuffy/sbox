package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestAgentPipeHelper(t *testing.T) {
	if os.Getenv("SBOX_TEST_RPC") != "1" {
		return
	}
	dec := json.NewDecoder(os.Stdin)
	for {
		var m map[string]string
		if dec.Decode(&m) != nil {
			os.Exit(0)
		}
		if m["type"] == "prompt" {
			fmt.Fprintln(os.Stdout, `{"type":"message","text":"x y"}`)
			fmt.Fprintln(os.Stderr, "fixture stderr")
		} else {
			b, _ := json.Marshal(map[string]any{"type": "response", "id": m["id"], "success": true, "data": map[string]string{"sessionFile": "/workspace/.sbox/sessions/current.jsonl"}})
			fmt.Fprintln(os.Stdout, string(b))
		}
	}
}
func TestRPCUsesLFAndDrainsBothPipes(t *testing.T) {
	ctx, end := context.WithTimeout(context.Background(), 4*time.Second)
	defer end()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentPipeHelper$")
	cmd.Env = append(os.Environ(), "SBOX_TEST_RPC=1")
	s := New(cmd, "pi")
	if e := s.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() {
		end()
		for range s.Events() {
		}
		s.Err()
	}()
	if e := s.Prompt("a\nb"); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		select {
		case ev := <-s.Events():
			if !strings.Contains(string(ev.Data), "fixture stderr") && !strings.Contains(string(ev.Data), "x y") {
				t.Fatal(string(ev.Data))
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if path, e := s.SessionPath(ctx); e != nil || !strings.HasSuffix(path, ".jsonl") {
		t.Fatal(path, e)
	}
	if e := s.Abort(ctx); e != nil {
		t.Fatal(e)
	}
}

func TestClaudeInterruptDiscardsOnlyUnsentFollowUps(t *testing.T) {
	input, output := io.Pipe()
	defer input.Close()
	defer output.Close()
	s := &Session{engine: "claude", input: output, pending: map[string]chan reply{}, done: make(chan struct{})}
	for _, text := range []string{"admitted", "queued"} {
		if e := s.FollowUp(text); e != nil {
			t.Fatal(e)
		}
	}
	dispatched := make(chan error, 1)
	go func() {
		sent, err := s.NextFollowUp()
		if !sent && err == nil {
			err = fmt.Errorf("admitted message disappeared")
		}
		dispatched <- err
	}()
	dec := json.NewDecoder(input)
	var message struct{ Message struct{ Content string } }
	if err := dec.Decode(&message); err != nil || message.Message.Content != "admitted" {
		t.Fatal(message, err)
	}
	if err := <-dispatched; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	aborted := make(chan error, 1)
	go func() { aborted <- s.Abort(ctx) }()
	var interrupt map[string]any
	if err := dec.Decode(&interrupt); err != nil {
		t.Fatal(err)
	}
	id, ok := interrupt["request_id"].(string)
	if !ok || id == "" {
		t.Fatal(interrupt)
	}
	s.mu.Lock()
	ch := s.pending[id]
	s.mu.Unlock()
	ch <- reply{Success: true}
	if err := <-aborted; err != nil {
		t.Fatal(err)
	}
	if s.HasFollowUp() {
		t.Fatal("aborted queue still has a pending command")
	}
	if sent, err := s.NextFollowUp(); sent || err != nil {
		t.Fatalf("dispatch after abort: sent=%v err=%v", sent, err)
	}
}
