package memenet

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

func TestProtoACMessageRoundTrip(t *testing.T) {
	i1 := &acMessage{
		OpType: 1,
		Auth: &authMsg{
			AuthMode:  1,
			PartnerID: DefaultPartnerID,
			AppID:     DefaultAppID,
			NonceR2:   bytes.Repeat([]byte{0xaa}, 32),
			SHA1RC4R2: bytes.Repeat([]byte{0xbb}, 20),
			AccountAuth: &accountAuthMsg{
				Account: "12345678",
				EncRc:   bytes.Repeat([]byte{0xcc}, 32),
				HMAC:    bytes.Repeat([]byte{0xdd}, 20),
			},
			Dispatch: &dispatchMsg{Field1: 0, Field2: 0},
		},
	}
	wire := i1.marshal()
	if len(wire) == 0 {
		t.Fatal("empty marshal")
	}

	// Build an AuthRetMessage manually and verify parseACMessage decodes all fields.
	var hd []byte
	hd = appendVarintField(hd, 1, 1)
	hd = appendVarintField(hd, 2, 1)
	hd = appendBytesField(hd, 3, []byte("redir.memenet.net"))
	hd = appendVarintField(hd, 4, 8100)

	var ar []byte
	ar = appendBytesField(ar, 1, bytes.Repeat([]byte{0x11}, 32))
	ar = appendBytesField(ar, 2, bytes.Repeat([]byte{0x22}, 20))
	ar = appendBytesField(ar, 3, hd)

	var ac []byte
	ac = appendVarintField(ac, 1, 1)
	ac = appendBytesField(ac, 3, ar)

	got, err := parseACMessage(ac)
	if err != nil {
		t.Fatalf("parseACMessage: %v", err)
	}
	if got.OpType != 1 || got.AuthRet == nil || got.AuthRet.RedirectHost == nil {
		t.Fatalf("missing fields: %+v", got)
	}
	if !got.AuthRet.RedirectHost.IsDomain || string(got.AuthRet.RedirectHost.Host) != "redir.memenet.net" || got.AuthRet.RedirectHost.Port != 8100 {
		t.Fatalf("bad redirect host: %+v", got.AuthRet.RedirectHost)
	}
}

func TestGWSAAllAlgoLevels(t *testing.T) {
	secret := bytes.Repeat([]byte{0x42}, 32)
	payload := []byte("hello memenet smb packet payload 12345")
	dst := net.IPv4(25, 1, 2, 3)

	for _, level := range []int{1, 2, 3} {
		algo, hmc := algoFromLevel(level)
		sa := newGWSA(secret, algo, hmc)
		sa.hmacEnabled = true
		wire, err := packGWFrame(gwCmdData, dst, payload, sa)
		if err != nil {
			t.Fatalf("level %d pack: %v", level, err)
		}
		cmd, gotDst, gotPayload, err := unpackGWFrame(wire, sa)
		if err != nil {
			t.Fatalf("level %d unpack: %v", level, err)
		}
		if cmd != gwCmdData || !gotDst.Equal(dst) || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("level %d mismatch: cmd=%d dst=%v payload=%q", level, cmd, gotDst, gotPayload)
		}

		// Tamper with a byte and ensure HMAC rejects (levels 2 & 3)
		if level >= 2 {
			wire[0] ^= 0xff
			if _, _, _, err := unpackGWFrame(wire, sa); err == nil {
				t.Fatalf("level %d: expected hmac failure on tampered packet", level)
			}
		}
	}
}

// TestMockASAndGWHandshake verifies the full AS TCP + GW UDP state machine against local mock servers.
func TestMockASAndGWHandshake(t *testing.T) {
	const (
		account   = "testacct"
		password  = "testpass"
		devDomain = "dev123.memenet.net"
		clientVIP = "25.10.20.30"
		gwVIP     = "25.12.0.1"
	)
	pwMD5, keyPW, _ := derivePasswordKey(password, false)
	gwPWIV := md5Sum(pwMD5[:])

	// 1. Mock GW UDP server
	gwAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gwSock, err := net.ListenUDP("udp", gwAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer gwSock.Close()
	gwPort := gwSock.LocalAddr().(*net.UDPAddr).Port

	gwDone := make(chan error, 1)
	go func() {
		var sa *gwSA
		var rsGW [32]byte
		for i := range rsGW {
			rsGW[i] = byte(0x70 + i)
		}
		buf := make([]byte, 4096)
		for {
			_ = gwSock.SetReadDeadline(time.Now().Add(5 * time.Second))
			n, from, err := gwSock.ReadFromUDP(buf)
			if err != nil {
				gwDone <- err
				return
			}
			cmd, _, payload, err := unpackGWFrame(buf[:n], sa)
			if err != nil {
				gwDone <- err
				return
			}
			switch cmd {
			case gwCmdHello:
				resp, _ := packGWFrame(gwCmdHello, nil, payload, nil)
				_, _ = gwSock.WriteToUDP(resp, from)
			case gwCmdI1:
				resp, _ := packGWFrame(gwCmdR1, nil, payload, nil)
				_, _ = gwSock.WriteToUDP(resp, from)
			case gwCmdI2:
				rcGW, err := aesCBCDecryptStateless(keyPW[:], gwPWIV[:], payload[:32])
				if err != nil {
					gwDone <- err
					return
				}
				rcIV := md5Sum(rcGW)
				encRs, _ := aesCBCEncryptStateless(rcGW, rcIV[:], rsGW[:])
				var r2 [52]byte
				copy(r2[:32], encRs)
				copy(r2[32:], hmacSHA1(keyPW[:], rsGW[:]))
				resp, _ := packGWFrame(gwCmdR2, nil, r2[:], nil)
				_, _ = gwSock.WriteToUDP(resp, from)
			case gwCmdI3:
				r3K0 := md5Sum(keyPW[:])
				r3K1 := md5Sum(r3K0[:])
				var r3Key [32]byte
				copy(r3Key[:16], r3K0[:])
				copy(r3Key[16:], r3K1[:])
				r3IV := md5Sum(r3K0[:])
				var plain [32]byte // status = 0
				enc, _ := aesCBCEncryptStateless(r3Key[:], r3IV[:], plain[:])
				var r3 [52]byte
				copy(r3[:32], enc)
				copy(r3[32:], hmacSHA1(keyPW[:], plain[:]))
				resp, _ := packGWFrame(gwCmdR3, nil, r3[:], nil)
				_, _ = gwSock.WriteToUDP(resp, from)
				sa = newGWSA(rsGW[:], gwAlgoRC4, gwHMACMD5)
			case gwCmdCfgGet:
				var zb bytes.Buffer
				zw := zlib.NewWriter(&zb)
				_, _ = zw.Write([]byte(`{"pisces":{"vip":"` + clientVIP + `","ip":"` + gwVIP + `","mask":"255.0.0.0"}}`))
				_ = zw.Close()
				resp, _ := packGWFrame(gwCmdCfgGet, nil, zb.Bytes(), sa)
				_, _ = gwSock.WriteToUDP(resp, from)
			case gwCmdBuildTunnel:
				resp, _ := packGWFrame(gwCmdBuildTunnel, nil, nil, sa)
				_, _ = gwSock.WriteToUDP(resp, from)
				sa.hmacEnabled = true
			case gwCmdData:
				if len(payload) >= 42 && payload[12] == 0x08 && payload[13] == 0x06 {
					// Answer ARP request with a reply carrying a fake gateway MAC.
					rep := make([]byte, 42)
					copy(rep, payload)
					copy(rep[0:6], payload[6:12])
					copy(rep[6:12], []byte{0, 0xff, 25, 4, 0, 1})
					rep[21] = 2
					copy(rep[22:28], []byte{0, 0xff, 25, 4, 0, 1})
					resp, _ := packGWFrame(gwCmdData, net.IPv4bcast, rep, sa)
					_, _ = gwSock.WriteToUDP(resp, from)
					continue
				}
				if len(payload) > 23 && payload[23] == 1 {
					continue // ignore ICMP keepalives
				}
				// Echo IPv4 frame back
				resp, _ := packGWFrame(gwCmdData, net.ParseIP(clientVIP), payload, sa)
				_, _ = gwSock.WriteToUDP(resp, from)
				gwDone <- nil
				return
			}
		}
	}()

	// 2. Mock AS TCP server
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	asPort := ln.Addr().(*net.TCPAddr).Port

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sc := &asConn{conn: conn}

		// Recv I1
		_, _, body, err := sc.recv()
		if err != nil {
			return
		}
		// Extract EncRc (field 2 -> field 6 -> field 2)
		var encRc []byte
		for b := body; len(b) > 0; {
			fn, _, _, bs, rest, _ := consumeField(b)
			b = rest
			if fn == 2 {
				for b2 := bs; len(b2) > 0; {
					fn2, _, _, bs2, rest2, _ := consumeField(b2)
					b2 = rest2
					if fn2 == 6 {
						for b3 := bs2; len(b3) > 0; {
							fn3, _, _, bs3, rest3, _ := consumeField(b3)
							b3 = rest3
							if fn3 == 2 {
								encRc = bs3
							}
						}
					}
				}
			}
		}
		rc, _ := aesCBCDecryptStateless(keyPW[:], pwMD5[:], encRc)
		var rs [32]byte
		for i := range rs {
			rs[i] = byte(0x30 + i)
		}
		encRs, _ := aesCBCEncryptStateless(keyPW[:], pwMD5[:], rs[:])
		var ar []byte
		ar = appendBytesField(ar, 1, encRs)
		ar = appendBytesField(ar, 2, hmacSHA1(keyPW[:], rs[:]))
		var r1 []byte
		r1 = appendVarintField(r1, 1, 1)
		r1 = appendBytesField(r1, 3, ar)
		_ = sc.send(asCmdAuth1, 0, r1)

		// Recv I2
		_, _, body2, err := sc.recv()
		if err != nil {
			return
		}
		i2m, _ := parseACMessage(body2)
		srvRxCtx, _ := newStatefulCBC(rs[:], encRc[16:32])
		decI2, _ := srvRxCtx.Decrypt(i2m.KeyEx.EncNonce)
		if !bytes.Equal(decI2, rc) {
			t.Errorf("mock AS: I2 nonce mismatch")
			return
		}
		if !bytes.Equal(hmacSHA1(rs[:], rc), i2m.KeyEx.HMAC) {
			t.Errorf("mock AS: I2 HMAC mismatch")
			return
		}

		srvTxCtx, _ := newStatefulCBC(rc, encRs[16:32])
		encR2, _ := srvTxCtx.Encrypt(rs[:])
		var ke []byte
		ke = appendBytesField(ke, 1, encR2)
		ke = appendBytesField(ke, 2, hmacSHA1(rc, rs[:]))
		var r2 []byte
		r2 = appendVarintField(r2, 1, 2)
		r2 = appendBytesField(r2, 4, ke)
		_ = sc.send(asCmdAuth2, 0, r2)

		// Enable stateful AES-256-CBC on AS stream (server TX = client RX = R_s; server RX = client TX = R_c)
		tClientRx, _ := rc4XOR(sessionRC4Key, rs[:])
		k1 := md5Sum(tClientRx)
		k2 := md5Sum(k1[:])
		var srvTxKey [32]byte
		copy(srvTxKey[:16], k1[:])
		copy(srvTxKey[16:], k2[:])

		tClientTx, _ := rc4XOR(sessionRC4Key, rc)
		tk1 := md5Sum(tClientTx)
		tk2 := md5Sum(tk1[:])
		var srvRxKey [32]byte
		copy(srvRxKey[:16], tk1[:])
		copy(srvRxKey[16:], tk2[:])

		sc.txCBC, _ = newStatefulCBC(srvTxKey[:], srvTxCtx.IV())
		sc.rxCBC, _ = newStatefulCBC(srvRxKey[:], srvRxCtx.IV())

		// Recv CNC_DEVICE
		_, _, _, err = sc.recv()
		if err != nil {
			return
		}
		p16 := uint16(gwPort)
		wireGWPort := int((p16 >> 8) | (p16 << 8))
		logonResp, _ := json.Marshal(map[string]any{
			"devid":     "dev123",
			"userid":    "u1",
			"ticket":    "t1",
			"devdomain": devDomain,
			"subnet":    map[string]any{"net": "25.0.0.0", "mask": "255.0.0.0", "vip": clientVIP},
			"gw":        map[string]any{"ip": "127.0.0.1", "port": wireGWPort, "tuntimeout": 60},
		})
		_ = sc.send(asCmdDeviceLogon, 0, logonResp)

		// Recv GetNetworks
		_, _, _, err = sc.recv()
		if err != nil {
			return
		}
		_ = sc.send(asCmdGetNetworks, 0, []byte(`{"networks":[{"id":"net1","name":"home"}]}`))

		// Recv SwitchNetwork
		_, _, _, err = sc.recv()
		if err != nil {
			return
		}
		_ = sc.send(asCmdSwitchNetwork, 0, []byte(`{"devices":[{"id":"nas1","name":"NAS","vip":"25.1.2.3"}]}`))
		time.Sleep(2 * time.Second)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cl, err := Connect(ctx, Config{
		Account:   account,
		Password:  password,
		ASHost:    "127.0.0.1",
		ASPort:    asPort,
		AlgoLevel: 2,
	})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	defer cl.Close()

	if cl.ClientVIP().String() != clientVIP {
		t.Fatalf("got ClientVIP=%s want %s", cl.ClientVIP(), clientVIP)
	}
	if len(cl.Devices()) != 1 || cl.Devices()[0].VIP != "25.1.2.3" {
		t.Fatalf("unexpected devices: %+v", cl.Devices())
	}

	// Send an IPv4 packet through GW and verify echo back
	pkt := make([]byte, 20)
	pkt[0] = 0x45
	copy(pkt[12:16], net.ParseIP(clientVIP).To4())
	copy(pkt[16:20], net.ParseIP("25.1.2.3").To4())
	if err := cl.WriteIPv4(pkt); err != nil {
		t.Fatalf("WriteIPv4: %v", err)
	}
	gotPkt, err := cl.ReadIPv4(ctx)
	if err != nil {
		t.Fatalf("ReadIPv4: %v", err)
	}
	if !bytes.Equal(gotPkt, pkt) {
		t.Fatalf("echo mismatch: got %x want %x", gotPkt, pkt)
	}
	if err := <-gwDone; err != nil {
		t.Fatalf("mock gw error: %v", err)
	}
}
