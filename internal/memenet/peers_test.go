package memenet

import (
	"context"
	"testing"
	"time"
)

func TestPeerPushDiscovery(t *testing.T) {
	c := &Client{}
	go func() {
		time.Sleep(10 * time.Millisecond)
		// Shape captured from a live server; "os" is numeric here.
		c.peers.apply([]byte(`{"netid":"1","status":"online","vip":"25.1.2.3","device":{"id":"42","domain":"42.example","name":"NAS","vip":"25.1.2.3","os":0}}`))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ps, err := c.WaitPeers(ctx)
	if err != nil || len(ps) != 1 || ps[0].VIP.String() != "25.1.2.3" || ps[0].Domain != "42.example" {
		t.Fatalf("got %+v, %v", ps, err)
	}
	c.peers.apply([]byte(`{"status":"offline","vip":"25.1.2.3","device":{"id":"42"}}`))
	if n := len(c.OnlinePeers()); n != 0 {
		t.Fatalf("offline peer still listed (%d)", n)
	}
}
