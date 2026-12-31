package link

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/onscreen/onscreen/internal/safehttp"
)

// DefaultPort is the link's TCP port, and what an address without a port
// means.
const DefaultPort = 7369

// ErrAddressInvalid is a host or port that can't be dialled.
var ErrAddressInvalid = errors.New("link: not a host name or address, with an optional port")

// NormalizeAddress turns "home.example.net", "203.0.113.7:7400" or an IPv6
// address, bracketed or not, into host:port, and a server's web address
// ("https://films.example.net/") into its shortest form.
func NormalizeAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) <= maxAddressLen && strings.Contains(s, "://") && !strings.ContainsAny(s, "% \t\r\n") {
		return normalizeWeb(s)
	}
	if s == "" || len(s) > maxAddressLen || strings.ContainsAny(s, "/@?#% \t\r\n") {
		return "", ErrAddressInvalid
	}
	host, port := s, strconv.Itoa(DefaultPort)
	if ip, err := netip.ParseAddr(trimBrackets(s)); err == nil {
		host = ip.String()
	} else if h, p, err := net.SplitHostPort(s); err == nil {
		host, port = h, p
	} else if strings.ContainsAny(s, ":[]") {
		return "", ErrAddressInvalid
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", ErrAddressInvalid
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	} else if !validHostname(host) {
		return "", ErrAddressInvalid
	}
	return net.JoinHostPort(strings.ToLower(host), strconv.Itoa(n)), nil
}

func validHostname(h string) bool {
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, r := range l {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
				return false
			}
		}
	}
	// All digits in the last label is a malformed IPv4 address, not a name.
	last := labels[len(labels)-1]
	_, err := strconv.Atoi(last)
	return err != nil
}

// sharedSpace is the range providers use when many homes share one public
// address (RFC 6598). Nothing on the internet can be reached there.
var sharedSpace = netip.MustParsePrefix("100.64.0.0/10")

// neverPublic is what net/netip counts as global unicast and isn't: shared
// provider space, "this network", reserved, and IPv6 forms that carry an IPv4
// address, which could lead back inside.
var neverPublic = []netip.Prefix{
	sharedSpace,
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

// IsPublicIP reports whether the internet could reach ip.
func IsPublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range neverPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// publicOnly keeps the addresses a peer may tell us about: public ones and
// names. A name is checked again when it is dialled, after it resolves.
func publicOnly(addrs []string) []string {
	out := make([]string, 0, len(addrs))
	seen := map[string]bool{}
	for _, a := range addrs {
		n, err := NormalizeAddress(a)
		if err != nil || seen[n] {
			continue
		}
		if isWeb(n) && !IsWebAddress(n) {
			continue // not without a certificate
		}
		host := AddressHost(n)
		if ip, err := netip.ParseAddr(host); err == nil && !IsPublicIP(ip) {
			continue
		} else if err != nil && (host == "localhost" || !strings.Contains(host, ".")) {
			continue
		}
		seen[n] = true
		if out = append(out, n); len(out) == maxAddresses {
			break
		}
	}
	return out
}

// dialer returns a dialer for a peer's address. typed marks one an admin of
// this server entered, which may be on the local network. An address learned
// from the peer must be public: otherwise a peer could use this server to
// probe its own network. That includes devices with public IPv6 addresses on
// this server's own network, which the router's firewall hides from everyone
// outside but not from this server. The check runs on the resolved IP, so a
// name that points inside doesn't get through either.
func dialer(typed bool, timeout time.Duration) *net.Dialer {
	d := safehttp.NewDialer(safehttp.DialPolicy{AllowPrivate: typed})
	d.Timeout = timeout
	next := d.Control
	d.Control = func(network, address string, c syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return safehttp.ErrBlockedAddress
		}
		ip := ap.Addr().Unmap()
		if sharedSpace.Contains(ip) || (!typed && (!IsPublicIP(ip) || onLocalIPv6(ip))) {
			return safehttp.ErrBlockedAddress
		}
		return next(network, address, c)
	}
	return d
}

// interfacePrefixes lists this machine's networks. A variable for tests.
var interfacePrefixes = func() []netip.Prefix {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	out := make([]netip.Prefix, 0, len(addrs))
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				ones, _ := n.Mask.Size()
				if p, err := ip.Unmap().Prefix(ones); err == nil {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// onLocalIPv6 reports whether ip is on one of this machine's IPv6 networks. An
// address counts for its whole /64 even where the interface has a /128.
func onLocalIPv6(ip netip.Addr) bool {
	if !ip.Is6() {
		return false
	}
	for _, p := range interfacePrefixes() {
		if !p.Addr().Is6() {
			continue
		}
		if p.Bits() > 64 {
			p, _ = p.Addr().Prefix(64)
		}
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
