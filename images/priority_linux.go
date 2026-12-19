package images

import (
	"os/exec"
	"runtime"
	"syscall"
)

func startLowered(cmd *exec.Cmd) error {
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 19)
		started <- cmd.Start()
	}()
	return <-started
}
