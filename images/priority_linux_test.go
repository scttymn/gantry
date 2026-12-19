package images

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

func niceAsCanBe() bool {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return false
	}
	for _, task := range tasks {
		tid, err := strconv.Atoi(task.Name())
		if err != nil {
			return false
		}
		p, err := syscall.Getpriority(syscall.PRIO_PROCESS, tid)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil || p != 1 {
			return false
		}
	}
	return len(tasks) > 0
}
