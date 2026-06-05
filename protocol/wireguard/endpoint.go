package wireguard

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/endpoint"
	"github.com/sagernet/sing-box/common/dialer"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing-box/transport/wireguard"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

var (
	_ adapter.OutboundWithPreferredRoutes = (*Endpoint)(nil)
	_ dialer.PacketDialerWithDestination  = (*Endpoint)(nil)
)

func RegisterEndpoint(registry *endpoint.Registry) {
	endpoint.Register[option.WireGuardEndpointOptions](registry, C.TypeWireGuard, NewEndpoint)
}

type Endpoint struct {
	endpoint.Adapter
	ctx            context.Context
	router         adapter.Router
	dnsRouter      adapter.DNSRouter
	logger         logger.ContextLogger
	localAddresses []netip.Prefix
	endpoint       *wireguard.Endpoint
	started        atomic.Bool
}

func NewEndpoint(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.WireGuardEndpointOptions) (adapter.Endpoint, error) {
	ep := &Endpoint{
		Adapter:        endpoint.NewAdapterWithDialerOptions(C.TypeWireGuard, tag, []string{N.NetworkTCP, N.NetworkUDP, N.NetworkICMP}, options.DialerOptions),
		ctx:            ctx,
		router:         router,
		dnsRouter:      service.FromContext[adapter.DNSRouter](ctx),
		logger:         logger,
		localAddresses: options.Address,
	}
	if options.Detour != "" && options.ListenPort != 0 {
		return nil, E.New("`listen_port` is conflict with `detour`")
	}
	outboundDialer, err := dialer.NewWithOptions(dialer.Options{
		Context: ctx,
		Options: options.DialerOptions,
		RemoteIsDomain: common.Any(options.Peers, func(it option.WireGuardPeer) bool {
			return !M.ParseAddr(it.Address).IsValid()
		}),
		ResolverOnDetour: true,
	})
	if err != nil {
		return nil, err
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = C.UDPTimeout
	}
	wgEndpoint, err := wireguard.NewEndpoint(wireguard.EndpointOptions{
		Context:    ctx,
		Logger:     logger,
		System:     options.System,
		Handler:    ep,
		UDPTimeout: udpTimeout,
		Dialer:     outboundDialer,
		CreateDialer: func(interfaceName string) N.Dialer {
			return common.Must1(dialer.NewDefault(ctx, option.DialerOptions{
				BindInterface: interfaceName,
			}))
		},
		Name:       options.Name,
		MTU:        options.MTU,
		Address:    options.Address,
		PrivateKey: options.PrivateKey,
		ListenPort: options.ListenPort,
		EndpointCacheFile:         options.EndpointCacheFile,
		EndpointCacheDumpInterval: time.Duration(options.EndpointCacheDumpInterval),
		ResolvePeer: func(domain string) (netip.Addr, error) {
			endpointAddresses, lookupErr := ep.dnsRouter.Lookup(ctx, domain, outboundDialer.(dialer.ResolveDialer).QueryOptions())
			if lookupErr != nil {
				return netip.Addr{}, lookupErr
			}
			return endpointAddresses[0], nil
		},
		Peers: common.Map(options.Peers, func(it option.WireGuardPeer) wireguard.PeerOptions {
			return wireguard.PeerOptions{
				Endpoint:                    M.ParseSocksaddrHostPort(it.Address, it.Port),
				PublicKey:                   it.PublicKey,
				PreSharedKey:                it.PreSharedKey,
				AllowedIPs:                  it.AllowedIPs,
				PersistentKeepaliveInterval: it.PersistentKeepaliveInterval,
				Reserved:                    it.Reserved,
			}
		}),
		Workers: options.Workers,
	})
	if err != nil {
		return nil, err
	}
	ep.endpoint = wgEndpoint
	return ep, nil
}

func (w *Endpoint) Start(stage adapter.StartStage) error {
	switch stage {
	case adapter.StartStateStart:
		return w.endpoint.Start(false)
	case adapter.StartStatePostStart:
		err := w.endpoint.Start(true)
		if err != nil {
			return err
		}
		w.started.Store(true)
	}
	return nil
}

func (w *Endpoint) Close() error {
	w.started.Store(false)
	return w.endpoint.Close()
}

func (w *Endpoint) PrepareConnection(network string, source M.Socksaddr, destination M.Socksaddr, routeContext tun.DirectRouteContext, timeout time.Duration) (tun.DirectRouteDestination, error) {
	if !w.started.Load() {
		return nil, E.New("WireGuard is not ready yet")
	}
	var ipVersion uint8
	if !destination.IsIPv6() {
		ipVersion = 4
	} else {
		ipVersion = 6
	}
	metadata := adapter.InboundContext{
		Inbound:     w.Tag(),
		InboundType: w.Type(),
		IPVersion:   ipVersion,
		Network:     network,
		Source:      source,
		Destination: destination,
	}
	// Phase 2 per-flow reserved on the ICMP path: NewConnectionEx (TCP) and
	// NewPacketConnectionEx (UDP) both look the per-packet reserved up in the
	// cache and populate WireGuardReserved + RoutingMarkOverride on metadata.
	// PrepareConnection serves the ICMP forwarder and used to skip this lookup
	// entirely, so direct outbound on the server side saw RoutingMarkOverride=0
	// and never applied SO_MARK to the ICMP raw socket — Phase 3 form B SNAT
	// silently fell back to mark=0 (masquerade) for any ICMP through-flow.
	if network == N.NetworkICMP {
		proto := uint8(1) // ICMPv4
		if destination.Addr.Is6() {
			proto = 58 // ICMPv6
		}
		tup := wireguard.FlowTuple{
			SrcAddr:  source.Addr,
			DstAddr:  destination.Addr,
			Protocol: proto,
			// SrcPort/DstPort stay zero — ICMP has no L4 ports and that is
			// the key WriteMeta uses to stash the per-flow reserved.
		}
		if reserved, ok := w.endpoint.LookupReservedByInnerFlow(tup); ok {
			metadata.WireGuardReserved = reserved
			if reserved != ([3]uint8{}) {
				metadata.RoutingMarkOverride = uint32(reserved[0])<<16 | uint32(reserved[1])<<8 | uint32(reserved[2])
			}
		}
	}
	routeDestination, err := w.router.PreMatch(metadata, routeContext, timeout, false)
	if err != nil {
		switch {
		case rule.IsBypassed(err):
			err = nil
		case rule.IsRejected(err):
			w.logger.Trace("reject ", network, " connection from ", source.AddrString(), " to ", destination.AddrString())
		default:
			if network == N.NetworkICMP {
				w.logger.Warn(E.Cause(err, "link ", network, " connection from ", source.AddrString(), " to ", destination.AddrString()))
			}
		}
	}
	return routeDestination, err
}

func (w *Endpoint) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	var metadata adapter.InboundContext
	metadata.Inbound = w.Tag()
	metadata.InboundType = w.Type()
	metadata.Source = source
	// Phase 2: prefer per-flow cache (race-free, 5-tuple keyed) over the
	// peer-level fallback (LookupReservedByInnerIP) which loses to per-packet
	// reserved variation. Build the 5-tuple from the inner TCP SYN's source +
	// destination as observed by the gVisor stack handler.
	tup := wireguard.FlowTuple{
		SrcAddr:  source.Addr,
		DstAddr:  destination.Addr,
		SrcPort:  source.Port,
		DstPort:  destination.Port,
		Protocol: 6, // TCP (NewConnectionEx is the TCP forwarder entry point)
	}
	if reserved, ok := w.endpoint.LookupReservedByInnerFlow(tup); ok {
		metadata.WireGuardReserved = reserved
		// Phase 3: 24-bit reserved → uint32 SO_MARK override. Skipped when
		// reserved is all-zero (== "no tag" semantic) so downstream dialer's
		// static routing_mark — or no mark — keeps acting normally.
		if reserved != ([3]uint8{}) {
			metadata.RoutingMarkOverride = uint32(reserved[0])<<16 | uint32(reserved[1])<<8 | uint32(reserved[2])
		}
	}
	for _, localPrefix := range w.localAddresses {
		if localPrefix.Contains(destination.Addr) {
			metadata.OriginDestination = destination
			if destination.Addr.Is4() {
				destination.Addr = netip.AddrFrom4([4]uint8{127, 0, 0, 1})
			} else {
				destination.Addr = netip.IPv6Loopback()
			}
			break
		}
	}
	metadata.Destination = destination
	w.logger.InfoContext(ctx, "inbound connection from ", source)
	w.logger.InfoContext(ctx, "inbound connection to ", metadata.Destination)
	w.router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (w *Endpoint) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	var metadata adapter.InboundContext
	metadata.Inbound = w.Tag()
	metadata.InboundType = w.Type()
	metadata.Source = source
	metadata.Destination = destination
	// Phase 2: prefer per-flow cache (race-free). UDP NAT'd; protocol 17.
	tup := wireguard.FlowTuple{
		SrcAddr:  source.Addr,
		DstAddr:  destination.Addr,
		SrcPort:  source.Port,
		DstPort:  destination.Port,
		Protocol: 17, // UDP
	}
	if reserved, ok := w.endpoint.LookupReservedByInnerFlow(tup); ok {
		metadata.WireGuardReserved = reserved
		// Phase 3: 24-bit reserved → uint32 SO_MARK override. Same gating as
		// the TCP path: zero reserved == no tag, skip the override so legacy
		// dialer behaviour stays intact.
		if reserved != ([3]uint8{}) {
			metadata.RoutingMarkOverride = uint32(reserved[0])<<16 | uint32(reserved[1])<<8 | uint32(reserved[2])
		}
	}
	for _, localPrefix := range w.localAddresses {
		if localPrefix.Contains(destination.Addr) {
			metadata.OriginDestination = destination
			if destination.Addr.Is4() {
				metadata.Destination.Addr = netip.AddrFrom4([4]uint8{127, 0, 0, 1})
			} else {
				metadata.Destination.Addr = netip.IPv6Loopback()
			}
			conn = bufio.NewNATPacketConn(bufio.NewNetPacketConn(conn), metadata.OriginDestination, metadata.Destination)
		}
	}
	w.logger.InfoContext(ctx, "inbound packet connection from ", source)
	w.logger.InfoContext(ctx, "inbound packet connection to ", destination)
	w.router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

func (w *Endpoint) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	switch network {
	case N.NetworkTCP:
		w.logger.InfoContext(ctx, "outbound connection to ", destination)
	case N.NetworkUDP:
		w.logger.InfoContext(ctx, "outbound packet connection to ", destination)
	}
	if !w.started.Load() {
		return nil, E.New("WireGuard is not ready yet")
	}
	// Phase 2 per-flow reserved: read the route engine's per-flow mark from
	// metadata so registerFlowReserved() below can stash it in the flow cache
	// after DNS resolution (we need the resolved IPs to form the cache key).
	var perFlowReserved [3]uint8
	if md := adapter.ContextFrom(ctx); md != nil {
		perFlowReserved = md.WireGuardReservedOutbound
	}
	if destination.IsDomain() {
		destinationAddresses, err := w.dnsRouter.Lookup(ctx, destination.Fqdn, adapter.DNSQueryOptions{})
		if err != nil {
			return nil, err
		}
		if perFlowReserved != ([3]uint8{}) {
			for _, addr := range destinationAddresses {
				w.registerFlowReserved(network, addr, destination.Port, perFlowReserved)
			}
		}
		return N.DialSerial(ctx, w.endpoint, network, destination, destinationAddresses)
	} else if !destination.Addr.IsValid() {
		return nil, E.New("invalid destination: ", destination)
	}
	if perFlowReserved != ([3]uint8{}) {
		w.registerFlowReserved(network, destination.Addr, destination.Port, perFlowReserved)
	}
	return w.endpoint.DialContext(ctx, network, destination)
}

// registerFlowReserved stashes (clientInner src, dst, dstPort, proto) →
// reserved into the wg endpoint's per-flow cache. ReadMeta reads the cache
// by the same key (with SrcPort normalised to 0) so per-flow reserved gets
// stamped onto every outgoing WG packet for this dst+port.
//
// No-op when the TUN device does not have an inner address of the required
// family (cache key would carry an invalid SrcAddr which never matches the
// actual outgoing packet's 5-tuple).
func (w *Endpoint) registerFlowReserved(network string, dstAddr netip.Addr, dstPort uint16, reserved [3]uint8) {
	fc := w.endpoint.FlowCache()
	if fc == nil {
		return
	}
	// Pick proto consistent with what ParseFlowTuple sees on the wire — wrong
	// proto would store under a key the lookup never produces. ICMP needs
	// family-aware selection (1 for v4, 58 for v6) because the cache key
	// includes Protocol.
	var proto uint8
	switch network {
	case N.NetworkUDP:
		proto = 17
	case N.NetworkICMP:
		if dstAddr.Is6() {
			proto = 58
		} else {
			proto = 1
		}
	default:
		proto = 6 // TCP
	}
	var srcAddr netip.Addr
	if dstAddr.Is6() {
		srcAddr = w.endpoint.TunDevice().Inet6Address()
	} else {
		srcAddr = w.endpoint.TunDevice().Inet4Address()
	}
	if !srcAddr.IsValid() {
		// TUN device doesn't have a matching-family inner address; cache key
		// would be invalid and never hit at ReadMeta time.
		return
	}
	// For ICMP there is no L4 port; ParseFlowTuple emits DstPort=0 for the
	// same packet, so we must too — otherwise the lookup misses.
	if proto == 1 || proto == 58 {
		dstPort = 0
	}
	tup := wireguard.FlowTuple{
		SrcAddr:  srcAddr,
		DstAddr:  dstAddr,
		DstPort:  dstPort,
		Protocol: proto,
		// SrcPort 0 — gVisor picks at conn create; ReadMeta normalises lookup.
	}
	fc.Set(tup, reserved)
}

func (w *Endpoint) ListenPacketWithDestination(ctx context.Context, destination M.Socksaddr) (net.PacketConn, netip.Addr, error) {
	w.logger.InfoContext(ctx, "outbound packet connection to ", destination)
	if !w.started.Load() {
		return nil, netip.Addr{}, E.New("WireGuard is not ready yet")
	}
	// Phase 2 per-flow reserved: same logic as DialContext but for the UDP
	// outbound (ListenSerial / ListenPacket entry). DNS-resolved IPs each get
	// registered so packets to any of them carry the per-flow reserved.
	var perFlowReserved [3]uint8
	if md := adapter.ContextFrom(ctx); md != nil {
		perFlowReserved = md.WireGuardReservedOutbound
	}
	if destination.IsDomain() {
		destinationAddresses, err := w.dnsRouter.Lookup(ctx, destination.Fqdn, adapter.DNSQueryOptions{})
		if err != nil {
			return nil, netip.Addr{}, err
		}
		if perFlowReserved != ([3]uint8{}) {
			for _, addr := range destinationAddresses {
				w.registerFlowReserved(N.NetworkUDP, addr, destination.Port, perFlowReserved)
			}
		}
		return N.ListenSerial(ctx, w.endpoint, destination, destinationAddresses)
	}
	if perFlowReserved != ([3]uint8{}) && destination.Addr.IsValid() {
		w.registerFlowReserved(N.NetworkUDP, destination.Addr, destination.Port, perFlowReserved)
	}
	packetConn, err := w.endpoint.ListenPacket(ctx, destination)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	if destination.IsIP() {
		return packetConn, destination.Addr, nil
	}
	return packetConn, netip.Addr{}, nil
}

func (w *Endpoint) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	packetConn, destinationAddress, err := w.ListenPacketWithDestination(ctx, destination)
	if err != nil {
		return nil, err
	}
	if destinationAddress.IsValid() && destination != M.SocksaddrFrom(destinationAddress, destination.Port) {
		return bufio.NewNATPacketConn(bufio.NewPacketConn(packetConn), M.SocksaddrFrom(destinationAddress, destination.Port), destination), nil
	}
	return packetConn, nil
}

func (w *Endpoint) PreferredDomain(domain string) bool {
	return false
}

func (w *Endpoint) PreferredAddress(address netip.Addr) bool {
	if !w.started.Load() {
		return false
	}
	return w.endpoint.Lookup(address) != nil
}

func (w *Endpoint) NewDirectRouteConnection(metadata adapter.InboundContext, routeContext tun.DirectRouteContext, timeout time.Duration) (tun.DirectRouteDestination, error) {
	if !w.started.Load() {
		return nil, E.New("WireGuard is not ready yet")
	}
	// Phase 2 per-flow reserved for ICMP: TCP/UDP register the cache in
	// DialContext / ListenPacketWithDestination, but ICMP flows bypass those
	// — gVisor's ICMP forwarder routes through DirectRouteOutbound instead.
	// Without this hop, ReadMeta on the outgoing ICMP packet would miss the
	// cache and reserved would stay zero, breaking per-flow SNAT for ping.
	if metadata.WireGuardReservedOutbound != ([3]uint8{}) && metadata.Destination.Addr.IsValid() {
		w.registerFlowReserved(metadata.Network, metadata.Destination.Addr, metadata.Destination.Port, metadata.WireGuardReservedOutbound)
	}
	return w.endpoint.NewDirectRouteConnection(metadata, routeContext, timeout)
}

// UpdatePeers 让 hot-reload 路径在 wg endpoint 仅 Peers 字段变化时调用，
// 不重启 tunnel 替换 peer 列表。受 transport/wireguard.Endpoint.UpdatePeers 的
// allowed_ips union 约束 —— union 不等会返回 error，调用方需 fallback 整个
// endpoint recreate。[nvpn-hotreload]
func (w *Endpoint) UpdatePeers(newPeers []option.WireGuardPeer) error {
	if !w.started.Load() {
		return E.New("WireGuard is not ready yet")
	}
	transportPeers := common.Map(newPeers, func(it option.WireGuardPeer) wireguard.PeerOptions {
		return wireguard.PeerOptions{
			Endpoint:                    M.ParseSocksaddrHostPort(it.Address, it.Port),
			PublicKey:                   it.PublicKey,
			PreSharedKey:                it.PreSharedKey,
			AllowedIPs:                  it.AllowedIPs,
			PersistentKeepaliveInterval: it.PersistentKeepaliveInterval,
			Reserved:                    it.Reserved,
		}
	})
	return w.endpoint.UpdatePeers(transportPeers)
}
