package web

import (
	"errors"
	"net/netip"
	"testing"
)

func TestBlockedReason(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.255.255.254", // loopback
		"::1",
		"0.0.0.0", "::", // unspecified
		"10.0.0.1", "172.16.5.4", "172.31.255.255", "192.168.1.1", // RFC 1918
		"169.254.169.254",          // cloud metadata
		"fe80::1",                  // link-local v6
		"fd00:ec2::254", "fc00::1", // unique local
		"100.64.0.1", "100.127.255.255", // CGNAT / Tailscale
		"192.0.2.1", "198.51.100.7", "203.0.113.9", // documentation
		"198.18.0.1",           // benchmarking
		"224.0.0.1", "ff02::1", // multicast
		"240.0.0.1", "255.255.255.255", // reserved, broadcast
		"0.1.2.3",          // "this network"
		"::ffff:127.0.0.1", // IPv4-mapped loopback
		"::ffff:10.0.0.1",  // IPv4-mapped private
		"::ffff:169.254.169.254",
		"::127.0.0.1",     // deprecated IPv4-compatible
		"64:ff9b::7f00:1", // NAT64 wrapping 127.0.0.1
		"2002:7f00:1::",   // 6to4 wrapping 127.0.0.1
		"2001:0:1::1",     // Teredo
		"2001:db8::1",     // documentation
		"fec0::1",         // site-local
	}
	for _, s := range blocked {
		if why := BlockedReason(netip.MustParseAddr(s)); why == "" {
			t.Errorf("%s must be blocked, but was allowed", s)
		}
	}
	public := []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111", "2a00:1450:4001:81b::200e", "172.32.0.1", "100.63.255.255", "192.167.1.1"}
	for _, s := range public {
		if why := BlockedReason(netip.MustParseAddr(s)); why != "" {
			t.Errorf("%s is public but was blocked: %s", s, why)
		}
	}
	if BlockedReason(netip.Addr{}) == "" {
		t.Error("the zero Addr must be blocked")
	}
}

func TestDialControl(t *testing.T) {
	ctl := dialControl(nil)
	cases := []struct {
		addr    string
		wantErr bool
	}{
		{"93.184.216.34:443", false},
		{"93.184.216.34:80", false},
		{"[2606:4700:4700::1111]:443", false},
		{"93.184.216.34:22", true},   // not a web port
		{"93.184.216.34:8080", true}, // not a web port
		{"127.0.0.1:80", true},
		{"169.254.169.254:80", true},
		{"[::1]:443", true},
		{"10.1.2.3:443", true},
		{"example.com:443", true}, // a name must never reach connect unresolved
		{"garbage", true},
	}
	for _, c := range cases {
		err := ctl("tcp", c.addr, nil)
		if (err != nil) != c.wantErr {
			t.Errorf("dial %s: err=%v, wantErr=%v", c.addr, err, c.wantErr)
		}
	}
	// A refusal is a *BlockedError, so callers can tell it from a network failure.
	var be *BlockedError
	if err := ctl("tcp", "127.0.0.1:80", nil); !errors.As(err, &be) {
		t.Errorf("want *BlockedError, got %T", err)
	}
}

func TestDialControlExemptIsExact(t *testing.T) {
	// The test-only exemption must be able to name ONE address and port, so a
	// test server being reachable does not make all of loopback reachable.
	only := netip.MustParseAddrPort("127.0.0.1:45678")
	ctl := dialControl(func(ap netip.AddrPort) bool { return ap == only })
	if err := ctl("tcp", "127.0.0.1:45678", nil); err != nil {
		t.Errorf("exempt address refused: %v", err)
	}
	if err := ctl("tcp", "127.0.0.1:45679", nil); err == nil {
		t.Error("a different loopback port must still be refused")
	}
}
