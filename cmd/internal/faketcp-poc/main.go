//go:build linux

// Command faketcp-poc exercises common/faketcp without anytls: a plain TCP
// connection, a one-line upgrade, the handover, and then ping and
// throughput tests over the taken-over connection. Payloads are not
// encrypted; it is a dataplane test, not a protocol.
package main

import (
	"bufio"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/common/faketcp"
)

const (
	msgHello    = 1
	msgHelloAck = 2
	msgPing     = 3
	msgPong     = 4
	msgData     = 5
	msgStatsReq = 6
	msgStats    = 7
	msgDownReq  = 8
)

var (
	mode     = flag.String("mode", "", "server or client")
	iface    = flag.String("iface", "", "interface to attach to")
	xdpMode  = flag.String("xdp", "", "native, generic or empty for auto")
	listen   = flag.String("listen", ":9443", "server listen address")
	server   = flag.String("server", "", "client: server address")
	test     = flag.String("test", "ping", "client: ping, up, down, idle")
	duration = flag.Duration("duration", 5*time.Second, "throughput test duration or idle time")
	count    = flag.Int("count", 10, "ping count")
	ackBytes = flag.Int("ack-bytes", 64<<10, "receiver sends a pure ACK after this many bytes")
	ackEvery = flag.Duration("ack-interval", 20*time.Millisecond, "receiver sends a pending pure ACK after this long")
	keepTick = flag.Duration("keepalive", 0, "idle test: send a TCP keepalive probe this often")
)

func main() {
	flag.Parse()
	dp, err := faketcp.NewDataplane()
	if err != nil {
		log.Fatal(err)
	}
	defer dp.Close()
	_, err = dp.Attach(*iface, faketcp.XDPMode(*xdpMode))
	if err != nil {
		log.Fatal(err)
	}
	switch *mode {
	case "server":
		runServer(dp)
	case "client":
		runClient(dp)
	default:
		log.Fatal("-mode server or client")
	}
}

// peer wraps a flow with the receive-side ACK pacing and the counters both
// sides need.
type peer struct {
	flow       *faketcp.Flow
	writeLock  sync.Mutex
	unacked    atomic.Int64
	rxData     atomic.Int64
	rxPackets  atomic.Int64
	lastAck    atomic.Int64
	blasting   atomic.Bool
	closed     chan struct{}
	closedOnce sync.Once
}

func newPeer(flow *faketcp.Flow) *peer {
	p := &peer{flow: flow, closed: make(chan struct{})}
	go p.ackLoop()
	return p
}

func (p *peer) close() {
	p.closedOnce.Do(func() { close(p.closed) })
}

func (p *peer) send(payload []byte) error {
	dg := make([]byte, p.flow.HeaderLen()+len(payload))
	copy(dg[p.flow.HeaderLen():], payload)
	p.writeLock.Lock()
	defer p.writeLock.Unlock()
	p.unacked.Store(0)
	return p.flow.WriteSegment(dg, faketcp.FlagPSH)
}

func (p *peer) pureAck() {
	dg := make([]byte, p.flow.HeaderLen())
	p.writeLock.Lock()
	p.unacked.Store(0)
	p.flow.WriteSegment(dg, 0)
	p.writeLock.Unlock()
	p.lastAck.Store(time.Now().UnixNano())
}

func (p *peer) received(n int) {
	if p.unacked.Add(int64(n)) >= int64(*ackBytes) {
		p.pureAck()
	}
}

func (p *peer) ackLoop() {
	ticker := time.NewTicker(*ackEvery)
	defer ticker.Stop()
	for {
		select {
		case <-p.closed:
			return
		case <-ticker.C:
			if p.unacked.Load() > 0 {
				p.pureAck()
			}
		}
	}
}

// read returns the next segment with a payload of ours. Leftovers of the
// stream (a retransmitted upgrade reply) and pure ACKs are skipped.
func (p *peer) read(buf []byte) (faketcp.Segment, error) {
	for {
		seg, err := p.flow.ReadSegment(buf)
		if err != nil {
			return seg, err
		}
		if seg.Flags&faketcp.FlagRST != 0 {
			log.Printf("RST seen seq=%d (ignored)", seg.Seq)
			continue
		}
		if len(seg.Payload) == 0 || seg.Payload[0] < msgHello || seg.Payload[0] > msgDownReq {
			continue
		}
		p.flow.Accept(&seg)
		return seg, nil
	}
}

func runServer(dp *faketcp.Dataplane) {
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			err := serve(dp, conn.(*net.TCPConn))
			if err != nil {
				log.Print("session: ", err)
			}
		}()
	}
}

func serve(dp *faketcp.Dataplane, conn *net.TCPConn) error {
	flow, err := dp.NewFlow(conn, *iface)
	if err != nil {
		conn.Close()
		return err
	}
	defer flow.Close()
	line, err := bufio.NewReaderSize(conn, 16).ReadString('\n')
	if err != nil || line != "UPGRADE\n" {
		return fmt.Errorf("bad upgrade %q: %v", line, err)
	}
	// Capture from the point the stream has reached before replying, so
	// nothing the client sends after reading the reply reaches the stream.
	err = flow.BeginHandover()
	if err != nil {
		return err
	}
	_, err = conn.Write([]byte("OK\n"))
	if err != nil {
		return err
	}
	p := newPeer(flow)
	defer p.close()
	buf := make([]byte, 65536)
	flow.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		seg, err := p.read(buf)
		if err != nil {
			return fmt.Errorf("handover: %w", err)
		}
		if seg.Payload[0] == msgHello {
			break
		}
	}
	err = flow.Establish()
	if err != nil {
		return err
	}
	flow.SetReadDeadline(time.Time{})
	log.Printf("established %s mss=%d", conn.RemoteAddr(), flow.MSS())
	p.send([]byte{msgHelloAck})
	for {
		seg, err := p.read(buf)
		if err != nil {
			return err
		}
		switch seg.Payload[0] {
		case msgHello:
			p.send([]byte{msgHelloAck})
		case msgPing:
			reply := append([]byte{msgPong}, seg.Payload[1:]...)
			p.send(reply)
		case msgData:
			p.rxData.Add(int64(len(seg.Payload)))
			p.rxPackets.Add(1)
			p.received(len(seg.Payload))
		case msgStatsReq:
			reply := make([]byte, 17)
			reply[0] = msgStats
			binary.BigEndian.PutUint64(reply[1:], uint64(p.rxData.Load()))
			binary.BigEndian.PutUint64(reply[9:], uint64(p.rxPackets.Load()))
			p.send(reply)
			st := flow.Stats()
			log.Printf("stats %+v", st)
		case msgDownReq:
			if len(seg.Payload) < 9 || !p.blasting.CompareAndSwap(false, true) {
				continue
			}
			d := time.Duration(binary.BigEndian.Uint64(seg.Payload[1:]))
			go func() {
				blast(p, d)
				p.blasting.Store(false)
			}()
		}
	}
}

func blast(p *peer, d time.Duration) (packets, bytes int64) {
	size := p.flow.MSS()
	payload := make([]byte, size)
	payload[0] = msgData
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		for i := 0; i < 64; i++ {
			if err := p.send(payload); err != nil {
				log.Print("send: ", err)
				return
			}
			packets++
			bytes += int64(size)
		}
	}
	return
}

func runClient(dp *faketcp.Dataplane) {
	conn, err := net.Dial("tcp", *server)
	if err != nil {
		log.Fatal(err)
	}
	flow, err := dp.NewFlow(conn.(*net.TCPConn), *iface)
	if err != nil {
		log.Fatal(err)
	}
	defer flow.Close()
	_, err = conn.Write([]byte("UPGRADE\n"))
	if err != nil {
		log.Fatal(err)
	}
	reply := make([]byte, 3)
	_, err = readFull(conn, reply)
	if err != nil || string(reply) != "OK\n" {
		log.Fatalf("upgrade reply %q: %v", reply, err)
	}
	err = flow.Establish()
	if err != nil {
		log.Fatal(err)
	}
	p := newPeer(flow)
	defer p.close()
	buf := make([]byte, 65536)

	// HELLO until the server answers: it captures our segments only once it
	// has seen its reply leave.
	start := time.Now()
	for {
		p.send([]byte{msgHello})
		flow.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		seg, err := p.read(buf)
		if err == nil && seg.Payload[0] == msgHelloAck {
			break
		}
		if time.Since(start) > 5*time.Second {
			log.Fatal("handover timed out")
		}
	}
	flow.SetReadDeadline(time.Time{})
	log.Printf("established in %v mss=%d", time.Since(start), flow.MSS())

	switch *test {
	case "ping":
		ping(p, buf, *count)
	case "up":
		pkts, bytes := blast(p, *duration)
		time.Sleep(200 * time.Millisecond)
		// The request or reply may be lost like any datagram; ask again.
		attempts := 0
		for {
			p.send([]byte{msgStatsReq})
			attempts++
			flow.SetReadDeadline(time.Now().Add(time.Second))
			seg, err := p.read(buf)
			if err != nil {
				if attempts < 3 {
					continue
				}
				log.Printf("stats reply: %v; stats %+v", err, flow.Stats())
				os.Exit(1)
			}
			if seg.Payload[0] == msgStats {
				rx := binary.BigEndian.Uint64(seg.Payload[1:])
				rxp := binary.BigEndian.Uint64(seg.Payload[9:])
				log.Printf("up: sent %d pkts %.1f Mbit/s, server got %d pkts (%.2f%% loss) %.1f Mbit/s",
					pkts, float64(bytes)*8/duration.Seconds()/1e6, rxp,
					100*(1-float64(rxp)/float64(pkts)), float64(rx)*8/duration.Seconds()/1e6)
				break
			}
		}
	case "down":
		req := make([]byte, 9)
		req[0] = msgDownReq
		binary.BigEndian.PutUint64(req[1:], uint64(*duration))
		p.send(req)
		var rx, rxp int64
		for attempts := 1; ; {
			flow.SetReadDeadline(time.Now().Add(time.Second))
			seg, err := p.read(buf)
			if err != nil {
				// The request may be lost like any datagram; ask again.
				if rxp == 0 && attempts < 3 {
					attempts++
					p.send(req)
					continue
				}
				break
			}
			if seg.Payload[0] == msgData {
				rx += int64(len(seg.Payload))
				rxp++
				p.received(len(seg.Payload))
			}
		}
		log.Printf("down: got %d pkts %.1f Mbit/s", rxp, float64(rx)*8/duration.Seconds()/1e6)
		flow.SetReadDeadline(time.Time{})
	case "idle":
		end := time.Now().Add(*duration)
		for time.Now().Before(end) {
			if *keepTick > 0 {
				time.Sleep(*keepTick)
				p.send([]byte{msgPing, 0, 0, 0, 0, 0, 0, 0, 0})
			} else {
				time.Sleep(time.Until(end))
			}
		}
		ping(p, buf, *count)
	}
	log.Printf("stats %+v", flow.Stats())
}

func ping(p *peer, buf []byte, n int) {
	lost := 0
	for i := 0; i < n; i++ {
		msg := make([]byte, 9)
		msg[0] = msgPing
		binary.BigEndian.PutUint64(msg[1:], uint64(time.Now().UnixNano()))
		p.send(msg)
		p.flow.SetReadDeadline(time.Now().Add(time.Second))
		for {
			seg, err := p.read(buf)
			if err != nil {
				lost++
				log.Printf("ping %d: lost", i)
				break
			}
			if seg.Payload[0] == msgPong && len(seg.Payload) == 9 {
				sent := int64(binary.BigEndian.Uint64(seg.Payload[1:]))
				if sent == 0 {
					continue
				}
				log.Printf("ping %d: %v", i, time.Duration(time.Now().UnixNano()-sent))
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.flow.SetReadDeadline(time.Time{})
	if lost > 0 {
		log.Printf("ping: %d/%d lost", lost, n)
		os.Exit(1)
	}
}

func readFull(conn net.Conn, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := conn.Read(b[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
