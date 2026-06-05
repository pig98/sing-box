// Test helpers shared across the dialer_test.go-style files.
//
// We deliberately construct a minimal *DefaultDialer by hand rather than going
// through NewDefault — building a full DialerOptions with sane defaults pulls
// in service contexts, network managers, etc. The fields we touch in tests
// (dialer4 / dialer6 inner net.Dialers, hasStaticMark) are populated directly.
package dialer

import (
	"net"
	"net/netip"
	"runtime"
	"testing"

	"github.com/sagernet/sing/common/control"

	"github.com/database64128/tfo-go/v2"
)

func addr4(s string) netip.Addr { return netip.MustParseAddr(s) }
func addr6(s string) netip.Addr { return netip.MustParseAddr(s) }

func controlIsLinux() bool { return runtime.GOOS == "linux" }

// mkDefaultDialerForICMPTest assembles a DefaultDialer with just the fields
// ICMPControlForOverride reads: dialer4.Dialer.Control and dialer6.Dialer.Control
// (via DialerForICMPDestination) plus the hasStaticMark flag.
func mkDefaultDialerForICMPTest(t *testing.T, v4Static, v6Static control.Func, hasStaticMark bool) *DefaultDialer {
	t.Helper()
	return &DefaultDialer{
		dialer4:       tfo.Dialer{Dialer: net.Dialer{Control: v4Static}},
		dialer6:       tfo.Dialer{Dialer: net.Dialer{Control: v6Static}},
		hasStaticMark: hasStaticMark,
	}
}
