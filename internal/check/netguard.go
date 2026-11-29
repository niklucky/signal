package check

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"
)

// blockedPrefixes are non-public ranges not covered by the netip.Addr helpers.
var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this" network
	netip.MustParsePrefix("100.64.0.0/10"),   // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, incl. broadcast
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64, can map to private v4
	netip.MustParsePrefix("64:ff9b:1::/48"),  // local-use NAT64
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
	netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated (SIIT)
	netip.MustParsePrefix("100::/64"),        // discard-only
	netip.MustParsePrefix("2001::/32"),       // Teredo, embeds IPv4
	netip.MustParsePrefix("2002::/16"),       // 6to4, embeds IPv4
	netip.MustParsePrefix("fec0::/10"),       // deprecated site-local
	// Cloud platform endpoints on otherwise public addresses.
	netip.MustParsePrefix("168.63.129.16/32"), // Azure WireServer / host DNS
}

// IsPublicAddr reports whether ip is a globally routable unicast address.
// Loopback, private, link-local (incl. cloud metadata 169.254.169.254),
// multicast and reserved ranges are not public.
func IsPublicAddr(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false // scoped addresses are link-local by definition
	}
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// hostAddrs caches the addresses of the agent's own interfaces. Dials also
// check after connecting whether the kernel delivered them locally (see
// LocallyDelivered), which covers addresses added since the last refresh.
var hostAddrs struct {
	sync.Mutex
	at    time.Time
	addrs map[netip.Addr]bool
}

// isHostAddr reports whether ip is assigned to one of this host's
// interfaces. Connections to it are delivered locally, so a public address
// of the agent itself would expose services meant only for the host. If
// the interfaces cannot be listed and nothing is cached, every address
// counts as the host's (fail closed).
func isHostAddr(ip netip.Addr) bool {
	hostAddrs.Lock()
	defer hostAddrs.Unlock()
	if hostAddrs.addrs == nil || time.Since(hostAddrs.at) > 5*time.Second {
		if as, err := net.InterfaceAddrs(); err == nil {
			m := map[netip.Addr]bool{}
			for _, a := range as {
				if p, err := netip.ParsePrefix(a.String()); err == nil {
					m[p.Addr().Unmap()] = true
				}
			}
			hostAddrs.addrs, hostAddrs.at = m, time.Now()
		} else if hostAddrs.addrs == nil {
			return true
		}
	}
	return hostAddrs.addrs[ip.Unmap()]
}

// LocallyDelivered reports whether an established connection goes to this
// host: the kernel then uses the destination address as the source too.
func LocallyDelivered(c net.Conn) bool {
	l, ok1 := c.LocalAddr().(*net.TCPAddr)
	r, ok2 := c.RemoteAddr().(*net.TCPAddr)
	if !ok1 || !ok2 {
		return false
	}
	la, _ := netip.AddrFromSlice(l.IP)
	ra, _ := netip.AddrFromSlice(r.IP)
	return la.Unmap() == ra.Unmap()
}

// GuardedDial dials with dialer and refuses connections the kernel
// delivered to this host (a public address of the agent itself).
func GuardedDial(ctx context.Context, dialer *net.Dialer, network, addr string) (net.Conn, error) {
	c, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if LocallyDelivered(c) {
		c.Close()
		return nil, fmt.Errorf("%w: local address", ErrPrivateTarget)
	}
	return c, nil
}

// AllowedTarget reports whether checks on a shared agent may connect to ip:
// a public address that does not belong to the agent's own host.
func AllowedTarget(ip netip.Addr) bool {
	return IsPublicAddr(ip) && !isHostAddr(ip.WithZone(""))
}

// publicOnlyControl is a net.Dialer Control hook that refuses connections to
// non-public addresses. It runs after DNS resolution on the exact address being
// dialed, so it also defeats DNS rebinding and redirects to internal hosts.
func publicOnlyControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("unexpected dial address %q", address)
	}
	if !AllowedTarget(ip) {
		return fmt.Errorf("%w: %s", ErrPrivateTarget, ip)
	}
	return nil
}
