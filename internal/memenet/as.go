package memenet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"time"
)

const (
	asProtoVersion = 0x03

	asCmdAuth1         uint16 = 1
	asCmdAuth2         uint16 = 2
	asCmdDeviceLogon   uint16 = 3
	asCmdKeepalive     uint16 = 4
	asCmdGetNetworks   uint16 = 5
	asCmdSwitchNetwork uint16 = 6
	asCmdPeerStatus    uint16 = 7
	asCmdLocalInfo     uint16 = 9

	asRetRedirect uint16 = 0xd3 // 211
)

// ErrDeviceRefused means the account accepted the password but not this device.
// It was seen after several new machine IDs had been registered in a row.
var ErrDeviceRefused = errors.New("memenet: the account refuses this device (ret=203), probably because too many devices are registered")

const retDeviceRefused = 203

// PeerDevice describes a device or gateway in a MemeNet virtual network.
type PeerDevice struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Domain     string `json:"domain"`
	VIP        string `json:"vip"`
	IP         string `json:"ip"`
	VNet       string `json:"vnet"`
	VMask      string `json:"vmask"`
	PubIP      string `json:"pubip"`
	PubPort    int    `json:"pubport"`
	PrivIP     string `json:"privip"`
	PrivPort   int    `json:"privport"`
	DeviceType int    `json:"dtype"`
	OS         string `json:"os"`
	Ver        string `json:"ver"`
	Kind       string `json:"-"` // "device", "smartnode", or "gateway"
}

// NetworkInfo describes a MemeNet virtual network returned by AS.
type NetworkInfo struct {
	ID         string       `json:"id"`
	NetID      string       `json:"netid"`
	Name       string       `json:"name"`
	Owner      string       `json:"owner"`
	UID        string       `json:"uid"`
	Devices    []PeerDevice `json:"devices"`
	SmartNodes []PeerDevice `json:"smartnodes"`
	Gateways   []PeerDevice `json:"gateways"`
}

// LogonInfo holds the result of AS CNC_DEVICE logon.
type LogonInfo struct {
	DevID      string
	UserID     string
	Ticket     string
	DevDomain  string
	ClientVIP  string
	SubnetNet  string
	SubnetMask string
	GWHost     string
	GWPort     int
	TunTimeout int
	Networks   []NetworkInfo
	Devices    []PeerDevice
}

type asConn struct {
	conn  net.Conn
	txMu  sync.Mutex
	txCBC *statefulCBC
	rxCBC *statefulCBC
}

func (c *asConn) send(cmd uint16, retCode uint16, payload []byte) error {
	c.txMu.Lock()
	defer c.txMu.Unlock()

	if len(payload) > 0xffff {
		return fmt.Errorf("as send: payload too large (%d)", len(payload))
	}
	var hdr [16]byte
	hdr[0] = asProtoVersion
	binary.BigEndian.PutUint16(hdr[1:3], cmd)
	binary.BigEndian.PutUint16(hdr[3:5], uint16(len(payload)))
	binary.BigEndian.PutUint16(hdr[5:7], retCode)
	binary.BigEndian.PutUint32(hdr[7:11], crc32IEEE(payload))

	hdrWire := hdr[:]
	var bodyWire []byte
	if len(payload) > 0 {
		bodyWire = payload
	}

	if c.txCBC != nil {
		var err error
		hdrWire, err = c.txCBC.Encrypt(hdr[:])
		if err != nil {
			return err
		}
		if len(payload) > 0 {
			paddedLen := (len(payload) + 15) &^ 15
			buf := make([]byte, paddedLen)
			copy(buf, payload)
			bodyWire, err = c.txCBC.Encrypt(buf)
			if err != nil {
				return err
			}
		}
	}

	if _, err := c.conn.Write(hdrWire); err != nil {
		return err
	}
	if len(bodyWire) > 0 {
		if _, err := c.conn.Write(bodyWire); err != nil {
			return err
		}
	}
	return nil
}

func (c *asConn) recv() (cmd uint16, retCode uint16, payload []byte, err error) {
	var rawHdr [16]byte
	if _, err = io.ReadFull(c.conn, rawHdr[:]); err != nil {
		return 0, 0, nil, err
	}
	hdr := rawHdr[:]
	if c.rxCBC != nil {
		hdr, err = c.rxCBC.Decrypt(rawHdr[:])
		if err != nil {
			return 0, 0, nil, err
		}
	}
	if hdr[0] != asProtoVersion {
		return 0, 0, nil, fmt.Errorf("as recv: unexpected version %d (header=%x)", hdr[0], hdr)
	}
	cmd = binary.BigEndian.Uint16(hdr[1:3])
	payloadLen := int(binary.BigEndian.Uint16(hdr[3:5]))
	retCode = binary.BigEndian.Uint16(hdr[5:7])
	wantCRC := binary.BigEndian.Uint32(hdr[7:11])

	if payloadLen == 0 {
		return cmd, retCode, nil, nil
	}

	readLen := payloadLen
	if c.rxCBC != nil {
		readLen = (payloadLen + 15) &^ 15
	}
	buf := make([]byte, readLen)
	if _, err = io.ReadFull(c.conn, buf); err != nil {
		return 0, 0, nil, err
	}
	if c.rxCBC != nil {
		buf, err = c.rxCBC.Decrypt(buf)
		if err != nil {
			return 0, 0, nil, err
		}
	}
	payload = buf[:payloadLen]
	if gotCRC := crc32IEEE(payload); gotCRC != wantCRC {
		return 0, 0, nil, fmt.Errorf("as recv: crc32 mismatch (got %08x want %08x)", gotCRC, wantCRC)
	}
	return cmd, retCode, payload, nil
}

func (c *asConn) close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// Config configures a MemeNet SDVN client session.
type Config struct {
	Account        string
	Password       string
	HashedPassword bool
	PartnerID      string
	AppID          string
	ASHost         string
	ASPort         int
	AlgoLevel      int // 1=none, 2=RC4+HMAC-MD5 (default), 3=AES-256-CBC+HMAC-SHA1
	DeviceID       string
	MachineID      string
	DeviceName     string
	DeviceClass    int
	Logf           func(format string, args ...any)
}

func (cfg *Config) withDefaults() Config {
	c := *cfg
	if c.PartnerID == "" {
		c.PartnerID = DefaultPartnerID
	}
	if c.AppID == "" {
		c.AppID = DefaultAppID
	}
	if c.ASHost == "" {
		c.ASHost = DefaultASHost
	}
	if c.ASPort == 0 {
		c.ASPort = DefaultASPort
	}
	if c.AlgoLevel < 1 || c.AlgoLevel > 3 {
		c.AlgoLevel = 2
	}
	if c.DeviceClass == 0 {
		c.DeviceClass = 0x6d0041 // 7143489 (Lenovo macOS smartfamily client)
	}
	if c.DeviceName == "" {
		h, _ := os.Hostname()
		if h == "" {
			h = "open-lenovo-cloud"
		}
		c.DeviceName = h
	}
	if c.MachineID == "" {
		// Deterministic machine ID derived from hostname + OS so AS reuses the slot.
		h := md5Sum([]byte("olc:" + c.DeviceName + ":" + runtime.GOOS))
		c.MachineID = fmt.Sprintf("%x", h)
	}
	if c.Logf == nil {
		c.Logf = func(string, ...any) {}
	}
	return c
}

// asConnectAndAuth performs TCP connect (following 0xd3 redirects), I1/R1, I2/R2,
// CNC_DEVICE logon, and network discovery.
func asConnectAndAuth(ctx context.Context, cfg Config) (*asConn, *LogonInfo, error) {
	pwMD5, keyPW, err := derivePasswordKey(cfg.Password, cfg.HashedPassword)
	if err != nil {
		return nil, nil, err
	}

	host := cfg.ASHost
	port := cfg.ASPort

	var ac *asConn
	var rc, rs [32]byte
	var txCtx, rxCtx *statefulCBC

	for attempt := 0; attempt < 5; attempt++ {
		addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
		cfg.Logf("AS: connecting to %s", addr)
		dialer := net.Dialer{Timeout: 10 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, nil, fmt.Errorf("as dial %s: %w", addr, err)
		}
		ac = &asConn{conn: conn}
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

		if _, err := rand.Read(rc[:]); err != nil {
			ac.close()
			return nil, nil, err
		}
		var r2 [32]byte
		if _, err := rand.Read(r2[:]); err != nil {
			ac.close()
			return nil, nil, err
		}

		// I1 crypto
		encRc, err := aesCBCEncryptStateless(keyPW[:], pwMD5[:], rc[:])
		if err != nil {
			ac.close()
			return nil, nil, err
		}
		acctSHA1 := sha1Sum([]byte(cfg.Account))
		hmacInput := make([]byte, 52)
		copy(hmacInput[:32], rc[:])
		copy(hmacInput[32:], acctSHA1[:])
		hmacI1 := hmacSHA1(keyPW[:], hmacInput)

		uuidMD5 := md5Sum([]byte(authUUIDSalt))
		rc4R2, err := rc4XOR(uuidMD5[:], r2[:])
		if err != nil {
			ac.close()
			return nil, nil, err
		}
		sha1RC4R2 := sha1Sum(rc4R2)

		i1 := &acMessage{
			OpType: 1,
			Auth: &authMsg{
				AuthMode:  1,
				PartnerID: cfg.PartnerID,
				AppID:     cfg.AppID,
				NonceR2:   r2[:],
				SHA1RC4R2: sha1RC4R2[:],
				AccountAuth: &accountAuthMsg{
					Account: cfg.Account,
					EncRc:   encRc,
					HMAC:    hmacI1,
				},
				Dispatch: &dispatchMsg{Field1: 0, Field2: 0},
			},
		}
		if err := ac.send(asCmdAuth1, 0, i1.marshal()); err != nil {
			ac.close()
			return nil, nil, fmt.Errorf("as send I1: %w", err)
		}

		cmd, retCode, body, err := ac.recv()
		if err != nil {
			ac.close()
			return nil, nil, fmt.Errorf("as recv R1: %w", err)
		}
		if cmd != asCmdAuth1 {
			ac.close()
			return nil, nil, fmt.Errorf("as R1: unexpected cmd %d", cmd)
		}

		if retCode == asRetRedirect {
			ac.close()
			msg, err := parseACMessage(body)
			if err != nil || msg.AuthRet == nil || msg.AuthRet.RedirectHost == nil {
				return nil, nil, fmt.Errorf("as R1 redirect: failed to parse redirect host")
			}
			rh := msg.AuthRet.RedirectHost
			if rh.IsDomain {
				host = string(rh.Host)
			} else if rh.IsIPv4 && len(rh.Host) == 4 {
				host = net.IP(rh.Host).String()
			} else if len(rh.Host) == 16 {
				host = net.IP(rh.Host).String()
			} else {
				host = string(rh.Host)
			}
			// sdvnd writes int32 HostDefine.Port at [0:4] and reads uint16 at [2:4] in network byte order
			// (i.e. wire value is htonl(port) where high 16 bits hold htons(port)).
			rawPort := uint32(rh.Port)
			if rawPort > 65535 {
				hi := uint16(rawPort >> 16)
				port = int((hi >> 8) | (hi << 8))
			} else if rawPort > 0 {
				port = int(rawPort)
			}
			cfg.Logf("AS: redirected to %s:%d", host, port)
			continue
		}
		if retCode != 0 {
			ac.close()
			return nil, nil, fmt.Errorf("as R1: auth error code %d", retCode)
		}

		r1Msg, err := parseACMessage(body)
		if err != nil || r1Msg.AuthRet == nil || len(r1Msg.AuthRet.EncRs) != 32 {
			ac.close()
			return nil, nil, fmt.Errorf("as R1: malformed AuthRetMessage")
		}
		decRs, err := aesCBCDecryptStateless(keyPW[:], pwMD5[:], r1Msg.AuthRet.EncRs)
		if err != nil {
			ac.close()
			return nil, nil, err
		}
		if !bytes.Equal(hmacSHA1(keyPW[:], decRs), r1Msg.AuthRet.HMACRs) {
			ac.close()
			return nil, nil, fmt.Errorf("as R1: HMAC mismatch")
		}
		copy(rs[:], decRs)

		// AES_Init(..., iv=NULL) in sdvnd preserves each context's chaining IV from Step 1:
		// txCtx keeps encRc[16:32] and rxCtx keeps r1Msg.AuthRet.EncRs[16:32].
		txCtx, err = newStatefulCBC(rs[:], encRc[16:32])
		if err != nil {
			ac.close()
			return nil, nil, err
		}
		rxCtx, err = newStatefulCBC(rc[:], r1Msg.AuthRet.EncRs[16:32])
		if err != nil {
			ac.close()
			return nil, nil, err
		}
		cfg.Logf("AS: R1 OK, sending I2")
		break
	}
	if ac == nil || txCtx == nil {
		return nil, nil, fmt.Errorf("as auth: too many redirects")
	}

	// Step 2: I2 -> R2
	// txCtx (key=R_s, iv=0) encrypts R_c; HMAC-SHA1(key=R_s, data=R_c).
	encI2, err := txCtx.Encrypt(rc[:])
	if err != nil {
		ac.close()
		return nil, nil, err
	}
	hmacI2 := hmacSHA1(rs[:], rc[:])
	i2 := &acMessage{
		OpType: 2,
		KeyEx: &keyExchangeMsg{
			EncNonce: encI2,
			HMAC:     hmacI2,
		},
	}
	if err := ac.send(asCmdAuth2, 0, i2.marshal()); err != nil {
		ac.close()
		return nil, nil, fmt.Errorf("as send I2: %w", err)
	}

	cmd, retCode, body, err := ac.recv()
	if err != nil {
		ac.close()
		return nil, nil, fmt.Errorf("as recv R2: %w", err)
	}
	if cmd != asCmdAuth2 || retCode != 0 {
		ac.close()
		return nil, nil, fmt.Errorf("as R2: error cmd=%d ret=%d", cmd, retCode)
	}
	r2Msg, err := parseACMessage(body)
	if err != nil || r2Msg.KeyEx == nil || len(r2Msg.KeyEx.EncNonce) != 32 {
		ac.close()
		return nil, nil, fmt.Errorf("as R2: malformed KeyExchangeMessage")
	}
	// rxCtx (key=R_c, iv=0) decrypts R_s; HMAC-SHA1(key=R_c, data=R_s).
	decR2, err := rxCtx.Decrypt(r2Msg.KeyEx.EncNonce)
	if err != nil {
		ac.close()
		return nil, nil, err
	}
	if !bytes.Equal(decR2, rs[:]) {
		ac.close()
		return nil, nil, fmt.Errorf("as R2: decrypted nonce mismatch")
	}
	if !bytes.Equal(hmacSHA1(rc[:], rs[:]), r2Msg.KeyEx.HMAC) {
		ac.close()
		return nil, nil, fmt.Errorf("as R2: HMAC mismatch")
	}

	// Derive persistent AS stream AES-256-CBC keys:
	// RX uses R_s (+ rxCtx IV); TX uses R_c (+ txCtx IV).
	tRx, _ := rc4XOR(sessionRC4Key, rs[:])
	rxK1 := md5Sum(tRx)
	rxK2 := md5Sum(rxK1[:])
	var rxKey [32]byte
	copy(rxKey[:16], rxK1[:])
	copy(rxKey[16:], rxK2[:])

	tTx, _ := rc4XOR(sessionRC4Key, rc[:])
	txK1 := md5Sum(tTx)
	txK2 := md5Sum(txK1[:])
	var txKey [32]byte
	copy(txKey[:16], txK1[:])
	copy(txKey[16:], txK2[:])

	ac.rxCBC, err = newStatefulCBC(rxKey[:], rxCtx.IV())
	if err != nil {
		ac.close()
		return nil, nil, err
	}
	ac.txCBC, err = newStatefulCBC(txKey[:], txCtx.IV())
	if err != nil {
		ac.close()
		return nil, nil, err
	}
	cfg.Logf("AS: authentication succeeded")

	// Step 3: CNC_DEVICE logon (cmd = 3)
	reqObj := map[string]any{
		"machineId":   cfg.MachineID,
		"osver":       "macOS",
		"name":        cfg.DeviceName,
		"X64":         true,
		"sgeo":        0,
		"devid":       cfg.DeviceID,
		"deviceClass": cfg.DeviceClass,
		"auxAuthMode": 0,
		"lang":        "en",
		"version":     DefaultVersion,
	}
	reqJSON, _ := json.Marshal(reqObj)
	if err := ac.send(asCmdDeviceLogon, 0, reqJSON); err != nil {
		ac.close()
		return nil, nil, fmt.Errorf("as send CNC_DEVICE: %w", err)
	}
	cmd, retCode, body, err = ac.recv()
	if err != nil {
		ac.close()
		return nil, nil, fmt.Errorf("as recv CNC_DEVICE: %w", err)
	}
	if cmd != asCmdDeviceLogon || retCode != 0 {
		ac.close()
		if retCode == retDeviceRefused {
			return nil, nil, ErrDeviceRefused
		}
		return nil, nil, fmt.Errorf("as CNC_DEVICE failed: cmd=%d ret=%d", cmd, retCode)
	}

	info, err := parseLogonJSON(body)
	if err != nil {
		ac.close()
		return nil, nil, err
	}
	cfg.Logf("AS: device logon ok (devdomain=%s, gw=%s:%d)", info.DevDomain, info.GWHost, info.GWPort)

	// Step 4: Get networks (cmd = 5) and switch to first network if needed to get device list
	if err := ac.send(asCmdGetNetworks, 0, nil); err == nil {
		if nCmd, nRet, nBody, nErr := ac.recv(); nErr == nil && nCmd == asCmdGetNetworks && nRet == 0 {
			parseDevicesInto(nBody, info)
			var nr struct {
				Networks []NetworkInfo `json:"networks"`
			}
			if json.Unmarshal(nBody, &nr) == nil && len(nr.Networks) > 0 {
				info.Networks = nr.Networks
				for _, netw := range nr.Networks {
					appendPeers(info, netw.Devices, "device")
					appendPeers(info, netw.SmartNodes, "smartnode")
					appendPeers(info, netw.Gateways, "gateway")
				}
				netID := nr.Networks[0].ID
				if netID == "" {
					netID = nr.Networks[0].NetID
				}
				if netID != "" {
					swReq, _ := json.Marshal(map[string]string{"netid": netID})
					if err := ac.send(asCmdSwitchNetwork, 0, swReq); err == nil {
						if sCmd, sRet, sBody, sErr := ac.recv(); sErr == nil && sCmd == asCmdSwitchNetwork && sRet == 0 {
							parseDevicesInto(sBody, info)
						} else {
							cfg.Logf("AS: SwitchNetwork cmd=%d ret=%d err=%v", sCmd, sRet, sErr)
						}
					}
				}
			} else if len(info.Devices) == 0 {
				cfg.Logf("AS: GetNetworks returned no networks/devices (len=%d keys=%v)", len(nBody), topJSONKeys(nBody))
			}
		} else if nErr != nil {
			cfg.Logf("AS: GetNetworks recv err: %v", nErr)
		} else {
			cfg.Logf("AS: GetNetworks returned cmd=%d ret=%d", nCmd, nRet)
		}
	}
	if len(info.Devices) == 0 {
		cfg.Logf("AS: CNC_DEVICE keys=%v", topJSONKeys(body))
	}

	_ = ac.conn.SetDeadline(time.Time{})
	return ac, info, nil
}

func parseLogonJSON(body []byte) (*LogonInfo, error) {
	var raw struct {
		DevID     string `json:"devid"`
		UserID    string `json:"userid"`
		Ticket    string `json:"ticket"`
		DevDomain string `json:"devdomain"`
		Subnet    struct {
			Net  string `json:"net"`
			Mask string `json:"mask"`
			VIP  string `json:"vip"`
		} `json:"subnet"`
		GW struct {
			IP         string `json:"ip"`
			Port       int    `json:"port"`
			TunTimeout int    `json:"tuntimeout"`
		} `json:"gw"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("as CNC_DEVICE parse: %w", err)
	}
	// The AS server sends gw.port pre-swapped in network byte order (e.g. htons(6001) = 28951);
	// sdvnd stores it directly into sockaddr_in.sin_port without calling htons().
	p16 := uint16(raw.GW.Port)
	gwPort := int((p16 >> 8) | (p16 << 8))
	info := &LogonInfo{
		DevID:      raw.DevID,
		UserID:     raw.UserID,
		Ticket:     raw.Ticket,
		DevDomain:  raw.DevDomain,
		ClientVIP:  raw.Subnet.VIP,
		SubnetNet:  raw.Subnet.Net,
		SubnetMask: raw.Subnet.Mask,
		GWHost:     raw.GW.IP,
		GWPort:     gwPort,
		TunTimeout: raw.GW.TunTimeout,
	}
	parseDevicesInto(body, info)
	return info, nil
}

func parseDevicesInto(body []byte, info *LogonInfo) {
	var raw struct {
		Devices    []PeerDevice `json:"devices"`
		SmartNodes []PeerDevice `json:"smartnodes"`
		Gateways   []PeerDevice `json:"gateways"`
	}
	if json.Unmarshal(body, &raw) == nil {
		appendPeers(info, raw.Devices, "device")
		appendPeers(info, raw.SmartNodes, "smartnode")
		appendPeers(info, raw.Gateways, "gateway")
	}
}

func appendPeers(info *LogonInfo, peers []PeerDevice, kind string) {
	seen := make(map[string]bool, len(info.Devices))
	for _, d := range info.Devices {
		if d.VIP != "" {
			seen[d.VIP] = true
		}
	}
	for _, p := range peers {
		p.Kind = kind
		if p.Name == "" {
			p.Name = p.Domain
		}
		if p.VIP != "" && seen[p.VIP] {
			continue
		}
		if p.VIP != "" {
			seen[p.VIP] = true
		}
		info.Devices = append(info.Devices, p)
	}
}

func topJSONKeys(b []byte) []string {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
