//go:build !linux && !darwin && !freebsd

package ws

func newPoller() (poller, error) {
	return nil, nil
}
