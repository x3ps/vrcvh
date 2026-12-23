package egress

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

var fakeIPRange = netip.MustParsePrefix("198.18.0.0/15")

var special = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), // Azure platform virtual IP
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), fakeIPRange,
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}
var globalV6 = netip.MustParsePrefix("2000::/3")

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is6() && !globalV6.Contains(ip) {
		return false
	}
	for _, block := range special {
		if block.Contains(ip) {
			return false
		}
	}
	return true
}

func validPort(s string) bool {
	n, err := strconv.ParseUint(s, 10, 16)
	return err == nil && n != 0
}

func hostname(s string) (string, error) {
	if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" {
		return ip.String(), nil
	}
	ascii, err := idna.Lookup.ToASCII(s)
	if err != nil {
		return "", errDenied
	}
	ascii = strings.TrimSuffix(ascii, ".")
	if ascii == "" || len(ascii) > 253 {
		return "", errDenied
	}
	for label := range strings.SplitSeq(ascii, ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", errDenied
		}
	}
	return ascii, nil
}

func destination(host string) (string, error) {
	name, err := hostname(host)
	if err != nil {
		return "", err
	}
	if ip, err := netip.ParseAddr(name); err == nil {
		if !public(ip) {
			return "", errDenied
		}
		return name, nil
	}
	// Single labels can invoke search domains. Numeric final labels may be
	// interpreted as legacy octal, hex or shortened IPv4 by another resolver.
	last := strings.LastIndexByte(name, '.')
	if last < 0 {
		return "", errDenied
	}
	final := name[last+1:]
	if strings.Trim(final, "0123456789") == "" || strings.HasPrefix(final, "0x") {
		return "", errDenied
	}
	for _, suffix := range []string{"localhost", "local", "internal", "home.arpa", "localdomain", "metadata.google.com", "instance-data.ec2.aws"} {
		if name == suffix || strings.HasSuffix(name, "."+suffix) {
			return "", errDenied
		}
	}
	return name, nil
}

func checkURL(u *url.URL) error {
	if u == nil || u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.Opaque != "" || strings.HasSuffix(u.Host, ":") || u.Port() != "" && !validPort(u.Port()) {
		return errDenied
	}
	_, err := destination(u.Hostname())
	return err
}

// Network allows embedding applications to supply a resolver and a dialer.
// Dial only receives numeric endpoints, never an unchecked origin hostname.
type Network struct {
	Lookup func(context.Context, string) ([]netip.Addr, error)
	Dial   func(context.Context, *net.Dialer, string, string) (net.Conn, error)
}

func (r *Route) addresses(ctx context.Context, host string, origin bool) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		if origin && !public(ip) {
			return nil, errDenied
		}
		return []netip.Addr{ip.Unmap()}, nil
	}
	ips, err := r.network.Lookup(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, errUnavailable
	}
	// Do not dial any address until the entire answer has passed policy.
	if origin {
		for _, ip := range ips {
			// A trusted router maps DNS answers, never literal URL addresses.
			if r.profile.AllowFakeIP && fakeIPRange.Contains(ip.Unmap()) {
				continue
			}
			if !public(ip) {
				return nil, errDenied
			}
		}
	}
	return ips, nil
}
