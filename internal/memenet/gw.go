package memenet

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	gwHeaderSize   = 9
	gwProtoVersion = 0x04

	gwCmdData        uint16 = 0x01
	gwCmdError       uint16 = 0x0b
	gwCmdHello       uint16 = 0x0e
	gwCmdR3          uint16 = 0x0f
	gwCmdI1          uint16 = 0x18
	gwCmdI2          uint16 = 0x19
	gwCmdI3          uint16 = 0x1a
	gwCmdR1          uint16 = 0x1b
	gwCmdR2          uint16 = 0x1c
	gwCmdCfgGet      uint16 = 0x1f
	gwCmdBuildTunnel uint16 = 0x20

	gwAlgoNone   = 10
	gwAlgoRC4    = 20
	gwAlgoAES256 = 50

	gwHMACNone = 10
	gwHMACMD5  = 20
	gwHMACSHA1 = 30
)

type gwSA struct {
	algoType    int
	hmacType    int
	keyLen      int
	blockSize   int
	hmacLen     int
	hmacEnabled bool // enabled only after BuildTunnel succeeds (sdvnd flag 0x958)
	encKey      [32]byte
	iv          [32]byte
}

func algoFromLevel(level int) (algoType, hmacType int) {
	switch level {
	case 1:
		return gwAlgoNone, gwHMACNone
	case 2:
		return gwAlgoRC4, gwHMACMD5
	default:
		return gwAlgoAES256, gwHMACSHA1
	}
}

func newGWSA(secret []byte, algoType, hmacType int) *gwSA {
	sa := &gwSA{
		algoType: algoType,
		hmacType: hmacType,
	}
	k1 := md5Sum(secret)
	k2 := md5Sum(k1[:])
	iv1 := md5Sum(k2[:])
	iv2 := md5Sum(iv1[:])
	copy(sa.encKey[:16], k1[:])
	copy(sa.encKey[16:], k2[:])
	copy(sa.iv[:16], iv1[:])
	copy(sa.iv[16:], iv2[:])

	switch algoType {
	case gwAlgoNone:
		sa.keyLen = 16
		sa.blockSize = 1
	case gwAlgoRC4:
		sa.keyLen = 16
		sa.blockSize = 1
	default:
		sa.keyLen = 32
		sa.blockSize = 16
	}
	switch hmacType {
	case gwHMACNone, gwHMACMD5:
		sa.hmacLen = 16
	default:
		sa.hmacLen = 20
	}
	return sa
}

func (sa *gwSA) seal(raw []byte) ([]byte, error) {
	paddedLen := (len(raw) + sa.blockSize - 1) &^ (sa.blockSize - 1)
	padLen := paddedLen - len(raw)

	tailLen := 0
	if sa.hmacEnabled {
		tailLen = 1 + sa.hmacLen
	}
	buf := make([]byte, paddedLen+tailLen)
	copy(buf, raw)

	switch sa.algoType {
	case gwAlgoNone:
		// plaintext
	case gwAlgoRC4:
		enc, err := rc4XOR(sa.encKey[:16], buf[:paddedLen])
		if err != nil {
			return nil, err
		}
		copy(buf[:paddedLen], enc)
	case gwAlgoAES256:
		enc, err := aesCBCEncryptStateless(sa.encKey[:32], sa.iv[:16], buf[:paddedLen])
		if err != nil {
			return nil, err
		}
		copy(buf[:paddedLen], enc)
	default:
		return nil, fmt.Errorf("gw sa: unsupported algo %d", sa.algoType)
	}

	if !sa.hmacEnabled {
		return buf, nil
	}

	buf[paddedLen] = byte(padLen)

	var tag []byte
	switch sa.hmacType {
	case gwHMACNone:
		tag = make([]byte, 16)
	case gwHMACMD5:
		tag = hmacMD5(sa.encKey[:sa.keyLen], buf[:paddedLen+1])
	case gwHMACSHA1:
		tag = hmacSHA1(sa.encKey[:sa.keyLen], buf[:paddedLen+1])
	default:
		return nil, fmt.Errorf("gw sa: unsupported hmac %d", sa.hmacType)
	}
	copy(buf[paddedLen+1:], tag)
	return buf, nil
}

func (sa *gwSA) open(pkt []byte) ([]byte, error) {
	ct := pkt
	if sa.hmacEnabled {
		if len(pkt) < sa.hmacLen+1+gwHeaderSize {
			return nil, fmt.Errorf("gw sa: packet too short (%d)", len(pkt))
		}
		bodyEnd := len(pkt) - sa.hmacLen
		gotTag := pkt[bodyEnd:]

		var wantTag []byte
		switch sa.hmacType {
		case gwHMACNone:
			wantTag = make([]byte, 16)
		case gwHMACMD5:
			wantTag = hmacMD5(sa.encKey[:sa.keyLen], pkt[:bodyEnd])
		case gwHMACSHA1:
			wantTag = hmacSHA1(sa.encKey[:sa.keyLen], pkt[:bodyEnd])
		default:
			return nil, fmt.Errorf("gw sa: unsupported hmac %d", sa.hmacType)
		}
		if !bytes.Equal(gotTag, wantTag) {
			return nil, fmt.Errorf("gw sa: hmac mismatch")
		}
		ct = pkt[:bodyEnd-1]
	} else if len(pkt) < gwHeaderSize {
		return nil, fmt.Errorf("gw sa: packet too short (%d)", len(pkt))
	}

	switch sa.algoType {
	case gwAlgoNone:
		out := make([]byte, len(ct))
		copy(out, ct)
		return out, nil
	case gwAlgoRC4:
		return rc4XOR(sa.encKey[:16], ct)
	case gwAlgoAES256:
		return aesCBCDecryptStateless(sa.encKey[:32], sa.iv[:16], ct)
	default:
		return nil, fmt.Errorf("gw sa: unsupported algo %d", sa.algoType)
	}
}

func packGWFrame(cmd uint16, dstVIP net.IP, payload []byte, sa *gwSA) ([]byte, error) {
	rawLen := gwHeaderSize + len(payload)
	if (cmd == gwCmdCfgGet || cmd == gwCmdBuildTunnel || cmd == 0x22) && rawLen <= 21 {
		rawLen = 22
	}
	raw := make([]byte, rawLen)
	binary.BigEndian.PutUint16(raw[0:2], cmd)
	binary.BigEndian.PutUint16(raw[2:4], uint16(len(payload)))
	raw[4] = gwProtoVersion
	if v4 := dstVIP.To4(); v4 != nil {
		copy(raw[5:9], v4)
	} else {
		raw[5], raw[6], raw[7], raw[8] = 0xff, 0xff, 0xff, 0xff
	}
	copy(raw[gwHeaderSize:], payload)

	if sa == nil {
		return raw, nil
	}
	return sa.seal(raw)
}

func unpackGWFrame(pkt []byte, sa *gwSA) (cmd uint16, dstVIP net.IP, payload []byte, err error) {
	plain := pkt
	if sa != nil {
		plain, err = sa.open(pkt)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	if len(plain) < gwHeaderSize {
		return 0, nil, nil, fmt.Errorf("gw unpack: packet too short (%d)", len(plain))
	}
	if (plain[4] & 0x0e) != gwProtoVersion {
		return 0, nil, nil, fmt.Errorf("gw unpack: unexpected version byte 0x%02x", plain[4])
	}
	cmd = binary.BigEndian.Uint16(plain[0:2])
	pLen := int(binary.BigEndian.Uint16(plain[2:4]))
	if gwHeaderSize+pLen > len(plain) {
		return 0, nil, nil, fmt.Errorf("gw unpack: truncated payload (%d > %d)", pLen, len(plain)-gwHeaderSize)
	}
	dstVIP = net.IPv4(plain[5], plain[6], plain[7], plain[8])
	payload = make([]byte, pLen)
	copy(payload, plain[gwHeaderSize:gwHeaderSize+pLen])
	return cmd, dstVIP, payload, nil
}

// GWConfig holds the tunnel config returned by Gateway CfgGet.
type GWConfig struct {
	ClientVIP  net.IP
	GatewayVIP net.IP
	SubnetMask net.IPMask
	Routes     []net.IPNet
	RawJSON    string
}

type gwRoute struct {
	net     net.IPNet
	nexthop net.IP
}

type gwConn struct {
	raddr    *net.UDPAddr
	udp      *net.UDPConn
	sa       *gwSA
	localMAC [6]byte
	gwMAC    [6]byte
	cfg      *GWConfig
	gwRoutes []gwRoute
	txMu     sync.Mutex
}

func (g *gwConn) sendFrame(cmd uint16, dstVIP net.IP, payload []byte) error {
	g.txMu.Lock()
	defer g.txMu.Unlock()
	wire, err := packGWFrame(cmd, dstVIP, payload, g.sa)
	if err != nil {
		return err
	}
	_, err = g.udp.WriteToUDP(wire, g.raddr)
	return err
}

func (g *gwConn) recvFrame(timeout time.Duration) (cmd uint16, dstVIP net.IP, payload []byte, err error) {
	if timeout > 0 {
		_ = g.udp.SetReadDeadline(time.Now().Add(timeout))
	} else {
		_ = g.udp.SetReadDeadline(time.Time{})
	}
	buf := make([]byte, 4096)
	for {
		n, from, err := g.udp.ReadFromUDP(buf)
		if err != nil {
			return 0, nil, nil, err
		}
		if !from.IP.Equal(g.raddr.IP) || from.Port != g.raddr.Port {
			continue
		}
		return unpackGWFrame(buf[:n], g.sa)
	}
}

func (g *gwConn) sendAndExpect(sendCmd uint16, payload []byte, expectCmd uint16) ([]byte, error) {
	var lastErr error
	for try := 0; try < 3; try++ {
		if err := g.sendFrame(sendCmd, net.IPv4zero, payload); err != nil {
			lastErr = err
			continue
		}
		cmd, _, resp, err := g.recvFrame(4 * time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		if cmd == gwCmdError {
			var code uint32
			if len(resp) >= 4 {
				code = binary.BigEndian.Uint32(resp[:4])
			}
			return nil, fmt.Errorf("gw error response code %d (for cmd 0x%x)", code, sendCmd)
		}
		if cmd != expectCmd {
			lastErr = fmt.Errorf("gw unexpected cmd 0x%x (want 0x%x)", cmd, expectCmd)
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

func mapAlgoToHelloWire(algoType int) uint32 {
	switch algoType {
	case gwAlgoNone:
		return 11
	case gwAlgoRC4:
		return 10
	default:
		return 12
	}
}

func mapHMACToHelloWire(hmacType int) uint32 {
	switch hmacType {
	case gwHMACNone:
		return 3
	case gwHMACMD5:
		return 2
	default:
		return 1
	}
}

func gwEstablish(ctx context.Context, cfg Config, logon *LogonInfo) (*gwConn, error) {
	raddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(logon.GWHost, fmt.Sprintf("%d", logon.GWPort)))
	if err != nil {
		return nil, fmt.Errorf("gw resolve %s:%d: %w", logon.GWHost, logon.GWPort, err)
	}
	udp, err := net.ListenUDP("udp", nil)
	if err != nil {
		return nil, fmt.Errorf("gw listen: %w", err)
	}

	g := &gwConn{udp: udp, raddr: raddr}
	for _, d := range logon.Devices {
		if d.Kind != "gateway" || d.VIP == "" || d.VNet == "" || d.VMask == "" {
			continue
		}
		nh := net.ParseIP(d.VIP).To4()
		vn := net.ParseIP(d.VNet).To4()
		vm := net.ParseIP(d.VMask).To4()
		if nh != nil && vn != nil && vm != nil {
			mask := net.IPMask(vm)
			g.gwRoutes = append(g.gwRoutes, gwRoute{
				net:     net.IPNet{IP: vn.Mask(mask), Mask: mask},
				nexthop: nh,
			})
		}
	}
	if _, err := rand.Read(g.localMAC[:]); err != nil {
		udp.Close()
		return nil, err
	}
	g.localMAC[0] = (g.localMAC[0] & 0xfe) | 0x02 // locally administered unicast

	algoType, hmacType := algoFromLevel(cfg.AlgoLevel)

	// 1. HELO (cmd = 0x0e, 21 bytes)
	var helo [21]byte
	binary.BigEndian.PutUint32(helo[0:4], 0x69)
	binary.BigEndian.PutUint32(helo[4:8], mapAlgoToHelloWire(algoType))
	binary.BigEndian.PutUint32(helo[8:12], 0x0c)
	binary.BigEndian.PutUint32(helo[12:16], mapHMACToHelloWire(hmacType))
	helo[20] = 0x01

	cfg.Logf("GW: HELO -> %s (algo=%d hmac=%d)", raddr, algoType, hmacType)
	if _, err := g.sendAndExpect(gwCmdHello, helo[:], gwCmdHello); err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw HELO: %w", err)
	}

	// 2. I1 / R1 (cmd = 0x18 / 0x1b, 148 bytes: devdomain[128] + SHA1(devdomain[128]))
	var i1 [148]byte
	devDom := logon.DevDomain
	if len(devDom) > 127 {
		devDom = devDom[:127]
	}
	copy(i1[:128], devDom)
	i1Hash := sha1Sum(i1[:128])
	copy(i1[128:], i1Hash[:])

	r1, err := g.sendAndExpect(gwCmdI1, i1[:], gwCmdR1)
	if err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw I1/R1: %w", err)
	}
	if len(r1) < len(devDom) || !bytes.Equal(r1[:len(devDom)], []byte(devDom)) {
		udp.Close()
		return nil, fmt.Errorf("gw R1: devdomain mismatch")
	}

	// 3. I2 / R2 (cmd = 0x19 / 0x1c, 52 bytes)
	pwMD5, gwPWKey, err := derivePasswordKey(cfg.Password, cfg.HashedPassword)
	if err != nil {
		udp.Close()
		return nil, err
	}
	gwPWIV := md5Sum(pwMD5[:]) // 0x979 in sdvnd = MD5(pw_md5)

	var rcGW [32]byte
	if _, err := rand.Read(rcGW[:]); err != nil {
		udp.Close()
		return nil, err
	}
	encRcGW, err := aesCBCEncryptStateless(gwPWKey[:], gwPWIV[:], rcGW[:])
	if err != nil {
		udp.Close()
		return nil, err
	}
	var i2 [52]byte
	copy(i2[:32], encRcGW)
	copy(i2[32:], hmacSHA1(gwPWKey[:], rcGW[:]))

	r2, err := g.sendAndExpect(gwCmdI2, i2[:], gwCmdR2)
	if err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw I2/R2: %w", err)
	}
	if len(r2) < 52 {
		udp.Close()
		return nil, fmt.Errorf("gw R2: short response %d", len(r2))
	}
	rcGWIV := md5Sum(rcGW[:])
	rsGW, err := aesCBCDecryptStateless(rcGW[:], rcGWIV[:], r2[:32])
	if err != nil {
		udp.Close()
		return nil, err
	}
	if !bytes.Equal(hmacSHA1(gwPWKey[:], rsGW), r2[32:52]) {
		udp.Close()
		return nil, fmt.Errorf("gw R2: HMAC mismatch")
	}

	// 4. I3 / R3 (cmd = 0x1a / 0x0f, 52 bytes)
	encRsGW, err := aesCBCEncryptStateless(gwPWKey[:], gwPWIV[:], rsGW)
	if err != nil {
		udp.Close()
		return nil, err
	}
	var i3 [52]byte
	copy(i3[:32], encRsGW)
	copy(i3[32:], hmacSHA1(gwPWKey[:], rsGW))

	r3, err := g.sendAndExpect(gwCmdI3, i3[:], gwCmdR3)
	if err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw I3/R3: %w", err)
	}
	if len(r3) < 52 {
		udp.Close()
		return nil, fmt.Errorf("gw R3: short response %d", len(r3))
	}
	r3K0 := md5Sum(gwPWKey[:])
	r3K1 := md5Sum(r3K0[:])
	var r3Key [32]byte
	copy(r3Key[:16], r3K0[:])
	copy(r3Key[16:], r3K1[:])
	r3IV := md5Sum(r3K0[:])

	decR3, err := aesCBCDecryptStateless(r3Key[:], r3IV[:], r3[:32])
	if err != nil {
		udp.Close()
		return nil, err
	}
	if !bytes.Equal(hmacSHA1(gwPWKey[:], decR3), r3[32:52]) {
		udp.Close()
		return nil, fmt.Errorf("gw R3: HMAC mismatch")
	}
	if status := binary.BigEndian.Uint32(decR3[:4]); status != 0 {
		udp.Close()
		return nil, fmt.Errorf("gw R3: gateway rejected auth (status=%d)", status)
	}

	// Activate SA using rsGW
	g.sa = newGWSA(rsGW, algoType, hmacType)
	cfg.Logf("GW: authentication succeeded, SA active")

	// 5. CfgGet (cmd = 0x1f, cipher-only):
	// First empty request returns 10-byte header: [totalLen:4 BE][crc/meta:4 BE][chunkSize:2 BE],
	// followed by chunked requests carrying uint32 BE(chunkIdx) -> [chunkIdx:4 BE][data...].
	cfgMeta, err := g.sendAndExpect(gwCmdCfgGet, nil, gwCmdCfgGet)
	if err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw CfgGet: %w", err)
	}
	cfgPayload := cfgMeta
	if len(cfgMeta) == 10 {
		totalLen := int(binary.BigEndian.Uint32(cfgMeta[0:4]))
		chunkSize := int(binary.BigEndian.Uint16(cfgMeta[8:10]))
		cfg.Logf("GW: CfgGet meta totalLen=%d chunkSize=%d", totalLen, chunkSize)
		var assembled bytes.Buffer
		if totalLen > 0 && totalLen < 1<<20 {
			assembled.Grow(totalLen)
		}
		for idx := uint32(0); ; idx++ {
			var req [4]byte
			binary.BigEndian.PutUint32(req[:], idx)
			resp, err := g.sendAndExpect(gwCmdCfgGet, req[:], gwCmdCfgGet)
			if err != nil {
				udp.Close()
				return nil, fmt.Errorf("gw CfgGet chunk %d: %w", idx, err)
			}
			if len(resp) < 4 {
				udp.Close()
				return nil, fmt.Errorf("gw CfgGet chunk %d: short response %d", idx, len(resp))
			}
			if gotIdx := binary.BigEndian.Uint32(resp[:4]); gotIdx != idx {
				udp.Close()
				return nil, fmt.Errorf("gw CfgGet chunk index mismatch: got %d want %d", gotIdx, idx)
			}
			data := resp[4:]
			assembled.Write(data)
			if (chunkSize > 0 && len(data) < chunkSize) || (totalLen > 0 && assembled.Len() >= totalLen) || len(data) == 0 {
				break
			}
		}
		cfgPayload = assembled.Bytes()
	}
	gwCfg, err := parseGWConfig(cfgPayload, logon)
	if err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw CfgGet parse: %w", err)
	}
	g.cfg = gwCfg
	cfg.Logf("GW: config ok (clientVIP=%s gwVIP=%s)", gwCfg.ClientVIP, gwCfg.GatewayVIP)

	// 6. BuildTunnel (cmd = 0x20, cipher-only before HMAC is enabled)
	if _, err := g.sendAndExpect(gwCmdBuildTunnel, nil, gwCmdBuildTunnel); err != nil {
		udp.Close()
		return nil, fmt.Errorf("gw BuildTunnel: %w", err)
	}
	g.sa.hmacEnabled = true
	cfg.Logf("GW: tunnel established! (HMAC enabled)")

	// 7. Resolve Gateway virtual MAC via ARP (sdvnd _tx_request_arp / _rx_process_arp)
	if err := g.resolveGatewayMAC(cfg); err != nil {
		cfg.Logf("GW: ARP resolve warning: %v (continuing)", err)
	}

	_ = ctx
	return g, nil
}

func (g *gwConn) buildARPRequest(targetIP net.IP) []byte {
	eth := make([]byte, 42)
	// Broadcast destination MAC
	eth[0], eth[1], eth[2], eth[3], eth[4], eth[5] = 0xff, 0xff, 0xff, 0xff, 0xff, 0xff
	copy(eth[6:12], g.localMAC[:])
	eth[12], eth[13] = 0x08, 0x06 // ARP
	// ARP header: Ethernet(1), IPv4(0x0800), hlen(6), plen(4), ARPOP_REQUEST(1)
	binary.BigEndian.PutUint16(eth[14:16], 1)
	binary.BigEndian.PutUint16(eth[16:18], 0x0800)
	eth[18] = 6
	eth[19] = 4
	binary.BigEndian.PutUint16(eth[20:22], 1)
	copy(eth[22:28], g.localMAC[:])
	if src := g.cfg.ClientVIP.To4(); src != nil {
		copy(eth[28:32], src)
	}
	// target MAC = 00:00:00:00:00:00
	if dst := targetIP.To4(); dst != nil {
		copy(eth[38:42], dst)
	}
	return eth
}

func (g *gwConn) resolveGatewayMAC(cfg Config) error {
	req := g.buildARPRequest(g.cfg.GatewayVIP)
	var lastErr error
	for try := 0; try < 3; try++ {
		if err := g.sendFrame(gwCmdData, net.IPv4zero, req); err != nil {
			lastErr = err
			continue
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			rem := time.Until(deadline)
			if rem <= 0 {
				break
			}
			cmd, _, payload, err := g.recvFrame(rem)
			if err != nil {
				lastErr = err
				break
			}
			if cmd == gwCmdData && len(payload) >= 42 && binary.BigEndian.Uint16(payload[12:14]) == 0x0806 {
				op := binary.BigEndian.Uint16(payload[20:22])
				if op == 2 { // ARPOP_REPLY
					copy(g.gwMAC[:], payload[22:28])
					cfg.Logf("GW: learned gateway MAC %02x:%02x:%02x:%02x:%02x:%02x",
						g.gwMAC[0], g.gwMAC[1], g.gwMAC[2], g.gwMAC[3], g.gwMAC[4], g.gwMAC[5])
					return nil
				}
			}
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return fmt.Errorf("no ARP reply for %s", g.cfg.GatewayVIP)
}

func parseGWConfig(compressed []byte, logon *LogonInfo) (*GWConfig, error) {
	var rawBytes []byte
	if len(compressed) > 0 && (compressed[0] == '{' || compressed[0] == '<') {
		rawBytes = compressed
	} else {
		// Chunked CfgGet prefixes the zlib stream with a 4-byte BE uncompressed length (e.g. 00 00 00 7c 78 01 ...).
		zsrc := compressed
		if len(zsrc) > 6 && zsrc[0] != 0x78 && zsrc[4] == 0x78 {
			zsrc = zsrc[4:]
		}
		zr, err := zlib.NewReader(bytes.NewReader(zsrc))
		if err != nil {
			preview := compressed
			if len(preview) > 24 {
				preview = preview[:24]
			}
			return nil, fmt.Errorf("zlib open: %w (len=%d head=%x)", err, len(compressed), preview)
		}
		defer zr.Close()
		rawBytes, err = io.ReadAll(zr)
		if err != nil {
			return nil, fmt.Errorf("zlib read: %w", err)
		}
	}

	rawStr := string(rawBytes)
	out := &GWConfig{RawJSON: rawStr}
	if logon != nil && logon.ClientVIP != "" {
		out.ClientVIP = net.ParseIP(logon.ClientVIP).To4()
	}

	// Support XML format (<pisces><vip ip="..." mask="..."/></pisces>) as well as JSON.
	if strings.HasPrefix(strings.TrimSpace(rawStr), "<") {
		if ip := xmlAttr(rawStr, "ip"); ip != "" {
			if v := net.ParseIP(ip).To4(); v != nil {
				out.ClientVIP = v
			}
		}
		if mask := xmlAttr(rawStr, "mask"); mask != "" {
			if m := net.ParseIP(mask).To4(); m != nil {
				out.SubnetMask = net.IPMask(m)
			}
		}
		if out.ClientVIP == nil {
			return nil, fmt.Errorf("gw config XML missing client VIP: %s", rawStr)
		}
		if out.SubnetMask == nil {
			out.SubnetMask = net.CIDRMask(8, 32)
		}
		if out.GatewayVIP == nil {
			netIP := out.ClientVIP.Mask(out.SubnetMask).To4()
			gw := append(net.IP(nil), netIP...)
			gw[3]++
			out.GatewayVIP = gw
		}
		out.Routes = append(out.Routes, net.IPNet{
			IP:   out.ClientVIP.Mask(out.SubnetMask),
			Mask: out.SubnetMask,
		})
		return out, nil
	}

	var parsed struct {
		VIP    string `json:"vip"`
		IP     string `json:"ip"`
		Mask   string `json:"mask"`
		Pisces struct {
			VIP  string `json:"vip"`
			IP   string `json:"ip"`
			Mask string `json:"mask"`
		} `json:"pisces"`
	}
	if err := json.Unmarshal(rawBytes, &parsed); err == nil {
		if parsed.VIP != "" {
			out.ClientVIP = net.ParseIP(parsed.VIP).To4()
		}
		if parsed.Pisces.VIP != "" {
			out.ClientVIP = net.ParseIP(parsed.Pisces.VIP).To4()
		}
		if parsed.Pisces.IP != "" {
			out.GatewayVIP = net.ParseIP(parsed.Pisces.IP).To4()
		} else if parsed.IP != "" {
			out.GatewayVIP = net.ParseIP(parsed.IP).To4()
		}
		maskStr := parsed.Pisces.Mask
		if maskStr == "" {
			maskStr = parsed.Mask
		}
		if mIP := net.ParseIP(maskStr).To4(); mIP != nil {
			out.SubnetMask = net.IPv4Mask(mIP[0], mIP[1], mIP[2], mIP[3])
		}
	}
	if out.SubnetMask == nil {
		out.SubnetMask = net.CIDRMask(8, 32)
	}
	// Default MemeNet virtual route
	out.Routes = []net.IPNet{
		{IP: net.IPv4(25, 0, 0, 0), Mask: net.CIDRMask(8, 32)},
	}
	return out, nil
}

func xmlAttr(s, name string) string {
	needle := name + `="`
	idx := strings.Index(s, needle)
	if idx < 0 {
		return ""
	}
	rest := s[idx+len(needle):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func (g *gwConn) lookupNextHop(dstIP net.IP) net.IP {
	v4 := dstIP.To4()
	if v4 == nil {
		return net.IPv4bcast
	}
	for _, r := range g.gwRoutes {
		if r.net.Contains(v4) {
			return r.nexthop
		}
	}
	return net.IPv4bcast
}

// sendIPv4 wraps an IPv4 packet in a 14-byte Ethernet II header and sends it via GW cmd=1.
func (g *gwConn) sendIPv4(pkt []byte) error {
	if len(pkt) < 20 || (pkt[0]>>4) != 4 {
		return fmt.Errorf("gw sendIPv4: not an IPv4 packet")
	}
	eth := make([]byte, 14+len(pkt))
	g.txMu.Lock() // handleARP updates gwMAC concurrently
	copy(eth[0:6], g.gwMAC[:])
	g.txMu.Unlock()
	copy(eth[6:12], g.localMAC[:])
	eth[12] = 0x08
	eth[13] = 0x00
	copy(eth[14:], pkt)
	dstIP := net.IPv4(pkt[16], pkt[17], pkt[18], pkt[19])
	nexthop := g.lookupNextHop(dstIP)
	return g.sendFrame(gwCmdData, nexthop, eth)
}

func (g *gwConn) sendKeepalive(seq uint16) error {
	dst := g.cfg.GatewayVIP
	if dst == nil {
		dst = net.IPv4(25, 12, 0, 1)
	}
	return g.sendPingTo(dst, seq)
}

func (g *gwConn) sendPingTo(dst net.IP, seq uint16) error {
	src := g.cfg.ClientVIP
	if src == nil || dst == nil {
		return nil
	}
	payload := []byte("This is a keepalive packet .")
	icmpLen := 8 + len(payload)
	ipLen := 20 + icmpLen
	pkt := make([]byte, ipLen)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(ipLen))
	binary.BigEndian.PutUint16(pkt[4:6], seq)
	pkt[8] = 64
	pkt[9] = 1 // ICMP
	copy(pkt[12:16], src.To4())
	copy(pkt[16:20], dst.To4())
	binary.BigEndian.PutUint16(pkt[10:12], inetChecksum(pkt[:20]))

	icmp := pkt[20:]
	icmp[0] = 8 // Echo Request
	icmp[1] = 0
	binary.BigEndian.PutUint16(icmp[4:6], 0x1337)
	binary.BigEndian.PutUint16(icmp[6:8], seq)
	copy(icmp[8:], payload)
	binary.BigEndian.PutUint16(icmp[2:4], inetChecksum(icmp))

	return g.sendIPv4(pkt)
}

func inetChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for (sum >> 16) != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}
