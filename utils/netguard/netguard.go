// Package netguard keeps outbound connections to user-supplied addresses, such
// as webhook targets, away from the internal network (server-side request
// forgery).
//
// [DenyPrivate] is a net.Dialer Control function. It runs for every connection
// after DNS resolution and before connecting, so a host name that resolves to
// an internal address is refused, also when a redirect leads there or the name
// resolved to a public address a moment earlier (DNS rebinding). Checking the
// URL or an HTTP middleware's view of it cannot do that.
//
//	transport := http.DefaultTransport.(*http.Transport).Clone()
//	transport.Proxy = nil
//	transport.DialContext = (&net.Dialer{
//		Timeout: 5 * time.Second,
//		Control: netguard.DenyPrivate,
//	}).DialContext
//	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
//
// # Proxies
//
// The check sees the address that is dialed. Through an HTTP proxy that is the
// proxy's, not the target's, so clear Transport.Proxy as above:
// http.DefaultTransport reads it from the environment. A transparent proxy
// that answers DNS with fake addresses (commonly from 198.18.0.0/15) hides the
// target as well, and every connection through it is refused.
package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"syscall"
)

// ErrPrivateAddress is wrapped by the error of a connection [DenyPrivate]
// refused. Retrying such a connection is pointless.
var ErrPrivateAddress = errors.New("netguard: address is not public")

// nat64 is the well-known NAT64 prefix; the last four bytes are the IPv4
// address the translator connects to.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// special lists the ranges that are not public and that netip.Addr has no
// predicate for.
var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // this network
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT, also cloud metadata
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments, also cloud metadata
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved and broadcast
	netip.MustParsePrefix("::/96"),          // IPv4-compatible, embeds an IPv4 address
	netip.MustParsePrefix("64:ff9b:1::/48"), // NAT64 with a local translator
	netip.MustParsePrefix("2001::/32"),      // Teredo, embeds an IPv4 address
	netip.MustParsePrefix("2002::/16"),      // 6to4, embeds an IPv4 address
	netip.MustParsePrefix("fec0::/10"),      // former site-local
}

// DenyPrivate is a net.Dialer Control function that refuses to connect to an
// address outside the public internet: loopback, private, link-local,
// multicast, carrier-grade NAT, reserved ranges, and IPv6 forms that lead to
// such an IPv4 address. The error wraps [ErrPrivateAddress]. An address that is
// not "ip:port", such as a unix socket path, is refused with another error.
func DenyPrivate(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("netguard: refusing to dial: %w", &net.AddrError{Err: err.Error(), Addr: address})
	}
	if !isPublic(addrPort.Addr()) {
		return fmt.Errorf("%w: %s", ErrPrivateAddress, addrPort.Addr())
	}
	return nil
}

func isPublic(addr netip.Addr) bool {
	// Prefix.Contains never matches an address that carries a zone.
	addr = addr.Unmap().WithZone("")
	if nat64.Contains(addr) {
		b := addr.As16()
		addr = netip.AddrFrom4([4]byte(b[12:]))
	}
	return addr.IsGlobalUnicast() && !addr.IsPrivate() &&
		!slices.ContainsFunc(special, func(p netip.Prefix) bool { return p.Contains(addr) })
}
