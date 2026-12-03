package runtime

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func BenchmarkSerialCapture(b *testing.B) {
	for _, name := range []string{"command-lines", "long-line"} {
		b.Run(name, func(b *testing.B) {
			var logs lines
			data := bytes.Repeat([]byte(strings.Repeat("x", 511)+"\n"), 128)
			if name == "long-line" {
				data = bytes.Repeat([]byte{'x'}, 65536)
				data[len(data)-1] = '\n'
			}
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				logs.Write(data)
			}
		})
	}
}

func BenchmarkGuestHeartbeat(b *testing.B) {
	n := &Node{transport: func(_ context.Context) (net.Conn, error) {
		host, guest := net.Pipe()
		go func() {
			defer guest.Close()
			if _, err := bufio.NewReader(guest).ReadBytes('\n'); err == nil {
				io.WriteString(guest, "{\"ok\":true}\n")
			}
		}()
		return host, nil
	}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := n.request(b.Context(), request{Op: "ping"}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNodePSS(b *testing.B) {
	// A real procfs rollup behind a cgroup layout with the usual controller
	// pseudo-files. Keep the same PID and directory contents for both revisions.
	group := b.TempDir()
	for i := range 96 {
		if err := os.WriteFile(filepath.Join(group, fmt.Sprintf("counter.%d", i)), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	for name, data := range map[string]string{"cgroup.procs": strconv.Itoa(os.Getpid()) + "\n", "cgroup.stat": "nr_descendants 0\nnr_dying_descendants 0\n"} {
		if err := os.WriteFile(filepath.Join(group, name), []byte(data), 0600); err != nil {
			b.Fatal(err)
		}
	}
	n := &Node{group: group}
	b.ReportAllocs()
	for b.Loop() {
		if pss := n.PSS(); pss == nil || *pss <= 0 {
			b.Fatal("missing process PSS")
		}
	}
}
