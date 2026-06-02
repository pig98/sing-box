package route

import (
	"context"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/process"
	"github.com/sagernet/sing-box/common/taskmonitor"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/task"
	"github.com/sagernet/sing/contrab/freelru"
	"github.com/sagernet/sing/contrab/maphash"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

var _ adapter.Router = (*Router)(nil)

type Router struct {
	ctx                      context.Context
	logger                   log.ContextLogger
	inbound                  adapter.InboundManager
	outbound                 adapter.OutboundManager
	dns                      adapter.DNSRouter
	dnsTransport             adapter.DNSTransportManager
	connection               adapter.ConnectionManager
	network                  adapter.NetworkManager
	rulesMu                  sync.RWMutex // [nvpn-hotreload] 保护 rules / ruleSets / ruleSetMap / needFindProcess* / processSearcher / processCache
	rules                    []adapter.Rule
	needFindProcess          bool // [nvpn-hotreload] 当前组合值 = route 端 || dns 端 || FindProcess 全局
	needFindProcessFromRoute bool // [nvpn-hotreload] route 规则 + ruleSets 的贡献（含 FindProcess 全局）
	needFindProcessFromDNS   bool // [nvpn-hotreload] DNS 规则的贡献，由 dns.Router.ReloadRules 通过 SetDNSNeedFindProcess 维护
	findProcessGlobal        bool // [nvpn-hotreload] route.find_process 全局选项；hot-reload 不可改（变化走 stop-restart）
	ruleSets                 []adapter.RuleSet
	ruleSetMap               map[string]adapter.RuleSet
	processSearcher          process.Searcher
	processCache             freelru.Cache[processCacheKey, processCacheEntry]
	pauseManager             pause.Manager
	trackers                 []adapter.ConnectionTracker
	platformInterface        adapter.PlatformInterface
	started                  bool
}

func NewRouter(ctx context.Context, logFactory log.Factory, options option.RouteOptions, dnsOptions option.DNSOptions) *Router {
	// [nvpn-hotreload] 拆开统计 route / dns 两端贡献，便于 hot-reload 时分别更新
	routeContribution := hasRule(options.Rules, isProcessRule) || options.FindProcess
	dnsContribution := hasDNSRule(dnsOptions.Rules, isProcessDNSRule)
	return &Router{
		ctx:                      ctx,
		logger:                   logFactory.NewLogger("router"),
		inbound:                  service.FromContext[adapter.InboundManager](ctx),
		outbound:                 service.FromContext[adapter.OutboundManager](ctx),
		dns:                      service.FromContext[adapter.DNSRouter](ctx),
		dnsTransport:             service.FromContext[adapter.DNSTransportManager](ctx),
		connection:               service.FromContext[adapter.ConnectionManager](ctx),
		network:                  service.FromContext[adapter.NetworkManager](ctx),
		rules:                    make([]adapter.Rule, 0, len(options.Rules)),
		ruleSetMap:               make(map[string]adapter.RuleSet),
		needFindProcess:          routeContribution || dnsContribution,
		needFindProcessFromRoute: routeContribution,
		needFindProcessFromDNS:   dnsContribution,
		findProcessGlobal:        options.FindProcess,
		pauseManager:             service.FromContext[pause.Manager](ctx),
		platformInterface:        service.FromContext[adapter.PlatformInterface](ctx),
	}
}

func (r *Router) Initialize(rules []option.Rule, ruleSets []option.RuleSet) error {
	for i, options := range rules {
		rule, err := R.NewRule(r.ctx, r.logger, options, false)
		if err != nil {
			return E.Cause(err, "parse rule[", i, "]")
		}
		r.rules = append(r.rules, rule)
	}
	for i, options := range ruleSets {
		if _, exists := r.ruleSetMap[options.Tag]; exists {
			return E.New("duplicate rule-set tag: ", options.Tag)
		}
		ruleSet, err := R.NewRuleSet(r.ctx, r.logger, options)
		if err != nil {
			return E.Cause(err, "parse rule-set[", i, "]")
		}
		r.ruleSets = append(r.ruleSets, ruleSet)
		r.ruleSetMap[options.Tag] = ruleSet
	}
	return nil
}

func (r *Router) Start(stage adapter.StartStage) error {
	monitor := taskmonitor.New(r.logger, C.StartTimeout)
	switch stage {
	case adapter.StartStateStart:
		var cacheContext *adapter.HTTPStartContext
		if len(r.ruleSets) > 0 {
			monitor.Start("initialize rule-set")
			cacheContext = adapter.NewHTTPStartContext(r.ctx)
			var ruleSetStartGroup task.Group
			for i, ruleSet := range r.ruleSets {
				ruleSetInPlace := ruleSet
				ruleSetStartGroup.Append0(func(ctx context.Context) error {
					err := ruleSetInPlace.StartContext(ctx, cacheContext)
					if err != nil {
						return E.Cause(err, "initialize rule-set[", i, "]")
					}
					return nil
				})
			}
			ruleSetStartGroup.Concurrency(5)
			ruleSetStartGroup.FastFail()
			err := ruleSetStartGroup.Run(r.ctx)
			monitor.Finish()
			if err != nil {
				return err
			}
		}
		if cacheContext != nil {
			cacheContext.Close()
		}
		r.network.Initialize(r.ruleSets)
		// [nvpn-hotreload] 把 ruleSets 的 ContainsProcessRule 贡献并入 route 端贡献，
		// 跟 dns 端贡献一起算出最终 needFindProcess。Android 平台总是需要。
		needFindProcessFromRoute := r.needFindProcessFromRoute
		for _, ruleSet := range r.ruleSets {
			metadata := ruleSet.Metadata()
			if metadata.ContainsProcessRule {
				needFindProcessFromRoute = true
			}
		}
		if C.IsAndroid && r.platformInterface != nil {
			needFindProcessFromRoute = true
		}
		r.needFindProcessFromRoute = needFindProcessFromRoute
		needFindProcess := needFindProcessFromRoute || r.needFindProcessFromDNS
		r.needFindProcess = needFindProcess
		if needFindProcess {
			if r.platformInterface != nil && r.platformInterface.UsePlatformConnectionOwnerFinder() {
				r.processSearcher = newPlatformSearcher(r.platformInterface)
			} else {
				monitor.Start("initialize process searcher")
				searcher, err := process.NewSearcher(process.Config{
					Logger:         r.logger,
					PackageManager: r.network.PackageManager(),
				})
				monitor.Finish()
				if err != nil {
					if err != os.ErrInvalid {
						r.logger.Warn(E.Cause(err, "create process searcher"))
					}
				} else {
					r.processSearcher = searcher
				}
			}
		}
		if r.processSearcher != nil {
			processCache := common.Must1(freelru.NewSharded[processCacheKey, processCacheEntry](256, maphash.NewHasher[processCacheKey]().Hash32))
			processCache.SetLifetime(200 * time.Millisecond)
			r.processCache = processCache
		}
	case adapter.StartStatePostStart:
		for i, rule := range r.rules {
			monitor.Start("initialize rule[", i, "]")
			err := rule.Start()
			monitor.Finish()
			if err != nil {
				return E.Cause(err, "initialize rule[", i, "]")
			}
		}
		for _, ruleSet := range r.ruleSets {
			monitor.Start("post start rule_set[", ruleSet.Name(), "]")
			err := ruleSet.PostStart()
			monitor.Finish()
			if err != nil {
				return E.Cause(err, "post start rule_set[", ruleSet.Name(), "]")
			}
		}
		r.started = true
		return nil
	case adapter.StartStateStarted:
		for _, ruleSet := range r.ruleSets {
			ruleSet.Cleanup()
		}
		runtime.GC()
	}
	return nil
}

func (r *Router) Close() error {
	monitor := taskmonitor.New(r.logger, C.StopTimeout)
	var err error
	for i, rule := range r.rules {
		monitor.Start("close rule[", i, "]")
		err = E.Append(err, rule.Close(), func(err error) error {
			return E.Cause(err, "close rule[", i, "]")
		})
		monitor.Finish()
	}
	for i, ruleSet := range r.ruleSets {
		monitor.Start("close rule-set[", i, "]")
		err = E.Append(err, ruleSet.Close(), func(err error) error {
			return E.Cause(err, "close rule-set[", i, "]")
		})
		monitor.Finish()
	}
	// [nvpn-hotreload] 防御性 RLock：理论上 Close 调用时已无 hot-reload 在飞（SIGTERM 跟
	// SIGHUP 同一 channel 串行），仍保持跟 ReloadRules 写路径一致的锁纪律。
	r.rulesMu.RLock()
	searcher := r.processSearcher
	r.rulesMu.RUnlock()
	if searcher != nil {
		monitor.Start("close process searcher")
		err = E.Append(err, searcher.Close(), func(err error) error {
			return E.Cause(err, "close process searcher")
		})
		monitor.Finish()
	}
	return err
}

func (r *Router) RuleSet(tag string) (adapter.RuleSet, bool) {
	// [nvpn-hotreload] 加 RLock 避免跟 ReloadRules swap r.ruleSetMap 并发触发
	// Go map 读写 race panic。
	r.rulesMu.RLock()
	defer r.rulesMu.RUnlock()
	ruleSet, loaded := r.ruleSetMap[tag]
	return ruleSet, loaded
}

func (r *Router) Rules() []adapter.Rule {
	// [nvpn-hotreload] 同上：返回 snapshot；调用方持有的是 swap 时刻的 slice header，
	// 后续 ReloadRules swap r.rules 不影响调用方副本。
	r.rulesMu.RLock()
	defer r.rulesMu.RUnlock()
	return r.rules
}

func (r *Router) AppendTracker(tracker adapter.ConnectionTracker) {
	r.trackers = append(r.trackers, tracker)
}

func (r *Router) NeedFindProcess() bool {
	// [nvpn-hotreload] RLock 跟 hot-reload 写 r.needFindProcess 配对
	r.rulesMu.RLock()
	defer r.rulesMu.RUnlock()
	return r.needFindProcess
}

func (r *Router) ResetNetwork() {
	r.network.ResetNetwork()
	r.dns.ResetNetwork()
}

// ReloadRules 热加载 route.rules + route.rule_set，不重启 instance、不影响已建立连接。
// [nvpn-hotreload]
//
// 两阶段 swap：因为 RuleSetItem.Start() 调 router.RuleSet(tag) 查 ruleSetMap，
// rules 的 parse + Start 必须在 ruleSetMap 已 swap 后进行。
//
// 流程：
//  1. 锁外 parse + StartContext 新 ruleSets（fswatcher）。失败 → 清理已建的，return
//  2. 短暂 Lock + swap r.ruleSets / r.ruleSetMap。Unlock
//  3. 锁外 parse + Start 新 rules。Start() 内部 RuleSetItem.Start 可经 r.RuleSet
//     (已加 RLock) 拿到新 ruleSet。失败 → rollback ruleSets，return
//  4. 按需起 processSearcher：新 rules / ruleSets 含 process 类规则但旧 processSearcher
//     是 nil 时，初始化一份。一旦初始化不再关闭（即便后续规则不再需要也不释放）
//  5. 短暂 Lock + swap r.rules + 更新 r.needFindProcess。Unlock
//  6. 锁外 Close 旧 rules / 旧 ruleSets（释放 fswatcher、process cache 等资源）
func (r *Router) ReloadRules(ctx context.Context, newRules []option.Rule, newRuleSets []option.RuleSet) error {
	// Phase 1: parse + StartContext 新 ruleSets
	ruleSets := make([]adapter.RuleSet, 0, len(newRuleSets))
	ruleSetMap := make(map[string]adapter.RuleSet, len(newRuleSets))
	cleanupNewRuleSets := func() {
		for _, rs := range ruleSets {
			_ = rs.Close()
		}
	}
	for i, opts := range newRuleSets {
		if _, exists := ruleSetMap[opts.Tag]; exists {
			cleanupNewRuleSets()
			return E.New("duplicate rule-set tag: ", opts.Tag)
		}
		ruleSet, err := R.NewRuleSet(r.ctx, r.logger, opts)
		if err != nil {
			cleanupNewRuleSets()
			return E.Cause(err, "parse rule-set[", i, "]")
		}
		if err := ruleSet.StartContext(ctx, adapter.NewHTTPStartContext(ctx)); err != nil {
			cleanupNewRuleSets()
			_ = ruleSet.Close()
			return E.Cause(err, "start rule-set[", i, "]")
		}
		ruleSets = append(ruleSets, ruleSet)
		ruleSetMap[opts.Tag] = ruleSet
	}

	// Phase 1.5: PostStart 新 ruleSets [nvpn-hotreload]
	// RemoteRuleSet.PostStart 会 spawn loopUpdate goroutine 做 URL 周期 refetch；
	// 不补这一步 → 新加的远程 rule-set 永远不会自动更新。LocalRuleSet.PostStart 是 no-op。
	// PostStart 之后 ctx 仍可被 Close 取消（rollback 路径走 cleanupNewRuleSets → Close）。
	for i, rs := range ruleSets {
		if err := rs.PostStart(); err != nil {
			cleanupNewRuleSets()
			return E.Cause(err, "post start rule-set[", i, "]")
		}
	}

	// Phase 2: swap ruleSets / ruleSetMap，让 Phase 3 的 RuleSetItem.Start 能拉到新值
	r.rulesMu.Lock()
	oldRuleSets := r.ruleSets
	oldRuleSetMap := r.ruleSetMap
	r.ruleSets = ruleSets
	r.ruleSetMap = ruleSetMap
	r.rulesMu.Unlock()

	rollbackRuleSets := func() {
		r.rulesMu.Lock()
		r.ruleSets = oldRuleSets
		r.ruleSetMap = oldRuleSetMap
		r.rulesMu.Unlock()
		cleanupNewRuleSets()
	}

	// Phase 3: parse + Start 新 rules（Start 内 RuleSetItem.Start 调 router.RuleSet 拿新 ruleSet）
	rules := make([]adapter.Rule, 0, len(newRules))
	for i, opts := range newRules {
		rule, err := R.NewRule(r.ctx, r.logger, opts, false)
		if err != nil {
			for _, rl := range rules {
				_ = rl.Close()
			}
			rollbackRuleSets()
			return E.Cause(err, "parse rule[", i, "]")
		}
		if err := rule.Start(); err != nil {
			_ = rule.Close()
			for _, rl := range rules {
				_ = rl.Close()
			}
			rollbackRuleSets()
			return E.Cause(err, "start rule[", i, "]")
		}
		rules = append(rules, rule)
	}

	// Phase 4: 计算 route 端 needFindProcess / needWIFIState 贡献（DNS 端贡献由
	// dns.ReloadRules 通过 SetDNSNeedFindProcess / SetDNSNeedWIFIState 维护）
	needFindProcessFromRoute := hasRule(newRules, isProcessRule) || r.findProcessGlobal
	needWIFIStateFromRoute := hasRule(newRules, isWIFIRule)
	for _, ruleSet := range ruleSets {
		md := ruleSet.Metadata()
		if md.ContainsProcessRule {
			needFindProcessFromRoute = true
		}
		if md.ContainsWIFIRule {
			needWIFIStateFromRoute = true
		}
	}
	if C.IsAndroid && r.platformInterface != nil {
		needFindProcessFromRoute = true
	}

	// Phase 5: swap rules + 更新 needFindProcess + 按需 lazy-init processSearcher
	// 全程在 rulesMu.Lock 内完成，跟 process_cache.go 的 RLock 配对避免 race。
	r.rulesMu.Lock()
	oldRules := r.rules
	r.rules = rules
	r.needFindProcessFromRoute = needFindProcessFromRoute
	r.needFindProcess = needFindProcessFromRoute || r.needFindProcessFromDNS
	needFindProcess := r.needFindProcess
	r.ensureProcessSearcherLocked()
	r.rulesMu.Unlock()

	// Phase 5.5: 把 route 端 WIFI 贡献推给 NetworkManager（不同 mutex，避免嵌套 lock）
	r.network.SetRouteNeedWIFIState(needWIFIStateFromRoute)

	// Phase 6: Close 旧资源
	for _, rs := range oldRuleSets {
		_ = rs.Close()
	}
	for _, rule := range oldRules {
		_ = rule.Close()
	}

	r.logger.Info("[hotreload] router rules reloaded: ", len(rules), " rules / ", len(ruleSets), " rule-sets, needFindProcess=", needFindProcess, ", needWIFIState=", needWIFIStateFromRoute)
	return nil
}

// SetDNSNeedFindProcess 由 dns.Router.ReloadRules 调用，让 route Router 感知 DNS 端
// process 规则变化并 lazy-init processSearcher。[nvpn-hotreload]
func (r *Router) SetDNSNeedFindProcess(needFindProcess bool) {
	r.rulesMu.Lock()
	defer r.rulesMu.Unlock()
	if r.needFindProcessFromDNS == needFindProcess {
		return // no-op，避免每次 DNS reload 都改 r.needFindProcess 触发 happens-before
	}
	r.needFindProcessFromDNS = needFindProcess
	r.needFindProcess = r.needFindProcessFromRoute || needFindProcess
	r.ensureProcessSearcherLocked()
}

// ensureProcessSearcherLocked 调用方必须已经持有 r.rulesMu.Lock。
// 当 r.needFindProcess 为 true 但 processSearcher 仍为 nil 时初始化一份；一旦初始化不再
// 关闭（即便后续规则不再需要也保留），跟 Router.Start 行为一致。[nvpn-hotreload]
func (r *Router) ensureProcessSearcherLocked() {
	if !r.needFindProcess || r.processSearcher != nil {
		return
	}
	if r.platformInterface != nil && r.platformInterface.UsePlatformConnectionOwnerFinder() {
		r.processSearcher = newPlatformSearcher(r.platformInterface)
	} else {
		searcher, err := process.NewSearcher(process.Config{
			Logger:         r.logger,
			PackageManager: r.network.PackageManager(),
		})
		if err != nil {
			if err != os.ErrInvalid {
				r.logger.Warn(E.Cause(err, "[hotreload] create process searcher"))
			}
			return
		}
		r.processSearcher = searcher
	}
	// processCache 跟 Router.Start 一致（之前 Start 路径漏了 processCache 的 lazy-init，
	// 这里同步初始化，避免 nil cache.Get/Add panic）
	if r.processCache == nil {
		processCache := common.Must1(freelru.NewSharded[processCacheKey, processCacheEntry](256, maphash.NewHasher[processCacheKey]().Hash32))
		processCache.SetLifetime(200 * time.Millisecond)
		r.processCache = processCache
	}
}
