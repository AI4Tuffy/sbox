package runtime

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Usage struct{ CPUMicros, Memory, Limit int64 }

func (n *Node) Usage() (Usage, bool) {
	var u Usage
	read := func(file string) (int64, error) {
		b, e := os.ReadFile(filepath.Join(n.group, file))
		if e != nil {
			return 0, e
		}
		return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	var e error
	if u.Memory, e = read("memory.current"); e != nil {
		return u, false
	}
	if u.Limit, e = read("memory.max"); e != nil {
		return u, false
	}
	b, e := os.ReadFile(filepath.Join(n.group, "cpu.stat"))
	if e != nil {
		return u, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "usage_usec" {
			u.CPUMicros, e = strconv.ParseInt(f[1], 10, 64)
			return u, e == nil
		}
	}
	return u, false
}
