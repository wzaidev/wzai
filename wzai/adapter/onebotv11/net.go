package adapteronebot

import (
	"context"
	"fmt"
	"net"
)

// callFunc performs one OneBot API call. Both the forward and reverse
// transports implement it, so capability registration is shared.
type callFunc func(ctx context.Context, action string, params map[string]any, out any) error

// newListener binds a TCP listener, reporting a friendly error when the port
// is already in use.
func newListener(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("onebot: listen %s: %w", addr, err)
	}
	return ln, nil
}
