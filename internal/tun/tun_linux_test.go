//go:build linux

package tun

import (
	"context"
	"net"
	"testing"
	"time"
)

type silent struct{}

func (silent) ReadIPv4(ctx context.Context) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }
func (silent) WriteIPv4([]byte) error                       { return nil }

// Needs CAP_NET_ADMIN and /dev/net/tun; see docs/sync.md for the command.
func TestBridgeStopsWithoutTraffic(t *testing.T) {
	d, err := Open("olctest0")
	if err != nil {
		t.Skip(err)
	}
	if err := d.Configure(net.IPv4(25, 1, 2, 3), nil, nil, 1400); err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Bridge(ctx, d, silent{}, t.Logf) }()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Bridge did not stop")
	}
}
