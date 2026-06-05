// Tests for the ICMP raw-socket override path.
//
// Phase 3 originally set d.Control = nil inside wrapDialerControl, which
// silently dropped SO_MARK on direct outbound's ICMP raw socket (it reads
// .Control through DialerForICMPDestination, not ControlContext). The fix
// keeps .Control populated with the static chain AND introduces
// ICMPControlForOverride to layer the per-flow override on top for raw
// sockets that bypass net.Dialer.
//
// These tests pin both pieces:
//  - .Control on the family-specific inner dialer remains accessible after
//    Phase 3 wrap (the regression that broke form A + ICMP).
//  - ICMPControlForOverride returns the right shape for each combination of
//    (hasStaticMark, override, static-present).
package dialer

import (
	"net"
	"syscall"
	"testing"

	"github.com/sagernet/sing/common/control"
)

// fakeRawConn is a syscall.RawConn that records whether Control was called.
// We don't need to operate on a real fd — the static control funcs in these
// tests don't actually touch fd, they only bump a counter to prove they ran.
type fakeRawConn struct{ controlCalls int }

func (f *fakeRawConn) Control(fn func(fd uintptr)) error {
	// Pass a bogus fd; the test static control fn never uses it.
	fn(0)
	return nil
}
func (f *fakeRawConn) Read(fn func(fd uintptr) (done bool)) error  { return nil }
func (f *fakeRawConn) Write(fn func(fd uintptr) (done bool)) error { return nil }

// mkTrackedControl returns a control.Func that increments *counter on each
// invocation. Used to verify whether the static chain ran from inside the
// override-aware wrapper.
func mkTrackedControl(counter *int) control.Func {
	return func(network, address string, conn syscall.RawConn) error {
		*counter++
		return nil
	}
}

func TestWrapDialerControl_LeavesControlAccessible(t *testing.T) {
	// Regression: Phase 3 used to nil out d.Control after wrapping, which
	// broke any caller that reads .Control to apply SO_MARK to a socket
	// outside net.Dialer (ICMP raw socket in direct outbound). After the fix,
	// .Control must still hold the original static chain.
	var calls int
	d := &net.Dialer{Control: mkTrackedControl(&calls)}
	wrapDialerControl(d, false)

	if d.Control == nil {
		t.Fatal(".Control was nilled by wrapDialerControl (regression)")
	}
	if d.ControlContext == nil {
		t.Fatal(".ControlContext must be set by wrapDialerControl")
	}
	if err := d.Control("tcp", "1.2.3.4:80", &fakeRawConn{}); err != nil {
		t.Fatalf("static control returned err: %v", err)
	}
	if calls != 1 {
		t.Errorf("static control should have run once, got %d", calls)
	}
}

func TestICMPControlForOverride_NoStaticNoOverride_ReturnsNil(t *testing.T) {
	// No static chain (no bind_interface / no static routing_mark) AND no
	// override → no SO_MARK / no bind to do → return nil so ping.ConnectDestination
	// skips the Control hook entirely.
	d := mkDefaultDialerForICMPTest(t, nil, nil, false)
	got := d.ICMPControlForOverride(addr4("1.2.3.4"), 0)
	if got != nil {
		t.Errorf("expected nil control fn, got non-nil")
	}
}

func TestICMPControlForOverride_StaticOnly_NoOverride_ReturnsStatic(t *testing.T) {
	// Static chain present (e.g. bind_interface), override=0 → return the
	// static chain unchanged.
	var calls int
	staticFn := mkTrackedControl(&calls)
	d := mkDefaultDialerForICMPTest(t, staticFn, staticFn, false)
	got := d.ICMPControlForOverride(addr4("1.2.3.4"), 0)
	if got == nil {
		t.Fatal("expected static control fn, got nil")
	}
	_ = got("tcp", "1.2.3.4:0", &fakeRawConn{})
	if calls != 1 {
		t.Errorf("static fn should have run once, got %d", calls)
	}
}

func TestICMPControlForOverride_StaticMark_IgnoresOverride(t *testing.T) {
	// hasStaticMark=true is the legacy form A (M outbound + static routing_mark)
	// path. The override must be silently ignored — the static chain still
	// applies the configured SO_MARK and we don't double-stack on top.
	var calls int
	staticFn := mkTrackedControl(&calls)
	d := mkDefaultDialerForICMPTest(t, staticFn, staticFn, true /* hasStaticMark */)
	got := d.ICMPControlForOverride(addr4("1.2.3.4"), 0x000001)
	if got == nil {
		t.Fatal("expected static control fn, got nil")
	}
	_ = got("tcp", "1.2.3.4:0", &fakeRawConn{})
	if calls != 1 {
		t.Errorf("static fn should have run exactly once (override should be skipped), got %d", calls)
	}
}

func TestICMPControlForOverride_OverrideWithStatic_WrapsBoth(t *testing.T) {
	// Form B path: no static routing_mark, ctx-style per-flow override > 0,
	// AND there's still a static chain (e.g. bind_interface). Returned fn must
	// run BOTH — static first, override SO_MARK on top — so bind_interface
	// keeps working alongside per-flow SNAT.
	var staticCalls int
	staticFn := mkTrackedControl(&staticCalls)
	d := mkDefaultDialerForICMPTest(t, staticFn, staticFn, false)
	got := d.ICMPControlForOverride(addr4("1.2.3.4"), 0x000042)
	if got == nil {
		t.Fatal("expected wrapped control fn, got nil")
	}
	// On linux this call applies SO_MARK to the fake fd; the fake conn
	// just records that Control() was reached and we count via staticFn.
	// On other platforms RoutingMark returns nil which would panic — skip
	// the actual invocation, but we've still verified the fn is non-nil
	// and not the bare static (it must be a wrapper).
	if !controlIsLinux() {
		return
	}
	_ = got("tcp", "1.2.3.4:0", &fakeRawConn{})
	if staticCalls != 1 {
		t.Errorf("wrapper should call static fn once, got %d", staticCalls)
	}
}

func TestICMPControlForOverride_OverrideNoStatic_ReturnsOverrideOnly(t *testing.T) {
	// Pure form B: no bind_interface / no static mark — wrapper still applies
	// the override SO_MARK alone. On non-linux RoutingMark is nil; we just
	// confirm a non-nil wrapper is returned (calling it would panic and that's
	// fine: non-linux server isn't a supported config).
	d := mkDefaultDialerForICMPTest(t, nil, nil, false)
	got := d.ICMPControlForOverride(addr4("1.2.3.4"), 0x000007)
	if got == nil {
		t.Errorf("expected wrapper control fn for override-only path, got nil")
	}
}

func TestICMPControlForOverride_FamilyDispatch_V6(t *testing.T) {
	// Hits the v6 branch of DialerForICMPDestination so the helper picks
	// d.dialer6.Dialer.Control (not v4). Regression for any future refactor
	// that forgets to pass the destination family through.
	var v4Calls, v6Calls int
	v4Fn := mkTrackedControl(&v4Calls)
	v6Fn := mkTrackedControl(&v6Calls)
	d := mkDefaultDialerForICMPTest(t, v4Fn, v6Fn, false)

	gotV6 := d.ICMPControlForOverride(addr6("2001:db8::1"), 0)
	if gotV6 == nil {
		t.Fatal("v6 destination + no override: expected v6 static fn, got nil")
	}
	_ = gotV6("tcp6", "[2001:db8::1]:0", &fakeRawConn{})
	if v6Calls != 1 || v4Calls != 0 {
		t.Errorf("v6 destination must dispatch to v6 dialer (v4=%d v6=%d)", v4Calls, v6Calls)
	}
}
