package rule

import (
	"testing"

	"github.com/sagernet/sing-box/adapter"
)

// [nvpn-reserved-routing] parseWGReservedMark covers:
//   - decimal: "1", "65537"
//   - hex 24-bit: "0x01", "0x000001", "0xABCDEF"
//   - byte list: "0x01,0x02,0x03"
//   - boundary: max 0xFFFFFF
//   - invalid: empty, overflow, malformed, wrong byte count

func TestParseWGReservedMark_Decimal(t *testing.T) {
	cases := []struct {
		in   string
		want [3]uint8
	}{
		{"0", [3]uint8{0, 0, 0}},
		{"1", [3]uint8{0, 0, 1}},
		{"255", [3]uint8{0, 0, 0xff}},
		{"256", [3]uint8{0, 1, 0}},
		{"65535", [3]uint8{0, 0xff, 0xff}},
		{"65536", [3]uint8{1, 0, 0}},
		{"16777215", [3]uint8{0xff, 0xff, 0xff}}, // max 24-bit
	}
	for _, c := range cases {
		got, err := parseWGReservedMark(c.in)
		if err != nil {
			t.Errorf("parseWGReservedMark(%q): unexpected err %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseWGReservedMark(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseWGReservedMark_Hex(t *testing.T) {
	cases := []struct {
		in   string
		want [3]uint8
	}{
		{"0x0", [3]uint8{0, 0, 0}},
		{"0x01", [3]uint8{0, 0, 1}},
		{"0X01", [3]uint8{0, 0, 1}}, // uppercase prefix
		{"0xff", [3]uint8{0, 0, 0xff}},
		{"0x000001", [3]uint8{0, 0, 1}},
		{"0xabcdef", [3]uint8{0xab, 0xcd, 0xef}},
		{"0xABCDEF", [3]uint8{0xab, 0xcd, 0xef}},
		{"0xFFFFFF", [3]uint8{0xff, 0xff, 0xff}},
	}
	for _, c := range cases {
		got, err := parseWGReservedMark(c.in)
		if err != nil {
			t.Errorf("parseWGReservedMark(%q): unexpected err %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseWGReservedMark(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseWGReservedMark_ByteList(t *testing.T) {
	cases := []struct {
		in   string
		want [3]uint8
	}{
		{"0x01,0x02,0x03", [3]uint8{0x01, 0x02, 0x03}},
		{"0xff,0xee,0xdd", [3]uint8{0xff, 0xee, 0xdd}},
		{"0x01, 0x02, 0x03", [3]uint8{0x01, 0x02, 0x03}},      // 带空格
		{"  0xaa  ,  0xbb  ,  0xcc  ", [3]uint8{0xaa, 0xbb, 0xcc}}, // 多空格
	}
	for _, c := range cases {
		got, err := parseWGReservedMark(c.in)
		if err != nil {
			t.Errorf("parseWGReservedMark(%q): unexpected err %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseWGReservedMark(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseWGReservedMark_Invalid(t *testing.T) {
	cases := []string{
		"",                  // empty
		"   ",               // whitespace only
		"0x1000000",         // 25-bit overflow
		"16777216",          // 24-bit + 1 = overflow
		"99999999999999",    // huge overflow
		"0xZZ",              // not hex
		"abc",               // garbage
		"0x01,0x02",         // 2 bytes
		"0x01,0x02,0x03,0x04", // 4 bytes
		"0x01,xx,0x03",      // bad middle byte
		"-1",                // negative
	}
	for _, c := range cases {
		_, err := parseWGReservedMark(c)
		if err == nil {
			t.Errorf("parseWGReservedMark(%q): expected error, got nil", c)
		}
	}
}

func TestWGReservedMarkItem_Match_Hit(t *testing.T) {
	item, err := NewWGReservedMarkItem([]string{"0x01", "0x000002"})
	if err != nil {
		t.Fatalf("NewWGReservedMarkItem err: %v", err)
	}
	hits := []adapter.InboundContext{
		{WireGuardReserved: [3]uint8{0, 0, 1}},
		{WireGuardReserved: [3]uint8{0, 0, 2}},
	}
	for _, m := range hits {
		if !item.Match(&m) {
			t.Errorf("expected match for reserved=%v", m.WireGuardReserved)
		}
	}
}

func TestWGReservedMarkItem_Match_Miss(t *testing.T) {
	item, err := NewWGReservedMarkItem([]string{"0x01", "0x000002"})
	if err != nil {
		t.Fatalf("NewWGReservedMarkItem err: %v", err)
	}
	misses := []adapter.InboundContext{
		{WireGuardReserved: [3]uint8{0, 0, 0}},
		{WireGuardReserved: [3]uint8{0, 0, 3}},
		{WireGuardReserved: [3]uint8{1, 0, 1}}, // 不同字节排列
		{WireGuardReserved: [3]uint8{0xff, 0xff, 0xff}},
	}
	for _, m := range misses {
		if item.Match(&m) {
			t.Errorf("expected no match for reserved=%v", m.WireGuardReserved)
		}
	}
}

// 默认 reserved=0 是常态（标准 WG client / 未升级 client），rule 不应该误匹配。
// 除非 rule 显式列了 "0x000000"。
func TestWGReservedMarkItem_DefaultZero(t *testing.T) {
	item, err := NewWGReservedMarkItem([]string{"0x01"})
	if err != nil {
		t.Fatal(err)
	}
	if item.Match(&adapter.InboundContext{WireGuardReserved: [3]uint8{0, 0, 0}}) {
		t.Errorf("zero reserved should not match rule [0x01]")
	}

	itemWithZero, err := NewWGReservedMarkItem([]string{"0x000000", "0x01"})
	if err != nil {
		t.Fatal(err)
	}
	if !itemWithZero.Match(&adapter.InboundContext{WireGuardReserved: [3]uint8{0, 0, 0}}) {
		t.Errorf("zero reserved should match rule containing [0x000000]")
	}
}

func TestWGReservedMarkItem_BadValue_Build(t *testing.T) {
	_, err := NewWGReservedMarkItem([]string{"0x01", "garbage"})
	if err == nil {
		t.Fatal("expected error on garbage value")
	}
}

func TestWGReservedMarkItem_String(t *testing.T) {
	item, _ := NewWGReservedMarkItem([]string{"0x01"})
	if s := item.String(); s != "wg_reserved_mark=0x01" {
		t.Errorf("single-value String got %q", s)
	}
	item2, _ := NewWGReservedMarkItem([]string{"0x01", "0x02"})
	if s := item2.String(); s != "wg_reserved_mark=[0x01 0x02]" {
		t.Errorf("multi-value String got %q", s)
	}
}

func TestFormatWGReservedMark(t *testing.T) {
	cases := []struct {
		in   [3]uint8
		want string
	}{
		{[3]uint8{0, 0, 0}, "0x000000"},
		{[3]uint8{0, 0, 1}, "0x000001"},
		{[3]uint8{0xff, 0xff, 0xff}, "0xffffff"},
		{[3]uint8{0xab, 0xcd, 0xef}, "0xabcdef"},
	}
	for _, c := range cases {
		if got := formatWGReservedMark(c.in); got != c.want {
			t.Errorf("formatWGReservedMark(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}
