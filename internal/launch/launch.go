// Package launch keeps the Linux parent thread of supervised children alive.
package launch

import (
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
)

type request struct {
	cmd    *exec.Cmd
	result chan error
}

// Linux ties Pdeathsig to the creating thread. Pin one parent thread for all
// such processes. Waiting on a child does not need its own operating system thread.
var parent = sync.OnceValue(func() chan request {
	requests := make(chan request)
	go func() {
		runtime.LockOSThread()
		for req := range requests {
			req.result <- req.cmd.Start()
		}
	}()
	return requests
})

func Start(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig == 0 {
		return cmd.Start()
	}
	done := make(chan error, 1)
	parent() <- request{cmd, done}
	return <-done
}

// Command creates the process in its final cgroup before exec. The cgroup
// descriptor is opened only during Start and is never passed to the child.
type Command struct {
	Cmd   *exec.Cmd
	Group string
}

func (c Command) Start() error {
	if c.Group == "" {
		return Start(c.Cmd)
	}
	dir, err := os.Open(c.Group)
	if err != nil {
		return err
	}
	defer dir.Close()
	attr := syscall.SysProcAttr{}
	if c.Cmd.SysProcAttr != nil {
		attr = *c.Cmd.SysProcAttr
	}
	attr.UseCgroupFD, attr.CgroupFD, attr.Pdeathsig = true, int(dir.Fd()), syscall.SIGKILL
	c.Cmd.SysProcAttr = &attr
	return Start(c.Cmd)
}
