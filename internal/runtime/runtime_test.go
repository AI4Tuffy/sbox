package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMissingCrunNeverStartsHostCommand(t *testing.T) {
	manager := New(Config{Crun: filepath.Join(t.TempDir(), "crun")})
	node, err := manager.Start(t.Context(), NodeSpec{TaskID: "task", Name: "test", Level: "L1"})
	if node != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("node=%v error=%v", node, err)
	}
	if _, err := manager.AgentCommand(t.Context(), AgentSpec{TaskID: "task", Argv: []string{"/bin/true"}}); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

func TestExecutionResponse(t *testing.T) {
	node := &Node{transport: func(_ context.Context) (net.Conn, error) {
		local, guest := net.Pipe()
		go func() {
			defer guest.Close()
			line, err := bufio.NewReader(guest).ReadBytes('\n')
			if err != nil {
				return
			}
			var req request
			if err := json.Unmarshal(line, &req); err != nil || req.Op != "exec" || req.ID != "id" || req.Argv[1] != "🧪" || req.TimeoutMS != 1000 {
				return
			}
			fmt.Fprintln(guest, `{"ok":true,"id":"id","exit_code":7,"bytes":8,"tail_offset":8,"head":"fixture!"}`)
		}()
		return local, nil
	}}
	result, err := node.Exec(t.Context(), "id", []string{"fixture", "🧪"}, time.Second)
	if err != nil || result.ExitCode != 7 || result.Head != "fixture!" {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

func TestTerminalPreservesBytesAfterAcknowledgement(t *testing.T) {
	node := &Node{transport: func(_ context.Context) (net.Conn, error) {
		local, guest := net.Pipe()
		go func() {
			defer guest.Close()
			wire := bufio.NewReader(guest)
			if _, err := wire.ReadString('\n'); err != nil {
				return
			}
			if _, err := io.WriteString(guest, "{\"ok\":true}\n\x1b[2J\x00"); err != nil {
				return
			}
			line, err := wire.ReadString('\n')
			if err == nil {
				io.WriteString(guest, line)
			}
		}()
		return local, nil
	}}
	stream, err := node.Terminal(t.Context(), "pty")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	control := make([]byte, 5)
	if _, err := io.ReadFull(stream, control); err != nil || string(control) != "\x1b[2J\x00" {
		t.Fatalf("terminal bytes %q, %v", control, err)
	}
	if _, err := stream.Write([]byte("whoami\n")); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(stream)
	if err != nil || string(response) != "whoami\n" {
		t.Fatalf("terminal response %q, %v", response, err)
	}
}

func TestSerialBoundedReplay(t *testing.T) {
	node := &Node{done: make(chan struct{})}
	for i := 0; i < 201; i++ {
		fmt.Fprintf(&node.diagnostics, "line %d\n", i)
	}
	serial := node.Serial(t.Context())
	if replay := strings.Split(strings.TrimSuffix(string(<-serial), "\r\n"), "\r\n"); len(replay) != 200 || replay[0] != "line 1" || replay[199] != "line 200" {
		t.Fatalf("unexpected replay length %d", len(replay))
	}
	fmt.Fprint(&node.diagnostics, "\x00\x1b[2J")
	if string(<-serial) != "\x00\x1b[2J" {
		t.Fatal("binary console bytes changed")
	}
	close(node.done)
	select {
	case _, open := <-serial:
		if open {
			t.Fatal("serial stream stayed open")
		}
	case <-time.After(time.Second):
		t.Fatal("serial stream did not end")
	}
}

func TestSerialPanicBeyondReplayLimit(t *testing.T) {
	var l lines
	l.Write([]byte(strings.Repeat("x", 65536) + "Ker"))
	l.Write([]byte("nel pan"))
	l.Write([]byte("ic - not syncing"))
	if !l.panicked {
		t.Fatal("split panic after a truncated line went unreported")
	}
	l.Write([]byte("\r\n"))
	first := l.list()
	for range 201 {
		l.Write([]byte("ok\n"))
	}
	if len(first) != 1 || len(first[0]) != 4096 || !l.panicked {
		t.Fatal("captured diagnostics changed during ring reuse")
	}
}

func TestL3SplitKernelDiagnostics(t *testing.T) {
	for _, marker := range fatalMarkers {
		for split := 1; split < len(marker); split++ {
			seen := make(chan string, 1)
			l := lines{l3: true, onPanic: func(reason string) { seen <- reason }}
			l.Write([]byte(marker[:split]))
			l.Write([]byte(marker[split:]))
			select {
			case got := <-seen:
				if got != marker {
					t.Fatal(got)
				}
			case <-time.After(time.Second):
				t.Fatal(marker, split)
			}
		}
	}
}
