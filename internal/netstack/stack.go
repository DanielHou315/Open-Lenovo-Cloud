package netstack

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// PacketTransport is the L3 IPv4 packet interface implemented by memenet.Client.
type PacketTransport interface {
	ReadIPv4(ctx context.Context) ([]byte, error)
	WriteIPv4(pkt []byte) error
}

// Stack wraps a rootless gVisor userspace TCP/IP stack attached to a PacketTransport.
type Stack struct {
	s      *stack.Stack
	ep     *channel.Endpoint
	nicID  tcpip.NICID
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New creates a userspace IPv4 TCP/IP stack bound to clientVIP and wired to transport.
func New(parentCtx context.Context, clientVIP net.IP, mtu uint32, transport PacketTransport, logf func(string, ...any)) (*Stack, error) {
	v4 := clientVIP.To4()
	if v4 == nil {
		return nil, fmt.Errorf("netstack: invalid IPv4 address %v", clientVIP)
	}
	if mtu == 0 {
		mtu = 1400
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}

	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocol,
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
			icmp.NewProtocol4,
		},
	})

	// Enable TCP SACK & reasonable receive/send buffers for high-RTT WAN SMB transfers.
	sack := tcpip.TCPSACKEnabled(true)
	_ = s.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)

	ep := channel.New(512, mtu, "")
	const nicID tcpip.NICID = 1
	if err := s.CreateNIC(nicID, ep); err != nil {
		return nil, fmt.Errorf("netstack: CreateNIC: %v", err)
	}

	addr4 := netip.AddrFrom4([4]byte{v4[0], v4[1], v4[2], v4[3]})
	protoAddr := tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: netip.PrefixFrom(addr4, 8), // 25.0.0.0/8 overlay
	}
	if err := s.AddProtocolAddress(nicID, protoAddr, stack.AddressProperties{}); err != nil {
		return nil, fmt.Errorf("netstack: AddProtocolAddress: %v", err)
	}

	// Route all IPv4 traffic through nicID.
	s.SetRouteTable([]tcpip.Route{
		{
			Destination: header.IPv4EmptySubnet,
			NIC:         nicID,
		},
	})

	ctx, cancel := context.WithCancel(parentCtx)
	ns := &Stack{
		s:      s,
		ep:     ep,
		nicID:  nicID,
		cancel: cancel,
	}

	// Pump: transport RX -> gVisor netstack
	ns.wg.Add(1)
	go func() {
		defer ns.wg.Done()
		for {
			pkt, err := transport.ReadIPv4(ctx)
			if err != nil {
				return
			}
			pkb := stack.NewPacketBuffer(stack.PacketBufferOptions{
				Payload: buffer.MakeWithData(pkt),
			})
			ep.InjectInbound(header.IPv4ProtocolNumber, pkb)
			pkb.DecRef()
		}
	}()

	// Pump: gVisor netstack TX -> transport
	ns.wg.Add(1)
	go func() {
		defer ns.wg.Done()
		for {
			pkb := ep.ReadContext(ctx)
			if pkb == nil {
				return
			}
			raw := pkb.ToView().AsSlice()
			pkt := make([]byte, len(raw))
			copy(pkt, raw)
			pkb.DecRef()
			if err := transport.WriteIPv4(pkt); err != nil {
				logf("netstack: WriteIPv4 error: %v", err)
			}
		}
	}()

	return ns, nil
}

// DialTCP opens a TCP connection through the userspace stack to targetIP:port.
func (n *Stack) DialTCP(ctx context.Context, targetIP net.IP, port uint16) (net.Conn, error) {
	v4 := targetIP.To4()
	if v4 == nil {
		return nil, fmt.Errorf("netstack: invalid target IPv4 %v", targetIP)
	}
	addr := tcpip.FullAddress{
		NIC:  n.nicID,
		Addr: tcpip.AddrFrom4Slice(v4),
		Port: port,
	}
	return gonet.DialContextTCP(ctx, n.s, addr, ipv4.ProtocolNumber)
}

// ListenTCP listens on a TCP port inside the userspace stack (useful for testing/reverse services).
func (n *Stack) ListenTCP(port uint16) (net.Listener, error) {
	addr := tcpip.FullAddress{
		NIC:  n.nicID,
		Port: port,
	}
	return gonet.ListenTCP(n.s, addr, ipv4.ProtocolNumber)
}

// ForwardTCP listens on localAddr on the host OS and forwards every accepted TCP connection
// through the userspace MemeNet stack to targetIP:targetPort.
func (n *Stack) ForwardTCP(ctx context.Context, listenAddr string, targetIP net.IP, targetPort uint16, logf func(string, ...any)) (net.Listener, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("forward listen %s: %w", listenAddr, err)
	}

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				up, err := n.DialTCP(ctx, targetIP, targetPort)
				if err != nil {
					logf("forward %s -> %s:%d dial error: %v", listenAddr, targetIP, targetPort, err)
					return
				}
				defer up.Close()
				pipeBidirectional(c, up)
			}(clientConn)
		}
	}()
	return ln, nil
}

func pipeBidirectional(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if tc, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = tc.CloseWrite()
		}
	}
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
}

// Close shuts down the userspace stack and packet pumps.
func (n *Stack) Close() error {
	n.cancel()
	n.ep.Close()
	n.s.Close()
	n.wg.Wait()
	return nil
}
