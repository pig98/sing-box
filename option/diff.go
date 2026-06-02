package option

// [nvpn-hotreload] DiffOptions：识别两份 Options 之间的字段变化，让
// SIGHUP 路径据此判断是否能走「热加载」。
//
// 凡是 route / dns 之外的字段（inbound / outbound / log / experimental 等）变化，
// 都必须降级到 stop-restart —— 它们涉及 listener / outbound 配置 / 实验性功能，
// 没法只更新 router state 来吸收。
//
// route / dns 内部细分：
//   - route.Rules / route.RuleSet 可走 route.Router.ReloadRules
//   - dns.Rules 可走 dns.Router.ReloadRules
//   - 其它 route/dns 字段（auto_detect_interface / default_interface / servers /
//     reverse_mapping / cache 配置 / **final** 等）必须走 stop-restart
//
// 注意 final 不可热加载：route.final 在 box.New 时被 outbound.NewManager 缓存为
// defaultTag；dns.final 同理被 dns.NewTransportManager 缓存。ReloadRules 不能改这
// 两个 manager 的默认值。如果允许 final 在 diff 时被抹平，ReloadRules 会被错误调用
// 但实际 default outbound 不变，用户改 final 看不到生效。

import "reflect"

// OptionsChanges 记录两份 Options 间哪些 top-level 字段变了
type OptionsChanges struct {
	Log            bool
	DNS            bool // dns 任意字段变化
	DNSOnlyRules   bool // dns 变化仅限 rules（可热加载）
	NTP            bool
	Certificate    bool
	Endpoints      bool
	Inbounds       bool
	Outbounds      bool
	Route          bool // route 任意字段变化
	RouteOnlyRules bool // route 变化仅限 rules / rule_set（可热加载）
	Services       bool
	Experimental   bool
	Schema         bool
}

// DiffOptions 计算 OptionsChanges。RawMessage 字段被忽略（它是输入侧原始 JSON，
// 不参与逻辑判断）。
func DiffOptions(a, b Options) OptionsChanges {
	c := OptionsChanges{
		Log:          !reflect.DeepEqual(a.Log, b.Log),
		DNS:          !reflect.DeepEqual(a.DNS, b.DNS),
		NTP:          !reflect.DeepEqual(a.NTP, b.NTP),
		Certificate:  !reflect.DeepEqual(a.Certificate, b.Certificate),
		Endpoints:    !reflect.DeepEqual(a.Endpoints, b.Endpoints),
		Inbounds:     !reflect.DeepEqual(a.Inbounds, b.Inbounds),
		Outbounds:    !reflect.DeepEqual(a.Outbounds, b.Outbounds),
		Route:        !reflect.DeepEqual(a.Route, b.Route),
		Services:     !reflect.DeepEqual(a.Services, b.Services),
		Experimental: !reflect.DeepEqual(a.Experimental, b.Experimental),
		Schema:       a.Schema != b.Schema,
	}
	if c.Route {
		c.RouteOnlyRules = routeOnlyRulesChanged(a.Route, b.Route)
	}
	if c.DNS {
		c.DNSOnlyRules = dnsOnlyRulesChanged(a.DNS, b.DNS)
	}
	return c
}

// routeOnlyRulesChanged 把 Rules / RuleSet 抹平后比较；
// 如果剩下的字段相等，说明 route 变化仅限可热加载的部分。
// Final 不在抹平之列：它在 outbound.Manager 创建时被缓存，ReloadRules 不能改。
func routeOnlyRulesChanged(a, b *RouteOptions) bool {
	var aOpt, bOpt RouteOptions
	if a != nil {
		aOpt = *a
	}
	if b != nil {
		bOpt = *b
	}
	aOpt.Rules, bOpt.Rules = nil, nil
	aOpt.RuleSet, bOpt.RuleSet = nil, nil
	return reflect.DeepEqual(aOpt, bOpt)
}

// dnsOnlyRulesChanged 同上，针对 DNSOptions。
// 注意 DNSOptions 含 RawDNSOptions + LegacyDNSOptions，抹掉的字段在 RawDNSOptions 里。
// Final 同 RouteOptions 不可抹平：它在 dns.TransportManager 创建时被缓存。
func dnsOnlyRulesChanged(a, b *DNSOptions) bool {
	var aOpt, bOpt DNSOptions
	if a != nil {
		aOpt = *a
	}
	if b != nil {
		bOpt = *b
	}
	aOpt.Rules, bOpt.Rules = nil, nil
	return reflect.DeepEqual(aOpt, bOpt)
}

// OnlyRouteChanged 返回是否仅 route 字段变了 — 其它字段都没改。
// 保留作历史 API；新代码请用 CanHotReload。
func (c OptionsChanges) OnlyRouteChanged() bool {
	return c.Route &&
		!c.Log && !c.DNS && !c.NTP && !c.Certificate &&
		!c.Endpoints && !c.Inbounds && !c.Outbounds &&
		!c.Services && !c.Experimental && !c.Schema
}

// CanHotReload 判定是否可以走 ReloadRules 路径：
//   - 其它 top-level 字段（log / ntp / inbound / outbound / endpoints / services /
//     experimental / certificate / schema）均无变化
//   - 至少 route 或 dns 有变化
//   - 若 route 变化，限于 rules / rule_set（final 不可热加载）
//   - 若 dns 变化，限于 rules（final 不可热加载）
func (c OptionsChanges) CanHotReload() bool {
	if c.Log || c.NTP || c.Certificate ||
		c.Endpoints || c.Inbounds || c.Outbounds ||
		c.Services || c.Experimental || c.Schema {
		return false
	}
	if !c.Route && !c.DNS {
		return false
	}
	if c.Route && !c.RouteOnlyRules {
		return false
	}
	if c.DNS && !c.DNSOnlyRules {
		return false
	}
	return true
}

// Nothing 返回是否完全没变化。SIGHUP 时如果两份完全一样，跳过任何操作。
func (c OptionsChanges) Nothing() bool {
	return !c.Log && !c.DNS && !c.NTP && !c.Certificate &&
		!c.Endpoints && !c.Inbounds && !c.Outbounds && !c.Route &&
		!c.Services && !c.Experimental && !c.Schema
}
