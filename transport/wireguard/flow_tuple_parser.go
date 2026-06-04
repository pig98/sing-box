package wireguard

import (
	"encoding/binary"
	"net/netip"
)

// IP/L4 wire format constants (avoid pulling sing-tun heavy deps just for this).
const (
	ipv4HeaderMinSize     = 20
	ipv4OffsetProtocol    = 9
	ipv4OffsetSrcAddr     = 12
	ipv4OffsetDstAddr     = 16
	ipv4OffsetIHL         = 0 // low nibble of byte 0

	ipv6HeaderSize        = 40
	ipv6OffsetNextHeader  = 6
	ipv6OffsetSrcAddr     = 8
	ipv6OffsetDstAddr     = 24

	tcpUDPOffsetSrcPort   = 0
	tcpUDPOffsetDstPort   = 2
	tcpUDPMinHeaderSize   = 4

	protoICMPv4 = 1
	protoTCP    = 6
	protoUDP    = 17
	protoICMPv6 = 58
)

// ParseFlowTuple parses an inner IP packet (starting at packet[0]) into a
// FlowTuple suitable for cache lookup. Returns (tuple, true) on success;
// (zero, false) if the packet is too short, has an unsupported version, or
// is a fragmented packet whose 5-tuple we cannot reliably extract.
//
// Only IPv4 + IPv6 with TCP / UDP / ICMP{v4,v6} are supported — covers all
// wireguard inner traffic relevant to per-flow reserved routing.
func ParseFlowTuple(packet []byte) (FlowTuple, bool) {
	if len(packet) < 1 {
		return FlowTuple{}, false
	}
	switch packet[0] >> 4 {
	case 4:
		return parseFlowTupleV4(packet)
	case 6:
		return parseFlowTupleV6(packet)
	}
	return FlowTuple{}, false
}

func parseFlowTupleV4(p []byte) (FlowTuple, bool) {
	if len(p) < ipv4HeaderMinSize {
		return FlowTuple{}, false
	}
	ihl := int(p[ipv4OffsetIHL]&0x0F) * 4
	if ihl < ipv4HeaderMinSize || len(p) < ihl {
		return FlowTuple{}, false
	}
	// Fragmented packets (offset != 0 or MF flag set): can't extract L4 ports
	// from non-first fragments. Drop into the "unknown" bucket.
	flagsFrag := binary.BigEndian.Uint16(p[6:8])
	if flagsFrag&0x3FFF != 0 {
		// Either MF flag (0x2000) set or non-zero fragment offset → skip.
		// First-fragment with MF set still has L4 in the same packet, but
		// we conservatively skip to avoid mis-categorisation of subsequent
		// fragments under the same key with a wrong tuple.
		if flagsFrag&0x1FFF != 0 {
			return FlowTuple{}, false
		}
	}
	proto := p[ipv4OffsetProtocol]
	src, _ := netip.AddrFromSlice(p[ipv4OffsetSrcAddr : ipv4OffsetSrcAddr+4])
	dst, _ := netip.AddrFromSlice(p[ipv4OffsetDstAddr : ipv4OffsetDstAddr+4])
	srcPort, dstPort := parseL4Ports(p[ihl:], proto)
	return FlowTuple{
		SrcAddr:  src,
		DstAddr:  dst,
		SrcPort:  srcPort,
		DstPort:  dstPort,
		Protocol: proto,
	}, true
}

func parseFlowTupleV6(p []byte) (FlowTuple, bool) {
	if len(p) < ipv6HeaderSize {
		return FlowTuple{}, false
	}
	proto := p[ipv6OffsetNextHeader]
	src, _ := netip.AddrFromSlice(p[ipv6OffsetSrcAddr : ipv6OffsetSrcAddr+16])
	dst, _ := netip.AddrFromSlice(p[ipv6OffsetDstAddr : ipv6OffsetDstAddr+16])
	srcPort, dstPort := parseL4Ports(p[ipv6HeaderSize:], proto)
	return FlowTuple{
		SrcAddr:  src,
		DstAddr:  dst,
		SrcPort:  srcPort,
		DstPort:  dstPort,
		Protocol: proto,
	}, true
}

func parseL4Ports(l4 []byte, proto uint8) (srcPort, dstPort uint16) {
	switch proto {
	case protoTCP, protoUDP:
		if len(l4) < tcpUDPMinHeaderSize {
			return 0, 0
		}
		return binary.BigEndian.Uint16(l4[tcpUDPOffsetSrcPort : tcpUDPOffsetSrcPort+2]),
			binary.BigEndian.Uint16(l4[tcpUDPOffsetDstPort : tcpUDPOffsetDstPort+2])
	}
	// ICMP / other: no ports.
	return 0, 0
}
