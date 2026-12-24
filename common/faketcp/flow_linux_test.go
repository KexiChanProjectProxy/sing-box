//go:build (386 || amd64 || arm || arm64 || loong64 || mips64le || mipsle || ppc64le || riscv64) && linux

package faketcp

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestAdvanceWraps(t *testing.T) {
	v := uint32(0xfffffff0)
	advance(&v, 0)
	if v != 0 {
		t.Fatalf("did not advance across the wrap: %#x", v)
	}
	// Zero is an ordinary position, not "unset".
	advance(&v, 0xfffffa00)
	if v != 0 {
		t.Fatalf("moved back from zero to %#x", v)
	}
	advance(&v, 0x10)
	if v != 0x10 {
		t.Fatalf("did not advance from zero: %#x", v)
	}
}

func TestTransientErrors(t *testing.T) {
	for _, err := range []error{unix.ECONNREFUSED, unix.EHOSTUNREACH, unix.ENETUNREACH} {
		if !transientError(err) {
			t.Errorf("%v is not transient", err)
		}
	}
	for _, err := range []error{unix.EBADF, unix.EMSGSIZE} {
		if transientError(err) {
			t.Errorf("%v is transient", err)
		}
	}
}
