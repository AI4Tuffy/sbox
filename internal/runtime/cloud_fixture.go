//go:build sbox_cloud && linux

package runtime

import (
	"context"
	"net"
	"os"
	"syscall"
)

// QualificationNode connects the production guest protocol to an inherited
// test descriptor. Normal builds contain no fixture constructor or listener.
func QualificationNode(gate *os.File) *Node {
	return &Node{done: make(chan struct{}), transport: func(ctx context.Context) (net.Conn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		local := os.NewFile(uintptr(pair[0]), "cloud-guest")
		defer local.Close()
		defer syscall.Close(pair[1])
		if err := syscall.Sendmsg(int(gate.Fd()), []byte{1}, syscall.UnixRights(pair[1]), nil, 0); err != nil {
			return nil, err
		}
		return net.FileConn(local)
	}}
}
