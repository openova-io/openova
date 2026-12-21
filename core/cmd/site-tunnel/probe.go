package main

import (
	"context"
	"net"
	"time"
)

// dialProbe returns a probe that opens a TCP connection to the address and
// closes it at once. The peer's gateway address lies in the peer's node range,
// which is routed through the tunnel link, so an answer proves the tunnel
// carries traffic both ways.
func dialProbe(timeout time.Duration) func(ctx context.Context, addr string) error {
	d := net.Dialer{Timeout: timeout}
	return func(ctx context.Context, addr string) error {
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		return c.Close()
	}
}
