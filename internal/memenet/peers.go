package memenet

import (
	"context"
	"encoding/json"
	"net"
	"sort"
	"sync"
)

// Peer is a device announced by the Auth Server after the tunnel is up (cmd=7).
// This is the only place a NAS's virtual IP is published: the logon and network
// responses list gateways only.
type Peer struct {
	ID     string
	Name   string
	Domain string
	VIP    net.IP
	Online bool
}

type peerTable struct {
	mu      sync.Mutex
	byID    map[string]Peer
	changed chan struct{} // closed and replaced on every update
}

func (t *peerTable) apply(body []byte) (Peer, bool) {
	var msg struct {
		Status string `json:"status"`
		VIP    string `json:"vip"`
		Device struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Domain string `json:"domain"`
			VIP    string `json:"vip"`
		} `json:"device"`
	}
	if json.Unmarshal(body, &msg) != nil || msg.Device.ID == "" {
		return Peer{}, false
	}
	vip := net.ParseIP(msg.VIP).To4()
	if vip == nil {
		vip = net.ParseIP(msg.Device.VIP).To4()
	}
	p := Peer{ID: msg.Device.ID, Name: msg.Device.Name, Domain: msg.Device.Domain, VIP: vip,
		Online: msg.Status == "online" && vip != nil}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byID == nil {
		t.byID = make(map[string]Peer)
	}
	t.byID[p.ID] = p
	if t.changed != nil {
		close(t.changed)
		t.changed = nil
	}
	return p, true
}

func (t *peerTable) online() ([]Peer, <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.changed == nil {
		t.changed = make(chan struct{})
	}
	var out []Peer
	for _, p := range t.byID {
		if p.Online {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, t.changed
}

// OnlinePeers returns the devices currently announced as online.
func (c *Client) OnlinePeers() []Peer {
	ps, _ := c.peers.online()
	return ps
}

// WaitPeers blocks until at least one device is online or ctx ends.
func (c *Client) WaitPeers(ctx context.Context) ([]Peer, error) {
	for {
		ps, changed := c.peers.online()
		if len(ps) > 0 {
			return ps, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
