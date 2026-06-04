package wireguard

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

// IPv4 header (20 bytes) + TCP (20+) constructed by hand. Avoids depending on
// gopacket / sing-tun for tests of a pure parser.
func mkIPv4TCP(src, dst string, srcPort, dstPort uint16) []byte {
	pkt := make([]byte, 40)
	pkt[0] = 0x45              // version 4, IHL 5 (= 20 bytes)
	pkt[ipv4OffsetProtocol] = protoTCP
	copy(pkt[ipv4OffsetSrcAddr:ipv4OffsetSrcAddr+4], netip.MustParseAddr(src).AsSlice())
	copy(pkt[ipv4OffsetDstAddr:ipv4OffsetDstAddr+4], netip.MustParseAddr(dst).AsSlice())
	binary.BigEndian.PutUint16(pkt[20+tcpUDPOffsetSrcPort:20+tcpUDPOffsetSrcPort+2], srcPort)
	binary.BigEndian.PutUint16(pkt[20+tcpUDPOffsetDstPort:20+tcpUDPOffsetDstPort+2], dstPort)
	return pkt
}

func mkIPv4UDP(src, dst string, srcPort, dstPort uint16) []byte {
	pkt := mkIPv4TCP(src, dst, srcPort, dstPort)
	pkt[ipv4OffsetProtocol] = protoUDP
	return pkt
}

func mkIPv4ICMP(src, dst string) []byte {
	pkt := mkIPv4TCP(src, dst, 0, 0)
	pkt[ipv4OffsetProtocol] = protoICMPv4
	return pkt
}

func mkIPv6TCP(src, dst string, srcPort, dstPort uint16) []byte {
	pkt := make([]byte, 60)
	pkt[0] = 0x60 // version 6
	pkt[ipv6OffsetNextHeader] = protoTCP
	copy(pkt[ipv6OffsetSrcAddr:ipv6OffsetSrcAddr+16], netip.MustParseAddr(src).AsSlice())
	copy(pkt[ipv6OffsetDstAddr:ipv6OffsetDstAddr+16], netip.MustParseAddr(dst).AsSlice())
	binary.BigEndian.PutUint16(pkt[40+tcpUDPOffsetSrcPort:40+tcpUDPOffsetSrcPort+2], srcPort)
	binary.BigEndian.PutUint16(pkt[40+tcpUDPOffsetDstPort:40+tcpUDPOffsetDstPort+2], dstPort)
	return pkt
}

func TestParseFlowTuple_IPv4TCP(t *testing.T) {
	pkt := mkIPv4TCP("10.0.0.1", "1.2.3.4", 12345, 443)
	tup, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("expected ok=true for valid IPv4/TCP packet")
	}
	want := FlowTuple{
		SrcAddr:  netip.MustParseAddr("10.0.0.1"),
		DstAddr:  netip.MustParseAddr("1.2.3.4"),
		SrcPort:  12345,
		DstPort:  443,
		Protocol: protoTCP,
	}
	if tup != want {
		t.Errorf("got %+v, want %+v", tup, want)
	}
}

func TestParseFlowTuple_IPv4UDP(t *testing.T) {
	pkt := mkIPv4UDP("10.0.0.1", "8.8.8.8", 6000, 53)
	tup, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("expected ok=true for valid IPv4/UDP")
	}
	if tup.Protocol != protoUDP {
		t.Errorf("protocol = %d, want %d", tup.Protocol, protoUDP)
	}
	if tup.DstPort != 53 {
		t.Errorf("dst port = %d, want 53", tup.DstPort)
	}
}

func TestParseFlowTuple_IPv4ICMP(t *testing.T) {
	// ICMP has no ports — parser MUST still return ok=true with port=0.
	pkt := mkIPv4ICMP("10.0.0.1", "8.8.8.8")
	tup, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("expected ok=true for valid IPv4/ICMP")
	}
	if tup.SrcPort != 0 || tup.DstPort != 0 {
		t.Errorf("ICMP must have zero ports, got src=%d dst=%d", tup.SrcPort, tup.DstPort)
	}
	if tup.Protocol != protoICMPv4 {
		t.Errorf("proto = %d, want %d", tup.Protocol, protoICMPv4)
	}
}

func TestParseFlowTuple_IPv6TCP(t *testing.T) {
	pkt := mkIPv6TCP("2001:db8::1", "2001:db8::2", 1234, 80)
	tup, ok := ParseFlowTuple(pkt)
	if !ok {
		t.Fatal("expected ok=true for valid IPv6/TCP")
	}
	if tup.SrcAddr.String() != "2001:db8::1" || tup.DstAddr.String() != "2001:db8::2" {
		t.Errorf("addrs got %s -> %s, want 2001:db8::1 -> 2001:db8::2", tup.SrcAddr, tup.DstAddr)
	}
}

func TestParseFlowTuple_TooShort(t *testing.T) {
	cases := [][]byte{
		nil,
		{},
		{0x45},                   // version only, no rest
		make([]byte, 19),         // < min IPv4 header
		{0x60, 0, 0, 0, 0, 0, 0}, // < min IPv6 header
	}
	for i, pkt := range cases {
		if i == 4 {
			// IPv6 needs the version bit set in nibble 4 of byte 0
			pkt[0] = 0x60
		} else if i >= 2 && len(pkt) > 0 {
			pkt[0] = 0x45 // version 4
		}
		if _, ok := ParseFlowTuple(pkt); ok {
			t.Errorf("case %d (len=%d): expected ok=false for too-short packet", i, len(pkt))
		}
	}
}

func TestParseFlowTuple_UnknownVersion(t *testing.T) {
	pkt := make([]byte, 40)
	pkt[0] = 0x50 // version 5 (unknown)
	if _, ok := ParseFlowTuple(pkt); ok {
		t.Errorf("unknown IP version should give ok=false")
	}
}

func TestParseFlowTuple_FragmentedNonFirst(t *testing.T) {
	// IPv4 packet with non-zero fragment offset → can't safely extract L4
	// ports; parser drops it.
	pkt := mkIPv4TCP("10.0.0.1", "1.2.3.4", 1234, 80)
	binary.BigEndian.PutUint16(pkt[6:8], 0x0001) // fragment offset = 1 unit
	if _, ok := ParseFlowTuple(pkt); ok {
		t.Errorf("non-first fragment should give ok=false")
	}
}
