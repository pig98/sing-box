package option

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// [nvpn-hotreload]

func TestDiffOptions_Identical(t *testing.T) {
	a := Options{
		Log:       &LogOptions{Level: "info"},
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
		Route:     &RouteOptions{Final: "direct"},
	}
	b := a
	c := DiffOptions(a, b)
	require.True(t, c.Nothing(), "identical options should report Nothing")
	require.False(t, c.OnlyRouteChanged(), "identical options should not report OnlyRouteChanged")
}

func TestDiffOptions_OnlyRoute(t *testing.T) {
	a := Options{
		Log:       &LogOptions{Level: "info"},
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
		Route:     &RouteOptions{Final: "direct"},
	}
	b := a
	b.Route = &RouteOptions{Final: "block"} // 只改 route.final
	c := DiffOptions(a, b)
	require.True(t, c.Route, "Route field should be marked changed")
	require.False(t, c.Nothing(), "should not be Nothing")
	require.True(t, c.OnlyRouteChanged(), "only route changed → OnlyRouteChanged true")
}

func TestDiffOptions_OutboundChanged(t *testing.T) {
	a := Options{
		Log:       &LogOptions{Level: "info"},
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
		Route:     &RouteOptions{Final: "direct"},
	}
	b := a
	b.Outbounds = []Outbound{
		{Type: "direct", Tag: "direct"},
		{Type: "direct", Tag: "direct-alt"}, // 新增 outbound
	}
	c := DiffOptions(a, b)
	require.True(t, c.Outbounds, "Outbounds field should be marked changed")
	require.False(t, c.OnlyRouteChanged(), "non-route change → OnlyRouteChanged false")
}

func TestDiffOptions_RouteAndOutboundBoth(t *testing.T) {
	a := Options{
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
		Route:     &RouteOptions{Final: "direct"},
	}
	b := a
	b.Outbounds = append([]Outbound{}, a.Outbounds...)
	b.Outbounds = append(b.Outbounds, Outbound{Type: "direct", Tag: "alt"})
	b.Route = &RouteOptions{Final: "alt"}
	c := DiffOptions(a, b)
	require.True(t, c.Route)
	require.True(t, c.Outbounds)
	require.False(t, c.OnlyRouteChanged(), "Outbounds 也变了 → 不算 OnlyRouteChanged")
}

func TestDiffOptions_InboundChanged(t *testing.T) {
	a := Options{
		Inbounds: []Inbound{{Type: "mixed", Tag: "in-mixed"}},
	}
	b := a
	b.Inbounds = []Inbound{
		{Type: "mixed", Tag: "in-mixed"},
		{Type: "tun", Tag: "in-tun"},
	}
	c := DiffOptions(a, b)
	require.True(t, c.Inbounds)
	require.False(t, c.OnlyRouteChanged())
}

func TestDiffOptions_LogChanged(t *testing.T) {
	a := Options{Log: &LogOptions{Level: "info"}}
	b := a
	b.Log = &LogOptions{Level: "debug"}
	c := DiffOptions(a, b)
	require.True(t, c.Log)
	require.False(t, c.OnlyRouteChanged(), "Log 改 → 不该走 hot-reload")
}

func TestDiffOptions_AllEmpty(t *testing.T) {
	c := DiffOptions(Options{}, Options{})
	require.True(t, c.Nothing(), "两份空 Options 应该 Nothing()")
}
