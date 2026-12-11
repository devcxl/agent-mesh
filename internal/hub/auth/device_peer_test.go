package auth

import (
	"net/netip"
	"testing"
)

func TestDevicePeerAccepted(t *testing.T) {
	wgPrefix := netip.MustParsePrefix("10.66.0.2/32")
	loopback := netip.MustParseAddr("127.0.0.1")
	meshClient := netip.MustParseAddr("10.66.0.2")
	publicIP := netip.MustParseAddr("203.0.113.10")

	tests := []struct {
		name          string
		remote        netip.Addr
		wg            *netip.Prefix
		allowLoopback bool
		wantPreflight bool
		wantVerified  bool
	}{
		{name: "loopback rejected by default", remote: loopback, wg: &wgPrefix, wantPreflight: false, wantVerified: false},
		{name: "loopback allowed only with opt-in", remote: loopback, wg: &wgPrefix, allowLoopback: true, wantPreflight: true, wantVerified: true},
		{name: "matching mesh IP", remote: meshClient, wg: &wgPrefix, wantPreflight: true, wantVerified: true},
		{name: "mesh IP without registered key", remote: meshClient, wg: nil, wantPreflight: true, wantVerified: false},
		{name: "public IP rejected before lookup", remote: publicIP, wg: nil, allowLoopback: true, wantPreflight: false, wantVerified: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			preflight, verified := devicePeerAccepted(tc.remote, tc.wg, tc.allowLoopback)
			if preflight != tc.wantPreflight || verified != tc.wantVerified {
				t.Fatalf("devicePeerAccepted(%s) = (%v, %v), want (%v, %v)",
					tc.remote, preflight, verified, tc.wantPreflight, tc.wantVerified)
			}
		})
	}
}
