package netstack

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"
)

type chanTransport struct {
	rx <-chan []byte
	tx chan<- []byte
}

func (c *chanTransport) ReadIPv4(ctx context.Context) ([]byte, error) {
	select {
	case pkt := <-c.rx:
		return pkt, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *chanTransport) WriteIPv4(pkt []byte) error {
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	c.tx <- cp
	return nil
}

func TestUserspaceNetstackTCPForward(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c2s := make(chan []byte, 256)
	s2c := make(chan []byte, 256)

	clientIP := net.IPv4(25, 10, 0, 2)
	serverIP := net.IPv4(25, 10, 0, 3)

	clientStack, err := New(ctx, clientIP, 1400, &chanTransport{rx: s2c, tx: c2s}, nil)
	if err != nil {
		t.Fatalf("client stack: %v", err)
	}
	defer clientStack.Close()

	serverStack, err := New(ctx, serverIP, 1400, &chanTransport{rx: c2s, tx: s2c}, nil)
	if err != nil {
		t.Fatalf("server stack: %v", err)
	}
	defer serverStack.Close()

	// Echo server running on virtual IP 25.10.0.3:445 inside serverStack
	srvLn, err := serverStack.ListenTCP(445)
	if err != nil {
		t.Fatalf("server ListenTCP: %v", err)
	}
	defer srvLn.Close()
	go func() {
		conn, err := srvLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()

	// Dial virtual server directly through clientStack
	conn, err := clientStack.DialTCP(ctx, serverIP, 445)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	defer conn.Close()

	msg := []byte("SMB3 payload through userspace gVisor netstack!")
	if _, err := conn.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("got %q want %q", got, msg)
	}
}
