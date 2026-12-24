//go:build (386 || amd64 || arm || arm64 || loong64 || mips64le || mipsle || ppc64le || riscv64) && linux

package faketcp

import (
	"encoding/binary"
	"unsafe"

	E "github.com/sagernet/sing/common/exceptions"

	"golang.org/x/sys/unix"
)

const (
	// enum { TCP_NO_QUEUE, TCP_RECV_QUEUE, TCP_SEND_QUEUE } in include/net/tcp.h.
	tcpRecvQueue = 1
	tcpSendQueue = 2

	tcpiOptTimestamps = 1
	tcpiOptWscale     = 4
)

type tcpParams struct {
	timestamps bool
	sndWscale  uint8
	rcvWscale  uint8
	mss        uint16
	// advmss is the MSS this side advertised: the most the peer sends.
	advmss uint16
}

// readTCPParams reads what the handshake negotiated. golang.org/x/sys drops
// the window scale bitfields of struct tcp_info, so the raw bytes are read.
func readTCPParams(fd int) (tcpParams, error) {
	var info [232]byte
	size := uint32(len(info))
	_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.IPPROTO_TCP, unix.TCP_INFO,
		uintptr(unsafe.Pointer(&info[0])), uintptr(unsafe.Pointer(&size)), 0)
	if errno != 0 {
		return tcpParams{}, E.Cause(errno, "read TCP_INFO")
	}
	options := info[5]
	params := tcpParams{
		timestamps: options&tcpiOptTimestamps != 0,
		// tcpi_snd_mss at offset 16.
		mss: uint16(binary.NativeEndian.Uint32(info[16:])),
		// tcpi_advmss at offset 84.
		advmss: uint16(binary.NativeEndian.Uint32(info[84:])),
	}
	if options&tcpiOptWscale != 0 {
		params.sndWscale = info[6] & 0x0f
		params.rcvWscale = info[6] >> 4
	}
	return params, nil
}

type repairState struct {
	sndNxt    uint32
	rcvNxt    uint32
	timestamp uint32 // the socket's current TSval clock
}

// readQueues reads write_seq and rcv_nxt. The socket must be in repair mode.
func readQueues(fd int) (snd, rcv uint32, err error) {
	err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR_QUEUE, tcpSendQueue)
	if err != nil {
		return 0, 0, E.Cause(err, "select TCP_SEND_QUEUE")
	}
	s, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_QUEUE_SEQ)
	if err != nil {
		return 0, 0, E.Cause(err, "read send queue sequence")
	}
	err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR_QUEUE, tcpRecvQueue)
	if err != nil {
		return 0, 0, E.Cause(err, "select TCP_RECV_QUEUE")
	}
	r, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_QUEUE_SEQ)
	if err != nil {
		return 0, 0, E.Cause(err, "read recv queue sequence")
	}
	return uint32(s), uint32(r), nil
}

// peekRcvNxt enters repair mode just long enough to read rcv_nxt. Leaving
// repair mode makes the kernel send a window probe, which is an ACK.
func peekRcvNxt(fd int) (uint32, error) {
	err := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_ON)
	if err != nil {
		return 0, E.Cause(err, "enter TCP_REPAIR (need CAP_NET_ADMIN)")
	}
	_, rcv, err := readQueues(fd)
	offErr := unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_OFF)
	if err != nil {
		return 0, err
	}
	if offErr != nil {
		return 0, E.Cause(offErr, "leave TCP_REPAIR")
	}
	return rcv, nil
}

// freeze puts the socket in repair mode for good and reads its state. From
// here the kernel neither sends on it nor tears it down on close.
func freeze(fd int) (repairState, error) {
	// TCP_TIMESTAMP is read before repair: in repair mode it is write-only
	// on some kernels.
	ts, err := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_TIMESTAMP)
	if err != nil {
		return repairState{}, E.Cause(err, "read TCP_TIMESTAMP")
	}
	err = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_REPAIR, unix.TCP_REPAIR_ON)
	if err != nil {
		return repairState{}, E.Cause(err, "enter TCP_REPAIR (need CAP_NET_ADMIN)")
	}
	snd, rcv, err := readQueues(fd)
	if err != nil {
		return repairState{}, err
	}
	return repairState{sndNxt: snd, rcvNxt: rcv, timestamp: uint32(ts)}, nil
}
