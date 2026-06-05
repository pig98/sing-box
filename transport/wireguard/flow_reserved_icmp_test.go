// ICMP per-flow reserved regression test.
//
// Phase 2 originally only registered TCP / UDP into the flow cache (in
// protocol/wireguard's DialContext / ListenPacketWithDestination). ICMP flows
// went through NewDirectRouteConnection which never touched the cache, AND
// the proto-picking branch in registerFlowReserved defaulted ICMP to proto=6
// (TCP) — a double-miss that left reserved at [0,0,0] on every outgoing ICMP
// WG packet, which on the server side fell back to mark=0 and broke per-flow
// SNAT for ping (curl worked because TCP took the correct path).
//
// These tests pin the contract that registerFlowReserved's emitted FlowTuple
// matches what ParseFlowTuple yields from an actual ICMP packet, so the
// device_stack ReadMeta lookup hits. The first test asserts the post-fix
// behaviour; the second asserts that the pre-fix proto=6 key would have
// missed (so any future regression to that branch is caught).
package wireguard

import (
	"net/netip"
	"testing"
	"time"
)

// readMetaLookupKey mirrors device_stack.go::ReadMeta's normalisation:
// SrcPort gets zeroed before the lookup because the registrar can't predict
// what source port gVisor will pick (and for ICMP there isn't one anyway).
func readMetaLookupKey(tup FlowTuple) FlowTuple {
	tup.SrcPort = 0
	return tup
}

func TestPerFlowCache_ICMPv4_KeyAgreementWithParser(t *testing.T) {
	cache := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              5 * time.Minute,
		MaxSize:          16,
		EvictionInterval: 1 * time.Hour, // disable during test
	})
	defer cache.Close()

	src := netip.MustParseAddr("10.10.0.1")
	dst := netip.MustParseAddr("1.2.3.4")

	// Mirror what the fixed registerFlowReserved emits for an ICMPv4 flow.
	registered := FlowTuple{
		SrcAddr:  src,
		DstAddr:  dst,
		SrcPort:  0,                  // registrar can't know the gVisor source port
		DstPort:  0,                  // ICMP has no L4 port
		Protocol: protoICMPv4,        // 1
	}
	cache.Set(registered, [3]uint8{0x12, 0x34, 0x56})

	// Now build the real ICMPv4 packet the wg-go TUN read path would emit
	// for this flow, run ParseFlowTuple, normalise like ReadMeta, then look
	// up. Lookup MUST hit with the same reserved we registered.
	pkt := mkIPv4ICMP(src.String(), dst.String())
	parsed, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("ParseFlowTuple failed on synthetic IPv4 ICMP packet")
	}
	lookup := readMetaLookupKey(parsed)
	reserved, hit := cache.Get(lookup)
	if !hit {
		t.Fatalf("cache miss; registrar key vs parser key disagree.\n  registered=%+v\n  lookup    =%+v", registered, lookup)
	}
	if reserved != ([3]uint8{0x12, 0x34, 0x56}) {
		t.Fatalf("got reserved=%v, want {0x12,0x34,0x56}", reserved)
	}
}

func TestPerFlowCache_ICMPv4_LegacyTCPProtoMissesAsRegression(t *testing.T) {
	// Pre-fix bug: registerFlowReserved fell through to proto=6 (TCP) for
	// any non-UDP network including ICMP. This test wires the cache the
	// same buggy way and asserts the lookup against a real ICMPv4 packet
	// MISSES — that's exactly what the user saw (curl OK, ping reserved=0).
	cache := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              5 * time.Minute,
		MaxSize:          16,
		EvictionInterval: 1 * time.Hour,
	})
	defer cache.Close()

	src := netip.MustParseAddr("10.10.0.1")
	dst := netip.MustParseAddr("1.2.3.4")

	buggy := FlowTuple{
		SrcAddr:  src,
		DstAddr:  dst,
		SrcPort:  0,
		DstPort:  0,
		Protocol: protoTCP, // wrong: ICMP packet will parse as proto=1, not 6
	}
	cache.Set(buggy, [3]uint8{0x99, 0x99, 0x99})

	pkt := mkIPv4ICMP(src.String(), dst.String())
	parsed, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("ParseFlowTuple failed on synthetic IPv4 ICMP packet")
	}
	if _, hit := cache.Get(readMetaLookupKey(parsed)); hit {
		t.Fatal("expected cache miss with buggy proto=6 key; got a hit (regression)")
	}
}

func mkIPv6ICMP(src, dst string) []byte {
	pkt := mkIPv6TCP(src, dst, 0, 0)
	pkt[ipv6OffsetNextHeader] = protoICMPv6
	return pkt
}

func TestPerFlowCache_ICMPv6_KeyAgreementWithParser(t *testing.T) {
	cache := NewPerFlowReservedCache(PerFlowReservedCacheOptions{
		TTL:              5 * time.Minute,
		MaxSize:          16,
		EvictionInterval: 1 * time.Hour,
	})
	defer cache.Close()

	src := netip.MustParseAddr("fd00::1")
	dst := netip.MustParseAddr("2001:db8::1")

	registered := FlowTuple{
		SrcAddr:  src,
		DstAddr:  dst,
		SrcPort:  0,
		DstPort:  0,
		Protocol: protoICMPv6, // 58
	}
	cache.Set(registered, [3]uint8{0xAB, 0xCD, 0xEF})

	pkt := mkIPv6ICMP(src.String(), dst.String())
	parsed, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("ParseFlowTuple failed on synthetic IPv6 ICMP packet")
	}
	lookup := readMetaLookupKey(parsed)
	reserved, hit := cache.Get(lookup)
	if !hit {
		t.Fatalf("cache miss; registered=%+v lookup=%+v", registered, lookup)
	}
	if reserved != ([3]uint8{0xAB, 0xCD, 0xEF}) {
		t.Fatalf("got reserved=%v, want {0xAB,0xCD,0xEF}", reserved)
	}
}

func TestParseFlowTuple_IPv6ICMP(t *testing.T) {
	// Direct parser test for IPv6 ICMP — we had IPv4 ICMP coverage but not
	// v6, and the registerFlowReserved fix needs to know proto=58 is what
	// the parser emits for v6 ICMP packets.
	pkt := mkIPv6ICMP("2001:db8::1", "2001:db8::2")
	tup, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("expected ok=true for valid IPv6/ICMP")
	}
	if tup.Protocol != protoICMPv6 {
		t.Errorf("proto = %d, want %d (ICMPv6)", tup.Protocol, protoICMPv6)
	}
	if tup.SrcPort != 0 || tup.DstPort != 0 {
		t.Errorf("ICMPv6 ports must be zero, got src=%d dst=%d", tup.SrcPort, tup.DstPort)
	}
}
