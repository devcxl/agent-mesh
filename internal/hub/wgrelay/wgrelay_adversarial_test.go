package wgrelay

import (
	"errors"
	"net/netip"
	"testing"
)

func TestIPAM_FullRangeExhaustionAndWrapAroundBoundaries(t *testing.T) {
	ipam := NewIPAM()

	// Verify reserved boundary addresses (.0.0, .0.1, .255.255) and outside-CIDR addresses.
	for _, raw := range []string{
		"10.66.0.0",
		"10.66.0.1",
		"10.66.255.255",
		"::ffff:10.66.0.0",
		"::ffff:10.66.0.1",
		"::ffff:10.66.255.255",
		"10.65.255.254",
		"10.67.0.0",
		"10.67.0.2",
	} {
		addr := netip.MustParseAddr(raw)
		if !ipam.IsReserved(addr) && mContains(ipam, addr) {
			t.Fatalf("expected %s to be marked reserved", raw)
		}
		if ipam.IsValidPeerIP(addr) {
			t.Fatalf("expected IsValidPeerIP(%s) == false", raw)
		}
	}

	// Verify octet /24 wrap-around transitions inside 10.66.0.0/16:
	// 10.66.0.254 -> 10.66.0.255 -> 10.66.1.0 -> 10.66.1.1 (valid host IPs in /16!)
	var upTo254 []netip.Addr
	for d := 2; d <= 254; d++ {
		upTo254 = append(upTo254, netip.AddrFrom4([4]byte{10, 66, 0, byte(d)}))
	}
	next255, err := ipam.AllocateNext(upTo254)
	if err != nil || next255 != netip.MustParseAddr("10.66.0.255") {
		t.Fatalf("expected 10.66.0.255, got %s (err=%v)", next255, err)
	}
	upTo255 := append(upTo254, next255)
	next10, err := ipam.AllocateNext(upTo255)
	if err != nil || next10 != netip.MustParseAddr("10.66.1.0") {
		t.Fatalf("expected 10.66.1.0, got %s (err=%v)", next10, err)
	}
	upTo10 := append(upTo255, next10)
	next11, err := ipam.AllocateNext(upTo10)
	if err != nil || next11 != netip.MustParseAddr("10.66.1.1") {
		t.Fatalf("expected 10.66.1.1, got %s (err=%v)", next11, err)
	}

	// Full 10.66.0.2..10.66.255.254 exhaustion test on real NewIPAM().
	// Build all 65533 valid host IPs except 10.66.255.254, allocate last, then verify exhaustion
	// does NOT wrap around to 10.66.0.0, 10.66.0.1, 10.66.255.255, or 10.67.0.0.
	allMinusLast := make([]netip.Addr, 0, 65533)
	for v := ipv4ToUint32(firstAllocatable); v < ipv4ToUint32(lastAllocatable); v++ {
		allMinusLast = append(allMinusLast, uint32ToIPv4(v))
	}
	lastIP, err := ipam.AllocateNext(allMinusLast)
	if err != nil {
		t.Fatalf("AllocateNext for 10.66.255.254: %v", err)
	}
	if lastIP != netip.MustParseAddr("10.66.255.254") {
		t.Fatalf("expected 10.66.255.254, got %s", lastIP)
	}

	allUsed := append(allMinusLast, lastIP)
	if got, err := ipam.AllocateNext(allUsed); !errors.Is(err, ErrIPPoolExhausted) {
		t.Fatalf("expected ErrIPPoolExhausted when all 65533 hosts used, got ip=%s err=%v", got, err)
	}
}

func mContains(ipam *IPAM, addr netip.Addr) bool {
	return ipam.prefix.Contains(addr.Unmap())
}
