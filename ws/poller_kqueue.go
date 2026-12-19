//go:build darwin || freebsd

package ws

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

type kqueuePoller struct {
	kq     int
	mu     sync.Mutex
	closed bool
	raw    []unix.Kevent_t
}

func newPoller() (poller, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	return &kqueuePoller{
		kq:  kq,
		raw: make([]unix.Kevent_t, 256),
	}, nil
}

func (p *kqueuePoller) AddRead(fd int) error {
	return p.ArmRead(fd)
}

func (p *kqueuePoller) ArmRead(fd int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return unix.EBADF
	}
	ev := []unix.Kevent_t{{
		Ident:  uint64(fd),
		Filter: unix.EVFILT_READ,
		Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_ONESHOT,
	}}
	_, err := unix.Kevent(p.kq, ev, nil, nil)
	return err
}

func (p *kqueuePoller) ArmWrite(fd int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return unix.EBADF
	}
	ev := []unix.Kevent_t{{
		Ident:  uint64(fd),
		Filter: unix.EVFILT_WRITE,
		Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_ONESHOT,
	}}
	_, err := unix.Kevent(p.kq, ev, nil, nil)
	return err
}

func (p *kqueuePoller) Remove(fd int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	ev := []unix.Kevent_t{
		{Ident: uint64(fd), Filter: unix.EVFILT_READ, Flags: unix.EV_DELETE},
		{Ident: uint64(fd), Filter: unix.EVFILT_WRITE, Flags: unix.EV_DELETE},
	}
	_, _ = unix.Kevent(p.kq, ev, nil, nil)
}

func (p *kqueuePoller) Wait(events []pollEvent, timeoutMs int) (int, error) {
	if len(p.raw) < len(events) {
		p.raw = make([]unix.Kevent_t, len(events))
	}
	var ts *unix.Timespec
	if timeoutMs >= 0 {
		t := unix.NsecToTimespec(int64(timeoutMs) * 1_000_000)
		ts = &t
	}
	for {
		n, err := unix.Kevent(p.kq, nil, p.raw[:len(events)], ts)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		for i := 0; i < n; i++ {
			ev := p.raw[i]
			var flags uint8
			switch ev.Filter {
			case unix.EVFILT_READ:
				flags |= evRead
			case unix.EVFILT_WRITE:
				flags |= evWrite
			}
			if (ev.Flags & (unix.EV_EOF | unix.EV_ERROR)) != 0 {
				flags |= evErr
			}
			events[i] = pollEvent{fd: int(ev.Ident), flags: flags}
		}
		return n, nil
	}
}

func (p *kqueuePoller) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	return unix.Close(p.kq)
}
