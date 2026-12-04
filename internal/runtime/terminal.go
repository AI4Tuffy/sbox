package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"
)

type terminalConn struct {
	net.Conn
	reader *bufio.Reader
	stop   func() bool
}

func (t *terminalConn) Read(p []byte) (int, error) { return t.reader.Read(p) }
func (t *terminalConn) Close() error               { t.stop(); return t.Conn.Close() }

// Terminal opens a binary PTY session inside the node. Close the stream to reap
// the terminal session, or pass its ID to Cancel for an acknowledged interrupt.
func (n *Node) ResizeTerminal(ctx context.Context, id string, cols, rows uint16) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := n.request(ctx, request{Op: "resize", ID: id, Cols: cols, Rows: rows})
	return err
}

func (n *Node) Terminal(ctx context.Context, id string) (net.Conn, error) {
	if !validID(id) {
		return nil, errors.New("invalid terminal ID")
	}
	if !n.transition.TryRLock() {
		return nil, errors.New("node is changing its snapshot state")
	}
	defer n.transition.RUnlock()
	setup, end := context.WithTimeout(ctx, 5*time.Second)
	defer end()
	conn, err := n.transport(setup)
	if err != nil {
		return nil, err
	}
	terminal := &terminalConn{Conn: conn, reader: bufio.NewReaderSize(conn, 4096), stop: context.AfterFunc(ctx, func() { conn.Close() })}
	ok := false
	defer func() {
		if !ok {
			terminal.Close()
		}
	}()
	deadline, _ := setup.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	data, err := json.Marshal(request{Op: "term", ID: n.guestJobID(id)})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return nil, err
	}
	line, err := terminal.reader.ReadSlice('\n')
	if err != nil {
		return nil, err
	}
	var response Result
	if err := json.Unmarshal(line, &response); err != nil {
		return nil, err
	}
	if !response.OK {
		if response.Error == "" {
			return nil, errors.New("guest rejected the terminal request")
		}
		return nil, errors.New(response.Error)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	ok = true
	return terminal, nil
}

// Serial replays the bounded diagnostic tail and continues with binary
// console batches. A subscriber that falls behind can reconnect to replay.
func (n *Node) Serial(ctx context.Context) <-chan []byte {
	return n.diagnostics.subscribe(ctx, n.done)
}
