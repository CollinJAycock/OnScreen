package v1

import (
	"errors"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

// The first-run gate's notion of "local": private ranges plus Tailscale/CGNAT
// and this host's own IPv6 /64s (dual-stack LANs hand out global IPv6). Public
// IPv4 — even a neighbour in the host's own public subnet — stays remote.
func TestIsLocalPeer(t *testing.T) {
	peer := func(addr string) bool {
		r := httptest.NewRequest("POST", "/api/v1/auth/register", nil)
		r.RemoteAddr = addr
		return isLocalPeer(r)
	}
	for _, a := range []string{"127.0.0.1:1", "192.168.1.5:1", "10.0.0.2:1", "[fd00::5]:1", "[fe80::1]:1", "100.101.102.103:1"} {
		if !peer(a) {
			t.Errorf("%s should be local", a)
		}
	}
	for _, a := range []string{"203.0.113.7:1", "8.8.8.8:1", "100.128.0.1:1", "[2001:db8:dead::1]:1"} {
		if peer(a) {
			t.Errorf("%s should NOT be local", a)
		}
	}
	// An IPv6 address inside one of this machine's own global /64s is local.
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() != nil || !n.IP.IsGlobalUnicast() || n.IP.IsPrivate() || ifc.Flags&net.FlagLoopback != 0 {
				continue
			}
			if ones, _ := n.Mask.Size(); ones < 64 {
				continue
			}
			sibling := make(net.IP, len(n.IP))
			copy(sibling, n.IP)
			sibling[15] ^= 0x01
			if !peer("[" + sibling.String() + "]:1") {
				t.Errorf("on-link IPv6 %s (prefix %s) should be local", sibling, n)
			}
			return
		}
	}
}

// onLinkPeer runs on every direct-play request from a global IPv6 client, so
// the host's prefixes are read once per TTL, not per call; a failed read keeps
// the previous list.
func TestOnLinkPrefixes_Cached(t *testing.T) {
	_, lan, _ := net.ParseCIDR("2001:db8:1234::/64")
	reads := 0
	var fail bool
	c := &prefixCache{ttl: time.Minute, read: func() ([]*net.IPNet, error) {
		reads++
		if fail {
			return nil, errors.New("netlink")
		}
		return []*net.IPNet{lan}, nil
	}}
	saved := hostPrefixes
	hostPrefixes = c
	t.Cleanup(func() { hostPrefixes = saved })

	for range 200 {
		if !onLinkPeer(net.ParseIP("2001:db8:1234::5")) {
			t.Fatal("a peer in the host's /64 should be on-link")
		}
		if onLinkPeer(net.ParseIP("2001:db8:9999::5")) {
			t.Fatal("a peer outside the host's prefixes should not be on-link")
		}
	}
	if reads != 1 {
		t.Fatalf("400 lookups read the interfaces %d times, want 1", reads)
	}
	// Past the TTL it re-reads; a failed read keeps the last good list.
	c.at = c.at.Add(-time.Minute)
	fail = true
	if !onLinkPeer(net.ParseIP("2001:db8:1234::5")) {
		t.Fatal("a failed re-read must keep the previous prefixes")
	}
	if reads != 2 {
		t.Fatalf("reads after the TTL = %d, want 2", reads)
	}
	// IPv4 never consults the prefixes.
	if onLinkPeer(net.ParseIP("203.0.113.7")) || reads != 2 {
		t.Fatalf("IPv4 peer: reads = %d", reads)
	}
}
