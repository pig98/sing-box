package box

// [nvpn-hotreload] 热加载：把一份新的 option.Options 按 diff 施加到**活着的 box** 上，
// 尽量不重启进程、不断隧道。
//
// 为什么在 package box 而不是 cmd/sing-box：
//   - 这些操作要按固定顺序改 box 的内部子系统（见 Reload 的注释），**顺序本身就是
//     box 的状态一致性不变量**，该由持有状态的一方维护，不该由调用方维护；
//   - 放在 cmd 里得靠 24 次 instance.X() 伸手，还得为此给 Box 加导出访问器
//     （DNSRouter/DNSTransport 就是这么加出来的）——加访问器给外部够内部，
//     本身就是"逻辑放错了地方"的信号；
//   - 顺带：包内直接用 s.logFactory，运行时日志走实例 logger 是显然的，
//     不会像在 cmd 里那样误用包级 log.*（那个没钟点、绕过 log 配置直写 stderr）。
//
// 留在 cmd 的是真正属于 CLI / 进程的部分：信号、读并合并配置文件、hot 还是 restart 的
// 策略判断、以及 stop-restart 兜底（box 没法自己重建自己）。
//
// ctx 走参数不走 Box 字段：Box 结构体本来就没有 ctx，加一个就得改 box.go，而 box.go
// 现在跟上游逐字节一致——那是最容易被上游改动波及的文件，fork 面积保持为 0 更值。
// 调用方传的是外层 globalCtx（不是 box.New 用的 per-instance ctx，后者会在下次重启时
// 被 cancel，新建的资源不该绑在它上面）。

import (
	"context"
	stderrors "errors"
	"reflect"
	"strings"

	"github.com/sagernet/sing-box/adapter/outbound"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
)

// Reload 按 changes 编排各子系统的热加载操作。[nvpn-hotreload]
//
// 调度顺序（一定要按这个序列，否则中间态会出现 rule 引用不存在的 outbound 等 bug）：
//
//  1. **add new outbounds / endpoints / inbounds** —— 全新 tag 的资源先建好，
//     这样后面 step 3 swap rules 时，rule 引用新 tag 能找到。
//
//  2. **modify outbounds / endpoints / inbounds** —— 同 tag 配置变了。
//     manager.Create 检测到 existing tag → close old + 替换。OLD 上的 in-flight
//     连接是否断要看协议（无 mux 的 direct/ss/vmess 不断；hysteria2/tuic/wg 整个
//     断；mux 协议断 mux session）。
//
//  3. **swap route.rules / rule_set / dns.rules** —— rule_set 引用 outbound 通过
//     tag 查表（route.Router.matchRule 调 r.outbound.Outbound(tag)）。step 1/2
//     已 finished，所有引用都能解析。
//
//  4. **remove old outbounds / endpoints / inbounds** —— 现在 rules 已经不再引用
//     这些 tag，可以安全 Remove。Remove 内部走 manager.Remove → common.Close。
//
// 失败语义：任一 step 失败 → 整个 Reload 返回 error → 调用方 fallback stop-restart。
// 中间态在 stop-restart 之后被 box 重建覆盖，用户感知不到。
//
// 注意：失败时已经做的步骤不会回滚 —— stop-restart 之后是全新 instance，所以
// 部分成功的状态不会持续。但日志会显示具体哪个 step 失败，方便排查。
func (s *Box) Reload(ctx context.Context, newOpts option.Options, changes option.OptionsChanges) error {
	// 施加动作的日志**全部**由 box 自己出（跟 box 宣告 "sing-box started" 同理：
	// 谁做的谁说）。这样 cmd 那边可以完全保持上游形状——只有失败时一句包级 log.*，
	// 不需要为了打日志去持有实例 logger。
	// 注意**不提 SIGHUP**——Reload 是个普通方法，box 不知道也不该知道是什么触发了它。
	hotLog := s.logFactory.NewLogger("hotreload")

	// 空 delta 也照常受理：调用方少一个分支，"收到了但没什么可做" 这句话也该由
	// 干活的一方来说。测试 T7 / STRESS-5 依赖这行。
	if changes.Nothing() {
		hotLog.Info("config unchanged, no-op")
		return nil
	}

	// Step 1: Add new resources (依赖前序由 user config 顺序保证)
	for _, ep := range changes.EndpointsChange.Added {
		name := "endpoint/" + ep.Type + "[" + ep.Tag + "]"
		if err := s.endpoint.Create(ctx, s.router,
			s.logFactory.NewLogger(name), ep.Tag, ep.Type, ep.Options); err != nil {
			return E.Cause(err, "create endpoint[", ep.Tag, "]")
		}
	}
	for _, ob := range changes.OutboundsChange.Added {
		name := "outbound/" + ob.Type + "[" + ob.Tag + "]"
		if err := s.outbound.Create(ctx, s.router,
			s.logFactory.NewLogger(name), ob.Tag, ob.Type, ob.Options); err != nil {
			return E.Cause(err, "create outbound[", ob.Tag, "]")
		}
	}
	for _, ib := range changes.InboundsChange.Added {
		name := "inbound/" + ib.Type + "[" + ib.Tag + "]"
		if err := s.inbound.Create(ctx, s.router,
			s.logFactory.NewLogger(name), ib.Tag, ib.Type, ib.Options); err != nil {
			return E.Cause(err, "create inbound[", ib.Tag, "]")
		}
	}
	// [nvpn-hotreload] DNS servers add/modify/remove —— dns.TransportManager 跟
	// outbound.Manager 同款，提供 Create(tag, type, options) / Remove(tag) 接口。
	for _, srv := range changes.DNSServersChange.Added {
		name := "dns/" + srv.Type + "[" + srv.Tag + "]"
		if err := s.dnsTransport.Create(ctx,
			s.logFactory.NewLogger(name), srv.Tag, srv.Type, srv.Options); err != nil {
			return E.Cause(err, "create dns server[", srv.Tag, "]")
		}
	}

	// Step 2: Modify existing resources (Create 检测到 existing tag → close + 替换)
	for _, mod := range changes.EndpointsChange.Modified {
		ep := mod.New
		if err := s.updateEndpoint(ctx, hotLog, mod); err != nil {
			return E.Cause(err, "modify endpoint[", ep.Tag, "]")
		}
	}
	for _, mod := range changes.OutboundsChange.Modified {
		ob := mod.New
		name := "outbound/" + ob.Type + "[" + ob.Tag + "]"
		if err := s.outbound.Create(ctx, s.router,
			s.logFactory.NewLogger(name), ob.Tag, ob.Type, ob.Options); err != nil {
			return E.Cause(err, "modify outbound[", ob.Tag, "]")
		}
	}
	for _, mod := range changes.InboundsChange.Modified {
		ib := mod.New
		name := "inbound/" + ib.Type + "[" + ib.Tag + "]"
		if err := s.inbound.Create(ctx, s.router,
			s.logFactory.NewLogger(name), ib.Tag, ib.Type, ib.Options); err != nil {
			return E.Cause(err, "modify inbound[", ib.Tag, "]")
		}
	}
	for _, mod := range changes.DNSServersChange.Modified {
		srv := mod.New
		name := "dns/" + srv.Type + "[" + srv.Tag + "]"
		if err := s.dnsTransport.Create(ctx,
			s.logFactory.NewLogger(name), srv.Tag, srv.Type, srv.Options); err != nil {
			return E.Cause(err, "modify dns server[", srv.Tag, "]")
		}
	}

	// Step 3: Swap rules. route 先于 dns，因为 dns rules 可能引用 route 的 rule_set。
	if changes.Route {
		// [nvpn-hotreload] default_domain_resolver 变了先 reload —— 后续 rules 重建跟着用新 resolver。
		// 跟 dns server hot-reload 同款语义：只影响新建/重建的 dialer，已有 dialer baked-in。
		if changes.RouteDefaultDomainResolverChanged {
			var newResolver *option.DomainResolveOptions
			if newOpts.Route != nil {
				newResolver = newOpts.Route.DefaultDomainResolver
			}
			s.network.ReloadDefaultDomainResolver(newResolver)
		}
		var rules []option.Rule
		var ruleSets []option.RuleSet
		if newOpts.Route != nil {
			rules = newOpts.Route.Rules
			ruleSets = newOpts.Route.RuleSet
		}
		if err := s.router.ReloadRules(ctx, rules, ruleSets); err != nil {
			return E.Cause(err, "reload route rules")
		}
	}
	if changes.DNS {
		var dnsRules []option.DNSRule
		if newOpts.DNS != nil {
			dnsRules = newOpts.DNS.Rules
		}
		if err := s.dnsRouter.ReloadRules(ctx, dnsRules); err != nil {
			return E.Cause(err, "reload dns rules")
		}
	}

	// Step 4: Remove old resources（rules 已经不再引用它们）
	for _, tag := range changes.InboundsChange.Removed {
		if err := s.inbound.Remove(tag); err != nil {
			return E.Cause(err, "remove inbound[", tag, "]")
		}
	}
	// [nvpn-hotreload] outbound 之间可能有依赖（selector/urltest/chain 引用其它 outbound），
	// manager.Remove() 内部检查 dependByTag 非空时拒绝。这里用 retry loop：
	// 每轮跳过 "is depended by" 错误，下一轮重试。dependents 先删 → 依赖项才能删。
	// 极端 case：循环依赖会导致 progress=false → 报错。
	remaining := changes.OutboundsChange.Removed
	for len(remaining) > 0 {
		var stillFailing []string
		progress := false
		for _, tag := range remaining {
			err := s.outbound.Remove(tag)
			if err == nil {
				progress = true
				continue
			}
			if stderrors.Is(err, outbound.ErrOutboundHasDependents) {
				stillFailing = append(stillFailing, tag)
				continue
			}
			return E.Cause(err, "remove outbound[", tag, "]")
		}
		if !progress {
			return E.New("circular outbound dependency removing: ", strings.Join(stillFailing, ", "))
		}
		remaining = stillFailing
	}
	for _, tag := range changes.EndpointsChange.Removed {
		if err := s.endpoint.Remove(tag); err != nil {
			return E.Cause(err, "remove endpoint[", tag, "]")
		}
	}
	// [nvpn-hotreload] DNS servers Remove —— 同 outbound 走 retry loop（dns transport 之间也可能有依赖）。
	dnsRemaining := changes.DNSServersChange.Removed
	for len(dnsRemaining) > 0 {
		var stillFailing []string
		progress := false
		for _, tag := range dnsRemaining {
			err := s.dnsTransport.Remove(tag)
			if err == nil {
				progress = true
				continue
			}
			if stderrors.Is(err, dns.ErrDNSServerHasDependents) {
				stillFailing = append(stillFailing, tag)
				continue
			}
			return E.Cause(err, "remove dns server[", tag, "]")
		}
		if !progress {
			return E.New("circular dns server dependency removing: ", strings.Join(stillFailing, ", "))
		}
		dnsRemaining = stillFailing
	}
	hotLog.Info("rules reloaded without restart")
	return nil
}

// updateEndpoint 决定 modify 一个 endpoint 是用 sub-resource 级别更新还是整个重建。
// 当前实现：WireGuard endpoint 如果仅 peers 变了 → 调 UpdatePeers（tunnel 不断）；
// 其它字段变 / 其它类型 endpoint → 整个 Create-replace（实际把 tunnel 断了重建）。
// [nvpn-hotreload]
func (s *Box) updateEndpoint(ctx context.Context, hotLog log.ContextLogger, mod option.ResourceModification[option.Endpoint]) error {
	ep := mod.New
	if mod.Old.Type == C.TypeWireGuard && mod.New.Type == C.TypeWireGuard {
		// [nvpn-hotreload] option.Endpoint.Options 是 pointer 类型（registry 用 new(Options)
		// 创建后再 unmarshal），所以这里 assert *option.WireGuardEndpointOptions 后解引用。
		oldPtr, oldOK := mod.Old.Options.(*option.WireGuardEndpointOptions)
		newPtr, newOK := mod.New.Options.(*option.WireGuardEndpointOptions)
		if oldOK && newOK && oldPtr != nil && newPtr != nil && wireguardOnlyPeersChanged(*oldPtr, *newPtr) {
			existing, loaded := s.endpoint.Get(mod.Old.Tag)
			if loaded {
				if updater, ok := existing.(interface {
					UpdatePeers(peers []option.WireGuardPeer) error
				}); ok {
					if err := updater.UpdatePeers(newPtr.Peers); err == nil {
						hotLog.Info("wg endpoint[", mod.Old.Tag, "] peers updated without tunnel restart")
						return nil
					} else {
						hotLog.Warn(E.Cause(err, "wg endpoint[", mod.Old.Tag, "] UpdatePeers failed, falling back to full recreate"))
					}
				}
			}
		}
	}
	// 默认路径：full recreate（Create 检测到 existing tag → close + 替换）
	name := "endpoint/" + ep.Type + "[" + ep.Tag + "]"
	return s.endpoint.Create(ctx, s.router,
		s.logFactory.NewLogger(name), ep.Tag, ep.Type, ep.Options)
}

// wireguardOnlyPeersChanged 判断 wg endpoint 的 OLD 跟 NEW options 是否仅 Peers 字段变了。
// 其它字段（PrivateKey / Address / MTU / ListenPort / DialerOptions 等）变 → 必须整个
// recreate（拓扑改变了）。[nvpn-hotreload]
func wireguardOnlyPeersChanged(oldOpts, newOpts option.WireGuardEndpointOptions) bool {
	a, b := oldOpts, newOpts
	a.Peers, b.Peers = nil, nil
	return reflect.DeepEqual(a, b)
}
