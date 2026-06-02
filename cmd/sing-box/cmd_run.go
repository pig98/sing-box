package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	runtimeDebug "runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/sagernet/sing-box"
	C "github.com/sagernet/sing-box/constant"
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

				// 可热加载：route.rules / route.rule_set / dns.rules 任一字段单独变
				// 或同时变，均走 ReloadRules。其它字段（含 route.final / dns.final）
				// 变化降级 stop-restart。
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

// hotReload 按 changes 调用 route / dns Router 的 ReloadRules。
// [nvpn-hotreload]
//
// 顺序：route 先于 dns。因为 dns.rules 可能引用 rule_set，而 rule_set 由 route.Router
// 持有 —— route 先 swap，dns 再 swap 时 RuleSetItem.Start 才能拿到新 rule_set。
//
// 失败语义：
//   - route reload 失败 → 整个失败，route 已 rollback；调用方 fallback stop-restart。
//   - dns reload 失败 → 整个失败，但 route 已经 swap 成功；同样 fallback stop-restart，
//     stop-restart 会重新读 config 重建一切，所以中间状态不可见。
func hotReload(instance *box.Box, newOpts option.Options, changes option.OptionsChanges) error {
	if changes.Route {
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
	return nil
}
