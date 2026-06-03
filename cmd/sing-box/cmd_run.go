package main

import (
	"context"
	stderrors "errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	runtimeDebug "runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter/outbound"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badjson"

	"github.com/spf13/cobra"
)

var commandRun = &cobra.Command{
	Use:   "run",
	Short: "Run service",
	Run: func(cmd *cobra.Command, args []string) {
		err := run()
		if err != nil {
			log.Fatal(err)
		}
	},
}

func init() {
	mainCommand.AddCommand(commandRun)
}

type OptionsEntry struct {
	content []byte
	path    string
	options option.Options
}

func readConfigAt(path string) (*OptionsEntry, error) {
	var (
		configContent []byte
		err           error
	)
	if path == "stdin" {
		configContent, err = io.ReadAll(os.Stdin)
	} else {
		configContent, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, E.Cause(err, "read config at ", path)
	}
	options, err := json.UnmarshalExtendedContext[option.Options](globalCtx, configContent)
	if err != nil {
		return nil, E.Cause(err, "decode config at ", path)
	}
	return &OptionsEntry{
		content: configContent,
		path:    path,
		options: options,
	}, nil
}

func readConfig() ([]*OptionsEntry, error) {
	var optionsList []*OptionsEntry
	for _, path := range configPaths {
		optionsEntry, err := readConfigAt(path)
		if err != nil {
			return nil, err
		}
		optionsList = append(optionsList, optionsEntry)
	}
	for _, directory := range configDirectories {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return nil, E.Cause(err, "read config directory at ", directory)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".json") || entry.IsDir() {
				continue
			}
			optionsEntry, err := readConfigAt(filepath.Join(directory, entry.Name()))
			if err != nil {
				return nil, err
			}
			optionsList = append(optionsList, optionsEntry)
		}
	}
	sort.Slice(optionsList, func(i, j int) bool {
		return optionsList[i].path < optionsList[j].path
	})
	return optionsList, nil
}

func readConfigAndMerge() (option.Options, error) {
	optionsList, err := readConfig()
	if err != nil {
		return option.Options{}, err
	}
	if len(optionsList) == 1 {
		return optionsList[0].options, nil
	}
	var mergedMessage json.RawMessage
	for _, options := range optionsList {
		mergedMessage, err = badjson.MergeJSON(globalCtx, options.options.RawMessage, mergedMessage, false)
		if err != nil {
			return option.Options{}, E.Cause(err, "merge config at ", options.path)
		}
	}
	var mergedOptions option.Options
	err = mergedOptions.UnmarshalJSONContext(globalCtx, mergedMessage)
	if err != nil {
		return option.Options{}, E.Cause(err, "unmarshal merged config")
	}
	return mergedOptions, nil
}

func create() (*box.Box, context.CancelFunc, error) {
	options, err := readConfigAndMerge()
	if err != nil {
		return nil, nil, err
	}
	if disableColor {
		if options.Log == nil {
			options.Log = &option.LogOptions{}
		}
		options.Log.DisableColor = true
	}
	ctx, cancel := context.WithCancel(globalCtx)
	instance, err := box.New(box.Options{
		Context: ctx,
		Options: options,
	})
	if err != nil {
		cancel()
		return nil, nil, E.Cause(err, "create service")
	}

	osSignals := make(chan os.Signal, 1)
	signal.Notify(osSignals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer func() {
		signal.Stop(osSignals)
		close(osSignals)
	}()
	startCtx, finishStart := context.WithCancel(context.Background())
	go func() {
		_, loaded := <-osSignals
		if loaded {
			cancel()
			closeMonitor(startCtx)
		}
	}()
	err = instance.Start()
	finishStart()
	if err != nil {
		cancel()
		return nil, nil, E.Cause(err, "start service")
	}
	return instance, cancel, nil
}

func run() error {
	osSignals := make(chan os.Signal, 1)
	signal.Notify(osSignals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(osSignals)
	// [nvpn-hotreload] 维持当前 instance 对应的 Options，让 SIGHUP 时可以跟新 config diff
	var currentOptions option.Options
	for {
		instance, cancel, err := create()
		if err != nil {
			return err
		}
		// 拿最近一次 create 用的 options（create 内部读 config 后用，这里重新读一次）
		if opts, optErr := readConfigAndMerge(); optErr == nil {
			currentOptions = opts
		}
		runtimeDebug.FreeOSMemory()
		for {
			osSignal := <-osSignals
			if osSignal == syscall.SIGHUP {
				// [nvpn-hotreload] 注意：不再调用 check() —— check 内部创建临时 box.New
				// 会覆盖 service registry 里 Router 的注册（用临时 router_check 取代
				// router_main），check.Close 之后 registry 仍指向 dead router，导致
				// ReloadRules 内部 NewRule 通过 service.FromContext[Router] 拿到错误对象。
				// ReloadRules 自己会 parse 新 rules + 失败 fallback 到 stop-restart，
				// 等同于 check 的校验语义。
				newOptions, rErr := readConfigAndMerge()
				if rErr != nil {
					log.Error(E.Cause(rErr, "read config on SIGHUP"))
					continue
				}

				// [nvpn-hotreload] diff 两份 options 决定路径
				changes := option.DiffOptions(currentOptions, newOptions)

				// 完全无变化：什么都不做
				if changes.Nothing() {
					log.Info("[hotreload] SIGHUP: config unchanged, no-op")
					continue
				}

				// 可热加载：route.rules / route.rule_set / dns.rules 任一字段变化，
				// 或 inbound/outbound/endpoint 的 by-tag add/remove/modify 都走 hotReload。
				// 其它字段（含 route.final / dns.final / log / experimental 等）降级 stop-restart。
				if changes.CanHotReload() {
					hotErr := hotReload(instance, newOptions, changes)
					if hotErr == nil {
						currentOptions = newOptions
						log.Info("[hotreload] SIGHUP: rules reloaded without restart")
						continue
					}
					log.Warn(E.Cause(hotErr, "[hotreload] hot reload failed, falling back to stop-restart"))
					// 不 continue，下面 cancel() + Close() 走 stop-restart
				} else {
					// 非 rules 字段变化（inbound/outbound/log/dns servers/...）：直接 stop-restart
					log.Info("[hotreload] SIGHUP: non-reloadable fields changed, doing stop-restart")
				}
			}
			cancel()
			closeCtx, closed := context.WithCancel(context.Background())
			go closeMonitor(closeCtx)
			err = instance.Close()
			closed()
			if osSignal != syscall.SIGHUP {
				if err != nil {
					log.Error(E.Cause(err, "sing-box did not closed properly"))
				}
				return nil
			}
			break
		}
	}
}

func closeMonitor(ctx context.Context) {
	time.Sleep(C.FatalStopTimeout)
	select {
	case <-ctx.Done():
		return
	default:
	}
	log.Fatal("sing-box did not close!")
}

// updateEndpoint 决定 modify 一个 endpoint 是用 sub-resource 级别更新还是整个重建。
// 当前实现：WireGuard endpoint 如果仅 peers 变了 → 调 UpdatePeers（tunnel 不断）；
// 其它字段变 / 其它类型 endpoint → 整个 Create-replace（实际把 tunnel 断了重建）。
// [nvpn-hotreload]
func updateEndpoint(instance *box.Box, logFactory log.Factory, mod option.ResourceModification[option.Endpoint]) error {
	ep := mod.New
	if mod.Old.Type == C.TypeWireGuard && mod.New.Type == C.TypeWireGuard {
		// [nvpn-hotreload] option.Endpoint.Options 是 pointer 类型（registry 用 new(Options)
		// 创建后再 unmarshal），所以这里 assert *option.WireGuardEndpointOptions 后解引用。
		oldPtr, oldOK := mod.Old.Options.(*option.WireGuardEndpointOptions)
		newPtr, newOK := mod.New.Options.(*option.WireGuardEndpointOptions)
		if oldOK && newOK && oldPtr != nil && newPtr != nil && wireguardOnlyPeersChanged(*oldPtr, *newPtr) {
			existing, loaded := instance.Endpoint().Get(mod.Old.Tag)
			if loaded {
				if updater, ok := existing.(interface {
					UpdatePeers(peers []option.WireGuardPeer) error
				}); ok {
					if err := updater.UpdatePeers(newPtr.Peers); err == nil {
						log.Info("[hotreload] wg endpoint[", mod.Old.Tag, "] peers updated without tunnel restart")
						return nil
					} else {
						log.Warn(E.Cause(err, "[hotreload] wg endpoint[", mod.Old.Tag, "] UpdatePeers failed, falling back to full recreate"))
					}
				}
			}
		}
	}
	// 默认路径：full recreate（Create 检测到 existing tag → close + 替换）
	name := "endpoint/" + ep.Type + "[" + ep.Tag + "]"
	return instance.Endpoint().Create(globalCtx, instance.Router(),
		logFactory.NewLogger(name), ep.Tag, ep.Type, ep.Options)
}

// wireguardOnlyPeersChanged 判断 wg endpoint 的 OLD 跟 NEW options 是否仅 Peers 字段变了。
// 其它字段（PrivateKey / Address / MTU / ListenPort / DialerOptions 等）变 → 必须整个
// recreate（拓扑改变了）。[nvpn-hotreload]
func wireguardOnlyPeersChanged(oldOpts, newOpts option.WireGuardEndpointOptions) bool {
	a, b := oldOpts, newOpts
	a.Peers, b.Peers = nil, nil
	return reflect.DeepEqual(a, b)
}

// hotReload 按 changes 编排各子系统的热加载操作。[nvpn-hotreload]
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
// 失败语义：任一 step 失败 → 整个 hotReload 返回 error → cmd_run.go fallback
// stop-restart。中间态在 stop-restart 之后被 box 重建覆盖，用户感知不到。
//
// 注意：失败时已经做的步骤不会回滚 —— stop-restart 之后是全新 instance，所以
// 部分成功的状态不会持续。但日志会显示具体哪个 step 失败，方便排查。
func hotReload(instance *box.Box, newOpts option.Options, changes option.OptionsChanges) error {
	logFactory := instance.LogFactory()

	// Step 1: Add new resources (依赖前序由 user config 顺序保证)
	for _, ep := range changes.EndpointsChange.Added {
		name := "endpoint/" + ep.Type + "[" + ep.Tag + "]"
		if err := instance.Endpoint().Create(globalCtx, instance.Router(),
			logFactory.NewLogger(name), ep.Tag, ep.Type, ep.Options); err != nil {
			return E.Cause(err, "create endpoint[", ep.Tag, "]")
		}
	}
	for _, ob := range changes.OutboundsChange.Added {
		name := "outbound/" + ob.Type + "[" + ob.Tag + "]"
		if err := instance.Outbound().Create(globalCtx, instance.Router(),
			logFactory.NewLogger(name), ob.Tag, ob.Type, ob.Options); err != nil {
			return E.Cause(err, "create outbound[", ob.Tag, "]")
		}
	}
	for _, ib := range changes.InboundsChange.Added {
		name := "inbound/" + ib.Type + "[" + ib.Tag + "]"
		if err := instance.Inbound().Create(globalCtx, instance.Router(),
			logFactory.NewLogger(name), ib.Tag, ib.Type, ib.Options); err != nil {
			return E.Cause(err, "create inbound[", ib.Tag, "]")
		}
	}
	// [nvpn-hotreload] DNS servers add/modify/remove —— dns.TransportManager 跟
	// outbound.Manager 同款，提供 Create(tag, type, options) / Remove(tag) 接口。
	for _, srv := range changes.DNSServersChange.Added {
		name := "dns/" + srv.Type + "[" + srv.Tag + "]"
		if err := instance.DNSTransport().Create(globalCtx,
			logFactory.NewLogger(name), srv.Tag, srv.Type, srv.Options); err != nil {
			return E.Cause(err, "create dns server[", srv.Tag, "]")
		}
	}

	// Step 2: Modify existing resources (Create 检测到 existing tag → close + 替换)
	for _, mod := range changes.EndpointsChange.Modified {
		ep := mod.New
		if err := updateEndpoint(instance, logFactory, mod); err != nil {
			return E.Cause(err, "modify endpoint[", ep.Tag, "]")
		}
	}
	for _, mod := range changes.OutboundsChange.Modified {
		ob := mod.New
		name := "outbound/" + ob.Type + "[" + ob.Tag + "]"
		if err := instance.Outbound().Create(globalCtx, instance.Router(),
			logFactory.NewLogger(name), ob.Tag, ob.Type, ob.Options); err != nil {
			return E.Cause(err, "modify outbound[", ob.Tag, "]")
		}
	}
	for _, mod := range changes.InboundsChange.Modified {
		ib := mod.New
		name := "inbound/" + ib.Type + "[" + ib.Tag + "]"
		if err := instance.Inbound().Create(globalCtx, instance.Router(),
			logFactory.NewLogger(name), ib.Tag, ib.Type, ib.Options); err != nil {
			return E.Cause(err, "modify inbound[", ib.Tag, "]")
		}
	}
	for _, mod := range changes.DNSServersChange.Modified {
		srv := mod.New
		name := "dns/" + srv.Type + "[" + srv.Tag + "]"
		if err := instance.DNSTransport().Create(globalCtx,
			logFactory.NewLogger(name), srv.Tag, srv.Type, srv.Options); err != nil {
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
			instance.Network().ReloadDefaultDomainResolver(newResolver)
		}
		var rules []option.Rule
		var ruleSets []option.RuleSet
		if newOpts.Route != nil {
			rules = newOpts.Route.Rules
			ruleSets = newOpts.Route.RuleSet
		}
		if err := instance.Router().ReloadRules(globalCtx, rules, ruleSets); err != nil {
			return E.Cause(err, "reload route rules")
		}
	}
	if changes.DNS {
		var dnsRules []option.DNSRule
		if newOpts.DNS != nil {
			dnsRules = newOpts.DNS.Rules
		}
		if err := instance.DNSRouter().ReloadRules(globalCtx, dnsRules); err != nil {
			return E.Cause(err, "reload dns rules")
		}
	}

	// Step 4: Remove old resources（rules 已经不再引用它们）
	for _, tag := range changes.InboundsChange.Removed {
		if err := instance.Inbound().Remove(tag); err != nil {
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
			err := instance.Outbound().Remove(tag)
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
		if err := instance.Endpoint().Remove(tag); err != nil {
			return E.Cause(err, "remove endpoint[", tag, "]")
		}
	}
	// [nvpn-hotreload] DNS servers Remove —— 同 outbound 走 retry loop（dns transport 之间也可能有依赖）。
	dnsRemaining := changes.DNSServersChange.Removed
	for len(dnsRemaining) > 0 {
		var stillFailing []string
		progress := false
		for _, tag := range dnsRemaining {
			err := instance.DNSTransport().Remove(tag)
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
	return nil
}
