package rule

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/sagernet/sing-box/adapter"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
)

var _ RuleItem = (*WGReservedMarkItem)(nil)

// WGReservedMarkItem matches the 3-byte WireGuard reserved field captured at receive
// time on the inbound connection's source peer. Each rule value is a 24-bit integer
// encoded as decimal, hex (`0x...`), or comma-separated bytes (`0x01,0x02,0x03`).
// Multiple values in the rule list are OR'd together.
//
// [nvpn-reserved-routing]
type WGReservedMarkItem struct {
	rawValues []string
	marks     map[[3]uint8]struct{}
}

// NewWGReservedMarkItem parses each input string into a 3-byte reserved value and
// builds a lookup set for O(1) match.
//
// [nvpn-reserved-routing]
func NewWGReservedMarkItem(values []string) (*WGReservedMarkItem, error) {
	item := &WGReservedMarkItem{
		rawValues: values,
		marks:     make(map[[3]uint8]struct{}, len(values)),
	}
	for _, v := range values {
		mark, err := parseWGReservedMark(v)
		if err != nil {
			return nil, E.Cause(err, "parse wg_reserved_mark value ", v)
		}
		item.marks[mark] = struct{}{}
	}
	return item, nil
}

// parseWGReservedMark accepts:
//   - decimal:   "1", "65537"
//   - hex 24-bit: "0x01", "0x000001", "0xABCDEF"
//   - byte list:  "0x01,0x02,0x03"
//
// Returns the 3 bytes ordered the same way they sit in the WG packet header
// (byte 1 → mark[0], byte 2 → mark[1], byte 3 → mark[2]).
//
// [nvpn-reserved-routing]
func parseWGReservedMark(s string) ([3]uint8, error) {
	var out [3]uint8
	s = strings.TrimSpace(s)
	if s == "" {
		return out, E.New("empty value")
	}
	// byte-list form: "0xAA,0xBB,0xCC"
	if strings.Contains(s, ",") {
		parts := strings.Split(s, ",")
		if len(parts) != 3 {
			return out, E.New("byte-list form needs exactly 3 bytes, got ", len(parts))
		}
		for i, p := range parts {
			p = strings.TrimSpace(p)
			p = strings.TrimPrefix(p, "0x")
			p = strings.TrimPrefix(p, "0X")
			b, err := hex.DecodeString(p)
			if err != nil || len(b) != 1 {
				return out, E.New("byte ", i, " not a single hex byte: ", parts[i])
			}
			out[i] = b[0]
		}
		return out, nil
	}
	// decimal or 0x... hex 24-bit number
	var v uint64
	var err error
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err = strconv.ParseUint(s[2:], 16, 32)
	} else {
		v, err = strconv.ParseUint(s, 10, 32)
	}
	if err != nil {
		return out, E.Cause(err, "parse uint")
	}
	if v > 0xFFFFFF {
		return out, E.New("value ", v, " exceeds 24-bit max 0xFFFFFF")
	}
	// 24-bit number → 3 bytes. byte[0] = high, byte[2] = low.
	// Reflects natural wire-order semantics: e.g. 0x010203 → reserved bytes (0x01, 0x02, 0x03).
	out[0] = uint8((v >> 16) & 0xff)
	out[1] = uint8((v >> 8) & 0xff)
	out[2] = uint8(v & 0xff)
	return out, nil
}

// Match returns true if metadata.WireGuardReserved is in the rule's mark set.
//
// [nvpn-reserved-routing]
func (r *WGReservedMarkItem) Match(metadata *adapter.InboundContext) bool {
	_, ok := r.marks[metadata.WireGuardReserved]
	return ok
}

func (r *WGReservedMarkItem) String() string {
	if len(r.rawValues) == 1 {
		return F.ToString("wg_reserved_mark=", r.rawValues[0])
	}
	return F.ToString("wg_reserved_mark=[", strings.Join(r.rawValues, " "), "]")
}

// formatWGReservedMark is a debug helper that pretty-prints a [3]uint8 as 0xAABBCC.
//
// [nvpn-reserved-routing]
func formatWGReservedMark(m [3]uint8) string {
	return fmt.Sprintf("0x%02x%02x%02x", m[0], m[1], m[2])
}
