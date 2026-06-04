package dialer

import (
	"context"
	"testing"

	"github.com/sagernet/sing-box/adapter"
)

// TestShouldApplyMarkOverride_NoStaticNoOverride pins the legacy path:
// when no static routing_mark is configured and ctx has no override, we don't
// apply any mark at all. Phase 1 / mixed inbound / etc. all hit this case.
func TestShouldApplyMarkOverride_NoStaticNoOverride(t *testing.T) {
	d := &DefaultDialer{hasStaticMark: false}
	if d.shouldApplyMarkOverride(context.Background()) {
		t.Errorf("no static + no ctx override → should not apply override")
	}
}

// TestShouldApplyMarkOverride_StaticWins pins the backward-compat contract:
// when a static routing_mark IS configured, the override is silently ignored
// even if ctx carries one. Legacy M-outbound configs keep behaving identically
// regardless of which WG inbound feeds them.
func TestShouldApplyMarkOverride_StaticWins(t *testing.T) {
	d := &DefaultDialer{hasStaticMark: true}
	ctx := adapter.WithContext(context.Background(), &adapter.InboundContext{
		RoutingMarkOverride: 0x123456,
	})
	if d.shouldApplyMarkOverride(ctx) {
		t.Errorf("static mark configured → override must not apply")
	}
}

// TestShouldApplyMarkOverride_OverrideAppliesWhenNoStatic is THE Phase 3
// success path: no static mark, ctx carries override → override takes over,
// allowing the "1 outbound + 0 rule" server form.
func TestShouldApplyMarkOverride_OverrideAppliesWhenNoStatic(t *testing.T) {
	d := &DefaultDialer{hasStaticMark: false}
	ctx := adapter.WithContext(context.Background(), &adapter.InboundContext{
		RoutingMarkOverride: 0x000001,
	})
	if !d.shouldApplyMarkOverride(ctx) {
		t.Errorf("no static + ctx override=0x000001 → override should apply")
	}
}

// TestShouldApplyMarkOverride_ZeroOverrideIgnored: even with no static mark,
// a zero override on ctx means "no tag" (WG-reserved=0 semantic) and we MUST
// NOT apply any mark. Otherwise non-WG inbounds (mixed/tun/socks etc.) that
// never write RoutingMarkOverride would accidentally get SO_MARK=0 setsockopt
// (benign but pointless).
func TestShouldApplyMarkOverride_ZeroOverrideIgnored(t *testing.T) {
	d := &DefaultDialer{hasStaticMark: false}
	ctx := adapter.WithContext(context.Background(), &adapter.InboundContext{
		RoutingMarkOverride: 0,
	})
	if d.shouldApplyMarkOverride(ctx) {
		t.Errorf("override=0 should not trigger override path")
	}
}

// TestShouldApplyMarkOverride_NoInboundContext covers the case where ctx has
// no InboundContext attached at all (e.g., DNS lookups, internal dials). The
// helper must safely return false without panicking on nil dereference.
func TestShouldApplyMarkOverride_NoInboundContext(t *testing.T) {
	d := &DefaultDialer{hasStaticMark: false}
	// Plain context — no WithContext wrap.
	if d.shouldApplyMarkOverride(context.Background()) {
		t.Errorf("ctx with no InboundContext → should not apply override")
	}
	// Also nil ctx? — net.Dialer would panic upstream anyway; the helper's
	// own ContextFrom handles nil ctx safely (defensive but not required).
}

// TestContextRoutingMarkOverride_RoundTrip pins the metadata round-trip via
// adapter.WithContext / ContextFrom — when phase 3 propagates the value via
// ctx, both ends agree on what bits are in there.
func TestContextRoutingMarkOverride_RoundTrip(t *testing.T) {
	cases := []uint32{0, 1, 0xFF, 0xFFFFFF /* max 24-bit */, 0x123456}
	for _, want := range cases {
		ctx := adapter.WithContext(context.Background(), &adapter.InboundContext{
			RoutingMarkOverride: want,
		})
		if got := contextRoutingMarkOverride(ctx); got != want {
			t.Errorf("round-trip %#x: got %#x", want, got)
		}
	}
}
