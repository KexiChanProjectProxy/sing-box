// Package faketcp carries datagrams over a TCP connection that user space has
// taken over with TCP_REPAIR, rewriting packets between UDP and TCP with eBPF
// programs (bpf/faketcp.c). It is Linux only and needs CAP_NET_ADMIN and
// CAP_BPF.
package faketcp

// The generated files are committed so a normal build needs no clang. To
// regenerate, run on a Linux host with clang and the libbpf headers, passing
// the directory that holds asm/types.h:
//
//	BPF_INCLUDE=/usr/include/$(uname -m)-linux-gnu go generate ./common/faketcp
//
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -tags linux -target bpfel -cflags "-O2 -g -Wall -Werror -mcpu=v3 -I${BPF_INCLUDE}" bpf bpf/faketcp.c
