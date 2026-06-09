package wireguard

import (
	"context"
	"net/netip"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/logger"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/wireguard-go/device"
	wgTun "github.com/sagernet/wireguard-go/tun"
)

type Device interface {
	wgTun.Device
	N.Dialer
	Start() error
	SetDevice(device *device.Device)
	Inet4Address() netip.Addr
	Inet6Address() netip.Addr
	// SetFlowCache wires the Endpoint's per-flow reserved cache so the device
	// can stash (server WriteMeta) or look up (client ReadMeta) reserved keyed
	// by inner-packet 5-tuple. Implementations that don't support per-flow
	// reserved can leave this a no-op.
	SetFlowCache(c *PerFlowReservedCache)
	// UpdateRouteAddress 在 wireguard tunnel 不重启的前提下把 allowed_ips union
	// 对应的 route table（systemDevice 上的 TUN kernel routes / stackDevice 上
	// 的 gVisor stack route table）换成 newAllowedAddress.
	//
	// 调用方：transport/wireguard.Endpoint.UpdatePeers，在检测到旧/新 peers 的
	// allowed_ips union 不等时调，让 add/remove peer 不再必须 fallback recreate
	// 整个 endpoint（旧 fallback 路径会撞 UDP bind: address already in use）.
	//
	// 失败时返回 error，调用方决定要不要 fallback 到上游 cmd_run.go 的 full
	// recreate 路径（已有保底）. 实现可能在中间某一步失败，导致部分新路由装
	// 上了/部分老路由还没卸 —— 由 OS 路由表自洽兜底 (kernel 自动 dedup)，
	// 调用方拿到 error 后多半触发 recreate 把状态重置.
	//
	// 注意：当前 systemDevice 实现走 sing-tun.UpdateRouteOptions 的 unset-all
	// 后 set-all 模式，中间有微秒级"无 TUN 路由"窗口. WG 协议自带重传，业务
	// 流量看不到. 未来真有人觉得这是问题，可以在这一层算 add/remove delta 自
	// 己直接走 netlink / PF_ROUTE socket，绕开 sing-tun 的全替换.
	UpdateRouteAddress(newAllowedAddress []netip.Prefix) error
}

type DeviceOptions struct {
	Context        context.Context
	Logger         logger.ContextLogger
	System         bool
	Handler        tun.Handler
	UDPTimeout     time.Duration
	CreateDialer   func(interfaceName string) N.Dialer
	Name           string
	MTU            uint32
	Address        []netip.Prefix
	AllowedAddress []netip.Prefix
}

func NewDevice(options DeviceOptions) (Device, error) {
	if !options.System {
		return newStackDevice(options)
	} else if !tun.WithGVisor {
		return newSystemDevice(options)
	} else {
		return newSystemStackDevice(options)
	}
}

type NatDevice interface {
	Device
	CreateDestination(metadata adapter.InboundContext, routeContext tun.DirectRouteContext, timeout time.Duration) (tun.DirectRouteDestination, error)
}
