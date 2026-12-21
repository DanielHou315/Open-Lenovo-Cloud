package memenet

import (
	"encoding/binary"
	"fmt"
)

// Minimal zero-dependency protobuf wire encoder/decoder for sdvn.astoc.*.

const (
	wireVarint = 0
	wireBytes  = 2
)

func appendVarintField(dst []byte, fieldNum uint32, val uint64) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNum<<3|wireVarint))
	dst = binary.AppendUvarint(dst, val)
	return dst
}

func appendBytesField(dst []byte, fieldNum uint32, data []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNum<<3|wireBytes))
	dst = binary.AppendUvarint(dst, uint64(len(data)))
	return append(dst, data...)
}

func appendStringField(dst []byte, fieldNum uint32, s string) []byte {
	return appendBytesField(dst, fieldNum, []byte(s))
}

func consumeField(b []byte) (fieldNum uint32, wireType uint8, varintVal uint64, bytesVal []byte, rest []byte, err error) {
	tag, n := binary.Uvarint(b)
	if n <= 0 {
		return 0, 0, 0, nil, nil, fmt.Errorf("proto: invalid tag")
	}
	b = b[n:]
	fieldNum = uint32(tag >> 3)
	wireType = uint8(tag & 0x7)
	switch wireType {
	case wireVarint:
		v, m := binary.Uvarint(b)
		if m <= 0 {
			return 0, 0, 0, nil, nil, fmt.Errorf("proto: invalid varint for field %d", fieldNum)
		}
		return fieldNum, wireType, v, nil, b[m:], nil
	case wireBytes:
		l, m := binary.Uvarint(b)
		if m <= 0 || l > uint64(len(b)-m) {
			return 0, 0, 0, nil, nil, fmt.Errorf("proto: invalid length for field %d", fieldNum)
		}
		b = b[m:]
		return fieldNum, wireType, 0, b[:l], b[l:], nil
	case 1: // 64-bit
		if len(b) < 8 {
			return 0, 0, 0, nil, nil, fmt.Errorf("proto: truncated 64-bit field %d", fieldNum)
		}
		return fieldNum, wireType, 0, b[:8], b[8:], nil
	case 5: // 32-bit
		if len(b) < 4 {
			return 0, 0, 0, nil, nil, fmt.Errorf("proto: truncated 32-bit field %d", fieldNum)
		}
		return fieldNum, wireType, 0, b[:4], b[4:], nil
	default:
		return 0, 0, 0, nil, nil, fmt.Errorf("proto: unsupported wire type %d", wireType)
	}
}

type accountAuthMsg struct {
	Account string
	EncRc   []byte
	HMAC    []byte
}

func (m *accountAuthMsg) marshal() []byte {
	var b []byte
	b = appendStringField(b, 1, m.Account)
	b = appendBytesField(b, 2, m.EncRc)
	b = appendBytesField(b, 3, m.HMAC)
	return b
}

type dispatchMsg struct {
	Field1 int32
	Field2 int32
}

func (m *dispatchMsg) marshal() []byte {
	var b []byte
	b = appendVarintField(b, 1, uint64(uint32(m.Field1)))
	b = appendVarintField(b, 2, uint64(uint32(m.Field2)))
	return b
}

type authMsg struct {
	AuthMode    int32
	PartnerID   string
	AppID       string
	NonceR2     []byte
	SHA1RC4R2   []byte
	AccountAuth *accountAuthMsg
	Dispatch    *dispatchMsg
}

func (m *authMsg) marshal() []byte {
	var b []byte
	b = appendVarintField(b, 1, uint64(uint32(m.AuthMode)))
	b = appendStringField(b, 2, m.PartnerID)
	b = appendStringField(b, 3, m.AppID)
	b = appendBytesField(b, 4, m.NonceR2)
	b = appendBytesField(b, 5, m.SHA1RC4R2)
	if m.AccountAuth != nil {
		b = appendBytesField(b, 6, m.AccountAuth.marshal())
	}
	if m.Dispatch != nil {
		b = appendBytesField(b, 8, m.Dispatch.marshal())
	}
	return b
}

type hostDefine struct {
	IsDomain bool
	IsIPv4   bool
	Host     []byte
	Port     int32
}

func parseHostDefine(b []byte) (*hostDefine, error) {
	h := &hostDefine{}
	for len(b) > 0 {
		fn, wt, v, bs, rest, err := consumeField(b)
		if err != nil {
			return nil, err
		}
		b = rest
		switch fn {
		case 1:
			if wt == wireVarint {
				h.IsDomain = v != 0
			}
		case 2:
			if wt == wireVarint {
				h.IsIPv4 = v != 0
			}
		case 3:
			if wt == wireBytes {
				h.Host = append([]byte(nil), bs...)
			}
		case 4:
			if wt == wireVarint {
				h.Port = int32(v)
			}
		}
	}
	return h, nil
}

type authRetMsg struct {
	EncRs        []byte
	HMACRs       []byte
	RedirectHost *hostDefine
}

func parseAuthRetMsg(b []byte) (*authRetMsg, error) {
	m := &authRetMsg{}
	for len(b) > 0 {
		fn, wt, _, bs, rest, err := consumeField(b)
		if err != nil {
			return nil, err
		}
		b = rest
		switch fn {
		case 1:
			if wt == wireBytes {
				m.EncRs = append([]byte(nil), bs...)
			}
		case 2:
			if wt == wireBytes {
				m.HMACRs = append([]byte(nil), bs...)
			}
		case 3:
			if wt == wireBytes {
				hd, err := parseHostDefine(bs)
				if err != nil {
					return nil, err
				}
				m.RedirectHost = hd
			}
		}
	}
	return m, nil
}

type keyExchangeMsg struct {
	EncNonce []byte
	HMAC     []byte
}

func (m *keyExchangeMsg) marshal() []byte {
	var b []byte
	b = appendBytesField(b, 1, m.EncNonce)
	b = appendBytesField(b, 2, m.HMAC)
	return b
}

func parseKeyExchangeMsg(b []byte) (*keyExchangeMsg, error) {
	m := &keyExchangeMsg{}
	for len(b) > 0 {
		fn, wt, _, bs, rest, err := consumeField(b)
		if err != nil {
			return nil, err
		}
		b = rest
		switch fn {
		case 1:
			if wt == wireBytes {
				m.EncNonce = append([]byte(nil), bs...)
			}
		case 2:
			if wt == wireBytes {
				m.HMAC = append([]byte(nil), bs...)
			}
		}
	}
	return m, nil
}

type acMessage struct {
	OpType  int32
	Auth    *authMsg
	AuthRet *authRetMsg
	KeyEx   *keyExchangeMsg
}

func (m *acMessage) marshal() []byte {
	var b []byte
	b = appendVarintField(b, 1, uint64(uint32(m.OpType)))
	if m.Auth != nil {
		b = appendBytesField(b, 2, m.Auth.marshal())
	}
	if m.KeyEx != nil {
		b = appendBytesField(b, 4, m.KeyEx.marshal())
	}
	return b
}

func parseACMessage(b []byte) (*acMessage, error) {
	m := &acMessage{}
	for len(b) > 0 {
		fn, wt, v, bs, rest, err := consumeField(b)
		if err != nil {
			return nil, err
		}
		b = rest
		switch fn {
		case 1:
			if wt == wireVarint {
				m.OpType = int32(v)
			}
		case 3:
			if wt == wireBytes {
				ar, err := parseAuthRetMsg(bs)
				if err != nil {
					return nil, err
				}
				m.AuthRet = ar
			}
		case 4:
			if wt == wireBytes {
				ke, err := parseKeyExchangeMsg(bs)
				if err != nil {
					return nil, err
				}
				m.KeyEx = ke
			}
		}
	}
	return m, nil
}
