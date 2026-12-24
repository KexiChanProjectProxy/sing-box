package anytls

import (
	"context"
	"net"
)

type fakeTCPDialHookKey struct{}

// contextWithDialHook makes dialOut call hook with each new connection to
// the server, before anything is sent on it.
func contextWithDialHook(ctx context.Context, hook func(conn net.Conn) error) context.Context {
	return context.WithValue(ctx, fakeTCPDialHookKey{}, hook)
}

func dialHookFromContext(ctx context.Context) func(conn net.Conn) error {
	hook, _ := ctx.Value(fakeTCPDialHookKey{}).(func(conn net.Conn) error)
	return hook
}
