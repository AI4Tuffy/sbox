package agent

import (
	"context"
	"encoding/json"
	"fmt"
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
