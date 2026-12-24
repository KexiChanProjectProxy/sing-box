package tunnel

import (
	"crypto/sha256"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/common/faketcp"
)

// mockLink is one end of an in-memory link. Segments written on one end
// arrive at the other unless the path filter drops them.
type mockLink struct {
	name   string
	hlen   int
	mss    int
	in     chan faketcp.Segment
	peer   *mockLink
	closed chan struct{}
	once   sync.Once
	seq    atomic.Uint32

	// path decides what happens to a segment this end sends: return false
	// to drop it. It may delay delivery by sleeping.
	path atomic.Pointer[func(seg *faketcp.Segment) bool]

	deadlineAccess sync.Mutex
	deadline       time.Time

	accepted    atomic.Int64
	established atomic.Int32
	sentFlags   sync.Map // flags -> *atomic.Int64
	writes      atomic.Int64
	handover    bool
}

func newMockPair() (*mockLink, *mockLink) {
	a := &mockLink{name: "client", hlen: 24, mss: 1448, in: make(chan faketcp.Segment, 4096), closed: make(chan struct{})}
	b := &mockLink{name: "server", hlen: 24, mss: 1448, in: make(chan faketcp.Segment, 4096), closed: make(chan struct{})}
	a.peer, b.peer = b, a
	return a, b
}

func (l *mockLink) setPath(f func(seg *faketcp.Segment) bool) {
	l.path.Store(&f)
}

func (l *mockLink) countFlags(flags uint8) int64 {
	v, _ := l.sentFlags.LoadOrStore(flags, new(atomic.Int64))
	return v.(*atomic.Int64).Load()
}

func (l *mockLink) HeaderLen() int { return l.hlen }
func (l *mockLink) MSS() int       { return l.mss }

func (l *mockLink) WriteSegment(dg []byte, flags uint8) error {
	select {
	case <-l.closed:
		return os.ErrClosed
	default:
	}
	if l.handover && l.established.Load() == 0 {
		// A server's dataplane drops what it sends before Establish.
		return nil
	}
	flags |= faketcp.FlagACK
	v, _ := l.sentFlags.LoadOrStore(flags, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
	l.writes.Add(1)
	payload := append([]byte(nil), dg[l.hlen:]...)
	seq := l.seq.Add(uint32(len(payload))) - uint32(len(payload))
	seg := faketcp.Segment{Seq: seq, Flags: flags, Payload: payload}
	if p := l.path.Load(); p != nil && !(*p)(&seg) {
		return nil
	}
	l.peer.deliver(seg)
	return nil
}

func (l *mockLink) deliver(seg faketcp.Segment) {
	select {
	case <-l.closed:
	case l.in <- seg:
	default:
	}
}

func (l *mockLink) ReadSegment(buf []byte) (faketcp.Segment, error) {
	l.deadlineAccess.Lock()
	deadline := l.deadline
	l.deadlineAccess.Unlock()
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return faketcp.Segment{}, os.ErrDeadlineExceeded
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case seg := <-l.in:
		n := copy(buf, seg.Payload)
		seg.Payload = buf[:n]
		return seg, nil
	case <-l.closed:
		return faketcp.Segment{}, os.ErrClosed
	case <-timeout:
		return faketcp.Segment{}, os.ErrDeadlineExceeded
	}
}

func (l *mockLink) Accept(*faketcp.Segment) { l.accepted.Add(1) }

func (l *mockLink) SetReadDeadline(t time.Time) error {
	l.deadlineAccess.Lock()
	l.deadline = t
	l.deadlineAccess.Unlock()
	return nil
}

func (l *mockLink) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// handoverLink is a server mock that must be established before it sends.
type handoverLink struct{ *mockLink }

func (l handoverLink) Establish() error {
	l.established.Add(1)
	return nil
}

var testPassword = sha256.Sum256([]byte("password"))

func testKeys(t *testing.T) (client, server *Keys) {
	t.Helper()
	ck, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	sk, err := NewKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	client, err = DeriveKeys(ck, sk.Public(), testPassword, ck.Public(), sk.Public(), true)
	if err != nil {
		t.Fatal(err)
	}
	server, err = DeriveKeys(sk, ck.Public(), testPassword, ck.Public(), sk.Public(), false)
	if err != nil {
		t.Fatal(err)
	}
	return
}

// lossy returns a path that drops a fraction of segments and delays some,
// which reorders them.
func lossy(l *mockLink, loss, reorder float64) func(seg *faketcp.Segment) bool {
	return func(seg *faketcp.Segment) bool {
		if rand.Float64() < loss {
			return false
		}
		if rand.Float64() < reorder {
			delayed := *seg
			time.AfterFunc(2*time.Millisecond, func() { l.peer.deliver(delayed) })
			return false
		}
		return true
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
