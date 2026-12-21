package memenet

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"sync"
	"time"
)

// Client manages an active MemeNet SDVN session (AS TCP control plane + GW UDP tunnel).
type Client struct {
	cfg   Config
	as    *asConn
	gw    *gwConn
	logon *LogonInfo

	rxCh    chan []byte
	closeCh chan struct{}
	once    sync.Once

	peers peerTable
}

// Connect authenticates to the MemeNet Auth Server and establishes the Gateway UDP tunnel.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	c := cfg.withDefaults()
	as, logon, err := asConnectAndAuth(ctx, c)
	if err != nil {
		return nil, err
	}
	if logon.GWHost == "" || logon.GWPort == 0 {
		as.close()
		return nil, fmt.Errorf("memenet: AS logon did not return a gateway endpoint")
	}
	gw, err := gwEstablish(ctx, c, logon)
	if err != nil {
		as.close()
		return nil, err
	}

	cl := &Client{
		cfg:     c,
		as:      as,
		gw:      gw,
		logon:   logon,
		rxCh:    make(chan []byte, 512),
		closeCh: make(chan struct{}),
	}
	go cl.asLoop()
	cl.sendLocalInfo()
	go cl.gwReadLoop()
	go cl.gwKeepaliveLoop()
	return cl, nil
}

// sendLocalInfo reports our LAN endpoint to the AS (cmd=9), as sdvnd's _send_local_info does after the tunnel is up.
func (c *Client) sendLocalInfo() {
	lanIP := "0.0.0.0"
	if conn, err := net.Dial("udp", c.gw.raddr.String()); err == nil {
		if la, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			lanIP = la.IP.String()
		}
		conn.Close()
	}
	port := 0
	if la, ok := c.gw.udp.LocalAddr().(*net.UDPAddr); ok {
		port = la.Port
	}
	body, _ := json.Marshal(map[string]any{"lanip": lanIP, "lanport": port})
	if err := c.as.send(asCmdLocalInfo, 0, body); err != nil {
		c.cfg.Logf("AS: send local info: %v", err)
	}
}

// ClientVIP returns the assigned virtual IPv4 address on the MemeNet overlay.
func (c *Client) ClientVIP() net.IP {
	if c.gw != nil && c.gw.cfg != nil && c.gw.cfg.ClientVIP != nil {
		return c.gw.cfg.ClientVIP
	}
	return net.ParseIP(c.logon.ClientVIP).To4()
}

// GatewayVIP returns the MemeNet Gateway's virtual IPv4 address.
func (c *Client) GatewayVIP() net.IP {
	if c.gw != nil && c.gw.cfg != nil {
		return c.gw.cfg.GatewayVIP
	}
	return nil
}

// Routes returns the overlay routes advertised for the tunnel.
func (c *Client) Routes() []net.IPNet {
	if c.gw != nil && c.gw.cfg != nil {
		return c.gw.cfg.Routes
	}
	return nil
}

// Devices returns peer devices discovered during AS logon/network switch.
func (c *Client) Devices() []PeerDevice {
	return c.logon.Devices
}

// Logon returns the AS logon metadata.
func (c *Client) Logon() *LogonInfo {
	return c.logon
}

// WriteIPv4 sends a raw IPv4 packet through the MemeNet Gateway tunnel.
func (c *Client) WriteIPv4(pkt []byte) error {
	return c.gw.sendIPv4(pkt)
}

// ReadIPv4 receives the next raw IPv4 packet from the MemeNet Gateway tunnel.
func (c *Client) ReadIPv4(ctx context.Context) ([]byte, error) {
	select {
	case pkt, ok := <-c.rxCh:
		if !ok {
			return nil, fmt.Errorf("memenet: tunnel closed")
		}
		return pkt, nil
	case <-c.closeCh:
		return nil, fmt.Errorf("memenet: tunnel closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close shuts down the Gateway UDP socket and Auth Server TCP connection.
func (c *Client) Close() error {
	c.once.Do(func() {
		close(c.closeCh)
		if c.gw != nil && c.gw.udp != nil {
			_ = c.gw.udp.Close()
		}
		if c.as != nil {
			_ = c.as.close()
		}
	})
	return nil
}

func (c *Client) asLoop() {
	// Keepalive ticker + drain server push notifications
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := c.as.send(asCmdKeepalive, 0, nil); err != nil {
					c.cfg.Logf("AS: keepalive error: %v", err)
					return
				}
			case <-c.closeCh:
				return
			}
		}
	}()

	for {
		cmd, ret, body, err := c.as.recv()
		if err != nil {
			select {
			case <-c.closeCh:
			default:
				c.cfg.Logf("AS: reader closed: %v", err)
			}
			return
		}
		if cmd == asCmdPeerStatus && ret == 0 {
			if p, ok := c.peers.apply(body); ok {
				c.cfg.Logf("AS: peer %q vip=%s online=%v", p.Name, p.VIP, p.Online)
			}
			continue
		}
		if cmd != asCmdKeepalive {
			c.cfg.Logf("AS: push cmd=%d ret=%d len=%d", cmd, ret, len(body))
		}
	}
}

func (c *Client) gwKeepaliveLoop() {
	// Immediate ICMP echo to the gateway so it learns our VIP.
	_ = c.gw.sendKeepalive(0)
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	var seq uint16 = 1
	for {
		select {
		case <-t.C:
			if err := c.gw.sendKeepalive(seq); err != nil {
				c.cfg.Logf("GW: keepalive error: %v", err)
			}
			seq++
		case <-c.closeCh:
			return
		}
	}
}

func (c *Client) gwReadLoop() {
	defer close(c.rxCh)
	buf := make([]byte, 4096)
	for {
		_ = c.gw.udp.SetReadDeadline(time.Time{})
		n, from, err := c.gw.udp.ReadFromUDP(buf)
		if err == nil && (!from.IP.Equal(c.gw.raddr.IP) || from.Port != c.gw.raddr.Port) {
			continue
		}
		if err != nil {
			select {
			case <-c.closeCh:
			default:
				c.cfg.Logf("GW: read error: %v", err)
			}
			return
		}
		cmd, _, payload, err := unpackGWFrame(buf[:n], c.gw.sa)
		if err != nil {
			c.cfg.Logf("GW: unpack error (len=%d): %v", n, err)
			continue
		}
		if cmd != gwCmdData || len(payload) < 14 {
			continue
		}
		etherType := binary.BigEndian.Uint16(payload[12:14])
		switch etherType {
		case 0x0800: // IPv4
			ipv4 := payload[14:]
			if len(ipv4) < 20 || (ipv4[0]>>4) != 4 {
				continue
			}
			pkt := make([]byte, len(ipv4))
			copy(pkt, ipv4)
			select {
			case c.rxCh <- pkt:
			default:
				// drop on backpressure
			}
		case 0x0806: // ARP request/reply
			c.handleARP(payload)
		default:
		}
	}
}

func (c *Client) handleARP(eth []byte) {
	// Ethernet(14) + ARP(28) = 42 bytes
	if len(eth) < 42 {
		return
	}
	arp := eth[14:42]
	op := binary.BigEndian.Uint16(arp[6:8])
	if op == 2 { // ARPOP_REPLY -> update gateway MAC
		c.gw.txMu.Lock()
		copy(c.gw.gwMAC[:], arp[8:14])
		c.gw.txMu.Unlock()
		return
	}
	if op != 1 { // ARPOP_REQUEST
		return
	}
	myVIP := c.ClientVIP()
	if myVIP == nil || !myVIP.Equal(net.IPv4(arp[24], arp[25], arp[26], arp[27])) {
		return
	}
	reply := make([]byte, 42)
	copy(reply[0:6], eth[6:12]) // dst MAC = requester
	copy(reply[6:12], c.gw.localMAC[:])
	reply[12], reply[13] = 0x08, 0x06
	copy(reply[14:20], arp[0:6])                // htype, ptype, hlen, plen
	binary.BigEndian.PutUint16(reply[20:22], 2) // ARPOP_REPLY
	copy(reply[22:28], c.gw.localMAC[:])
	copy(reply[28:32], myVIP.To4())
	copy(reply[32:38], arp[8:14])  // target MAC = sender MAC
	copy(reply[38:42], arp[14:18]) // target IP = sender IP
	dstVIP := c.GatewayVIP()
	if dstVIP == nil {
		dstVIP = net.IPv4zero
	}
	_ = c.gw.sendFrame(gwCmdData, dstVIP, reply)
}
