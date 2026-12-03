package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUsageReadsLiveCountersAndStops(t *testing.T) {
	n := &Node{group: t.TempDir()}
	for name, value := range map[string]string{"cpu.stat": "user_usec 3\nusage_usec 91\n", "memory.current": "517", "memory.max": "991"} {
		if err := os.WriteFile(filepath.Join(n.group, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	numbers, ok := n.Usage()
	if !ok || numbers != (Usage{91, 517, 991}) {
		t.Fatal(numbers, ok)
	}
	if err := os.WriteFile(filepath.Join(n.group, "memory.max"), []byte("125"), 0600); err != nil {
		t.Fatal(err)
	}
	if u, ok := n.Usage(); !ok || u.Limit != 125 {
		t.Fatal(u, ok)
	}
	n.meter.close()
	if _, ok := n.Usage(); ok {
		t.Fatal("sampled a retired node")
	}
}
