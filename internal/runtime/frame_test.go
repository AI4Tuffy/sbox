package runtime

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestGuestReplyFrameLimit(t *testing.T) {
	for _, n := range []int{16, 511, 512, 513, 4096, maxGuestResponse, maxGuestResponse + 1} {
		frame := bytes.Repeat([]byte{'x'}, n)
		frame[n-1] = '\n'
		got, err := guestLine(bytes.NewReader(frame))
		if n <= maxGuestResponse {
			if err != nil || !bytes.Equal(got, frame) {
				t.Fatalf("length %d: %v", n, err)
			}
		} else if err == nil {
			t.Fatal("oversize reply accepted")
		}
	}
	if _, e := guestLine(bytes.NewReader(bytes.Repeat([]byte{'x'}, 2000))); !errors.Is(e, io.EOF) {
		t.Fatal(e)
	}
}
