//go:build !linux

package ws

func newPoller() (poller, error) {
	return nil, nil
}
