//go:build !linux && !darwin && !freebsd

package ws

import (
	"errors"
	"io"
	"net"
)

var errUnsupportedPoller = errors.New("ws: native poller unavailable on this platform")

func makeWakePipe() (int, int, error) {
	return -1, -1, errUnsupportedPoller
}

func closeFD(_ int) {}

func extractSocketFD(_ net.Conn) int {
	return -1
}

func readFD(_ int, _ []byte) (int, bool, error) {
	return 0, false, io.EOF
}

func writeFD(_ int, _ []byte) (int, bool, error) {
	return 0, false, io.EOF
}
