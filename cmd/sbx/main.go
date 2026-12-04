// sbx deliberately avoids net/http to keep the task-local CLI small. Its
// only transport is the task-scoped Unix socket bound into the Agent Box.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

func run(args []string) (int, error) {
	method, path, body := "GET", "/status", []byte(nil)
	var timeout int64
	if len(args) >= 3 && args[0] == "exec" && args[1] == "--timeout" {
		d, err := time.ParseDuration(args[2])
		if err != nil || d < time.Millisecond || d > 24*time.Hour {
			return 2, errors.New("timeout must be 1ms to 24h")
		}
		timeout = d.Milliseconds()
		args = append([]string{"exec"}, args[3:]...)
	}
	workMethod, workPath, workBody, err := workerArgs(args)
	if err == nil && len(args) > 0 && args[0] == "task" {
		workMethod, workPath, workBody, err = taskArgs(args)
	}
	if err != nil {
		return 2, err
	}
	switch {
	case workPath != "":
		method, path, body = workMethod, workPath, workBody
	case len(args) == 1 && args[0] == "status":
	case len(args) >= 4 && args[0] == "exec" && args[2] == "--":
		method, path = "POST", "/exec"
		var e error
		body, e = json.Marshal(map[string]any{"node": args[1], "argv": args[3:], "timeout_ms": timeout})
		if e != nil {
			return 1, e
		}
	default:
		return 2, errors.New("usage: sbx status | sbx exec [--timeout DURATION] NODE -- PROGRAM [ARG...]")
	}
	sock := os.Getenv("SBOX_CONTROL_SOCKET")
	if sock == "" {
		sock = "/run/sbox/control.sock"
	}
	c, e := net.Dial("unix", sock)
	if e != nil {
		return 1, e
	}
	defer c.Close()
	// HTTP/1.0 asks the server to close instead of chunking the short result.
	if _, e = fmt.Fprintf(c, "%s %s HTTP/1.0\r\nHost: sbox\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", method, path, len(body)); e != nil {
		return 1, e
	}
	if _, e = c.Write(body); e != nil {
		return 1, e
	}
	rd := bufio.NewReader(c)
	line, e := rd.ReadString('\n')
	if e != nil {
		return 1, e
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 1, errors.New("invalid daemon response")
	}
	status, e := strconv.Atoi(fields[1])
	if e != nil {
		return 1, e
	}
	for {
		line, e = rd.ReadString('\n')
		if e != nil {
			return 1, e
		}
		if line == "\r\n" {
			break
		}
	}
	b, e := io.ReadAll(io.LimitReader(rd, 512<<10))
	if e != nil {
		return 1, e
	}
	if status >= 300 {
		return 1, fmt.Errorf("daemon %d: %s", status, b)
	}
	if path != "/exec" {
		_, e = os.Stdout.Write(b)
		return 0, e
	}
	var v struct {
		ExitCode     int `json:"exit_code"`
		Head, Tail   string
		TimedOut     bool `json:"timed_out"`
		Cancelled    bool `json:"cancelled"`
		LogTruncated bool `json:"log_truncated"`
		Truncated    bool
		LogPath      string `json:"log_path"`
		TailOffset   int64  `json:"tail_offset"`
	}
	if e = json.Unmarshal(b, &v); e != nil {
		return 1, e
	}
	if v.TimedOut {
		fmt.Fprintln(os.Stderr, "timed_out=true")
	}
	if v.Cancelled {
		fmt.Fprintln(os.Stderr, "cancelled=true")
	}
	fmt.Print(v.Head)
	if v.Truncated {
		fmt.Printf("\n[tail at byte %d]\n", v.TailOffset)
	}
	fmt.Print(v.Tail)
	if v.LogTruncated {
		fmt.Fprintf(os.Stderr, "\nSaved log prefix (64 MiB): %s\n", v.LogPath)
	} else if v.Truncated {
		fmt.Fprintf(os.Stderr, "\nFull log: %s\n", v.LogPath)
	}
	return v.ExitCode, nil
}
func main() {
	n, e := run(os.Args[1:])
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
	}
	os.Exit(n)
}
