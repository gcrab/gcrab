// Package web is gcrab's network side: fetching a page, searching, and turning
// what comes back into text a model can read.
//
// Everything in here handles content written by strangers, reached at
// addresses chosen by a model. Three rules follow from that and are enforced
// structurally:
//
//   - A model-chosen URL may only reach the public internet. The address is
//     checked at CONNECT time, on the IP actually being dialed, so a hostname
//     that resolves to a private address, a redirect, and a DNS answer that
//     changes between check and use all fail the same way (see guard.go).
//   - Whatever comes back is bounded before it is read, and reduced to text
//     with scripts, comments and hidden elements removed (see html.go).
//   - That text is handed to the model inside a frame whose boundary the page
//     could not have predicted, so a page cannot close the frame and speak in
//     gcrab's voice (see frame.go).
//
// Standard library only, like the rest of gcrab.
package web

import (
	"fmt"
	"net/netip"
	"syscall"
)

// blockedPrefixes are address ranges that are never the public internet but
// that netip's own predicates do not cover.
var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",          // "this network"
		"100.64.0.0/10",      // carrier-grade NAT; also Tailscale's range
		"192.0.0.0/24",       // IETF protocol assignments
		"192.0.2.0/24",       // TEST-NET-1
		"198.18.0.0/15",      // benchmarking
		"198.51.100.0/24",    // TEST-NET-2
		"203.0.113.0/24",     // TEST-NET-3
		"240.0.0.0/4",        // reserved, includes broadcast
		"168.63.129.16/32",   // Azure's platform address (metadata, DNS, health) inside a VM
		"::/96",              // deprecated IPv4-compatible IPv6
		"::ffff:0:0:0/96",    // IPv4-translated (SIIT): carries an IPv4 address
		"64:ff9b::/96",       // NAT64: carries an IPv4 address in its low bits
		"64:ff9b:1::/48",     // local-use NAT64
		"2001::/32",          // Teredo: carries IPv4 addresses
		"2001:db8::/32",      // documentation
		"2002::/16",          // 6to4: carries an IPv4 address
		"fec0::/10",          // deprecated site-local
		"169.254.0.0/16",     // link-local, where cloud metadata lives
		"fd00:ec2::254/128",  // AWS metadata over IPv6 (also inside fc00::/7)
		"255.255.255.255/32", // broadcast
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// BlockedReason reports why addr must not be dialed on behalf of a model, or
// "" when it is an ordinary public address.
//
// The list is a denylist of everything that is not the public internet:
// loopback (other services on this host), private and CGNAT ranges (the LAN,
// the VPN), link-local (cloud metadata endpoints, which hand out credentials
// to anyone who can make a GET), and the IPv6 forms that smuggle an IPv4
// address inside them.
func BlockedReason(addr netip.Addr) string {
	if !addr.IsValid() {
		return "not a valid IP address"
	}
	// A zone ("fe80::1%eth0") has no business in a public address, and
	// netip.Prefix.Contains is false for every zoned address, which would walk
	// a zoned NAT64 or 6to4 form straight past the prefix list below.
	if addr.Zone() != "" {
		return "address has an IPv6 zone"
	}
	// ::ffff:127.0.0.1 is 127.0.0.1. Classify what will actually be reached.
	addr = addr.Unmap()
	switch {
	case addr.IsUnspecified():
		return "unspecified address"
	case addr.IsLoopback():
		return "loopback address"
	case addr.IsPrivate():
		return "private network address"
	case addr.IsLinkLocalUnicast():
		return "link-local address"
	case addr.IsMulticast():
		return "multicast address"
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return "reserved or non-public address range " + p.String()
		}
	}
	return ""
}

// allowedPort reports whether a model-chosen URL may use this port. Only the
// two web ports: anything else is a way to poke at services that are not
// websites, on this host or someone else's.
func allowedPort(port uint16) bool { return port == 80 || port == 443 }

// dialControl returns the net.Dialer.Control hook that enforces the guard.
//
// Control runs after name resolution and immediately before connect(2), with
// the literal IP and port about to be dialed. Checking here — rather than
// resolving the hostname first and then handing the name to the HTTP client —
// is what closes DNS rebinding: there is no second lookup between the check
// and the connection for an attacker's DNS server to answer differently.
//
// exempt, when non-nil, lets tests reach a local test server. It is never set
// outside _test files.
func dialControl(exempt func(netip.AddrPort) bool) func(network, address string, _ syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return fmt.Errorf("web: refusing to dial %q: not an IP address and port", address)
		}
		if exempt != nil && exempt(ap) {
			return nil
		}
		if why := BlockedReason(ap.Addr()); why != "" {
			return &BlockedError{Addr: ap.Addr().String(), Why: why}
		}
		if !allowedPort(ap.Port()) {
			return &BlockedError{Addr: ap.String(), Why: fmt.Sprintf("port %d is not a web port (80 or 443)", ap.Port())}
		}
		return nil
	}
}

// BlockedError is returned when the guard refuses a connection. Why is for the
// operator and the event log; the model is told only that the address is not
// on the public internet.
type BlockedError struct {
	Addr string
	Why  string
}

func (e *BlockedError) Error() string {
	return "web: refused to connect to " + e.Addr + ": " + e.Why
}
