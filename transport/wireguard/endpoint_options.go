package wireguard

import (
	"context"
	"net/netip"
	"time"

	"github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type EndpointOptions struct {
	Context                   context.Context
	Logger                    logger.ContextLogger
	System                    bool
	Handler                   tun.Handler
	UDPTimeout                time.Duration
	Dialer                    N.Dialer
	CreateDialer              func(interfaceName string) N.Dialer
	Name                      string
	MTU                       uint32
	Address                   []netip.Prefix
	PrivateKey                string
	ListenPort                uint16
	ResolvePeer               func(domain string) (netip.Addr, error)
	Peers                     []PeerOptions
	Workers                   int
	EndpointCacheFile         string        // 持久化每个 peer 最近一次握手到的 UDP endpoint。空 = 关闭。
	EndpointCacheDumpInterval time.Duration // 0 = 用默认 30s
}

type PeerOptions struct {
	Endpoint                    M.Socksaddr
	PublicKey                   string
	PreSharedKey                string
	AllowedIPs                  []netip.Prefix
	PersistentKeepaliveInterval uint16
	Reserved                    []uint8
}
