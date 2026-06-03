package option

// [nvpn-hotreload] DiffOptions：识别两份 Options 之间的字段变化，让
// SIGHUP 路径据此判断是否能走「热加载」。
//
// 凡是 route / dns 之外的字段（log / experimental 等）变化，
// 都必须降级到 stop-restart —— 它们涉及子系统重启，没法只更新 router state 来吸收。
//
// route / dns 内部细分：
//   - route.Rules / route.RuleSet 可走 route.Router.ReloadRules
//   - dns.Rules 可走 dns.Router.ReloadRules
//   - 其它 route/dns 字段（auto_detect_interface / default_interface / servers /
//     reverse_mapping / cache 配置 / **final** 等）必须走 stop-restart
//
// inbound / outbound / endpoint：按 tag 做 add/remove/modify 级别的 diff。
// 三个 manager 上游已有 Create(tag, type, options) / Remove(tag)，clash-api 用同样接口。
// hot-reload 调度顺序：先 add 新 → swap rules → remove 旧 → modify 现有。
//
// 注意 final 不可热加载：route.final 在 box.New 时被 outbound.NewManager 缓存为
// defaultTag；dns.final 同理被 dns.NewTransportManager 缓存。ReloadRules 不能改这
// 两个 manager 的默认值。如果允许 final 在 diff 时被抹平，ReloadRules 会被错误调用
// 但实际 default outbound 不变，用户改 final 看不到生效。

import "reflect"

// ResourceChange[T] 记录一份 by-tag 资源列表（inbound / outbound / endpoint）
// 在 hot-reload 之间的增量。Added/Removed/Modified 按 tag 标识。Modified 用
// ResourceModification[T] 保留 Old/New 两份原始 options，让调用方据此识别
// 「能否走 sub-resource 级别热更新」（比如 wg endpoint 仅 peer 变 → UpdatePeers
// 而非整个 endpoint 替换）。
// [nvpn-hotreload]
type ResourceChange[T any] struct {
	Added    []T
	Removed  []string
	Modified []ResourceModification[T]
}

// ResourceModification[T] 单个被修改资源的 Old/New 对。[nvpn-hotreload]
type ResourceModification[T any] struct {
	Old T
	New T
}

// NonEmpty 返回是否有任何实际增量。
func (c ResourceChange[T]) NonEmpty() bool {
	return len(c.Added) > 0 || len(c.Removed) > 0 || len(c.Modified) > 0
}

// diffByTag 通用 by-tag diff。getTag 从 T 拿 tag（Inbound.Tag / Outbound.Tag / Endpoint.Tag）。
// Added 按 new 顺序、Modified 按 new 顺序、Removed 按 old 顺序 —— 保留依赖前序。
func diffByTag[T any](old, new []T, getTag func(T) string) ResourceChange[T] {
	oldMap := make(map[string]T, len(old))
	for _, item := range old {
		oldMap[getTag(item)] = item
	}
	newMap := make(map[string]T, len(new))
	for _, item := range new {
		newMap[getTag(item)] = item
	}
	var result ResourceChange[T]
	for _, newItem := range new {
		tag := getTag(newItem)
		if oldItem, exists := oldMap[tag]; !exists {
			result.Added = append(result.Added, newItem)
		} else if !reflect.DeepEqual(oldItem, newItem) {
			result.Modified = append(result.Modified, ResourceModification[T]{
				Old: oldItem,
				New: newItem,
			})
		}
	}
	for _, oldItem := range old {
		tag := getTag(oldItem)
		if _, exists := newMap[tag]; !exists {
			result.Removed = append(result.Removed, tag)
		}
	}
	return result
}

// DiffInbounds 计算 inbound 列表的 by-tag 增量。[nvpn-hotreload]
func DiffInbounds(old, new []Inbound) ResourceChange[Inbound] {
	return diffByTag(old, new, func(o Inbound) string { return o.Tag })
}

// DiffOutbounds 同上，针对 outbound。[nvpn-hotreload]
func DiffOutbounds(old, new []Outbound) ResourceChange[Outbound] {
	return diffByTag(old, new, func(o Outbound) string { return o.Tag })
}

// DiffEndpoints 同上，针对 endpoint。[nvpn-hotreload]
func DiffEndpoints(old, new []Endpoint) ResourceChange[Endpoint] {
	return diffByTag(old, new, func(o Endpoint) string { return o.Tag })
}

// DiffDNSServers 同上，针对 dns.servers。dns.TransportManager 同 outbound.Manager
// 一样有 Create(tag, type, options) / Remove(tag) 接口，所以 dns.servers 也能
// by-tag 热加载（不止 dns.rules）。[nvpn-hotreload]
func DiffDNSServers(old, new []DNSServerOptions) ResourceChange[DNSServerOptions] {
	return diffByTag(old, new, func(o DNSServerOptions) string { return o.Tag })
}

// OptionsChanges 记录两份 Options 间哪些 top-level 字段变了
type OptionsChanges struct {
	Log                    bool
	DNS                    bool // dns 任意字段变化
	DNSOnlyRules           bool // dns 变化仅限 rules（向后兼容字段）
	DNSOnlyRulesAndServers bool // dns 变化仅限 rules + servers（可热加载的更宽范围）
	DNSRulesChanged        bool // dns.rules 切片是否真的变了（用来区分「仅 servers 变」vs「rules 也变」）
	DNSServersChange       ResourceChange[DNSServerOptions] // dns.servers by-tag 增量
	NTP                    bool
	Certificate            bool
	Endpoints              bool                     // endpoint 切片任意变化（含顺序）
	EndpointsChange        ResourceChange[Endpoint] // by-tag 增量
	Inbounds               bool
	InboundsChange         ResourceChange[Inbound] // [nvpn-hotreload]
	Outbounds              bool
	OutboundsChange        ResourceChange[Outbound] // [nvpn-hotreload]
	Route                              bool                     // route 任意字段变化
	RouteOnlyRules                     bool                     // route 变化仅限 rules / rule_set
	RouteOnlyRulesAndDomainResolver    bool                     // route 变化仅限 rules / rule_set / default_domain_resolver
	RouteDefaultDomainResolverChanged  bool                     // default_domain_resolver 字段本身变化（含 nil↔非 nil）
	Services                  bool
	Experimental           bool
	Schema                 bool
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
		c.RouteOnlyRulesAndDomainResolver = routeOnlyRulesAndDomainResolverChanged(a.Route, b.Route)
		c.RouteDefaultDomainResolverChanged = routeDefaultDomainResolverChanged(a.Route, b.Route)
	}
	if c.DNS {
		c.DNSOnlyRules = dnsOnlyRulesChanged(a.DNS, b.DNS)
		c.DNSOnlyRulesAndServers = dnsOnlyRulesAndServersChanged(a.DNS, b.DNS)
		var aServers, bServers []DNSServerOptions
		var aRules, bRules []DNSRule
		if a.DNS != nil {
			aServers = a.DNS.Servers
			aRules = a.DNS.Rules
		}
		if b.DNS != nil {
			bServers = b.DNS.Servers
			bRules = b.DNS.Rules
		}
		c.DNSServersChange = DiffDNSServers(aServers, bServers)
		c.DNSRulesChanged = !reflect.DeepEqual(aRules, bRules)
	}
	if c.Inbounds {
		c.InboundsChange = DiffInbounds(a.Inbounds, b.Inbounds)
	}
	if c.Outbounds {
		c.OutboundsChange = DiffOutbounds(a.Outbounds, b.Outbounds)
	}
	if c.Endpoints {
		c.EndpointsChange = DiffEndpoints(a.Endpoints, b.Endpoints)
	}
	return c
}

// routeOnlyRulesChanged 把 Rules / RuleSet 抹平后比较；
// 如果剩下的字段相等，说明 route 变化仅限可热加载的 rules / rule_set 部分。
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

// routeOnlyRulesAndDomainResolverChanged 同上但再抹掉 default_domain_resolver。
// 用作 CanHotReload 的 route gate —— rules / rule_set / default_domain_resolver
// 都走得通热加载。[nvpn-hotreload]
func routeOnlyRulesAndDomainResolverChanged(a, b *RouteOptions) bool {
	var aOpt, bOpt RouteOptions
	if a != nil {
		aOpt = *a
	}
	if b != nil {
		bOpt = *b
	}
	aOpt.Rules, bOpt.Rules = nil, nil
	aOpt.RuleSet, bOpt.RuleSet = nil, nil
	aOpt.DefaultDomainResolver, bOpt.DefaultDomainResolver = nil, nil
	return reflect.DeepEqual(aOpt, bOpt)
}

// routeDefaultDomainResolverChanged 单独检查 default_domain_resolver 字段是否变了。
// hotReload 据此决定是否调 NetworkManager.ReloadDefaultDomainResolver。
// 注：nil ↔ 非 nil 也算变化（用户加了/删了这个字段）。[nvpn-hotreload]
func routeDefaultDomainResolverChanged(a, b *RouteOptions) bool {
	var aD, bD *DomainResolveOptions
	if a != nil {
		aD = a.DefaultDomainResolver
	}
	if b != nil {
		bD = b.DefaultDomainResolver
	}
	return !reflect.DeepEqual(aD, bD)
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

// dnsOnlyRulesAndServersChanged 在 dnsOnlyRulesChanged 基础上多抹掉 Servers —— 让
// dns.servers 的 by-tag 增删改也走 hot-reload 路径（dns.TransportManager 有 Create/Remove
// 接口，跟 outbound.Manager 同款）。Final / ReverseMapping / cache 配置等仍不抹平。
// [nvpn-hotreload]
func dnsOnlyRulesAndServersChanged(a, b *DNSOptions) bool {
	var aOpt, bOpt DNSOptions
	if a != nil {
		aOpt = *a
	}
	if b != nil {
		bOpt = *b
	}
	aOpt.Rules, bOpt.Rules = nil, nil
	aOpt.Servers, bOpt.Servers = nil, nil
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

// CanHotReload 判定是否可以走 ReloadRules + Resource hot-swap 路径：
//   - 不可热加载字段（log / ntp / cert / services / experimental / schema）均未变
//   - 若 route 变化必须 RouteOnlyRulesAndDomainResolver=true（仅 rules/rule_set/default_domain_resolver 变）
//   - 若 dns 变化必须 DNSOnlyRulesAndServers=true（仅 rules 和/或 servers 变）
//   - 必须至少有一项实质变化（用 Nothing() 反向判定，保证「仅顺序变」走 no-op 一致）
//
// [nvpn-hotreload]
func (c OptionsChanges) CanHotReload() bool {
	if c.Log || c.NTP || c.Certificate || c.Services || c.Experimental || c.Schema {
		return false
	}
	if c.Route && !c.RouteOnlyRulesAndDomainResolver {
		return false
	}
	if c.DNS && !c.DNSOnlyRulesAndServers {
		return false
	}
	// 至少要有一项真变化。若所有变化都是「仅顺序变」（Nothing 也认为是 no-op）→ false
	if c.Nothing() {
		return false
	}
	return true
}

// Nothing 返回是否完全没变化。SIGHUP 时如果两份完全一样，跳过任何操作。
// inbound/outbound/endpoint 的「仅顺序变」（DeepEqual 失败但 by-tag diff 空）也算 Nothing
// —— 顺序在 sing-box 里通常无语义。同样 dns.servers 仅顺序变（rules / 其它字段不变）
// 也算 Nothing —— TransportManager 按 tag 查 transport，slice 顺序无运行时意义。
// route 任意变化都算实质（rules 顺序 = 优先级），所以 c.Route 直接 disqualify。
func (c OptionsChanges) Nothing() bool {
	if c.Log || c.NTP || c.Certificate ||
		c.Services || c.Experimental || c.Schema ||
		c.Route {
		return false
	}
	// DNS：仅 servers 顺序变 + rules 不变 + 没改其它字段 → Nothing
	if c.DNS {
		if !c.DNSOnlyRulesAndServers {
			return false // dns 还改了 final/cache/reverse_mapping 等
		}
		if c.DNSRulesChanged {
			return false // dns rules 真改了
		}
		if c.DNSServersChange.NonEmpty() {
			return false // dns servers 真增删改了
		}
		// 否则：c.DNS=true 但实际就是 servers slice 顺序变 → 当 no-op
	}
	// inbound/outbound/endpoint：只有 by-tag diff 非空才算实质变化
	if c.Inbounds && c.InboundsChange.NonEmpty() {
		return false
	}
	if c.Outbounds && c.OutboundsChange.NonEmpty() {
		return false
	}
	if c.Endpoints && c.EndpointsChange.NonEmpty() {
		return false
	}
	return true
}
