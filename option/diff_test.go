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
	// dns.servers 变化 → 现在也可热加载（by-tag add 走 DNSServersChange）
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
	require.False(t, c.DNSOnlyRules, "servers 变 → 不是 OnlyRules（旧字段）")
	require.True(t, c.DNSOnlyRulesAndServers, "servers 变 → OnlyRulesAndServers")
	require.Len(t, c.DNSServersChange.Added, 1)
	require.Equal(t, "remote", c.DNSServersChange.Added[0].Tag)
	require.True(t, c.CanHotReload(), "dns.servers 变 → 走 hot-reload")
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
	require.False(t, c.RouteOnlyRulesAndDomainResolver, "auto_detect_interface 也不在热加载 gate 范围里")
	require.False(t, c.CanHotReload())
}

// [nvpn-hotreload] default_domain_resolver hot-reload 系列测试

func TestDiffOptions_Route_OnlyDefaultDomainResolverChanged(t *testing.T) {
	a := Options{
		Route: &RouteOptions{
			Final:                 "direct",
			DefaultDomainResolver: &DomainResolveOptions{Server: "dns-a"},
		},
	}
	b := a
	b.Route = &RouteOptions{
		Final:                 "direct",
		DefaultDomainResolver: &DomainResolveOptions{Server: "dns-b"},
	}
	c := DiffOptions(a, b)
	require.True(t, c.Route, "default_domain_resolver 变 → c.Route=true")
	require.False(t, c.RouteOnlyRules, "default_domain_resolver 变不属于 RouteOnlyRules")
	require.True(t, c.RouteOnlyRulesAndDomainResolver, "仅 default_domain_resolver 变 → 落在 RouteOnlyRulesAndDomainResolver gate 里")
	require.True(t, c.RouteDefaultDomainResolverChanged, "RouteDefaultDomainResolverChanged 真实变化标记")
	require.True(t, c.CanHotReload(), "应可热加载")
}

func TestDiffOptions_Route_DefaultDomainResolverNilToValue(t *testing.T) {
	// nil → 非 nil 也算变化
	a := Options{Route: &RouteOptions{Final: "direct"}}
	b := Options{Route: &RouteOptions{
		Final:                 "direct",
		DefaultDomainResolver: &DomainResolveOptions{Server: "dns-new"},
	}}
	c := DiffOptions(a, b)
	require.True(t, c.RouteDefaultDomainResolverChanged)
	require.True(t, c.RouteOnlyRulesAndDomainResolver)
	require.True(t, c.CanHotReload())
}

func TestDiffOptions_Route_DefaultDomainResolverValueToNil(t *testing.T) {
	a := Options{Route: &RouteOptions{
		Final:                 "direct",
		DefaultDomainResolver: &DomainResolveOptions{Server: "dns-old"},
	}}
	b := Options{Route: &RouteOptions{Final: "direct"}}
	c := DiffOptions(a, b)
	require.True(t, c.RouteDefaultDomainResolverChanged)
	require.True(t, c.RouteOnlyRulesAndDomainResolver)
	require.True(t, c.CanHotReload())
}

func TestDiffOptions_Route_RulesAndDefaultDomainResolverBothChanged(t *testing.T) {
	// rules 变 + default_domain_resolver 变 → 都在 gate 范围里
	a := Options{Route: &RouteOptions{
		Final:                 "direct",
		Rules:                 []Rule{{Type: "default"}},
		DefaultDomainResolver: &DomainResolveOptions{Server: "dns-a"},
	}}
	b := Options{Route: &RouteOptions{
		Final:                 "direct",
		Rules:                 []Rule{},
		DefaultDomainResolver: &DomainResolveOptions{Server: "dns-b"},
	}}
	c := DiffOptions(a, b)
	require.False(t, c.RouteOnlyRules, "rules+default_domain_resolver 同时变 → 不是 only-rules")
	require.True(t, c.RouteOnlyRulesAndDomainResolver)
	require.True(t, c.RouteDefaultDomainResolverChanged)
	require.True(t, c.CanHotReload())
}

func TestDiffOptions_Route_OnlyRulesUnaffected(t *testing.T) {
	// 既有的"仅 rules 变"行为不能回归
	a := Options{Route: &RouteOptions{Final: "direct", Rules: []Rule{}}}
	b := Options{Route: &RouteOptions{Final: "direct", Rules: []Rule{{Type: "default"}}}}
	c := DiffOptions(a, b)
	require.True(t, c.RouteOnlyRules, "仅 rules 变 → RouteOnlyRules 仍然 true（向后兼容）")
	require.True(t, c.RouteOnlyRulesAndDomainResolver, "也算可热加载 gate 范围")
	require.False(t, c.RouteDefaultDomainResolverChanged, "默认 resolver 没变")
	require.True(t, c.CanHotReload())
}

func TestDiffOptions_CanHotReload_RequiresChange(t *testing.T) {
	// 没有任何变化 → CanHotReload=false（没东西可 reload）
	c := DiffOptions(Options{}, Options{})
	require.False(t, c.CanHotReload(), "完全相同 → CanHotReload=false")
}

// [nvpn-hotreload] 以下覆盖 resource-level (inbound/outbound/endpoint) by-tag diff

func TestDiffInbounds_AddRemoveModify(t *testing.T) {
	a := []Inbound{
		{Type: "mixed", Tag: "in-mixed"},
		{Type: "tun", Tag: "in-tun"},
	}
	b := []Inbound{
		{Type: "mixed", Tag: "in-mixed"}, // unchanged
		{Type: "socks", Tag: "in-socks"}, // added
		// in-tun removed
	}
	d := DiffInbounds(a, b)
	require.Len(t, d.Added, 1)
	require.Equal(t, "in-socks", d.Added[0].Tag)
	require.Len(t, d.Removed, 1)
	require.Equal(t, "in-tun", d.Removed[0])
	require.Len(t, d.Modified, 0)
	require.True(t, d.NonEmpty())
}

func TestDiffOutbounds_ModifyOnly(t *testing.T) {
	a := []Outbound{
		{Type: "direct", Tag: "direct"},
		{Type: "shadowsocks", Tag: "ss1", Options: "old-password"},
	}
	b := []Outbound{
		{Type: "direct", Tag: "direct"},
		{Type: "shadowsocks", Tag: "ss1", Options: "new-password"}, // modified
	}
	d := DiffOutbounds(a, b)
	require.Len(t, d.Added, 0)
	require.Len(t, d.Removed, 0)
	require.Len(t, d.Modified, 1)
	require.Equal(t, "ss1", d.Modified[0].New.Tag)
	require.Equal(t, "old-password", d.Modified[0].Old.Options)
	require.Equal(t, "new-password", d.Modified[0].New.Options)
	require.True(t, d.NonEmpty())
}

func TestDiffOutbounds_ReorderOnly_NonEmptyIsFalse(t *testing.T) {
	// 顺序变但 tag 内容一样 → by-tag diff 是空
	a := []Outbound{
		{Type: "direct", Tag: "A"},
		{Type: "direct", Tag: "B"},
	}
	b := []Outbound{
		{Type: "direct", Tag: "B"},
		{Type: "direct", Tag: "A"},
	}
	d := DiffOutbounds(a, b)
	require.False(t, d.NonEmpty(), "仅顺序变 → 没有真实增量")
}

func TestDiffEndpoints_AddOnly(t *testing.T) {
	a := []Endpoint{{Type: "wireguard", Tag: "wg-A"}}
	b := []Endpoint{
		{Type: "wireguard", Tag: "wg-A"},
		{Type: "wireguard", Tag: "wg-B"},
	}
	d := DiffEndpoints(a, b)
	require.Len(t, d.Added, 1)
	require.Equal(t, "wg-B", d.Added[0].Tag)
	require.Empty(t, d.Removed)
	require.Empty(t, d.Modified)
}

func TestCanHotReload_OutboundAddOnly(t *testing.T) {
	a := Options{Outbounds: []Outbound{{Type: "direct", Tag: "direct"}}}
	b := Options{Outbounds: []Outbound{
		{Type: "direct", Tag: "direct"},
		{Type: "shadowsocks", Tag: "ss-new", Options: "config"},
	}}
	c := DiffOptions(a, b)
	require.True(t, c.Outbounds)
	require.Len(t, c.OutboundsChange.Added, 1)
	require.True(t, c.CanHotReload(), "outbound 新增 → 可热加载")
}

func TestCanHotReload_InboundRemoveOnly(t *testing.T) {
	a := Options{Inbounds: []Inbound{
		{Type: "mixed", Tag: "in-mixed"},
		{Type: "tun", Tag: "in-tun"},
	}}
	b := Options{Inbounds: []Inbound{{Type: "mixed", Tag: "in-mixed"}}}
	c := DiffOptions(a, b)
	require.True(t, c.Inbounds)
	require.Len(t, c.InboundsChange.Removed, 1)
	require.True(t, c.CanHotReload())
}

func TestCanHotReload_OutboundAddPlusRouteRules(t *testing.T) {
	// outbound 新增 + route.rules 同时改 → 可热加载
	a := Options{
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
		Route:     &RouteOptions{Rules: []Rule{}},
	}
	b := Options{
		Outbounds: []Outbound{
			{Type: "direct", Tag: "direct"},
			{Type: "shadowsocks", Tag: "ss-new"},
		},
		Route: &RouteOptions{Rules: []Rule{{Type: "default"}}},
	}
	c := DiffOptions(a, b)
	require.True(t, c.CanHotReload(), "outbound add + route.rules → 都可热加载")
}

func TestCanHotReload_OutboundReorderOnly_False(t *testing.T) {
	// outbound 顺序变（语义无变化）→ Outbounds=true 但 OutboundsChange 空 →
	// CanHotReload=false（没真实变化可做）
	a := Options{Outbounds: []Outbound{
		{Type: "direct", Tag: "A"},
		{Type: "direct", Tag: "B"},
	}}
	b := Options{Outbounds: []Outbound{
		{Type: "direct", Tag: "B"},
		{Type: "direct", Tag: "A"},
	}}
	c := DiffOptions(a, b)
	require.True(t, c.Outbounds, "DeepEqual 失败")
	require.False(t, c.OutboundsChange.NonEmpty(), "by-tag 无变化")
	require.False(t, c.CanHotReload(), "无实质变化 → 不做事")
}

func TestCanHotReload_LogChange_StillFalse(t *testing.T) {
	// log 变了 + outbound 也变了 → 因为 log 不可热加载 → 整体 false
	a := Options{
		Log:       &LogOptions{Level: "info"},
		Outbounds: []Outbound{{Type: "direct", Tag: "direct"}},
	}
	b := Options{
		Log: &LogOptions{Level: "debug"},
		Outbounds: []Outbound{
			{Type: "direct", Tag: "direct"},
			{Type: "shadowsocks", Tag: "ss"},
		},
	}
	c := DiffOptions(a, b)
	require.True(t, c.Log)
	require.True(t, c.Outbounds)
	require.False(t, c.CanHotReload(), "log 不可热加载 → 整体降级")
}

func TestNothing_OutboundChange_False(t *testing.T) {
	a := Options{Outbounds: []Outbound{{Type: "direct", Tag: "direct"}}}
	b := Options{Outbounds: []Outbound{{Type: "direct", Tag: "direct"}, {Type: "direct", Tag: "alt"}}}
	c := DiffOptions(a, b)
	require.False(t, c.Nothing(), "outbound 变了 → 不是 Nothing")
}

// [nvpn-hotreload] 仅 outbound 顺序变 → 应当 Nothing()=true，不触发 stop-restart
func TestNothing_OutboundReorderOnly_True(t *testing.T) {
	a := Options{Outbounds: []Outbound{
		{Type: "direct", Tag: "A"},
		{Type: "direct", Tag: "B"},
	}}
	b := Options{Outbounds: []Outbound{
		{Type: "direct", Tag: "B"},
		{Type: "direct", Tag: "A"},
	}}
	c := DiffOptions(a, b)
	require.True(t, c.Outbounds, "DeepEqual 失败")
	require.False(t, c.OutboundsChange.NonEmpty(), "by-tag 无变化")
	require.True(t, c.Nothing(), "纯顺序变 → Nothing=true（不该 stop-restart）")
}

// [nvpn-hotreload] DNS servers by-tag 增删改测试

func TestDiffDNSServers_RemoveAndModify(t *testing.T) {
	a := []DNSServerOptions{
		{Tag: "local", Type: "local"},
		{Tag: "remote", Type: "udp", Options: "old"},
	}
	b := []DNSServerOptions{
		{Tag: "remote", Type: "udp", Options: "new"}, // modify
		// local removed
		{Tag: "new", Type: "https"}, // add
	}
	d := DiffDNSServers(a, b)
	require.Len(t, d.Added, 1)
	require.Equal(t, "new", d.Added[0].Tag)
	require.Len(t, d.Removed, 1)
	require.Equal(t, "local", d.Removed[0])
	require.Len(t, d.Modified, 1)
	require.Equal(t, "remote", d.Modified[0].New.Tag)
	require.Equal(t, "old", d.Modified[0].Old.Options)
	require.Equal(t, "new", d.Modified[0].New.Options)
}

func TestCanHotReload_DNSServersOnly(t *testing.T) {
	a := Options{
		DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
			Servers: []DNSServerOptions{{Tag: "local", Type: "local"}},
		}},
	}
	b := a
	b.DNS = &DNSOptions{RawDNSOptions: RawDNSOptions{
		Servers: []DNSServerOptions{
			{Tag: "local", Type: "local"},
			{Tag: "remote", Type: "udp"},
		},
	}}
	c := DiffOptions(a, b)
	require.True(t, c.CanHotReload(), "仅 dns.servers 增加也走 hot-reload")
	require.False(t, c.DNSOnlyRules)
	require.True(t, c.DNSOnlyRulesAndServers)
}

func TestCanHotReload_DNSRulesAndServersBoth(t *testing.T) {
	a := Options{
		DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
			Servers: []DNSServerOptions{{Tag: "local", Type: "local"}},
		}},
	}
	b := a
	b.DNS = &DNSOptions{RawDNSOptions: RawDNSOptions{
		Servers: []DNSServerOptions{{Tag: "local", Type: "local"}, {Tag: "udp", Type: "udp"}},
		Rules:   []DNSRule{{Type: "default"}},
	}}
	c := DiffOptions(a, b)
	require.True(t, c.CanHotReload(), "dns.servers + dns.rules 同时变也走 hot-reload")
	require.True(t, c.DNSOnlyRulesAndServers)
	require.True(t, c.DNSServersChange.NonEmpty())
}

func TestCanHotReload_DNSFinalWithServersChange_False(t *testing.T) {
	// dns.servers 变 + dns.final 也变 → final 不能热加载 → 整体降级
	a := Options{
		DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
			Servers: []DNSServerOptions{{Tag: "local", Type: "local"}},
			Final:   "local",
		}},
	}
	b := a
	b.DNS = &DNSOptions{RawDNSOptions: RawDNSOptions{
		Servers: []DNSServerOptions{{Tag: "remote", Type: "udp"}},
		Final:   "remote", // ← final 改了
	}}
	c := DiffOptions(a, b)
	require.True(t, c.DNS)
	require.False(t, c.DNSOnlyRulesAndServers, "final 也变 → 不止 rules+servers")
	require.False(t, c.CanHotReload())
}

func TestNothing_DNSServersReorderOnly(t *testing.T) {
	// dns.servers 仅顺序变 → Nothing=true（runtime 按 tag 查，跟顺序无关）
	a := Options{DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
		Servers: []DNSServerOptions{{Tag: "A", Type: "local"}, {Tag: "B", Type: "udp"}},
	}}}
	b := Options{DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
		Servers: []DNSServerOptions{{Tag: "B", Type: "udp"}, {Tag: "A", Type: "local"}},
	}}}
	c := DiffOptions(a, b)
	require.True(t, c.DNS, "DeepEqual 失败")
	require.False(t, c.DNSServersChange.NonEmpty(), "by-tag diff 空")
	require.True(t, c.DNSOnlyRulesAndServers, "其它 dns 字段没变")
	require.False(t, c.DNSRulesChanged, "rules 没变")
	require.True(t, c.Nothing(), "仅 servers 顺序变 → Nothing 跟 outbound/inbound/endpoint reorder 一致")
	require.False(t, c.CanHotReload(), "Nothing → CanHotReload=false（不进 hotReload）")
}

func TestCanHotReload_DNSRulesReorderOnly_True(t *testing.T) {
	// dns.rules 顺序变（即使 by-index 顺序变）→ rules 真改了（优先级变）→ hot-reload
	a := Options{DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
		Rules: []DNSRule{{Type: "default"}, {Type: "logical"}},
	}}}
	b := Options{DNS: &DNSOptions{RawDNSOptions: RawDNSOptions{
		Rules: []DNSRule{{Type: "logical"}, {Type: "default"}},
	}}}
	c := DiffOptions(a, b)
	require.True(t, c.DNS)
	require.True(t, c.DNSRulesChanged, "rules 顺序变也是 changed")
	require.True(t, c.CanHotReload(), "rules 改了走 hot-reload")
	require.False(t, c.Nothing())
}
