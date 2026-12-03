package runtime

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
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
