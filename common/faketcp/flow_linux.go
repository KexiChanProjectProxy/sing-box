//go:build (386 || amd64 || arm || arm64 || loong64 || mips64le || mipsle || ppc64le || riscv64) && linux

package faketcp

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sagernet/sing/common/control"
	E "github.com/sagernet/sing/common/exceptions"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

// socketBuffer is the receive and send buffer of a flow's UDP socket.
const socketBuffer = 4 << 20

// GuardTime is how long a closed flow keeps dropping stray packets of its
// tuple before the tuple is released to the kernel.
const GuardTime = 30 * time.Second

// Flow is one taken-over TCP connection and the UDP socket that carries its
// segments.
//
// The lifecycle is NewFlow, then either BeginHandover (the side that sends
// the last stream message, the server) or nothing, then Establish once the
// peer is known to have stopped using the stream, then Close.
type Flow struct {
	dp      *Dataplane
	id      uint32
	state   *flowState
	tcpConn *net.TCPConn
	fd      int
	udpConn *net.UDPConn
	batch   batchConn
	// readMessages is reused by ReadSegments, which one goroutine calls.
	readMessages []ipv4.Message
	local        netip.AddrPort
	remote       netip.AddrPort
	tcpKey       bpfTuple
	udpKey       bpfTuple
	params       tcpParams
	pmtuMSS      atomic.Int32
	hlen         int
	window       uint16
	// tsAuthed is set by the first authenticated segment. Until then
	// TSRecent holds what the ingress program saw, which anyone who knows
	// the tuple could have sent, and the first authenticated TSval replaces
	// it instead of only moving it forward.
	tsAuthed atomic.Bool
	// access orders BeginHandover, Establish and Close; closed is set by
	// Close, after which the others fail.
	access      sync.Mutex
	closed      bool
	frozen      bool
	owned       bool
	released    chan struct{}
	releaseOnce sync.Once
}

// NewFlow registers conn with the dataplane. Nothing is rewritten until
// BeginHandover or Establish. device, when not empty, is the interface the
// programs are attached to: the UDP socket is bound to it, so that its
// datagrams cannot leave by another interface without being rewritten.
func (d *Dataplane) NewFlow(conn *net.TCPConn, device string) (*Flow, error) {
	local := conn.LocalAddr().(*net.TCPAddr).AddrPort()
	remote := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
	local = netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
	remote = netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
	f := &Flow{dp: d, tcpConn: conn, local: local, remote: remote, released: make(chan struct{})}
	err := conn.SetKeepAlive(false)
	if err != nil {
		return nil, err
	}
	err = control.Conn(conn, func(fd uintptr) error {
		f.fd = int(fd)
		var err error
		f.params, err = readTCPParams(int(fd))
		if err != nil {
			return err
		}
		return unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_QUICKACK, 1)
	})
	if err != nil {
		return nil, err
	}
	f.hlen = HeaderLen(f.params.timestamps)
	// Advertise the largest window the scale allows; there is no receive
	// queue behind it, and middleboxes only check that the peer stays
	// inside it.
	f.window = 0xffff

	f.udpConn, err = openUDP(conn, local, remote, device)
	if err != nil {
		return nil, err
	}
	udpPort := f.udpConn.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	if local.Addr().Is4() {
		f.batch = ipv4.NewPacketConn(f.udpConn)
	} else {
		f.batch = ipv6.NewPacketConn(f.udpConn)
	}

	f.id, f.state, err = d.allocate()
	if err != nil {
		f.udpConn.Close()
		return nil, err
	}
	s := f.state
	if f.params.timestamps {
		s.Flags = flowFlagTimestamps
	}
	s.TCPPort = htons(local.Port())
	s.UDPPort = htons(udpPort)

	f.tcpKey = makeTuple(local.Addr(), remote.Addr(), local.Port(), remote.Port())
	f.udpKey = makeTuple(local.Addr(), remote.Addr(), udpPort, remote.Port())
	err = d.addPair(f.tcpKey)
	if err == nil {
		err = d.objects.TcpIndex.Put(&f.tcpKey, &f.id)
		if err == nil {
			err = d.objects.UdpIndex.Put(&f.udpKey, &f.id)
		}
		if err != nil {
			d.removePair(f.tcpKey)
		}
	}
	if err != nil {
		d.deleteIndex(d.objects.TcpIndex, &f.tcpKey, f.id)
		d.release(f.id)
		f.udpConn.Close()
		return nil, E.Cause(err, "register flow")
	}
	d.access.Lock()
	closed := d.closed
	if !closed {
		d.flows[f.id] = f
	}
	d.access.Unlock()
	if closed {
		f.releaseOnce.Do(func() { close(f.released) })
		d.deleteIndex(d.objects.UdpIndex, &f.udpKey, f.id)
		d.deleteIndex(d.objects.TcpIndex, &f.tcpKey, f.id)
		d.removePair(f.tcpKey)
		f.udpConn.Close()
		return nil, errDataplaneClosed
	}
	return f, nil
}

// BoundDevice returns the interface conn's socket is bound to, if any.
func BoundDevice(conn *net.TCPConn) string {
	var device string
	control.Conn(conn, func(fd uintptr) error {
		device, _ = unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
		return nil
	})
	return device
}

// openUDP opens a UDP socket on the TCP connection's local address,
// connected to its remote address, on the same routing (mark and bound
// device) as the TCP socket. UDP checksums are off: the egress program
// writes a TCP checksum and the ingress program leaves the UDP one zero.
func openUDP(conn *net.TCPConn, local, remote netip.AddrPort, attached string) (*net.UDPConn, error) {
	var mark int
	var device string
	err := control.Conn(conn, func(fd uintptr) error {
		mark, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK)
		device, _ = unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
		return nil
	})
	if device == "" {
		device = attached
	}
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{
		LocalAddr: net.UDPAddrFromAddrPort(netip.AddrPortFrom(local.Addr(), 0)),
		Control: func(network, address string, c syscall.RawConn) error {
			var innerErr error
			err := c.Control(func(fd uintptr) {
				s := int(fd)
				if mark != 0 {
					innerErr = unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_MARK, mark)
				}
				if innerErr == nil && device != "" {
					innerErr = unix.SetsockoptString(s, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, device)
				}
				if innerErr != nil {
					return
				}
				// Bursts outrun the default buffers; root may exceed rmem_max.
				if unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, socketBuffer) != nil {
					unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUF, socketBuffer)
				}
				if unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_SNDBUFFORCE, socketBuffer) != nil {
					unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_SNDBUF, socketBuffer)
				}
				if local.Addr().Is4() {
					innerErr = unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_NO_CHECK, 1)
					if innerErr == nil {
						innerErr = unix.SetsockoptInt(s, unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
					}
				} else {
					innerErr = unix.SetsockoptInt(s, unix.IPPROTO_UDP, unix.UDP_NO_CHECK6_TX, 1)
					if innerErr == nil {
						innerErr = unix.SetsockoptInt(s, unix.IPPROTO_UDP, unix.UDP_NO_CHECK6_RX, 1)
					}
					if innerErr == nil {
						innerErr = unix.SetsockoptInt(s, unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_DO)
					}
				}
			})
			if err != nil {
				return err
			}
			return innerErr
		},
	}
	network := "udp4"
	if !local.Addr().Is4() {
		network = "udp6"
	}
	c, err := dialer.Dial(network, remote.String())
	if err != nil {
		return nil, E.Cause(err, "open faketcp udp socket")
	}
	return c.(*net.UDPConn), nil
}

func makeTuple(local, remote netip.Addr, localPort, remotePort uint16) bpfTuple {
	t := bpfTuple{LocalPort: htons(localPort), RemotePort: htons(remotePort)}
	if local.Is4() {
		t.Family = 4
		l, r := local.As4(), remote.As4()
		t.LocalAddr[0] = binary.NativeEndian.Uint32(l[:])
		t.RemoteAddr[0] = binary.NativeEndian.Uint32(r[:])
	} else {
		t.Family = 6
		l, r := local.As16(), remote.As16()
		for i := 0; i < 4; i++ {
			t.LocalAddr[i] = binary.NativeEndian.Uint32(l[i*4:])
			t.RemoteAddr[i] = binary.NativeEndian.Uint32(r[i*4:])
		}
	}
	return t
}

func htons(v uint16) uint16 {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], v)
	return binary.NativeEndian.Uint16(b[:])
}

// BeginHandover is called by the side that sent the last stream message,
// right after sending it. Segments the peer sends past what the stream has
// received are captured; the kernel still sees the stream's retransmissions
// and acknowledgements, and may still retransmit the last message.
func (f *Flow) BeginHandover() error {
	f.access.Lock()
	defer f.access.Unlock()
	if f.closed {
		return net.ErrClosed
	}
	var rcv uint32
	err := control.Conn(f.tcpConn, func(fd uintptr) error {
		var err error
		rcv, err = peekRcvNxt(int(fd))
		return err
	})
	if err != nil {
		return err
	}
	atomic.StoreUint32(&f.state.HandoverRcv, rcv)
	atomic.StoreUint32(&f.state.RcvNxt, rcv)
	atomic.StoreUint32(&f.state.State, stateHandover)
	return nil
}

// Establish freezes the TCP socket and moves the flow to user space. The
// caller must have read everything the peer sent on the stream.
func (f *Flow) Establish() error {
	f.access.Lock()
	defer f.access.Unlock()
	if f.closed {
		return net.ErrClosed
	}
	var rs repairState
	err := control.Conn(f.tcpConn, func(fd uintptr) error {
		var err error
		rs, err = freeze(int(fd))
		return err
	})
	// Once repair mode is on, even half way, the socket is the flow's to
	// close: closed normally it would send a FIN for a stream gone stale.
	f.frozen = true
	if err != nil {
		return err
	}
	s := f.state
	atomic.StoreUint32(&s.SndNxt, rs.sndNxt)
	atomic.StoreUint32(&s.TSOffset, rs.timestamp-monotonicMillis())
	if atomic.LoadUint32(&s.State) == stateHandover {
		// User space may already have accepted segments past what the
		// stream received; keep whichever is further.
		advance(&s.RcvNxt, rs.rcvNxt)
	} else {
		atomic.StoreUint32(&s.RcvNxt, rs.rcvNxt)
	}
	if !f.tsAuthed.Load() {
		// Provisional, until the peer's first authenticated segment.
		atomic.StoreUint32(&s.TSRecent, atomic.LoadUint32(&s.TSSeen))
	}
	atomic.StoreUint32(&s.State, stateEstablished)
	return nil
}

func monotonicMillis() uint32 {
	var ts unix.Timespec
	unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint32(uint64(ts.Sec)*1000 + uint64(ts.Nsec)/1000000)
}

// MSS is the largest payload a segment may carry: what the handshake
// negotiated (tcpi_snd_mss, which already excludes the timestamp option),
// or less once the path MTU shrank.
func (f *Flow) MSS() int {
	mss := int(f.params.mss)
	if pmtu := int(f.pmtuMSS.Load()); pmtu > 0 && pmtu < mss {
		return pmtu
	}
	return mss
}

// ReceiveMSS is the largest payload the peer may send: the MSS this side
// advertised, or what it sends itself if that is more.
func (f *Flow) ReceiveMSS() int {
	return max(int(f.params.advmss), int(f.params.mss))
}

// refreshMTU lowers MSS to the path MTU the kernel learned, after a send
// failed with EMSGSIZE: an ICMP "fragmentation needed" for our segments is
// about the TCP tuple, and the kernel applies it to the route that the UDP
// socket shares.
func (f *Flow) refreshMTU() {
	var mtu, header int
	err := control.Conn(f.udpConn, func(fd uintptr) error {
		var err error
		if f.local.Addr().Is4() {
			mtu, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU)
			header = 20
		} else {
			mtu, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_MTU)
			header = 40
		}
		return err
	})
	if err != nil || mtu <= 0 {
		return
	}
	mss := mtu - header - (f.hlen + 8)
	if mss > 0 {
		f.pmtuMSS.Store(int32(mss))
	}
}

// transientError reports an error a connected UDP socket returns once after
// an ICMP error about its tuple. Anyone can send those, so they do not end
// the flow; a path that is really gone shows as silence.
func transientError(err error) bool {
	return errors.Is(err, unix.ECONNREFUSED) || errors.Is(err, unix.EHOSTUNREACH) ||
		errors.Is(err, unix.ENETUNREACH) || errors.Is(err, unix.EHOSTDOWN) ||
		errors.Is(err, unix.ENOPROTOOPT) || errors.Is(err, unix.EPROTO)
}

func (f *Flow) sendError(err error) error {
	if errors.Is(err, unix.EMSGSIZE) {
		f.refreshMTU()
	}
	return err
}

// HeaderLen is the space WriteSegment needs in front of the payload.
func (f *Flow) HeaderLen() int {
	return f.hlen
}

// WriteSegment sends dg as a segment. dg[:HeaderLen()] is scratch space for
// the header and the payload follows it.
func (f *Flow) WriteSegment(dg []byte, flags uint8) error {
	buildSegment(dg, f.params.timestamps, flags|FlagACK, f.window, 0)
	_, err := f.udpConn.Write(dg)
	if err != nil {
		return f.sendError(err)
	}
	return nil
}

// WriteKeepalive sends a TCP keepalive probe: no payload, seq one below
// snd_nxt.
func (f *Flow) WriteKeepalive() error {
	dg := make([]byte, f.hlen)
	buildSegment(dg, f.params.timestamps, FlagACK, f.window, instrKeepalive)
	_, err := f.udpConn.Write(dg)
	return err
}

// ReadSegment reads the next segment into buf. The segment is not trusted:
// call Accept once its payload authenticates.
// batchConn reads and writes several datagrams per system call
// (recvmmsg/sendmmsg). ipv4.PacketConn and ipv6.PacketConn both have it.
type batchConn interface {
	ReadBatch(ms []ipv4.Message, flags int) (int, error)
	WriteBatch(ms []ipv4.Message, flags int) (int, error)
}

// WriteSegments sends several segments, each dgs[i] laid out as for
// WriteSegment, with flags[i].
func (f *Flow) WriteSegments(dgs [][]byte, flags []uint8) error {
	messages := make([]ipv4.Message, len(dgs))
	for i, dg := range dgs {
		buildSegment(dg, f.params.timestamps, flags[i]|FlagACK, f.window, 0)
		messages[i].Buffers = [][]byte{dg}
	}
	var lastErr error
	retries := 0
	for len(messages) > 0 {
		n, err := f.batch.WriteBatch(messages, 0)
		if err != nil {
			if transientError(err) && retries < 8 {
				// A pending ICMP error was reported instead of sending;
				// it is cleared now.
				retries++
				continue
			}
			lastErr = f.sendError(err)
			if !errors.Is(err, unix.EMSGSIZE) {
				return lastErr
			}
			// Skip the datagram that did not fit and send the rest.
			n++
		}
		retries = 0
		messages = messages[min(n, len(messages)):]
	}
	return lastErr
}

// ReadSegments reads up to len(bufs) segments, at least one, into bufs.
// Datagrams that are not segments are skipped.
func (f *Flow) ReadSegments(bufs [][]byte, segments []Segment) (int, error) {
	if len(f.readMessages) < len(bufs) {
		f.readMessages = make([]ipv4.Message, len(bufs))
	}
	messages := f.readMessages[:len(bufs)]
	for i := range messages {
		messages[i].Buffers = [][]byte{bufs[i]}
		messages[i].N = 0
	}
	for {
		n, err := f.batch.ReadBatch(messages, 0)
		if err != nil {
			if transientError(err) {
				continue
			}
			return 0, err
		}
		count := 0
		for i := 0; i < n; i++ {
			s, err := parseSegment(bufs[i][:messages[i].N])
			if err != nil {
				continue
			}
			segments[count] = s
			count++
		}
		if count > 0 {
			return count, nil
		}
	}
}

func (f *Flow) ReadSegment(buf []byte) (Segment, error) {
	for {
		n, err := f.udpConn.Read(buf)
		if err != nil {
			if transientError(err) {
				continue
			}
			return Segment{}, err
		}
		s, err := parseSegment(buf[:n])
		if err != nil {
			continue
		}
		return s, nil
	}
}

// maxAdvance bounds how far one segment moves what this side acknowledges.
// The sequence number is not covered by the record's authentication; a
// segment claiming to be further ahead than the peer could have sent is
// taken for its payload but not acknowledged.
const maxAdvance = 1 << 30

// Accept advances what this side acknowledges and echoes to cover an
// authenticated segment.
func (f *Flow) Accept(seg *Segment) {
	end := seg.SegmentEnd()
	if end-atomic.LoadUint32(&f.state.RcvNxt) < maxAdvance {
		advance(&f.state.RcvNxt, end)
	}
	if seg.HasTS {
		if f.tsAuthed.Swap(true) {
			advance(&f.state.TSRecent, seg.TSVal)
		} else {
			atomic.StoreUint32(&f.state.TSRecent, seg.TSVal)
		}
	}
}

// advance moves *v forward to to, in sequence space; it never moves back.
func advance(v *uint32, to uint32) {
	for {
		old := atomic.LoadUint32(v)
		if !seqBefore(old, to) || atomic.CompareAndSwapUint32(v, old, to) {
			return
		}
	}
}

// SetReadDeadline sets the deadline for ReadSegment. After Close it does
// nothing, so that it cannot undo the wakeup Close gave readers.
func (f *Flow) SetReadDeadline(t time.Time) error {
	f.access.Lock()
	defer f.access.Unlock()
	if f.closed {
		return net.ErrClosed
	}
	return f.udpConn.SetReadDeadline(t)
}

// Stats is a snapshot of the dataplane counters.
type Stats struct {
	RxPackets, RxBytes, TxPackets, TxBytes uint64
	RxPassed, KernelDropped, TxDropped     uint64
	SndNxt, RcvNxt                         uint32
}

func (f *Flow) Stats() Stats {
	s := f.state
	return Stats{
		RxPackets:     atomic.LoadUint64(&s.RxPackets),
		RxBytes:       atomic.LoadUint64(&s.RxBytes),
		TxPackets:     atomic.LoadUint64(&s.TxPackets),
		TxBytes:       atomic.LoadUint64(&s.TxBytes),
		RxPassed:      atomic.LoadUint64(&s.RxPassed),
		KernelDropped: atomic.LoadUint64(&s.KernelDropped),
		TxDropped:     atomic.LoadUint64(&s.TxDropped),
		SndNxt:        atomic.LoadUint32(&s.SndNxt),
		RcvNxt:        atomic.LoadUint32(&s.RcvNxt),
	}
}

// Close stops the flow. A flow that was established keeps dropping stray
// packets of its tuple for GuardTime, holding both its sockets so that
// neither port is reused meanwhile; then the TCP socket, still in repair
// mode, is closed without a FIN or RST and the tuple is released. A flow
// that never was is released at once, its TCP socket closed as usual.
func (f *Flow) Close() error {
	f.access.Lock()
	defer f.access.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	if atomic.LoadUint32(&f.state.State) != stateEstablished {
		f.release()
		return nil
	}
	atomic.StoreUint32(&f.state.State, stateGuard)
	// Wakes a reader; the socket stays open until the release.
	f.udpConn.SetReadDeadline(time.Unix(1, 0))
	time.AfterFunc(GuardTime, f.release)
	return nil
}

// Own hands the TCP socket to the flow, which closes it when it is released
// whether or not it was ever frozen: the stream that owned it has let go.
func (f *Flow) Own() {
	f.access.Lock()
	defer f.access.Unlock()
	f.owned = true
}

// Released is closed once the flow has given its tuple, sockets and slot
// back, GuardTime after Close for a flow that was established.
func (f *Flow) Released() <-chan struct{} {
	return f.released
}

func (f *Flow) release() {
	f.releaseOnce.Do(f.doRelease)
}

func (f *Flow) doRelease() {
	f.dp.deleteIndex(f.dp.objects.UdpIndex, &f.udpKey, f.id)
	f.dp.deleteIndex(f.dp.objects.TcpIndex, &f.tcpKey, f.id)
	f.dp.removePair(f.tcpKey)
	atomic.StoreUint32(&f.state.State, stateFree)
	f.udpConn.Close()
	if f.frozen || f.owned {
		f.tcpConn.Close()
	}
	// Otherwise the socket still belongs to the stream that dialed or
	// accepted it, which closes it.
	f.dp.release(f.id)
	close(f.released)
}
