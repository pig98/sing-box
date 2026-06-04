package wireguard

import (
	"net/netip"
	"testing"
)

// [nvpn-reserved-routing] remoteEndpoint wrapper tests:
//   - conn.Endpoint interface methods
//   - Reserved() returns the captured bytes
//   - AddrPort() returns the wrapped address
//   - DstToString matches AddrPort.String

func TestRemoteEndpoint_AddrAndReserved(t *testing.T) {
	addr := netip.MustParseAddrPort("203.0.113.1:51820")
	re := remoteEndpoint{
		addr:     addr,
		reserved: [3]uint8{0x01, 0x02, 0x03},
	}
	if got := re.AddrPort(); got != addr {
		t.Errorf("AddrPort() = %v, want %v", got, addr)
	}
	if got := re.Reserved(); got != [3]uint8{0x01, 0x02, 0x03} {
		t.Errorf("Reserved() = %v, want [0x01,0x02,0x03]", got)
	}
}

func TestRemoteEndpoint_ConnEndpointInterface(t *testing.T) {
	addr := netip.MustParseAddrPort("10.0.0.1:1234")
	re := remoteEndpoint{addr: addr, reserved: [3]uint8{0, 0, 5}}

	if s := re.DstToString(); s != "10.0.0.1:1234" {
		t.Errorf("DstToString() = %q", s)
	}
	if s := re.SrcToString(); s != "" {
		t.Errorf("SrcToString() = %q", s)
	}
	if ip := re.DstIP(); ip != addr.Addr() {
		t.Errorf("DstIP() = %v, want %v", ip, addr.Addr())
	}
	if (re.SrcIP() != netip.Addr{}) {
		t.Errorf("SrcIP() should be zero, got %v", re.SrcIP())
	}
	if b := re.DstToBytes(); len(b) == 0 {
		t.Errorf("DstToBytes() returned empty slice")
	}
}

func TestRemoteEndpoint_ZeroReservedForLegacy(t *testing.T) {
	// 标准 WG client（没有 reserved 字段）发包，receive 路径捕获到的 reserved 应该是全 0
	re := remoteEndpoint{
		addr:     netip.MustParseAddrPort("198.51.100.1:51820"),
		reserved: [3]uint8{}, // zeros
	}
	if got := re.Reserved(); got != [3]uint8{0, 0, 0} {
		t.Errorf("zero reserved expected, got %v", got)
	}
}

// 通过 remoteEndpoint 实例的类型断言能拿回 Reserved()，模拟
// sing-box 上层 cast `peer.Endpoint().(remoteEndpoint).Reserved()` 的路径
func TestRemoteEndpoint_TypeAssertionRoundTrip(t *testing.T) {
	re := remoteEndpoint{
		addr:     netip.MustParseAddrPort("[2001:db8::1]:51820"),
		reserved: [3]uint8{0xab, 0xcd, 0xef},
	}
	// wireguard-go 把 endpoint 当 conn.Endpoint interface 存，sing-box cast 回来读 reserved
	var anyEp interface{} = re
	cast, ok := anyEp.(remoteEndpoint)
	if !ok {
		t.Fatal("type assertion failed")
	}
	if got := cast.Reserved(); got != [3]uint8{0xab, 0xcd, 0xef} {
		t.Errorf("round-tripped reserved = %v", got)
	}
	if got := cast.AddrPort(); !got.IsValid() || got.Addr().Is4() {
		t.Errorf("expected v6 AddrPort, got %v", got)
	}
}
