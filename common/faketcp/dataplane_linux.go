//go:build (386 || amd64 || arm || arm64 || loong64 || mips64le || mipsle || ppc64le || riscv64) && linux

package faketcp

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/sagernet/netlink"
	E "github.com/sagernet/sing/common/exceptions"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
	"golang.org/x/sys/unix"
)

// MaxFlows is MAX_FLOWS in bpf/faketcp.c.
const MaxFlows = 4096

// Flow states, as in bpf/faketcp.c.
const (
	stateFree        = 0
	stateHandover    = 1
	stateEstablished = 2
	stateClosing     = 3
	stateGuard       = 4
)

const flowFlagTimestamps = 1

// flowState mirrors struct flow in bpf/faketcp.c. It lives in the mmapped
// flows array and is shared with the programs, so every field is accessed
// atomically.
type flowState struct {
	State         uint32
	Flags         uint32
	SndNxt        uint32
	RcvNxt        uint32
	HandoverRcv   uint32
	TSRecent      uint32
	TSOffset      uint32
	TCPPort       uint16 // network order
	UDPPort       uint16 // network order
	RxPackets     uint64
	RxBytes       uint64
	TxPackets     uint64
	TxBytes       uint64
	RxPassed      uint64
	KernelDropped uint64
	TxDropped     uint64
	TSSeen        uint32
	_             uint32
}

const flowStateSize = int(unsafe.Sizeof(flowState{}))

// XDPMode selects how the ingress program is attached.
type XDPMode string

const (
	XDPModeAuto    XDPMode = ""
	XDPModeNative  XDPMode = "native"
	XDPModeGeneric XDPMode = "generic"
)

// Dataplane holds the loaded programs and maps. One is shared by every flow
// in the process.
type Dataplane struct {
	access  sync.Mutex
	objects bpfObjects
	memory  []byte
	links   map[int][]io.Closer
	used    [MaxFlows]bool
	next    uint32
	// flows are the flows not yet released, which Close releases.
	flows  map[uint32]*Flow
	closed bool
}

func NewDataplane() (*Dataplane, error) {
	err := rlimit.RemoveMemlock()
	if err != nil {
		return nil, E.Cause(err, "remove memlock limit")
	}
	d := &Dataplane{links: make(map[int][]io.Closer), flows: make(map[uint32]*Flow)}
	err = loadBpfObjects(&d.objects, nil)
	if err != nil {
		return nil, E.Cause(err, "load faketcp programs")
	}
	if int(d.objects.Flows.ValueSize()) != flowStateSize {
		d.objects.Close()
		return nil, E.New("faketcp: struct flow is ", d.objects.Flows.ValueSize(), " bytes, want ", flowStateSize)
	}
	size := MaxFlows * flowStateSize
	pageSize := unix.Getpagesize()
	size = (size + pageSize - 1) / pageSize * pageSize
	d.memory, err = unix.Mmap(d.objects.Flows.FD(), 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		d.objects.Close()
		return nil, E.Cause(err, "mmap flows")
	}
	return d, nil
}

// Attach installs the programs on an interface. Flows whose packets use
// another interface are not rewritten. It returns the XDP mode used when it
// attached them, and an empty mode when they already were.
func (d *Dataplane) Attach(ifname string, mode XDPMode) (XDPMode, error) {
	iface, err := net.InterfaceByName(ifname)
	if err != nil {
		return "", err
	}
	// The programs parse Ethernet frames.
	switch linkType(ifname) {
	case unix.ARPHRD_ETHER, unix.ARPHRD_LOOPBACK:
	default:
		return "", E.New("faketcp: ", ifname, " is not an Ethernet interface")
	}
	d.access.Lock()
	defer d.access.Unlock()
	if d.closed {
		return "", errDataplaneClosed
	}
	if _, loaded := d.links[iface.Index]; loaded {
		return "", nil
	}
	used := mode
	var xdp link.Link
	switch mode {
	case XDPModeNative:
		xdp, err = link.AttachXDP(link.XDPOptions{Program: d.objects.FaketcpIngress, Interface: iface.Index, Flags: link.XDPDriverMode})
	case XDPModeGeneric:
		xdp, err = link.AttachXDP(link.XDPOptions{Program: d.objects.FaketcpIngress, Interface: iface.Index, Flags: link.XDPGenericMode})
	default:
		used = XDPModeNative
		xdp, err = link.AttachXDP(link.XDPOptions{Program: d.objects.FaketcpIngress, Interface: iface.Index, Flags: link.XDPDriverMode})
		if err != nil {
			used = XDPModeGeneric
			xdp, err = link.AttachXDP(link.XDPOptions{Program: d.objects.FaketcpIngress, Interface: iface.Index, Flags: link.XDPGenericMode})
		}
	}
	if err != nil {
		return "", E.Cause(err, "attach xdp to ", ifname)
	}
	var tc io.Closer
	if os.Getenv(envLegacyTC) == "" {
		tc, err = link.AttachTCX(link.TCXOptions{Program: d.objects.FaketcpEgress, Interface: iface.Index, Attach: ebpf.AttachTCXEgress})
	}
	if tc == nil {
		// TCX needs Linux 6.6; older kernels take a clsact filter.
		tc, err = attachClsact(iface.Index, d.objects.FaketcpEgress)
	}
	if err != nil {
		xdp.Close()
		return "", E.Cause(err, "attach tc egress to ", ifname)
	}
	d.links[iface.Index] = []io.Closer{xdp, tc}
	return used, nil
}

var errDataplaneClosed = E.New("faketcp: dataplane closed")

// linkType reads the interface's ARPHRD type, or -1.
func linkType(ifname string) int {
	content, err := os.ReadFile("/sys/class/net/" + ifname + "/type")
	if err != nil {
		return -1
	}
	t, err := strconv.Atoi(strings.TrimSpace(string(content)))
	if err != nil {
		return -1
	}
	return t
}

// envLegacyTC forces the clsact attachment, which TCX kernels also have,
// so that it can be tested there.
const envLegacyTC = "SING_BOX_FAKETCP_LEGACY_TC"

// clsactFilter is the handle and priority of our egress filter ("FT"). A
// filter left by a process that died is replaced, not duplicated.
const clsactFilter = 0x4654

type clsactLink struct {
	filter *netlink.BpfFilter
}

func (l *clsactLink) Close() error {
	return netlink.FilterDel(l.filter)
}

// attachClsact adds a clsact qdisc if the interface has none and our egress
// filter to it. Unlike a TCX link the filter outlives the process; Close
// removes it, and the next start replaces one left behind.
func attachClsact(ifindex int, program *ebpf.Program) (io.Closer, error) {
	qdisc := &netlink.GenericQdisc{
		QdiscAttrs: netlink.QdiscAttrs{
			LinkIndex: ifindex,
			Handle:    netlink.MakeHandle(0xffff, 0),
			Parent:    netlink.HANDLE_CLSACT,
		},
		QdiscType: "clsact",
	}
	err := netlink.QdiscAdd(qdisc)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, E.Cause(err, "add clsact qdisc")
	}
	filter := &netlink.BpfFilter{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: ifindex,
			Parent:    netlink.HANDLE_MIN_EGRESS,
			Handle:    netlink.MakeHandle(0, clsactFilter),
			Protocol:  unix.ETH_P_ALL,
			Priority:  clsactFilter,
		},
		Fd:           program.FD(),
		Name:         "faketcp_egress",
		DirectAction: true,
	}
	err = netlink.FilterReplace(filter)
	if err != nil {
		return nil, E.Cause(err, "add clsact filter")
	}
	return &clsactLink{filter: filter}, nil
}

// Close releases every flow, detaches the programs and unloads them. The
// flows array stays mapped: goroutines of flows being torn down may still
// read it, and it is small.
func (d *Dataplane) Close() error {
	d.access.Lock()
	if d.closed {
		d.access.Unlock()
		return nil
	}
	d.closed = true
	flows := make([]*Flow, 0, len(d.flows))
	for _, flow := range d.flows {
		flows = append(flows, flow)
	}
	d.access.Unlock()
	for _, flow := range flows {
		flow.Close()
		flow.release()
	}
	d.access.Lock()
	defer d.access.Unlock()
	for _, links := range d.links {
		for _, l := range links {
			l.Close()
		}
	}
	d.links = nil
	return d.objects.Close()
}

func (d *Dataplane) state(id uint32) *flowState {
	return (*flowState)(unsafe.Pointer(&d.memory[int(id)*flowStateSize]))
}

func (d *Dataplane) allocate() (uint32, *flowState, error) {
	d.access.Lock()
	defer d.access.Unlock()
	if d.closed {
		return 0, nil, errDataplaneClosed
	}
	for i := 0; i < MaxFlows; i++ {
		id := (d.next + uint32(i)) % MaxFlows
		if !d.used[id] {
			d.used[id] = true
			d.next = id + 1
			s := d.state(id)
			atomic.StoreUint32(&s.State, stateFree)
			*s = flowState{}
			return id, s, nil
		}
	}
	return 0, nil, E.New("faketcp: too many flows")
}

// addPair counts a flow for its address pair in pair_index; removePair
// undoes it.
func (d *Dataplane) addPair(key bpfTuple) error {
	key.LocalPort, key.RemotePort = 0, 0
	d.access.Lock()
	defer d.access.Unlock()
	var count uint32
	d.objects.PairIndex.Lookup(&key, &count)
	count++
	return d.objects.PairIndex.Put(&key, &count)
}

func (d *Dataplane) removePair(key bpfTuple) {
	key.LocalPort, key.RemotePort = 0, 0
	d.access.Lock()
	defer d.access.Unlock()
	var count uint32
	if d.objects.PairIndex.Lookup(&key, &count) != nil {
		return
	}
	if count <= 1 {
		d.objects.PairIndex.Delete(&key)
		return
	}
	count--
	d.objects.PairIndex.Put(&key, &count)
}

// deleteIndex removes key from index if it still names flow id: a tuple
// given back early may already belong to another flow.
func (d *Dataplane) deleteIndex(index *ebpf.Map, key *bpfTuple, id uint32) {
	var current uint32
	if index.Lookup(key, &current) == nil && current == id {
		index.Delete(key)
	}
}

func (d *Dataplane) release(id uint32) {
	d.access.Lock()
	defer d.access.Unlock()
	d.used[id] = false
	delete(d.flows, id)
}

var (
	sharedAccess sync.Mutex
	shared       *Dataplane
	sharedUsers  int
)

// Acquire returns the process's dataplane, loading it on first use. Each
// caller calls Release when done; the last one detaches the programs.
func Acquire() (*Dataplane, error) {
	sharedAccess.Lock()
	defer sharedAccess.Unlock()
	if shared == nil {
		d, err := NewDataplane()
		if err != nil {
			return nil, err
		}
		shared = d
	}
	sharedUsers++
	return shared, nil
}

// Release gives back a dataplane from Acquire.
func (d *Dataplane) Release() {
	sharedAccess.Lock()
	defer sharedAccess.Unlock()
	if shared != d {
		return
	}
	sharedUsers--
	if sharedUsers == 0 {
		shared = nil
		d.Close()
	}
}

// InterfaceFor returns the name of the interface that holds addr.
func InterfaceFor(addr netip.Addr) (string, error) {
	addr = addr.Unmap()
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			prefix, isPrefix := a.(*net.IPNet)
			if !isPrefix {
				continue
			}
			ip, ok := netip.AddrFromSlice(prefix.IP)
			if ok && ip.Unmap() == addr {
				return iface.Name, nil
			}
		}
	}
	return "", E.New("faketcp: no interface holds ", addr)
}
