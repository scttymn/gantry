//go:build linux

package ws

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

type epollPoller struct {
	epfd   int
	mu     sync.Mutex
	closed bool
	armed  map[int]uint32
	raw    []unix.EpollEvent
}

func newPoller() (poller, error) {
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &epollPoller{
		epfd:  epfd,
		armed: make(map[int]uint32),
		raw:   make([]unix.EpollEvent, 256),
	}, nil
}

func (p *epollPoller) AddRead(fd int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return unix.EBADF
	}
	mask := uint32(unix.EPOLLIN | unix.EPOLLRDHUP | unix.EPOLLONESHOT)
	p.armed[fd] = mask
	ev := unix.EpollEvent{Events: mask, Fd: int32(fd)}
	err := unix.EpollCtl(p.epfd, unix.EPOLL_CTL_ADD, fd, &ev)
	if err != nil {
		delete(p.armed, fd)
	}
	return err
}

func (p *epollPoller) ArmRead(fd int) error {
	return p.arm(fd, unix.EPOLLIN|unix.EPOLLRDHUP)
}

func (p *epollPoller) ArmWrite(fd int) error {
	return p.arm(fd, unix.EPOLLOUT)
}

func (p *epollPoller) arm(fd int, bits uint32) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return unix.EBADF
	}
	cur, ok := p.armed[fd]
	if !ok {
		return unix.ENOENT
	}
	next := cur | bits | unix.EPOLLONESHOT
	p.armed[fd] = next
	ev := unix.EpollEvent{Events: next, Fd: int32(fd)}
	return unix.EpollCtl(p.epfd, unix.EPOLL_CTL_MOD, fd, &ev)
}

func (p *epollPoller) Remove(fd int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	delete(p.armed, fd)
	_ = unix.EpollCtl(p.epfd, unix.EPOLL_CTL_DEL, fd, nil)
}

func (p *epollPoller) Wait(events []pollEvent, timeoutMs int) (int, error) {
	if len(p.raw) < len(events) {
		p.raw = make([]unix.EpollEvent, len(events))
	}
	for {
		n, err := unix.EpollWait(p.epfd, p.raw[:len(events)], timeoutMs)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n > 0 {
			p.mu.Lock()
			for i := 0; i < n; i++ {
				ev := p.raw[i]
				var flags uint8
				if (ev.Events & (unix.EPOLLIN | unix.EPOLLRDHUP)) != 0 {
					flags |= evRead
				}
				if (ev.Events & unix.EPOLLOUT) != 0 {
					flags |= evWrite
				}
				if (ev.Events & (unix.EPOLLERR | unix.EPOLLHUP | unix.EPOLLRDHUP)) != 0 {
					flags |= evErr
				}
				fd := int(ev.Fd)
				if cur, ok := p.armed[fd]; ok {
					clearBits := uint32(0)
					if (flags & evRead) != 0 {
						clearBits |= unix.EPOLLIN | unix.EPOLLRDHUP
					}
					if (flags & evWrite) != 0 {
						clearBits |= unix.EPOLLOUT
					}
					remaining := (cur &^ clearBits) &^ unix.EPOLLONESHOT
					if remaining != 0 {
						nextMask := remaining | unix.EPOLLONESHOT
						p.armed[fd] = nextMask
						rearm := unix.EpollEvent{Events: nextMask, Fd: int32(fd)}
						_ = unix.EpollCtl(p.epfd, unix.EPOLL_CTL_MOD, fd, &rearm)
					} else {
						p.armed[fd] = unix.EPOLLONESHOT
					}
				}
				events[i] = pollEvent{fd: fd, flags: flags}
			}
			p.mu.Unlock()
		}
		return n, nil
	}
}

func (p *epollPoller) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	clear(p.armed)
	return unix.Close(p.epfd)
}
