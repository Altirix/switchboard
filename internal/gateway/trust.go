package gateway

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
)

// ParsePrefixes parses a list of addresses or CIDR prefixes, such as trustedProxies. An address becomes a prefix of
// its full length.
func ParsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if pre, err := netip.ParsePrefix(s); err == nil {
			out = append(out, pre.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q is not an address or a CIDR prefix", s)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

// FromPrefixes reports whether the request comes from an address in one of the prefixes.
func FromPrefixes(r *http.Request, trusted []netip.Prefix) bool {
	// A bad address gives an empty host, which does not parse.
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(trusted, func(pre netip.Prefix) bool { return pre.Contains(a.Unmap()) })
}
