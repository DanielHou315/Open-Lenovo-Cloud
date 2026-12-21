package tun

import (
	"context"
	"fmt"
	"net"
	"sync"
)

// PacketTransport is the L3 IPv4 packet interface implemented by memenet.Client.
type PacketTransport interface {
	ReadIPv4(ctx context.Context) ([]byte, error)
	WriteIPv4(pkt []byte) error
}

// Device represents an OS kernel L3 TUN device (utun on macOS, /dev/net/tun on Linux).
type Device interface {
	Name() string
	ReadIPv4(buf []byte) (int, error)
	WriteIPv4(pkt []byte) error
	Configure(clientVIP, gatewayVIP net.IP, routes []net.IPNet, mtu int) error
	Close() error
}

// Bridge pumps IPv4 packets bidirectionally between a kernel TUN device and a MemeNet Client.
func Bridge(ctx context.Context, dev Device, transport PacketTransport, logf func(string, ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	// TUN -> MemeNet
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 4096)
		for {
			n, err := dev.ReadIPv4(buf)
			if err != nil {
				errCh <- fmt.Errorf("tun read: %w", err)
				return
			}
			if n < 20 || (buf[0]>>4) != 4 {
				continue
			}
			if err := transport.WriteIPv4(buf[:n]); err != nil {
				logf("tun -> memenet write error: %v", err)
			}
		}
	}()

	// MemeNet -> TUN
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			pkt, err := transport.ReadIPv4(ctx)
			if err != nil {
				errCh <- fmt.Errorf("memenet read: %w", err)
				return
			}
			if err := dev.WriteIPv4(pkt); err != nil {
				logf("memenet -> tun write error: %v", err)
			}
		}
	}()

	var retErr error
	select {
	case <-ctx.Done():
		retErr = ctx.Err()
	case retErr = <-errCh:
	}
	_ = dev.Close()
	wg.Wait()
	return retErr
}
