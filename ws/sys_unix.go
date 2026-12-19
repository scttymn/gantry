//go:build linux || darwin || freebsd

package ws

import (
	"errors"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

func makeWakePipe() (int, int, error) {
	var fds [2]int
	if err := unix.Pipe(fds[:]); err != nil {
		return -1, -1, err
	}
	_ = unix.SetNonblock(fds[0], true)
	_ = unix.SetNonblock(fds[1], true)
	return fds[0], fds[1], nil
}

func closeFD(fd int) {
	if fd >= 0 {
		_ = unix.Close(fd)
	}
}

func extractSocketFD(conn net.Conn) int {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return -1
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return -1
	}
	fd := -1
	ctrlErr := rc.Control(func(u uintptr) {
		candidate := int(u)
		if _, err := unix.GetsockoptInt(candidate, unix.SOL_SOCKET, unix.SO_TYPE); err == nil {
			if err := unix.SetNonblock(candidate, true); err == nil {
				fd = candidate
			}
		}
	})
	if ctrlErr != nil {
		return -1
	}
	return fd
}

func readFD(fd int, buf []byte) (int, bool, error) {
	n, err := unix.Read(fd, buf)
	if n < 0 {
		n = 0
	}
	if err != nil && (errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)) {
		return n, true, nil
	}
	return n, false, err
}

func writeFD(fd int, buf []byte) (int, bool, error) {
	n, err := unix.Write(fd, buf)
	if n < 0 {
		n = 0
	}
	if err != nil && (errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK)) {
		return n, true, nil
	}
	return n, false, err
}
