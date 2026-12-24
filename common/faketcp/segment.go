package faketcp

import (
	"encoding/binary"

	E "github.com/sagernet/sing/common/exceptions"
)

// A datagram on the flow's UDP socket is a TCP segment without its first 8
// bytes (ports and seq): it starts at the TCP ack field. Offsets below are
// into the datagram, that is TCP header offset minus 8.
const (
	dgAck     = 0  // TCP 8: ack; zero on send, filled by the egress program
	dgOff     = 4  // TCP 12: data offset << 4 | instruction bits
	dgFlags   = 5  // TCP 13
	dgWindow  = 6  // TCP 14
	dgCsum    = 8  // TCP 16: partial checksum on send; seq (high half) on receive
	dgUrg     = 10 // TCP 18: zero on send; seq (low half) on receive
	dgTSOpt   = 12 // TCP 20: NOP NOP 8 10 TSval TSecr
	dgTSVal   = 16
	dgTSEcr   = 20
	tcpHeader = 20
	tcpTSLen  = 32
)

// TCP flags.
const (
	FlagFIN = 0x01
	FlagSYN = 0x02
	FlagRST = 0x04
	FlagPSH = 0x08
	FlagACK = 0x10
)

// Instruction bits for the egress program, carried in the reserved nibble.
const (
	instrKeepalive = 0x1
)

// Segment is a received segment as user space sees it.
type Segment struct {
	Seq     uint32
	Ack     uint32
	Flags   uint8
	Window  uint16
	HasTS   bool
	TSVal   uint32
	TSEcr   uint32
	Payload []byte
}

// SegmentEnd is the sequence number after the segment, counting FIN and SYN.
func (s *Segment) SegmentEnd() uint32 {
	end := s.Seq + uint32(len(s.Payload))
	if s.Flags&(FlagFIN|FlagSYN) != 0 {
		end++
	}
	return end
}

// HeaderLen is the size of the TCP header remainder that precedes the payload
// in a datagram.
func HeaderLen(timestamps bool) int {
	if timestamps {
		return tcpTSLen - 8
	}
	return tcpHeader - 8
}

// buildSegment writes the header remainder into dg[:HeaderLen] (the payload
// must already be at dg[HeaderLen:]) and stores the partial checksum of the
// bytes user space controls. The egress program adds the pseudo header,
// ports, seq, ack and timestamps, each of which is zero here.
func buildSegment(dg []byte, timestamps bool, flags uint8, window uint16, instr uint8) {
	hlen := HeaderLen(timestamps)
	clear(dg[:hlen])
	dg[dgOff] = uint8((hlen+8)/4) << 4
	dg[dgFlags] = flags
	binary.BigEndian.PutUint16(dg[dgWindow:], window)
	if timestamps {
		dg[dgTSOpt] = 1
		dg[dgTSOpt+1] = 1
		dg[dgTSOpt+2] = 8
		dg[dgTSOpt+3] = 10
	}
	sum := checksum(dg, 0)
	binary.BigEndian.PutUint16(dg[dgCsum:], sum)
	// The instruction bits are set after the sum: the program clears them.
	dg[dgOff] |= instr & 0x0f
}

// parseSegment reads a datagram written by the ingress program.
func parseSegment(dg []byte) (Segment, error) {
	if len(dg) < tcpHeader-8 {
		return Segment{}, E.New("faketcp: short segment")
	}
	hlen := int(dg[dgOff]>>4)*4 - 8
	if hlen < tcpHeader-8 || hlen > len(dg) {
		return Segment{}, E.New("faketcp: bad data offset")
	}
	s := Segment{
		Seq:     binary.BigEndian.Uint32(dg[dgCsum:]),
		Ack:     binary.BigEndian.Uint32(dg[dgAck:]),
		Flags:   dg[dgFlags],
		Window:  binary.BigEndian.Uint16(dg[dgWindow:]),
		Payload: dg[hlen:],
	}
	if hlen >= tcpTSLen-8 && dg[dgTSOpt] == 1 && dg[dgTSOpt+1] == 1 && dg[dgTSOpt+2] == 8 && dg[dgTSOpt+3] == 10 {
		s.HasTS = true
		s.TSVal = binary.BigEndian.Uint32(dg[dgTSVal:])
		s.TSEcr = binary.BigEndian.Uint32(dg[dgTSEcr:])
	}
	return s, nil
}

// checksum returns the folded one's complement sum of b (not inverted).
func checksum(b []byte, initial uint32) uint16 {
	sum := uint64(initial)
	for len(b) >= 8 {
		v := binary.BigEndian.Uint64(b)
		sum += v >> 32
		sum += v & 0xffffffff
		b = b[8:]
	}
	for len(b) >= 2 {
		sum += uint64(binary.BigEndian.Uint16(b))
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint64(b[0]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return uint16(sum)
}

func seqBefore(a, b uint32) bool {
	return int32(a-b) < 0
}
