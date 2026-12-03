package runtime

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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

func TestCandidatePanicSurvivesConsoleRotation(t *testing.T) {
	var log candidateLog
	log.Write([]byte("Kernel panic - not syncing: test fixture\n"))
	log.Write(bytes.Repeat([]byte("shutdown\n"), 201))
	if err := log.check(false); err == nil {
		t.Fatal("lost the fatal state after console rotation")
	}
}

func TestGroupPIDsIncludesNestedFilesystemWorkers(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "vm")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"cgroup.stat": "nr_descendants 1\n", "cgroup.procs": "51\n", "vm/cgroup.stat": "nr_descendants 0\n", "vm/cgroup.procs": "52\n53\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	found, err := groupPIDs(root)
	if err != nil || !slices.Equal(found, []string{"51", "52", "53"}) {
		t.Fatal(found, err)
	}
}
