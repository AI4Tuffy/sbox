package runtime

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

type Usage struct{ CPUMicros, Memory, Limit int64 }

// Hold descriptors for the lifetime of this cgroup, not individual samples.
// Every pread obtains the current kernel value, including externally changed limits.
type usageMeter struct {
	mu     sync.Mutex
	files  [3]*os.File
	buffer [512]byte
	closed bool
}

func (s *usageMeter) release() {
	for i, f := range s.files {
		if f != nil {
			f.Close()
			s.files[i] = nil
		}
	}
}

func (s *usageMeter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.release()
}

func (n *Node) Usage() (Usage, bool) {
	s := &n.meter
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Usage{}, false
	}
	if s.files[0] == nil {
		for i, name := range [...]string{"cpu.stat", "memory.current", "memory.max"} {
			f, err := os.Open(filepath.Join(n.group, name))
			if err != nil {
				s.release()
				return Usage{}, false
			}
			s.files[i] = f
		}
	}
	var sample Usage
	buf := s.buffer[:]
	for i, dst := range [...]*int64{&sample.CPUMicros, &sample.Memory, &sample.Limit} {
		size, err := s.files[i].ReadAt(buf[:], 0)
		if err != nil && err != io.EOF {
			s.release()
			return Usage{}, false
		}
		data := bytes.TrimSpace(buf[:size])
		if i == 0 {
			// Split on field boundaries so user_usec cannot match usage_usec.
			found := false
			for line := range bytes.Lines(data) {
				if value, ok := bytes.CutPrefix(line, []byte("usage_usec ")); ok {
					data = bytes.TrimSpace(value)
					found = true
					break
				}
			}
			if !found {
				return Usage{}, false
			}
		}
		value, err := strconv.ParseInt(string(data), 10, 64)
		if err != nil || value < 0 {
			return Usage{}, false
		}
		*dst = value
	}
	return sample, true
}
