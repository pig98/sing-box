package wireguard

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/sagernet/wireguard-go/conn"
	"github.com/sagernet/wireguard-go/device"

	"go4.org/netipx"
)

type Endpoint struct {
	options        EndpointOptions
	peers          []peerConfig
	peersMu        sync.Mutex // [nvpn-hotreload] 保护 peers 跟 UpdatePeers
	ipcConf        string
	allowedAddress []netip.Prefix
	tunDevice      Device
	natDevice      NatDevice
	device         *device.Device
	bind           conn.Bind // [nvpn-hotreload] 保留 bind 让 UpdatePeers 能更新 reservedForEndpoint
	allowedIPs     *device.AllowedIPs
	pause          pause.Manager
	pauseCallback  *list.Element[pause.Callback]
	// flowCache holds per-inner-flow reserved values for Phase 2 per-flow
	// routing. Populated on the server side by stackDevice.WriteMeta as inner
	// packets arrive; populated on the client side by DialContext when a route
	// rule sets metadata.WireGuardReservedOutbound. Lifecycle owned by the
	// Endpoint (close at endpoint Close).
	flowCache *PerFlowReservedCache
	// endpointCacheStop signals the periodic endpoint-cache dumper to exit.
	// nil when EndpointCacheFile is unset (feature off). Closed in Close().
	endpointCacheStop chan struct{}
	// endpointCacheDone is closed by the dumper goroutine on exit. Close()
	// blocks on this BEFORE tearing down e.device — without the join the
	// dumper could race a final dump against device.Close() and end up
	// overwriting the on-disk snapshot with an empty one (LookupPeer returns
	// nil for every peer after device.Close clears keyMap).
	endpointCacheDone chan struct{}
}

func NewEndpoint(options EndpointOptions) (*Endpoint, error) {
	if options.PrivateKey == "" {
		return nil, E.New("missing private key")
	}
	privateKeyBytes, err := base64.StdEncoding.DecodeString(options.PrivateKey)
	if err != nil {
		return nil, E.Cause(err, "decode private key")
	}
	privateKey := hex.EncodeToString(privateKeyBytes)
	ipcConf := "private_key=" + privateKey
	if options.ListenPort != 0 {
		ipcConf += "\nlisten_port=" + F.ToString(options.ListenPort)
	}
	var peers []peerConfig
	for peerIndex, rawPeer := range options.Peers {
		peer := peerConfig{
			allowedIPs: rawPeer.AllowedIPs,
			keepalive:  rawPeer.PersistentKeepaliveInterval,
		}
		if rawPeer.Endpoint.Addr.IsValid() {
			peer.endpoint = rawPeer.Endpoint.AddrPort()
		} else if rawPeer.Endpoint.IsDomain() {
			peer.destination = rawPeer.Endpoint
		}
		publicKeyBytes, err := base64.StdEncoding.DecodeString(rawPeer.PublicKey)
		if err != nil {
			return nil, E.Cause(err, "decode public key for peer ", peerIndex)
		}
		peer.publicKeyHex = hex.EncodeToString(publicKeyBytes)
		if rawPeer.PreSharedKey != "" {
			preSharedKeyBytes, err := base64.StdEncoding.DecodeString(rawPeer.PreSharedKey)
			if err != nil {
				return nil, E.Cause(err, "decode pre shared key for peer ", peerIndex)
			}
			peer.preSharedKeyHex = hex.EncodeToString(preSharedKeyBytes)
		}
		if len(rawPeer.AllowedIPs) == 0 {
			return nil, E.New("missing allowed ips for peer ", peerIndex)
		}
		if len(rawPeer.Reserved) > 0 {
			if len(rawPeer.Reserved) != 3 {
				return nil, E.New("invalid reserved value for peer ", peerIndex, ", required 3 bytes, got ", len(peer.reserved))
			}
			copy(peer.reserved[:], rawPeer.Reserved[:])
		}
		peers = append(peers, peer)
	}
	var allowedPrefixBuilder netipx.IPSetBuilder
	for _, peer := range options.Peers {
		for _, prefix := range peer.AllowedIPs {
			allowedPrefixBuilder.AddPrefix(prefix)
		}
	}
	allowedIPSet, err := allowedPrefixBuilder.IPSet()
	if err != nil {
		return nil, err
	}
	allowedAddresses := allowedIPSet.Prefixes()
	if options.MTU == 0 {
		options.MTU = 1408
	}
	deviceOptions := DeviceOptions{
		Context:        options.Context,
		Logger:         options.Logger,
		System:         options.System,
		Handler:        options.Handler,
		UDPTimeout:     options.UDPTimeout,
		CreateDialer:   options.CreateDialer,
		Name:           options.Name,
		MTU:            options.MTU,
		Address:        options.Address,
		AllowedAddress: allowedAddresses,
	}
	tunDevice, err := NewDevice(deviceOptions)
	if err != nil {
		return nil, E.Cause(err, "create WireGuard device")
	}
	natDevice, isNatDevice := tunDevice.(NatDevice)
	if !isNatDevice {
		natDevice = NewNATDevice(options.Context, options.Logger, tunDevice)
	}
	// Wire the per-flow cache so the TUN device can stash (server WriteMeta)
	// and look up (client ReadMeta) reserved by 5-tuple. Constructed early so
	// it's available before Start; closed in Endpoint.Close.
	cache := NewPerFlowReservedCache(PerFlowReservedCacheOptions{})
	tunDevice.SetFlowCache(cache)
	return &Endpoint{
		options:        options,
		peers:          peers,
		ipcConf:        ipcConf,
		allowedAddress: allowedAddresses,
		tunDevice:      tunDevice,
		natDevice:      natDevice,
		flowCache:      cache,
	}, nil
}

func (e *Endpoint) Start(resolve bool) error {
	if common.Any(e.peers, func(peer peerConfig) bool {
		return !peer.endpoint.IsValid() && peer.destination.IsDomain()
	}) {
		if !resolve {
			return nil
		}
		for peerIndex, peer := range e.peers {
			if peer.endpoint.IsValid() || !peer.destination.IsDomain() {
				continue
			}
			destinationAddress, err := e.options.ResolvePeer(peer.destination.Fqdn)
			if err != nil {
				return E.Cause(err, "resolve endpoint domain for peer[", peerIndex, "]: ", peer.destination)
			}
			e.peers[peerIndex].endpoint = netip.AddrPortFrom(destinationAddress, peer.destination.Port)
		}
	} else if resolve {
		return nil
	}
	var bind conn.Bind
	wgListener, isWgListener := common.Cast[dialer.WireGuardListener](e.options.Dialer)
	if isWgListener {
		bind = conn.NewStdNetBind(wgListener.WireGuardControl())
	} else {
		var (
			isConnect   bool
			connectAddr netip.AddrPort
			reserved    [3]uint8
		)
		if len(e.peers) == 1 && e.peers[0].endpoint.IsValid() {
			isConnect = true
			connectAddr = e.peers[0].endpoint
			reserved = e.peers[0].reserved
		}
		bind = NewClientBind(e.options.Context, e.options.Logger, e.options.Dialer, isConnect, connectAddr, reserved)
	}
	if isWgListener || len(e.peers) > 1 {
		for _, peer := range e.peers {
			if peer.reserved != [3]uint8{} {
				bind.SetReservedForEndpoint(peer.endpoint, peer.reserved)
			}
		}
	}
	err := e.tunDevice.Start()
	if err != nil {
		return err
	}
	logger := &device.Logger{
		Verbosef: func(format string, args ...any) {
			e.options.Logger.Debug(fmt.Sprintf(strings.ToLower(format), args...))
		},
		Errorf: func(format string, args ...any) {
			e.options.Logger.Error(fmt.Sprintf(strings.ToLower(format), args...))
		},
	}
	var deviceInput Device
	if e.natDevice != nil {
		deviceInput = e.natDevice
	} else {
		deviceInput = e.tunDevice
	}
	wgDevice := device.NewDevice(e.options.Context, deviceInput, bind, logger, e.options.Workers)
	e.tunDevice.SetDevice(wgDevice)
	var ipcConf strings.Builder
	ipcConf.WriteString(e.ipcConf)
	for _, peer := range e.peers {
		ipcConf.WriteString(peer.GenerateIpcLines())
	}
	err = wgDevice.IpcSet(ipcConf.String())
	if err != nil {
		wgDevice.Close()
		return E.Cause(err, "setup wireguard: \n", ipcConf.String())
	}
	e.device = wgDevice
	e.bind = bind // [nvpn-hotreload] 留给 UpdatePeers 用
	e.pause = service.FromContext[pause.Manager](e.options.Context)
	if e.pause != nil {
		e.pauseCallback = e.pause.RegisterCallback(e.onPauseUpdated)
	}
	e.allowedIPs = (*device.AllowedIPs)(unsafe.Pointer(reflect.Indirect(reflect.ValueOf(wgDevice)).FieldByName("allowedips").UnsafeAddr()))
	// Endpoint cache restore + dumper. Order matters: restore BEFORE the
	// dumper starts so the first dump (30s from now) captures the live state
	// rather than just whatever we restored. The restore path also issues
	// SendHandshakeInitiation against the loaded endpoints — see
	// endpoint_cache.go header for design notes.
	if e.options.EndpointCacheFile != "" {
		e.restoreEndpointCacheBestEffort()
		e.endpointCacheStop = make(chan struct{})
		e.endpointCacheDone = make(chan struct{})
		go e.runEndpointCacheDumper()
	}
	return nil
}

func (e *Endpoint) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	if !destination.Addr.IsValid() {
		return nil, E.Cause(os.ErrInvalid, "invalid non-IP destination")
	}
	return e.tunDevice.DialContext(ctx, network, destination)
}

func (e *Endpoint) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	if !destination.Addr.IsValid() {
		return nil, E.Cause(os.ErrInvalid, "invalid non-IP destination")
	}
	return e.tunDevice.ListenPacket(ctx, destination)
}

func (e *Endpoint) Close() error {
	if e.pauseCallback != nil {
		e.pause.UnregisterCallback(e.pauseCallback)
		e.pauseCallback = nil
	}
	// Stop the dumper + JOIN it before any final dump or device teardown.
	// Without the join, a tick-driven dump could race with device.Close():
	// after Close, LookupPeer returns nil for every configured peer and the
	// dump writes an empty snapshot, erasing whatever we'd just saved.
	if e.endpointCacheStop != nil {
		close(e.endpointCacheStop)
		<-e.endpointCacheDone
		e.endpointCacheStop = nil
		e.endpointCacheDone = nil
		e.dumpEndpointCacheBestEffort()
	}
	if e.device != nil {
		e.device.Down()
		e.device.Close()
		e.device = nil
	}
	if e.flowCache != nil {
		e.flowCache.Close()
	}
	return nil
}

// FlowCache exposes the per-flow reserved cache. Used by the wg outbound
// (DialContext) to register reserved per inner-flow destination, and by
// LookupReservedByInnerFlow to read on the server side.
func (e *Endpoint) FlowCache() *PerFlowReservedCache {
	return e.flowCache
}

// TunDevice exposes the underlying TUN wrapper so the wg outbound can
// stamp per-flow reserved on outgoing inner packets via the cache the same
// device uses for ReadMeta.
func (e *Endpoint) TunDevice() Device {
	return e.tunDevice
}

func (e *Endpoint) Lookup(address netip.Addr) *device.Peer {
	if e.allowedIPs == nil {
		return nil
	}
	return e.allowedIPs.Lookup(address.AsSlice())
}

// LookupReservedByInnerIP returns the WG reserved 3 bytes most recently observed
// on packets from the peer whose allowed_ips matches the given inner src address.
// Returns zeros + false if no peer matches, the peer has no endpoint yet (no
// authenticated packets received), or the endpoint type is unrecognized.
//
// Two endpoint wrapper types are recognized:
//   - sing-box's own remoteEndpoint (used by ClientBind for non-WireGuardListener dialers)
//   - upstream conn.StdNetEndpoint (used by StdNetBind when the dialer implements WireGuardListener)
//
// Both expose the captured reserved 3 bytes; we type-switch to find the right field.
//
// [nvpn-reserved-routing] Drives server-side per-tenant routing: client sends WG
// packets with reserved=X; the receive path stashes X on the endpoint wrapper;
// wireguard-go stores it via peer.SetEndpointFromPacket; we recover it here when
// a new inner connection (TCP SYN / UDP first packet) needs to be routed to a
// tenant-specific outbound.
func (e *Endpoint) LookupReservedByInnerIP(address netip.Addr) ([3]uint8, bool) {
	peer := e.Lookup(address)
	if peer == nil {
		return [3]uint8{}, false
	}
	rawEndpoint := peer.Endpoint()
	if rawEndpoint == nil {
		return [3]uint8{}, false
	}
	switch ep := rawEndpoint.(type) {
	case remoteEndpoint:
		return ep.Reserved(), true
	case *conn.StdNetEndpoint:
		return ep.Reserved, true
	default:
		return [3]uint8{}, false
	}
}

// LookupReservedByInnerFlow is the Phase 2 per-flow counterpart of
// LookupReservedByInnerIP. It checks the per-flow cache first (race-free,
// 5-tuple keyed) and falls back to the peer-endpoint capture path
// (LookupReservedByInnerIP) so callers get the right answer regardless of
// whether the inbound device is a MetaAwareDevice. Returns (zero, false)
// when neither path matches.
func (e *Endpoint) LookupReservedByInnerFlow(tup FlowTuple) ([3]uint8, bool) {
	if e.flowCache != nil {
		if reserved, ok := e.flowCache.Get(tup); ok {
			return reserved, true
		}
	}
	return e.LookupReservedByInnerIP(tup.SrcAddr)
}

func (e *Endpoint) NewDirectRouteConnection(metadata adapter.InboundContext, routeContext tun.DirectRouteContext, timeout time.Duration) (tun.DirectRouteDestination, error) {
	if e.natDevice == nil {
		return nil, os.ErrInvalid
	}
	return e.natDevice.CreateDestination(metadata, routeContext, timeout)
}

func (e *Endpoint) onPauseUpdated(event int) {
	switch event {
	case pause.EventDevicePaused, pause.EventNetworkPause:
		e.device.Down()
	case pause.EventDeviceWake, pause.EventNetworkWake:
		e.device.Up()
	}
}

type peerConfig struct {
	destination     M.Socksaddr
	endpoint        netip.AddrPort
	publicKeyHex    string
	preSharedKeyHex string
	allowedIPs      []netip.Prefix
	keepalive       uint16
	reserved        [3]uint8
}

func (c peerConfig) GenerateIpcLines() string {
	var ipcLines strings.Builder
	ipcLines.WriteString("\npublic_key=" + c.publicKeyHex)
	if c.endpoint.IsValid() {
		ipcLines.WriteString("\nendpoint=" + c.endpoint.String())
	}
	if c.preSharedKeyHex != "" {
		ipcLines.WriteString("\npreshared_key=" + c.preSharedKeyHex)
	}
	for _, allowedIP := range c.allowedIPs {
		ipcLines.WriteString("\nallowed_ip=" + allowedIP.String())
	}
	if c.keepalive > 0 {
		ipcLines.WriteString("\npersistent_keepalive_interval=" + F.ToString(c.keepalive))
	}
	return ipcLines.String()
}

// [nvpn-hotreload] ─────────────────────────────────────────────────────────────
// Hot-reload peer 增量更新支持

// buildPeerConfigs 从 PeerOptions 列表构造 peerConfig 列表 + allowedAddress union。
// 抽自 NewEndpoint 里的同名逻辑，让 UpdatePeers 复用。
func buildPeerConfigs(rawPeers []PeerOptions) ([]peerConfig, []netip.Prefix, error) {
	var peers []peerConfig
	for peerIndex, rawPeer := range rawPeers {
		peer := peerConfig{
			allowedIPs: rawPeer.AllowedIPs,
			keepalive:  rawPeer.PersistentKeepaliveInterval,
		}
		if rawPeer.Endpoint.Addr.IsValid() {
			peer.endpoint = rawPeer.Endpoint.AddrPort()
		} else if rawPeer.Endpoint.IsDomain() {
			peer.destination = rawPeer.Endpoint
		}
		publicKeyBytes, err := base64.StdEncoding.DecodeString(rawPeer.PublicKey)
		if err != nil {
			return nil, nil, E.Cause(err, "decode public key for peer ", peerIndex)
		}
		peer.publicKeyHex = hex.EncodeToString(publicKeyBytes)
		if rawPeer.PreSharedKey != "" {
			preSharedKeyBytes, err := base64.StdEncoding.DecodeString(rawPeer.PreSharedKey)
			if err != nil {
				return nil, nil, E.Cause(err, "decode pre shared key for peer ", peerIndex)
			}
			peer.preSharedKeyHex = hex.EncodeToString(preSharedKeyBytes)
		}
		if len(rawPeer.AllowedIPs) == 0 {
			return nil, nil, E.New("missing allowed ips for peer ", peerIndex)
		}
		if len(rawPeer.Reserved) > 0 {
			if len(rawPeer.Reserved) != 3 {
				return nil, nil, E.New("invalid reserved value for peer ", peerIndex, ", required 3 bytes, got ", len(peer.reserved))
			}
			copy(peer.reserved[:], rawPeer.Reserved[:])
		}
		peers = append(peers, peer)
	}
	var allowedPrefixBuilder netipx.IPSetBuilder
	for _, peer := range rawPeers {
		for _, prefix := range peer.AllowedIPs {
			allowedPrefixBuilder.AddPrefix(prefix)
		}
	}
	allowedIPSet, err := allowedPrefixBuilder.IPSet()
	if err != nil {
		return nil, nil, err
	}
	return peers, allowedIPSet.Prefixes(), nil
}

// UpdatePeers 不重启 wireguard tunnel 的前提下替换 peer 列表（替换语义：
// 旧 peer 全部卸下、新 peer 全部装上，public_key 不变的 peer 由 wireguard-go
// device 内部按 key 匹配复用握手状态，所以"同 key 改 endpoint"不会触发 rehandshake）。
//
// allowed_ips union 变化（add/remove peer 几乎一定触发）：调
// Device.UpdateRouteAddress 把对应路由（systemDevice: kernel TUN routes;
// stackDevice: no-op）同步过去。失败时返回 error，上游 (cmd_run.go 的
// reloadEndpoint) 仍然会 fallback 到 endpoint recreate 兜底。
//
// 旧版本（pre-2026-06）这里直接 reject，会触发 fallback recreate；recreate
// 的 UDP rebind 在 close-then-bind 太快时撞 "bind: address already in use"，
// 把 endpoint 弄废。现在 in-place 走通就不会经过那条路径。
//
// 调用前提：device 必须已经 Start 过（e.device != nil）。
//
// [nvpn-hotreload] B14j: delta-only 模式。先 diff old vs new 找 added/removed/modified
// 集合，IpcSet 只写变化的 peer（modified 用 update_only=true、removed 用 remove=true），
// 不再 replace_peers=true 全量重建。典型 reload（改 1-10 个 peer）从 N 倍线性
// 降到常数；no-op（diff 为空）直接 return，省 IpcSet 整次开销。
func (e *Endpoint) UpdatePeers(newRawPeers []PeerOptions) error {
	e.peersMu.Lock()
	defer e.peersMu.Unlock()

	if e.device == nil {
		return E.New("wireguard endpoint not started")
	}

	newPeers, newAllowedAddress, err := buildPeerConfigs(newRawPeers)
	if err != nil {
		return E.Cause(err, "build new peer configs")
	}

	// allowed_ips union 变了 → 调 Device.UpdateRouteAddress 把对应的路由
	// （systemDevice: kernel TUN routes; stackDevice: no-op）换到新集合.
	//
	// 跟旧版的关键差别：旧版直接 return error 让上游 fallback 整个 endpoint
	// recreate. recreate 会重 bind UDP 端口，跟老 socket 抢同一个端口时撞
	// "bind: address already in use" 把 endpoint 弄废. add/remove peer 几
	// 乎一定会改 union（peer 的 allowed_ips 不同），那条路径太脆弱.
	//
	// 新版：调 UpdateRouteAddress (内部走 sing-tun.UpdateRouteOptions 的
	// unset-all + set-all 模式). 中间有微秒级"无路由"窗口，但 WG 协议本身
	// 有重传，业务流量看不到. UpdateRouteAddress 失败时返回 error，上游
	// 仍然能 fallback recreate 兜底（保留 graceful degrade）.
	if !prefixSliceEqualSet(newAllowedAddress, e.allowedAddress) {
		if err := e.tunDevice.UpdateRouteAddress(newAllowedAddress); err != nil {
			return E.Cause(err, "update tun routes for new allowed_ips union")
		}
		e.allowedAddress = newAllowedAddress
	}

	// 解析域名 endpoint
	for peerIndex, peer := range newPeers {
		if !peer.endpoint.IsValid() && peer.destination.IsDomain() {
			destinationAddress, err := e.options.ResolvePeer(peer.destination.Fqdn)
			if err != nil {
				return E.Cause(err, "resolve endpoint domain for peer[", peerIndex, "]: ", peer.destination)
			}
			newPeers[peerIndex].endpoint = netip.AddrPortFrom(destinationAddress, peer.destination.Port)
		}
	}

	// ── Delta diff (A1) ─────────────────────────────────────────────
	diff := diffPeers(e.peers, newPeers)

	// A2: 没有任何 peer 变化 → 跳过 IpcSet 整次开销
	if len(diff.added) == 0 && len(diff.removed) == 0 && len(diff.modified) == 0 {
		return nil
	}

	// ── 构造 IPC：只写 diff 部分 ──────────────────────────────────
	// 顺序：先 remove（释放 pubkey 槽位）→ modify（update_only=true）→ add（新建）
	var ipcConf strings.Builder
	// 预估容量：每条 ~120 字节，加 modified 的 allowed_ips 行
	ipcConf.Grow(120 * (len(diff.added) + len(diff.removed) + len(diff.modified)))

	for _, p := range diff.removed {
		ipcConf.WriteString("\npublic_key=")
		ipcConf.WriteString(p.publicKeyHex)
		ipcConf.WriteString("\nremove=true")
	}
	for _, mod := range diff.modified {
		ipcConf.WriteString(mod.generateIpcLinesUpdate())
	}
	for _, p := range diff.added {
		ipcConf.WriteString(p.GenerateIpcLines())
	}

	if err := e.device.IpcSet(ipcConf.String()); err != nil {
		return E.Cause(err, "wireguard IpcSet for peer update")
	}

	// ── 更新 bind 的 reservedForEndpoint —— 也走 delta 而非 ClearAll ──
	applyReservedDiffToBind(e.bind, diff)

	e.peers = newPeers
	return nil
}

// applyReservedDiffToBind 把 peer diff 转成对 bind.reservedForEndpoint 的增量更新。
// 抽出来是为了让单测能 mock bind 验证调用语义（UpdatePeers 主体需要真 wireguard-go
// device 才能跑 IpcSet，太重）。
//
// 调用方语义：
//   - added peers 写新条目（StdNetBind / ClientBind 都适用，走 conn.Bind 接口）
//   - modified peers 用新 reserved 覆盖（同上 —— 早期版本只在 *ClientBind 分支处理
//     modified，结果默认 dialer 走 StdNetBind 时 reload 改 reserved 不生效，被
//     test/reserved/T_RR_6 抓到）
//   - removed peers 和 modified-but-reserved-cleared 的清理：只能走 ClientBind 私有
//     API（RemoveReservedForEndpoint 没在 conn.Bind 接口里）。StdNetBind 上的 stale
//     条目会 leak，跟踪在 task #195。
func applyReservedDiffToBind(bind conn.Bind, diff peerDiffResult) {
	if bind == nil {
		return
	}
	// modified peer 的 reserved 更新对 ClientBind / StdNetBind 都要做。
	for _, mod := range diff.modified {
		if mod.new.reserved != [3]uint8{} && mod.new.endpoint.IsValid() {
			bind.SetReservedForEndpoint(mod.new.endpoint, mod.new.reserved)
		}
	}
	if cb, ok := bind.(*ClientBind); ok {
		// 删 removed peer 的老条目
		for _, p := range diff.removed {
			if p.endpoint.IsValid() {
				cb.RemoveReservedForEndpoint(p.endpoint)
			}
		}
		// modified peer 的额外 ClientBind 专属清理：
		//   1) endpoint 改了 → 删老 endpoint 条目
		//   2) reserved 从非 0 改 0 → 删（上面 hoist 的 SetReservedForEndpoint 这种
		//      情况不会调用，因为 mod.new.reserved 是 0）
		for _, mod := range diff.modified {
			if mod.old.endpoint.IsValid() && mod.old.endpoint != mod.new.endpoint {
				cb.RemoveReservedForEndpoint(mod.old.endpoint)
			}
			if mod.new.reserved == ([3]uint8{}) && mod.new.endpoint.IsValid() && mod.old.reserved != [3]uint8{} {
				cb.RemoveReservedForEndpoint(mod.new.endpoint)
			}
		}
	}
	// added peer：写新条目（StdNetBind / ClientBind 都适用）
	for _, p := range diff.added {
		if p.reserved != [3]uint8{} && p.endpoint.IsValid() {
			bind.SetReservedForEndpoint(p.endpoint, p.reserved)
		}
	}
}

// prefixSliceEqualSet 判断两个 prefix slice 作为集合是否相等（不考虑顺序）。
func prefixSliceEqualSet(a, b []netip.Prefix) bool {
	if len(a) != len(b) {
		return false
	}
	aSet := make(map[netip.Prefix]struct{}, len(a))
	for _, p := range a {
		aSet[p] = struct{}{}
	}
	for _, p := range b {
		if _, ok := aSet[p]; !ok {
			return false
		}
	}
	return true
}

// peerConfig.equalContent 判断两个 peerConfig 内容是否相同（除 public_key 外）。
// public_key 是身份不在内容里 —— 调用前自己保证两边 publicKeyHex 一致。
// [nvpn-hotreload] B14j
func (a peerConfig) equalContent(b peerConfig) bool {
	return a.endpoint == b.endpoint &&
		a.destination == b.destination &&
		a.preSharedKeyHex == b.preSharedKeyHex &&
		a.keepalive == b.keepalive &&
		a.reserved == b.reserved &&
		prefixSliceEqualSet(a.allowedIPs, b.allowedIPs)
}

// peerModification 记录一个 peer 的"老"和"新"。生成 update_only IPC 时按需 emit 变化字段。
// [nvpn-hotreload] B14j
type peerModification struct {
	old peerConfig
	new peerConfig
}

// peerDiffResult diffPeers 的结果。
// [nvpn-hotreload] B14j
type peerDiffResult struct {
	added    []peerConfig
	removed  []peerConfig
	modified []peerModification
}

// diffPeers 按 publicKey 索引 old/new，得出 added/removed/modified 三集合。
// 时间复杂度 O(N)，N = max(len(old), len(new))。
// [nvpn-hotreload] B14j
func diffPeers(old, new []peerConfig) peerDiffResult {
	oldByKey := make(map[string]peerConfig, len(old))
	for _, p := range old {
		oldByKey[p.publicKeyHex] = p
	}
	seen := make(map[string]struct{}, len(new))
	var added []peerConfig
	var modified []peerModification
	for _, p := range new {
		seen[p.publicKeyHex] = struct{}{}
		if oldP, ok := oldByKey[p.publicKeyHex]; ok {
			if !oldP.equalContent(p) {
				modified = append(modified, peerModification{old: oldP, new: p})
			}
		} else {
			added = append(added, p)
		}
	}
	var removed []peerConfig
	for _, p := range old {
		if _, ok := seen[p.publicKeyHex]; !ok {
			removed = append(removed, p)
		}
	}
	return peerDiffResult{added: added, removed: removed, modified: modified}
}

// generateIpcLinesUpdate 给 modified peer emit "只含变化字段" 的 IPC 段。
// 用 update_only=true 让 wireguard-go 拒绝创建（要求 peer 已存在），保证不会
// 因为 pubkey 拼错误建空 peer。
// [nvpn-hotreload] B14j
func (m peerModification) generateIpcLinesUpdate() string {
	var b strings.Builder
	b.WriteString("\npublic_key=")
	b.WriteString(m.new.publicKeyHex)
	b.WriteString("\nupdate_only=true")
	if m.new.endpoint != m.old.endpoint && m.new.endpoint.IsValid() {
		b.WriteString("\nendpoint=")
		b.WriteString(m.new.endpoint.String())
	}
	if m.new.preSharedKeyHex != m.old.preSharedKeyHex {
		b.WriteString("\npreshared_key=")
		b.WriteString(m.new.preSharedKeyHex) // 空字符串 = 清掉 psk
	}
	if m.new.keepalive != m.old.keepalive {
		b.WriteString("\npersistent_keepalive_interval=")
		b.WriteString(F.ToString(m.new.keepalive))
	}
	if !prefixSliceEqualSet(m.new.allowedIPs, m.old.allowedIPs) {
		b.WriteString("\nreplace_allowed_ips=true")
		for _, ip := range m.new.allowedIPs {
			b.WriteString("\nallowed_ip=")
			b.WriteString(ip.String())
		}
	}
	return b.String()
}

// endpointCacheDumpInterval is how often the dumper goroutine snapshots
// live peer endpoints to disk. 30s matches the order of magnitude of
// persistent_keepalive default — beyond that the lost-window-on-crash is
// bounded by client's own re-handshake timer anyway. Tests / aggressive
// deployments can override via EndpointOptions.EndpointCacheDumpInterval.
const defaultEndpointCacheDumpInterval = 30 * time.Second

func (e *Endpoint) endpointCacheDumpIntervalEffective() time.Duration {
	if e.options.EndpointCacheDumpInterval > 0 {
		return e.options.EndpointCacheDumpInterval
	}
	return defaultEndpointCacheDumpInterval
}

// restoreEndpointCacheBestEffort loads the on-disk cache (if any), then for
// each entry that matches a configured peer:
//
//  1. Updates wg-go's per-peer endpoint via SetEndpointFromPacket so the
//     next outbound packet goes to the right address even before any
//     handshake.
//  2. Restores bind.reservedForEndpoint for peers carrying a non-zero
//     reserved triple (matches the Start()-time loop that does the same
//     using peer.endpoint from config).
//  3. Calls SendHandshakeInitiation to force the handshake immediately,
//     instead of waiting for client persistent_keepalive (~25s typical).
//
// All failures are logged and swallowed — a corrupted cache or stale entry
// must not prevent startup.
func (e *Endpoint) restoreEndpointCacheBestEffort() {
	cached, err := LoadEndpointCache(e.options.EndpointCacheFile)
	if err != nil {
		e.options.Logger.Warn("endpoint cache restore: load failed: ", err)
		return
	}
	if len(cached) == 0 {
		return
	}
	if e.bind == nil || e.device == nil {
		return
	}
	restored := 0
	for _, peer := range e.peers {
		entry, ok := cached[peer.publicKeyHex]
		if !ok || !entry.Endpoint.IsValid() {
			continue
		}
		pkBytes, err := hex.DecodeString(peer.publicKeyHex)
		if err != nil || len(pkBytes) != 32 {
			continue
		}
		var pk device.NoisePublicKey
		copy(pk[:], pkBytes)
		wgPeer := e.device.LookupPeer(pk)
		if wgPeer == nil {
			continue
		}
		connEndpoint, err := e.bind.ParseEndpoint(entry.Endpoint.String())
		if err != nil {
			continue
		}
		wgPeer.SetEndpointFromPacket(connEndpoint)
		// Keep the bind's reservedForEndpoint map in sync — same gating as
		// Start()'s peer-config loop. Required when wg-server has per-peer
		// reserved configured but the endpoint we restored differs from
		// peer.endpoint at config time.
		if peer.reserved != [3]uint8{} {
			e.bind.SetReservedForEndpoint(entry.Endpoint, peer.reserved)
		}
		// wg-go's SendHandshakeInitiation has its own REKEY_TIMEOUT (5s)
		// dedup; safe to call without our own gating. Error is best-effort
		// — wg-go logs internally and the next dump cycle / client traffic
		// will pick up the slack.
		_ = wgPeer.SendHandshakeInitiation(false)
		restored++
	}
	if restored > 0 {
		e.options.Logger.Info("endpoint cache restore: ", restored, " peer(s) restored with force handshake")
	}
}

// runEndpointCacheDumper is the long-running ticker goroutine. Stops on
// either Endpoint.Close (via endpointCacheStop) or context cancellation.
// Always closes endpointCacheDone on exit so Close can join.
func (e *Endpoint) runEndpointCacheDumper() {
	defer close(e.endpointCacheDone)
	ticker := time.NewTicker(e.endpointCacheDumpIntervalEffective())
	defer ticker.Stop()
	for {
		select {
		case <-e.endpointCacheStop:
			return
		case <-e.options.Context.Done():
			return
		case <-ticker.C:
			e.dumpEndpointCacheBestEffort()
		}
	}
}

// dumpEndpointCacheBestEffort writes the current peer endpoint snapshot to
// disk. Failures are logged and ignored — the caller (ticker or Close) just
// gets a no-op on transient IO error and tries again on next tick.
func (e *Endpoint) dumpEndpointCacheBestEffort() {
	if e.options.EndpointCacheFile == "" || e.device == nil {
		return
	}
	snapshot := e.collectEndpointSnapshot()
	if err := SaveEndpointCache(e.options.EndpointCacheFile, snapshot); err != nil {
		e.options.Logger.Warn("endpoint cache dump failed: ", err)
	}
}

// collectEndpointSnapshot walks the configured peer list and pulls the live
// endpoint for each from wg-go state. Only peers that have one (i.e. ever
// completed a handshake or were just restored) make it into the result.
// peer state is read under peersMu to ride alongside any concurrent
// UpdatePeers — wg-go's Peer.Endpoint() itself is safe to call lockless.
func (e *Endpoint) collectEndpointSnapshot() map[string]CachedPeerEndpoint {
	e.peersMu.Lock()
	peers := make([]peerConfig, len(e.peers))
	copy(peers, e.peers)
	e.peersMu.Unlock()
	out := make(map[string]CachedPeerEndpoint, len(peers))
	now := time.Now()
	for _, peer := range peers {
		pkBytes, err := hex.DecodeString(peer.publicKeyHex)
		if err != nil || len(pkBytes) != 32 {
			continue
		}
		var pk device.NoisePublicKey
		copy(pk[:], pkBytes)
		wgPeer := e.device.LookupPeer(pk)
		if wgPeer == nil {
			continue
		}
		ep := wgPeer.Endpoint()
		if ep == nil {
			continue
		}
		addrPort, err := netip.ParseAddrPort(ep.DstToString())
		if err != nil || !addrPort.IsValid() {
			continue
		}
		out[peer.publicKeyHex] = CachedPeerEndpoint{
			Endpoint: addrPort,
			LastSeen: now,
		}
	}
	return out
}
