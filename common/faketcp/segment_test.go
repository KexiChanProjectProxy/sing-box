package faketcp

import (
	"encoding/binary"
	"testing"
)

// completeChecksum does what the egress program does to a built segment:
// fill seq, ack and timestamps and finish the checksum.
func completeChecksum(t *testing.T, tcp []byte, src, dst [4]byte, seq, ack, tsval, tsecr uint32) {
	t.Helper()
	partial := binary.BigEndian.Uint16(tcp[16:])
	tcp[12] &^= 0x0f
	binary.BigEndian.PutUint32(tcp[4:], seq)
	binary.BigEndian.PutUint32(tcp[8:], ack)
	words := make([]byte, 0, 40)
	words = append(words, src[:]...)
	words = append(words, dst[:]...)
	words = binary.BigEndian.AppendUint32(words, 6)
	words = binary.BigEndian.AppendUint32(words, uint32(len(tcp)))
	words = append(words, tcp[0:4]...)
	words = binary.BigEndian.AppendUint32(words, seq)
	words = binary.BigEndian.AppendUint32(words, ack)
	words = binary.BigEndian.AppendUint32(words, uint32(partial))
	if int(tcp[12]>>4)*4 >= tcpTSLen {
		binary.BigEndian.PutUint32(tcp[24:], tsval)
		binary.BigEndian.PutUint32(tcp[28:], tsecr)
		words = binary.BigEndian.AppendUint32(words, tsval)
		words = binary.BigEndian.AppendUint32(words, tsecr)
	}
	binary.BigEndian.PutUint16(tcp[16:], ^checksum(words, 0))
}

func TestSegmentChecksum(t *testing.T) {
	src, dst := [4]byte{10, 0, 0, 1}, [4]byte{10, 0, 0, 2}
	for _, timestamps := range []bool{false, true} {
		for _, size := range []int{0, 1, 7, 1448} {
			hlen := HeaderLen(timestamps)
			dg := make([]byte, hlen+size)
			for i := hlen; i < len(dg); i++ {
				dg[i] = byte(i * 7)
			}
			buildSegment(dg, timestamps, FlagACK|FlagPSH, 0xffff, instrKeepalive)
			// The datagram starts at TCP byte 8; prepend ports and seq.
			tcp := append([]byte{0x24, 0xe3, 0xd4, 0x31, 0, 0, 0, 0}, dg...)
			completeChecksum(t, tcp, src, dst, 0xdeadbeef, 0x01020304, 1000, 2000)
			pseudo := append(append(append([]byte{}, src[:]...), dst[:]...), 0, 6, byte(len(tcp)>>8), byte(len(tcp)))
			if got := checksum(tcp, uint32(checksum(pseudo, 0))); got != 0xffff {
				t.Errorf("timestamps=%v size=%d: segment sums to %#x, want 0xffff", timestamps, size, got)
			}
		}
	}
}

func TestParseSegment(t *testing.T) {
	hlen := HeaderLen(true)
	dg := make([]byte, hlen+3)
	copy(dg[hlen:], "abc")
	buildSegment(dg, true, FlagACK|FlagFIN, 1234, 0)
	// What the ingress program leaves: seq where checksum and urgent were.
	binary.BigEndian.PutUint32(dg[dgCsum:], 0xfffffffe)
	binary.BigEndian.PutUint32(dg[dgAck:], 77)
	binary.BigEndian.PutUint32(dg[dgTSVal:], 5)
	binary.BigEndian.PutUint32(dg[dgTSEcr:], 6)
	s, err := parseSegment(dg)
	if err != nil {
		t.Fatal(err)
	}
	if s.Seq != 0xfffffffe || s.Ack != 77 || s.Window != 1234 || !s.HasTS || s.TSVal != 5 || s.TSEcr != 6 || string(s.Payload) != "abc" {
		t.Fatalf("parsed %+v", s)
	}
	// 3 bytes of payload and a FIN wrap past zero.
	if end := s.SegmentEnd(); end != 2 {
		t.Fatalf("SegmentEnd = %d, want 2", end)
	}
	if _, err := parseSegment(dg[:5]); err == nil {
		t.Fatal("short segment parsed")
	}
}
