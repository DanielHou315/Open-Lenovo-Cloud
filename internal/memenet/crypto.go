package memenet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rc4"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"strings"
)

const (
	DefaultPartnerID = "PEMHF59RKYXDO9BMGAID"
	DefaultAppID     = "MJHGN1TKP1FUB20JPCMZ"
	DefaultASHost    = "app.memenet.net"
	DefaultASPort    = 8100
	DefaultVersion   = "3.0.0.1931"

	authUUIDSalt = "85D75FA3-D7D0-4BAE-9F14-3761D6881C32"
)

// sessionRC4Key is the static 16-byte RC4 key used in AS step 2 key derivation.
var sessionRC4Key = []byte{
	0x7a, 0x60, 0x15, 0xe8, 0x4b, 0x1c, 0x53, 0x9b,
	0xb2, 0x27, 0x81, 0x72, 0x10, 0x39, 0x74, 0x45,
}

func md5Sum(data []byte) [16]byte {
	return md5.Sum(data)
}

func sha1Sum(data []byte) [20]byte {
	return sha1.Sum(data)
}

func hmacSHA1(key, data []byte) []byte {
	mac := hmac.New(sha1.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func hmacMD5(key, data []byte) []byte {
	mac := hmac.New(md5.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func rc4XOR(key, data []byte) ([]byte, error) {
	c, err := rc4.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	c.XORKeyStream(out, data)
	return out, nil
}

func crc32IEEE(data []byte) uint32 {
	if len(data) == 0 {
		return 0
	}
	return crc32.ChecksumIEEE(data)
}

// passwordMD5 returns the 16-byte MD5 digest of password. If hashed is true,
// password is expected to be a 32-char hex string.
func passwordMD5(password string, hashed bool) ([16]byte, error) {
	var out [16]byte
	if hashed {
		b, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(password)))
		if err != nil || len(b) != 16 {
			return out, fmt.Errorf("memenet: invalid hashed password (expected 32 hex chars)")
		}
		copy(out[:], b)
		return out, nil
	}
	return md5.Sum([]byte(password)), nil
}

// derivePasswordKey returns pw_md5 (16B) and key_pw = pw_md5 || MD5(pw_md5) (32B).
func derivePasswordKey(password string, hashed bool) (pwMD5 [16]byte, keyPW [32]byte, err error) {
	pwMD5, err = passwordMD5(password, hashed)
	if err != nil {
		return pwMD5, keyPW, err
	}
	h2 := md5.Sum(pwMD5[:])
	copy(keyPW[:16], pwMD5[:])
	copy(keyPW[16:], h2[:])
	return pwMD5, keyPW, nil
}

// statefulCBC mirrors CRijndael in CBC mode with m_reset_chain == false:
// each Encrypt/Decrypt advances chain to the last ciphertext block.
type statefulCBC struct {
	block cipher.Block
	iv    [aes.BlockSize]byte
}

func newStatefulCBC(key, iv []byte) (*statefulCBC, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	s := &statefulCBC{block: blk}
	if len(iv) >= aes.BlockSize {
		copy(s.iv[:], iv[:aes.BlockSize])
	}
	return s, nil
}

func (s *statefulCBC) Encrypt(plain []byte) ([]byte, error) {
	if len(plain) == 0 || len(plain)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("cbc encrypt: invalid length %d", len(plain))
	}
	out := make([]byte, len(plain))
	mode := cipher.NewCBCEncrypter(s.block, s.iv[:])
	mode.CryptBlocks(out, plain)
	copy(s.iv[:], out[len(out)-aes.BlockSize:])
	return out, nil
}

func (s *statefulCBC) Decrypt(ct []byte) ([]byte, error) {
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("cbc decrypt: invalid length %d", len(ct))
	}
	out := make([]byte, len(ct))
	mode := cipher.NewCBCDecrypter(s.block, s.iv[:])
	mode.CryptBlocks(out, ct)
	copy(s.iv[:], ct[len(ct)-aes.BlockSize:])
	return out, nil
}

func (s *statefulCBC) IV() []byte {
	out := make([]byte, aes.BlockSize)
	copy(out, s.iv[:])
	return out
}

func aesCBCEncryptStateless(key, iv, plain []byte) ([]byte, error) {
	s, err := newStatefulCBC(key, iv)
	if err != nil {
		return nil, err
	}
	return s.Encrypt(plain)
}

func aesCBCDecryptStateless(key, iv, ct []byte) ([]byte, error) {
	s, err := newStatefulCBC(key, iv)
	if err != nil {
		return nil, err
	}
	return s.Decrypt(ct)
}
