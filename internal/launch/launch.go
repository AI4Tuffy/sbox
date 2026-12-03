// Package launch keeps the Linux parent thread of supervised children alive.
package launch

import (
	"os/exec"
	"runtime"
	"sync"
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
