package wireguard

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/sagernet/wireguard-go/conn"
)

var _ conn.Bind = (*ClientBind)(nil)

type ClientBind struct {
	ctx                 context.Context
	logger              logger.Logger
	pauseManager        pause.Manager
	bindCtx             context.Context
	bindDone            context.CancelFunc
	dialer              N.Dialer
	reservedMu          sync.RWMutex // [nvpn-hotreload] 保护 reservedForEndpoint map 读写
	reservedForEndpoint map[netip.AddrPort][3]uint8
	connAccess          sync.Mutex
	conn                *wireConn
	done                chan struct{}
	isConnect           bool
	connectAddr         netip.AddrPort
	reserved            [3]uint8
}

func NewClientBind(ctx context.Context, logger logger.Logger, dialer N.Dialer, isConnect bool, connectAddr netip.AddrPort, reserved [3]uint8) *ClientBind {
	return &ClientBind{
		ctx:                 ctx,
		logger:              logger,
		pauseManager:        service.FromContext[pause.Manager](ctx),
		dialer:              dialer,
		reservedForEndpoint: make(map[netip.AddrPort][3]uint8),
		done:                make(chan struct{}),
		isConnect:           isConnect,
		connectAddr:         connectAddr,
		reserved:            reserved,
	}
}

func (c *ClientBind) connect() (*wireConn, error) {
	serverConn := c.conn
	if serverConn != nil {
		select {
		case <-serverConn.done:
			serverConn = nil
		default:
			return serverConn, nil
		}
	}
	c.connAccess.Lock()
	defer c.connAccess.Unlock()
	select {
	case <-c.done:
		return nil, net.ErrClosed
	default:
	}
	serverConn = c.conn
	if serverConn != nil {
		select {
		case <-serverConn.done:
			serverConn = nil
		default:
			return serverConn, nil
		}
	}
	if c.isConnect {
		udpConn, err := c.dialer.DialContext(c.bindCtx, N.NetworkUDP, M.SocksaddrFromNetIP(c.connectAddr))
		if err != nil {
			return nil, err
		}
		c.conn = &wireConn{
			PacketConn: bufio.NewUnbindPacketConn(udpConn),
			done:       make(chan struct{}),
		}
	} else {
		udpConn, err := c.dialer.ListenPacket(c.bindCtx, M.Socksaddr{Addr: netip.IPv4Unspecified()})
		if err != nil {
			return nil, err
		}
		c.conn = &wireConn{
			PacketConn: bufio.NewPacketConn(udpConn),
			done:       make(chan struct{}),
		}
	}
	return c.conn, nil
}

func (c *ClientBind) Open(port uint16) (fns []conn.ReceiveFunc, actualPort uint16, err error) {
	select {
	case <-c.done:
		c.done = make(chan struct{})
	default:
	}
	c.bindCtx, c.bindDone = context.WithCancel(c.ctx)
	return []conn.ReceiveFunc{c.receive}, 0, nil
}

func (c *ClientBind) receive(packets [][]byte, sizes []int, eps []conn.Endpoint) (count int, err error) {
	udpConn, err := c.connect()
	if err != nil {
		select {
		case <-c.done:
			return
		default:
		}
		c.logger.Error(E.Cause(err, "connect to server"))
		err = nil
		c.pauseManager.WaitActive()
		time.Sleep(time.Second)
		return
	}
	n, addr, err := udpConn.ReadFrom(packets[0])
	if err != nil {
		udpConn.Close()
		select {
		case <-c.done:
		default:
			c.logger.Error(E.Cause(err, "read packet"))
			err = nil
		}
		return
	}
	sizes[0] = n
	// [nvpn-reserved-routing] capture reserved 3 bytes BEFORE clearing — wireguard-go
	// reads the first 4 bytes as MessageType (uint32 LE) so non-zero reserved would
	// break protocol parsing. We stash them on the returned endpoint wrapper so the
	// upper sing-box layer can recover them via Peer.Endpoint() type assertion.
	var reservedCapture [3]uint8
	if n > 3 {
		b := packets[0]
		reservedCapture[0] = b[1]
		reservedCapture[1] = b[2]
		reservedCapture[2] = b[3]
		clear(b[1:4])
	}
	eps[0] = remoteEndpoint{
		addr:     M.SocksaddrFromNet(addr).Unwrap().AddrPort(),
		reserved: reservedCapture,
	}
	count = 1
	return
}

func (c *ClientBind) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	if c.bindDone != nil {
		c.bindDone()
	}
	c.connAccess.Lock()
	defer c.connAccess.Unlock()
	common.Close(common.PtrOrNil(c.conn))
	return nil
}

func (c *ClientBind) SetMark(mark uint32) error {
	return nil
}

func (c *ClientBind) Send(bufs [][]byte, ep conn.Endpoint, offset int) error {
	udpConn, err := c.connect()
	if err != nil {
		c.pauseManager.WaitActive()
		time.Sleep(time.Second)
		return err
	}
	destination := ep.(remoteEndpoint).addr
	for _, buf := range bufs {
		if offset > 0 {
			buf = buf[offset:]
		}
		if len(buf) > 3 {
			// [nvpn-hotreload] RLock 配 SetReservedForEndpoint 的 Lock，避免 map race
			c.reservedMu.RLock()
			reserved, loaded := c.reservedForEndpoint[destination]
			c.reservedMu.RUnlock()
			if !loaded {
				reserved = c.reserved
			}
			copy(buf[1:4], reserved[:])
		}
		_, err = udpConn.WriteToUDPAddrPort(buf, destination)
		if err != nil {
			udpConn.Close()
			return err
		}
	}
	return nil
}

func (c *ClientBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		return nil, err
	}
	return remoteEndpoint{addr: ap}, nil
}

func (c *ClientBind) BatchSize() int {
	return 1
}

func (c *ClientBind) SetReservedForEndpoint(destination netip.AddrPort, reserved [3]byte) {
	// [nvpn-hotreload] Lock 配 Send 路径里的 RLock；wireguard-go send workers 并发读这个 map。
	c.reservedMu.Lock()
	defer c.reservedMu.Unlock()
	c.reservedForEndpoint[destination] = reserved
}

// ClearReservedEndpoints 清空整个 reservedForEndpoint map，给 hot-reload UpdatePeers 用：
// 老 peer 的 reserved 条目不能漏出到新 peer 集合里。调用 SetReservedForEndpoint 前先 Clear。
// [nvpn-hotreload]
func (c *ClientBind) ClearReservedEndpoints() {
	c.reservedMu.Lock()
	defer c.reservedMu.Unlock()
	c.reservedForEndpoint = make(map[netip.AddrPort][3]uint8)
}

// RemoveReservedForEndpoint 删单条 reserved 映射。给 delta-only UpdatePeers 用：
// 只清掉 removed peer 或 endpoint-改了的 peer 老条目，不影响其它 peer 的状态。
// [nvpn-hotreload]
func (c *ClientBind) RemoveReservedForEndpoint(destination netip.AddrPort) {
	c.reservedMu.Lock()
	defer c.reservedMu.Unlock()
	delete(c.reservedForEndpoint, destination)
}

type wireConn struct {
	net.PacketConn
	conn   net.Conn
	access sync.Mutex
	done   chan struct{}
}

func (w *wireConn) WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error) {
	if w.conn != nil {
		return w.conn.Write(b)
	}
	return w.PacketConn.WriteTo(b, M.SocksaddrFromNetIP(addr).UDPAddr())
}

func (w *wireConn) Close() error {
	w.access.Lock()
	defer w.access.Unlock()
	select {
	case <-w.done:
		return net.ErrClosed
	default:
	}
	w.PacketConn.Close()
	close(w.done)
	return nil
}

var _ conn.Endpoint = (*remoteEndpoint)(nil)

// remoteEndpoint wraps a UDP AddrPort plus the WireGuard packet's reserved bytes
// (header bytes 1-3) that were observed at receive time. It implements conn.Endpoint
// so wireguard-go transparently passes it from Bind.receive → peer.endpoint.val,
// and sing-box upper layers can type-assert it back via peer.Endpoint() to read
// the reserved bytes for routing decisions.
//
// [nvpn-reserved-routing] Reserved is captured BEFORE we zero out buf[1:4] in
// receive(); the zeroing is required because wireguard-go reads the first 4 bytes
// as MessageType (uint32 little-endian), so non-zero reserved would break protocol
// parsing. The wrapper lets us recover the captured bytes later without touching
// the wireguard-go pipeline.
type remoteEndpoint struct {
	addr     netip.AddrPort
	reserved [3]uint8
}

// Reserved returns the WG header reserved 3 bytes captured when this endpoint was
// first observed (server mode: from incoming client packet; client mode: zero,
// since outbound bind constructs endpoints without packet inspection).
//
// [nvpn-reserved-routing]
func (e remoteEndpoint) Reserved() [3]uint8 {
	return e.reserved
}

// AddrPort returns the UDP source/destination address of this endpoint.
//
// [nvpn-reserved-routing] Replaces the legacy bare-AddrPort type conversion idiom
// (`netip.AddrPort(ep.(remoteEndpoint))`) which no longer compiles after wrapping.
func (e remoteEndpoint) AddrPort() netip.AddrPort {
	return e.addr
}

func (e remoteEndpoint) ClearSrc() {
}

func (e remoteEndpoint) SrcToString() string {
	return ""
}

func (e remoteEndpoint) DstToString() string {
	return e.addr.String()
}

func (e remoteEndpoint) DstToBytes() []byte {
	b, _ := e.addr.MarshalBinary()
	return b
}

func (e remoteEndpoint) DstIP() netip.Addr {
	return e.addr.Addr()
}

func (e remoteEndpoint) SrcIP() netip.Addr {
	return netip.Addr{}
}
