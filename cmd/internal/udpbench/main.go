// Command udpbench is a UDP echo server and load generator for the faketcp
// end-to-end tests.
//
//	udpbench -mode echo -listen 10.71.2.2:7
//	udpbench -mode ping -to 127.0.0.1:5000 -count 10
//	udpbench -mode flood -to 127.0.0.1:5000 -size 1200 -duration 5s
//	udpbench -mode watch -to 127.0.0.1:5000 -duration 30s -interval 50ms
//
// ping and watch exit 1 when packets are lost; flood reports throughput
// and loss of the echoed packets.
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"sync/atomic"
	"time"
)

var (
	mode     = flag.String("mode", "", "echo, ping, flood or watch")
	listen   = flag.String("listen", "", "echo: listen address")
	to       = flag.String("to", "", "ping/flood/watch: target")
	count    = flag.Int("count", 10, "ping count")
	size     = flag.Int("size", 1200, "flood datagram size")
	duration = flag.Duration("duration", 5*time.Second, "flood/watch duration")
	interval = flag.Duration("interval", 50*time.Millisecond, "watch: send interval")
	maxGap   = flag.Duration("max-gap", 0, "watch: fail when echoes stop for longer than this")
	minRate  = flag.Float64("min-delivery", 0, "flood/watch: fail when fewer than this fraction come back")
	rate     = flag.Float64("rate", 0, "flood: send rate in Mbit/s, 0 for as fast as possible")
	maxRate  = flag.Float64("max-delivery", 1, "flood: fail when more than this fraction come back")
)

func main() {
	flag.Parse()
	switch *mode {
	case "echo":
		echo()
	case "ping":
		ping()
	case "flood":
		flood()
	case "watch":
		watch()
	default:
		log.Fatal("unknown -mode")
	}
}

func echo() {
	conn, err := net.ListenPacket("udp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	b := make([]byte, 65536)
	for {
		n, addr, err := conn.ReadFrom(b)
		if err != nil {
			log.Fatal(err)
		}
		conn.WriteTo(b[:n], addr)
	}
}

func dial() *net.UDPConn {
	addr, err := net.ResolveUDPAddr("udp", *to)
	if err != nil {
		log.Fatal(err)
	}
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		log.Fatal(err)
	}
	conn.SetReadBuffer(8 << 20)
	conn.SetWriteBuffer(8 << 20)
	return conn
}

func ping() {
	conn := dial()
	lost := 0
	b := make([]byte, 2048)
	for i := 0; i < *count; i++ {
		msg := make([]byte, 16)
		binary.BigEndian.PutUint64(msg, uint64(i))
		binary.BigEndian.PutUint64(msg[8:], uint64(time.Now().UnixNano()))
		conn.Write(msg)
		conn.SetReadDeadline(time.Now().Add(time.Second))
		for {
			n, err := conn.Read(b)
			if err != nil {
				lost++
				fmt.Printf("ping %d: lost\n", i)
				break
			}
			if n == 16 && binary.BigEndian.Uint64(b) == uint64(i) {
				sent := int64(binary.BigEndian.Uint64(b[8:]))
				fmt.Printf("ping %d: %v\n", i, time.Duration(time.Now().UnixNano()-sent).Round(time.Microsecond))
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if lost > 0 {
		fmt.Printf("ping: %d/%d lost\n", lost, *count)
		os.Exit(1)
	}
}

func flood() {
	conn := dial()
	var received, receivedBytes atomic.Int64
	go func() {
		b := make([]byte, 65536)
		for {
			n, err := conn.Read(b)
			if err != nil {
				return
			}
			received.Add(1)
			receivedBytes.Add(int64(n))
		}
	}()
	payload := make([]byte, *size)
	var sent int64
	start := time.Now()
	deadline := start.Add(*duration)
	// At a set rate, send in batches of 16 on schedule.
	var perBatch time.Duration
	if *rate > 0 {
		perBatch = time.Duration(float64(time.Second) * 16 * float64(*size) * 8 / (*rate * 1e6))
	}
	next := start
	for time.Now().Before(deadline) {
		for i := 0; i < 16; i++ {
			binary.BigEndian.PutUint64(payload, uint64(sent))
			_, err := conn.Write(payload)
			if err == nil {
				sent++
			}
		}
		if perBatch > 0 {
			next = next.Add(perBatch)
			if d := time.Until(next); d > 0 {
				time.Sleep(d)
			}
		}
	}
	elapsed := time.Since(start)
	time.Sleep(time.Second)
	conn.Close()
	rx := received.Load()
	delivery := float64(rx) / float64(max(sent, 1))
	fmt.Printf("flood: sent %d (%.1f Mbit/s), echoed %d (%.1f Mbit/s), delivery %.2f%%\n",
		sent, float64(sent)*float64(*size)*8/elapsed.Seconds()/1e6,
		rx, float64(receivedBytes.Load())*8/elapsed.Seconds()/1e6, 100*delivery)
	if delivery < *minRate || delivery > *maxRate {
		os.Exit(1)
	}
}

// watch sends a numbered datagram every interval and reports the longest
// time without an echo, which is how long an outage lasted.
func watch() {
	conn := dial()
	var received atomic.Int64
	var lastEcho atomic.Int64
	lastEcho.Store(time.Now().UnixNano())
	var longestGap atomic.Int64
	go func() {
		b := make([]byte, 2048)
		for {
			n, err := conn.Read(b)
			if err != nil {
				return
			}
			if n >= 8 {
				now := time.Now().UnixNano()
				gap := now - lastEcho.Swap(now)
				if gap > longestGap.Load() {
					longestGap.Store(gap)
				}
				received.Add(1)
			}
		}
	}()
	var sent int64
	end := time.Now().Add(*duration)
	ticker := time.NewTicker(*interval)
	for time.Now().Before(end) {
		<-ticker.C
		msg := make([]byte, 64)
		binary.BigEndian.PutUint64(msg, uint64(sent))
		conn.Write(msg)
		sent++
	}
	time.Sleep(500 * time.Millisecond)
	conn.Close()
	gap := time.Duration(longestGap.Load())
	if tail := time.Since(time.Unix(0, lastEcho.Load())) - 500*time.Millisecond; tail > gap {
		gap = tail
	}
	rx := received.Load()
	fmt.Printf("watch: sent %d, echoed %d (%.1f%%), longest gap %v\n", sent, rx, 100*float64(rx)/float64(sent), gap.Round(time.Millisecond))
	if (*maxGap > 0 && gap > *maxGap) || float64(rx)/float64(sent) < *minRate {
		os.Exit(1)
	}
}
