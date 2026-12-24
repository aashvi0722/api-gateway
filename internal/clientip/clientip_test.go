package clientip

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestResolve(t *testing.T) {
	r := NewResolver([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	for _, tc := range []struct {
		name, remote string
		forwarded    []string
		want         string
	}{
		{"direct client", "203.0.113.9:1000", nil, "203.0.113.9"},
		{"direct client cannot forge", "203.0.113.9:1000", []string{"1.1.1.1"}, "203.0.113.9"},
		{"behind trusted proxy", "10.0.0.1:1000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"forged entry on the left", "10.0.0.1:1000", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},
		{"forged entry in its own header", "10.0.0.1:1000", []string{"1.1.1.1", "203.0.113.9"}, "203.0.113.9"},
		{"two trusted proxies", "10.0.0.1:1000", []string{"203.0.113.9, 10.0.0.2"}, "203.0.113.9"},
		{"garbage stops the walk", "10.0.0.1:1000", []string{"1.1.1.1, nonsense"}, "10.0.0.1"},
		{"no header from proxy", "10.0.0.1:1000", nil, "10.0.0.1"},
		{"mapped IPv4", "[::ffff:203.0.113.9]:1000", nil, "203.0.113.9"},
		{"IPv6", "[2001:db8::1]:1000", nil, "2001:db8::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.RemoteAddr = tc.remote
			for _, value := range tc.forwarded {
				req.Header.Add("X-Forwarded-For", value)
			}
			if got := r.Resolve(req).String(); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestKeyGroupsIPv6Networks(t *testing.T) {
	key := func(s string) string { return Key(netip.MustParseAddr(s)) }
	if key("2001:db8::1") != key("2001:db8::ffff") {
		t.Error("addresses in one /64 got separate allowances")
	}
	if key("2001:db8::1") == key("2001:db8:0:1::1") {
		t.Error("different /64 networks share an allowance")
	}
	if key("203.0.113.1") == key("203.0.113.2") {
		t.Error("IPv4 addresses share an allowance")
	}
}
