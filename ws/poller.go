package ws

const (
	evRead  uint8 = 1 << 0
	evWrite uint8 = 1 << 1
	evErr   uint8 = 1 << 2
)

type pollEvent struct {
	fd    int
	flags uint8
}

type poller interface {
	AddRead(fd int) error
	ArmRead(fd int) error
	ArmWrite(fd int) error
	Remove(fd int)
	Wait(events []pollEvent, timeoutMs int) (int, error)
	Close() error
}
