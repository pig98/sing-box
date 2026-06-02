package option

// [nvpn-hotreload] DiffOptions：识别两份 Options 之间的字段变化，让
// SIGHUP 路径据此判断是否能走「热加载」（仅 route.rules / rule_set / final 变）。
//
// 凡是 route 之外的字段（inbound / outbound / log / dns / experimental 等）变化，
// 都必须降级到 stop-restart —— 它们涉及 listener / outbound 配置 / 实验性功能，
// 没法只更新 router state 来吸收。
//
// route 内部细分：rules / rule_set / final 是 ReloadRules 能处理的；
// auto_detect_interface / default_interface 等 routing 全局开关也需要重启。
// 当前简化：route 内任何变化都走 ReloadRules，失败再 fallback stop-restart。

import "reflect"

// OptionsChanges 记录两份 Options 间哪些 top-level 字段变了
type OptionsChanges struct {
	Log          bool
	DNS          bool
	NTP          bool
	Certificate  bool
	Endpoints    bool
	Inbounds     bool
	Outbounds    bool
	Route        bool
	Services     bool
	Experimental bool
	Schema       bool
}

// DiffOptions 计算 OptionsChanges。RawMessage 字段被忽略（它是输入侧原始 JSON，
// 不参与逻辑判断）。
func DiffOptions(a, b Options) OptionsChanges {
	return OptionsChanges{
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
}

// OnlyRouteChanged 返回是否仅 route 字段变了 — 其它字段都没改。
// 这是「能否走 hot-reload」的快速判定：仅 route 变化时尝试 ReloadRules。
func (c OptionsChanges) OnlyRouteChanged() bool {
	return c.Route &&
		!c.Log && !c.DNS && !c.NTP && !c.Certificate &&
		!c.Endpoints && !c.Inbounds && !c.Outbounds &&
		!c.Services && !c.Experimental && !c.Schema
}

// Nothing 返回是否完全没变化。SIGHUP 时如果两份完全一样，跳过任何操作。
func (c OptionsChanges) Nothing() bool {
	return !c.Log && !c.DNS && !c.NTP && !c.Certificate &&
		!c.Endpoints && !c.Inbounds && !c.Outbounds && !c.Route &&
		!c.Services && !c.Experimental && !c.Schema
}
