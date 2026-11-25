package auth

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// NormalizeIP parses an address, strips zones and unmaps IPv4-in-IPv6.
func NormalizeIP(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return netip.Addr{}, err
	}
	return a.Unmap().WithZone(""), nil
}

func trusted(a netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ClientIP returns the client address. The forwarded header is honoured only
// when the direct peer is a trusted proxy; it is then walked right to left,
// skipping trusted hops, so a client cannot spoof its address by prepending
// values.
func ClientIP(r *http.Request, trustedProxies []netip.Prefix, header string) (netip.Addr, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := NormalizeIP(host)
	if err != nil {
		return netip.Addr{}, errors.New("invalid remote address")
	}
	if !trusted(peer, trustedProxies) || header == "" {
		return peer, nil
	}
	values := r.Header.Values(header)
	if len(values) == 0 {
		return peer, nil
	}
	var hops []string
	for _, v := range values {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := NormalizeIP(hops[i])
		if err != nil {
			// Malformed hop: stop and use the last trusted address we know.
			return peer, nil
		}
		if !trusted(a, trustedProxies) {
			return a, nil
		}
		peer = a
	}
	return peer, nil
}
