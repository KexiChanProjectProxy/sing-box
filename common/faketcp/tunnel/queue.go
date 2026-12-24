package tunnel

import (
	"bytes"
	"encoding/binary"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
)

// queueSize is how many datagrams a flow buffers for its reader; more are
// dropped, as a UDP socket's full receive buffer drops them.
const queueSize = 512

type packet struct {
	data []byte
	addr M.Socksaddr
}

// packetQueue is a flow's receive side with a read deadline.
type packetQueue struct {
	// budget, when set, counts the bytes queued by every queue sharing it,
	// which together hold at most budgetLimit.
	budget      *atomic.Int64
	budgetLimit int64

	ch        chan packet
	closed    chan struct{}
	closeOnce sync.Once

	deadlineAccess sync.Mutex
	deadline       chan struct{}
	timer          *time.Timer
}

func newPacketQueue() *packetQueue {
	return &packetQueue{
		ch:       make(chan packet, queueSize),
		closed:   make(chan struct{}),
		deadline: make(chan struct{}),
	}
}

// push queues a copy of data. It never blocks.
func (q *packetQueue) push(data []byte, addr M.Socksaddr) bool {
	select {
	case <-q.closed:
		return false
	default:
	}
	size := int64(len(data))
	if q.budget != nil && q.budget.Add(size) > q.budgetLimit {
		q.budget.Add(-size)
		return false
	}
	select {
	case q.ch <- packet{data: bytes.Clone(data), addr: addr}:
		select {
		case <-q.closed:
			// Closed meanwhile: what close drained may not include it.
			q.drain()
		default:
		}
		return true
	default:
		if q.budget != nil {
			q.budget.Add(-size)
		}
		return false
	}
}

// drain empties the queue, giving its bytes back to the budget.
func (q *packetQueue) drain() {
	for {
		select {
		case p := <-q.ch:
			if q.budget != nil {
				q.budget.Add(-int64(len(p.data)))
			}
		default:
			return
		}
	}
}

func (q *packetQueue) pop() (packet, error) {
	q.deadlineAccess.Lock()
	deadline := q.deadline
	q.deadlineAccess.Unlock()
	select {
	case p := <-q.ch:
		if q.budget != nil {
			q.budget.Add(-int64(len(p.data)))
		}
		return p, nil
	case <-q.closed:
		return packet{}, os.ErrClosed
	case <-deadline:
		return packet{}, os.ErrDeadlineExceeded
	}
}

func (q *packetQueue) close() {
	q.closeOnce.Do(func() {
		close(q.closed)
		q.drain()
		q.deadlineAccess.Lock()
		if q.timer != nil {
			q.timer.Stop()
		}
		q.deadlineAccess.Unlock()
	})
}

func (q *packetQueue) setDeadline(t time.Time) {
	q.deadlineAccess.Lock()
	defer q.deadlineAccess.Unlock()
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
	select {
	case <-q.deadline:
		q.deadline = make(chan struct{})
	default:
	}
	if t.IsZero() {
		return
	}
	deadline := q.deadline
	d := time.Until(t)
	if d <= 0 {
		close(deadline)
		return
	}
	q.timer = time.AfterFunc(d, func() {
		q.deadlineAccess.Lock()
		defer q.deadlineAccess.Unlock()
		if q.deadline == deadline {
			select {
			case <-deadline:
			default:
				close(deadline)
			}
		}
	})
}

// Flow message bodies.

func appendFlowID(b []byte, id uint64) []byte {
	return binary.BigEndian.AppendUint64(b, id)
}

func appendAddr(b []byte, addr M.Socksaddr) []byte {
	buffer := buf.NewSize(M.SocksaddrSerializer.AddrPortLen(addr))
	defer buffer.Release()
	M.SocksaddrSerializer.WriteAddrPort(buffer, addr)
	return append(b, buffer.Bytes()...)
}

func readFlowID(body []byte) (uint64, []byte, error) {
	if len(body) < 8 {
		return 0, nil, errBadMessage
	}
	return binary.BigEndian.Uint64(body), body[8:], nil
}

func readAddr(body []byte) (M.Socksaddr, []byte, error) {
	reader := bytes.NewReader(body)
	addr, err := M.SocksaddrSerializer.ReadAddrPort(reader)
	if err != nil {
		return M.Socksaddr{}, nil, errBadMessage
	}
	return addr, body[len(body)-reader.Len():], nil
}

var errBadMessage = E.New("faketcp: malformed message")

// ErrUnavailable is returned when no session could be established, so the
// caller can fall back to another transport.
var ErrUnavailable = E.New("faketcp: no session available")
