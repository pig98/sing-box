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
		Route:     &RouteOptions{Rules: []Rule{}},
	}
	b := a
	// 只改 route.rules（route.final 不在 hot-reload 范围）
	b.Route = &RouteOptions{Rules: []Rule{{Type: "default"}}}
	c := DiffOptions(a, b)
	require.True(t, c.Route, "Route field should be marked changed")
	require.False(t, c.Nothing(), "should not be Nothing")
	require.True(t, c.OnlyRouteChanged(), "only route changed → OnlyRouteChanged true")
	require.True(t, c.RouteOnlyRules, "rules-only diff → RouteOnlyRules true")
}

// [nvpn-hotreload] route.final 不可热加载（在 outbound.Manager 创建时缓存）
func TestDiffOptions_RouteFinalChange_NotHotReloadable(t *testing.T) {
	a := Options{Route: &RouteOptions{Final: "direct"}}
	b := a
	b.Route = &RouteOptions{Final: "block"} // 只改 final
	c := DiffOptions(a, b)
	require.True(t, c.Route)
	require.False(t, c.RouteOnlyRules, "final 变 → 不属于 RouteOnlyRules")
	require.False(t, c.CanHotReload(), "final 变 → CanHotReload=false（必须 stop-restart）")
}

// [nvpn-hotreload] dns.final 不可热加载
func TestDiffOptions_DNSFinalChange_NotHotReloadable(t *testing.T) {
	a := Options{DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{Final: "local"}}}
	b := a
	b.DNS = &DNSOptions{RawDNSOptions: RawDNSOptions{Final: "remote"}}
	c := DiffOptions(a, b)
	require.True(t, c.DNS)
	require.False(t, c.DNSOnlyRules, "dns.final 变 → 不属于 DNSOnlyRules")
	require.False(t, c.CanHotReload(), "dns.final 变 → CanHotReload=false")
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

// [nvpn-hotreload] 以下覆盖 DNS hot-reload 和 CanHotReload 语义

func TestDiffOptions_DNS_OnlyRulesChanged(t *testing.T) {
	// dns.rules 变化 → DNSOnlyRules，CanHotReload 应为 true
	a := Options{
		DNS: &DNSOptions{
			RawDNSOptions: RawDNSOptions{
				Servers: []DNSServerOptions{{Tag: "local", Type: "local"}},
				Final:   "local",
				Rules:   []DNSRule{},
			},
		},
	}
	b := a
	b.DNS = &DNSOptions{
		RawDNSOptions: RawDNSOptions{
			Servers: []DNSServerOptions{{Tag: "local", Type: "local"}},
			Final:   "local",
			Rules:   []DNSRule{{Type: "default"}},
		},
	}
	c := DiffOptions(a, b)
	require.True(t, c.DNS, "DNS field should be flagged")
	require.True(t, c.DNSOnlyRules, "仅 dns.rules 变 → DNSOnlyRules=true")
	require.True(t, c.CanHotReload(), "DNS rules only → CanHotReload=true")
}

func TestDiffOptions_DNS_ServersChanged(t *testing.T) {
	// dns.servers 变化 → 不可热加载
	a := Options{
		DNS: &DNSOptions{
			RawDNSOptions: RawDNSOptions{
				Servers: []DNSServerOptions{{Tag: "local", Type: "local"}},
			},
		},
	}
	b := a
	b.DNS = &DNSOptions{
		RawDNSOptions: RawDNSOptions{
			Servers: []DNSServerOptions{
				{Tag: "local", Type: "local"},
				{Tag: "remote", Type: "udp"},
			},
		},
	}
	c := DiffOptions(a, b)
	require.True(t, c.DNS)
	require.False(t, c.DNSOnlyRules, "dns.servers 变 → 不是 DNSOnlyRules")
	require.False(t, c.CanHotReload(), "dns.servers 变 → CanHotReload=false")
}

func TestDiffOptions_RouteAndDNSRulesBoth(t *testing.T) {
	// route.rules + dns.rules 都变，其它字段没变 → 可热加载
	a := Options{
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
		Route:     &RouteOptions{Final: "direct"},
		DNS: &DNSOptions{
			RawDNSOptions: RawDNSOptions{Final: "local"},
		},
	}
	b := a
	b.Route = &RouteOptions{Final: "direct", Rules: []Rule{{Type: "default"}}}
	b.DNS = &DNSOptions{
		RawDNSOptions: RawDNSOptions{
			Final: "local",
			Rules: []DNSRule{{Type: "default"}},
		},
	}
	c := DiffOptions(a, b)
	require.True(t, c.Route)
	require.True(t, c.DNS)
	require.True(t, c.RouteOnlyRules)
	require.True(t, c.DNSOnlyRules)
	require.True(t, c.CanHotReload(), "route.rules + dns.rules 都变 → CanHotReload=true")
	require.False(t, c.OnlyRouteChanged(), "DNS 也变了 → 不是 OnlyRouteChanged")
}

func TestDiffOptions_Route_AutoDetectInterfaceChanged(t *testing.T) {
	// route 内非 rules 字段变化 → 不可热加载
	a := Options{
		Route: &RouteOptions{Final: "direct", AutoDetectInterface: false},
	}
	b := a
	b.Route = &RouteOptions{Final: "direct", AutoDetectInterface: true}
	c := DiffOptions(a, b)
	require.True(t, c.Route)
	require.False(t, c.RouteOnlyRules, "auto_detect_interface 变 → 不算 RouteOnlyRules")
	require.False(t, c.CanHotReload())
}

func TestDiffOptions_CanHotReload_RequiresChange(t *testing.T) {
	// 没有任何变化 → CanHotReload=false（没东西可 reload）
	c := DiffOptions(Options{}, Options{})
	require.False(t, c.CanHotReload(), "完全相同 → CanHotReload=false")
}
