// Package clientip works out which client a request came from without trusting
// headers that the client could have forged.
package clientip

import (
	"net/http"
	"net/netip"
	"strings"
)

// Resolver finds client addresses. X-Forwarded-For is only believed when the
// direct peer is one of the trusted proxies.
type Resolver struct {
	trusted []netip.Prefix
}

func NewResolver(trusted []netip.Prefix) *Resolver {
	return &Resolver{trusted: trusted}
}

// Resolve returns the client's address. The result is invalid only when the
// request has no usable remote address.
func (r *Resolver) Resolve(req *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(req.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	client := normalize(peer.Addr())
	if !r.Trusts(client) {
		return client
	}
	// Proxies append to the right, so walk leftwards until the first address
	// that is not one of ours. Anything further left may be forged.
	hops := strings.Split(strings.Join(req.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		client = normalize(hop)
		if !r.Trusts(client) {
			break
		}
	}
	return client
}

// Trusts reports whether addr belongs to a trusted proxy.
func (r *Resolver) Trusts(addr netip.Addr) bool {
	for _, prefix := range r.trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// Key returns the identity to rate limit by. IPv6 clients usually control a
// whole /64, so they are grouped by it.
func Key(addr netip.Addr) string {
	if addr.Is6() {
		if prefix, err := addr.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}

func normalize(addr netip.Addr) netip.Addr {
	return addr.Unmap().WithZone("")
}

// Proto returns the scheme the client used, believing X-Forwarded-Proto only
// from a trusted proxy.
func (r *Resolver) Proto(req *http.Request) string {
	if peer, err := netip.ParseAddrPort(req.RemoteAddr); err == nil && r.Trusts(normalize(peer.Addr())) {
		if proto := req.Header.Get("X-Forwarded-Proto"); proto == "http" || proto == "https" {
			return proto
		}
	}
	if req.TLS != nil {
		return "https"
	}
	return "http"
}
