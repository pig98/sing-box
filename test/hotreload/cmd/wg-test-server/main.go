// Hot-reload 测试专用：内嵌的 userspace WireGuard server。
//
// 一个进程里同时拉起 N 个独立的 WG endpoint（各自的 private_key / UDP 端口 /
// 内部 IP / allowed_peer pub），每个 endpoint 背后挂一个 gVisor netstack，
// 在 netstack 上跑个 HTTP server 提供 /hello + /bigfile。
//
// sing-box 侧把 wg endpoint 的 peer.endpoint 指到我们的 UDP 端口、
// peer.public_key 设成我们的 server pub，握手就能真打通。
// 测试 curl 走 sing-box mixed-in → outbound = wg-A → 10.10.0.1:8080/...
// 真正验证数据面（hot-reload 文档里 §12 列的"老连接不断"的核心承诺）。
//
// 启动靠 run-test.sh（在 setup 阶段先于 sing-box 起来）；stress 模式不需要 WG
// 数据面，run-stress.sh 不会拉起它。
// 用法：wg-test-server (默认起 2 个 server：A on :51821, B on :51830)

//go:build with_gvisor

package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"

	"github.com/sagernet/gvisor/pkg/buffer"
	"github.com/sagernet/gvisor/pkg/tcpip"
	"github.com/sagernet/gvisor/pkg/tcpip/adapters/gonet"
	"github.com/sagernet/gvisor/pkg/tcpip/header"
	"github.com/sagernet/gvisor/pkg/tcpip/link/channel"
	"github.com/sagernet/gvisor/pkg/tcpip/network/ipv4"
	"github.com/sagernet/gvisor/pkg/tcpip/stack"
	singtun "github.com/sagernet/sing-tun"
	"github.com/sagernet/wireguard-go/conn"
	"github.com/sagernet/wireguard-go/device"
	wgtun "github.com/sagernet/wireguard-go/tun"
	"golang.org/x/crypto/curve25519"
)

// serverSpec 单个 WG endpoint 的配置。
type serverSpec struct {
	name           string
	privateKey     string // base64
	listenPort     int    // UDP 端口
	innerIP        netip.Addr
	peerPubKey     string // base64
	peerAllowedIPs []netip.Prefix
	httpPort       int
}

// 默认 spec：跟 v15-v20.json 里 peer 的 endpoint 对齐。
// peerPubKey = sing-box 侧 client 的 pub（由 client private 推导出来）；
// 详见 derive 步骤的输出，签发在 docs 里。
var defaultSpecs = []serverSpec{
	{
		name:           "server-A",
		privateKey:     "WE5sBhJrGCBNi8aPnQH0gVlIw9j7nXqp9DrTOcRzdH0=", // pub = RKj602wBiFSILQKiuLHe9QWeE9uL1Md4IF4DPcmWoDM=
		listenPort:     51821,
		innerIP:        netip.MustParseAddr("10.10.0.1"),
		peerPubKey:     "It/0sDCREeMbgPXMyqrb0TrNsxejAyHhp6pKEZbPfRI=", // wg-A client (priv uAjvO...)
		peerAllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.10.0.2/32")},
		httpPort:       8080,
	},
	{
		name:           "server-B",
		privateKey:     "uHkPDz23GcXEbHEEvN12Ow2pJtm7MzGl6lXkOcEYrEU=", // pub = 9Q55gOkUbK1/zFpJU+dOwG9BGmYRC8VL5OE3yWkUPyE=
		listenPort:     51830,
		innerIP:        netip.MustParseAddr("10.20.0.1"),
		peerPubKey:     "WTxOh+jXKS+t/PJEbJ1BsuTUAn1rbijdCGJ3j8pzIHM=", // wg-B client (priv kCKBp...)
		peerAllowedIPs: []netip.Prefix{netip.MustParsePrefix("10.20.0.2/32")},
		httpPort:       8080,
	},
}

const mtu = 1408

// scalePrivFromIdx 跟 wg-bench-gen 的派生算法一致（sha256("wg-scale-server-{idx}")+clamp）。
// 两边用同一个 seed schema，保证 sing-box config 的 peer pubkey 跟这里启的 server pubkey 对得上。
// [nvpn-hotreload scale-traffic bench]
func scalePrivFromIdx(idx int) []byte {
	h := sha256.Sum256([]byte(fmt.Sprintf("wg-scale-server-%d", idx)))
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	return h[:]
}

// scaleClientPubFromIdx 派生 sing-box 端 K 个 active client peer 的 pubkey。
// 跟 wg-bench-gen 派生算法一致：client priv = sha256("scale-client-{seed}")（idx 不参与，
// 整个 endpoint 共用一个 client identity）。但 server 端 allowed_ips 要按 peer 拆分。
// 简化：scale 模式让 sing-box client 用 fixed seed "scale" 的 priv 当 endpoint identity，
// 而 K 个 server 端 allowedIPs[idx] = client 的 inner IP 10.255.255.254/8（共享）。
// 实际：因为 server 端 allowed_ips union 必须包含所有可能源 IP，每个 server 给 client
// 单一 pubkey 配一个 /32 即可，每个 server 的 allowed_ips 跟其它 server 不冲突。
//
// 为了让 sing-box 路由不同 dst IP 到不同 server，给每个 server 配对应 dst 网段就行：
//   - server-idx UDP listen :51901+idx, inner IP 10.100.idx.1/24
//   - sing-box peer-idx allowed_ips=10.100.idx.0/24, endpoint=127.0.0.1:51901+idx
func scaleClientPub() string {
	h := sha256.Sum256([]byte("wg-scale-client-0"))
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	pub, _ := curve25519.X25519(h[:], curve25519.Basepoint)
	return base64.StdEncoding.EncodeToString(pub)
}

// makeScaleSpecs 生成 K 个 server spec，跟 wg-bench-gen 派生匹配。
//
// 关键：server 的 allowedIPs 是"哪些 src IP 算这个 peer 发出来的"（cryptokey routing）。
// 客户端 sing-box 的 endpoint Address=10.255.255.254/8，所以 inner packet src=10.255.255.254。
// 所有 K server 都得允许这个 src IP 进来，否则握手包后续 TCP 应答会被 server 丢。
// [nvpn-hotreload scale-traffic bench]
func makeScaleSpecs(k int) []serverSpec {
	specs := make([]serverSpec, k)
	clientPub := scaleClientPub()
	clientSrc := netip.MustParsePrefix("10.255.255.254/32")
	for i := 0; i < k; i++ {
		priv := scalePrivFromIdx(i)
		specs[i] = serverSpec{
			name:           fmt.Sprintf("scale-server-%d", i),
			privateKey:     base64.StdEncoding.EncodeToString(priv),
			listenPort:     51901 + i,
			innerIP:        netip.MustParseAddr(fmt.Sprintf("10.100.%d.1", i)),
			peerPubKey:     clientPub,
			peerAllowedIPs: []netip.Prefix{clientSrc},
			httpPort:       8080,
		}
	}
	return specs
}

// stackTun 把 gVisor netstack 包装成 wireguard-go tun.Device。
// 模式跟 upstream golang.zx2c4.com/wireguard/tun/netstack 一致：
//   - 上行（peer → stack）：WG 调 tun.Write → InjectInbound 到 stack
//   - 下行（stack → peer）：stack 写 channel endpoint → WriteNotify → 排队给 WG 读
type stackTun struct {
	ep     *channel.Endpoint
	stack  *stack.Stack
	events chan wgtun.Event
	inbox  chan *buffer.View
	mtu    int

	closeOnce sync.Once
	closed    chan struct{}
}

func newStackTun(localIP netip.Addr) (*stackTun, *stack.Stack, error) {
	ep := channel.New(1024, mtu, "")
	st, err := singtun.NewGVisorStackWithOptions(ep, stack.NICOptions{}, false)
	if err != nil {
		return nil, nil, fmt.Errorf("new gvisor stack: %w", err)
	}
	t := &stackTun{
		ep:     ep,
		stack:  st,
		events: make(chan wgtun.Event, 4),
		inbox:  make(chan *buffer.View, 256),
		mtu:    mtu,
		closed: make(chan struct{}),
	}
	// channel.Endpoint 上有写入时，调 WriteNotify。
	ep.AddNotify(t)

	// 加 server 内网 IP。
	protoAddr := tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddrFromSlice(localIP.AsSlice()).WithPrefix(),
	}
	if tcpipErr := st.AddProtocolAddress(singtun.DefaultNIC, protoAddr, stack.AddressProperties{}); tcpipErr != nil {
		return nil, nil, fmt.Errorf("add protocol address: %v", tcpipErr)
	}

	t.events <- wgtun.EventUp
	return t, st, nil
}

func (t *stackTun) File() *os.File { return nil }

func (t *stackTun) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case view, ok := <-t.inbox:
		if !ok {
			return 0, os.ErrClosed
		}
		n, err := view.Read(bufs[0][offset:])
		if err != nil {
			return 0, err
		}
		sizes[0] = n
		return 1, nil
	case <-t.closed:
		return 0, os.ErrClosed
	}
}

func (t *stackTun) Write(bufs [][]byte, offset int) (int, error) {
	for _, b := range bufs {
		pkt := b[offset:]
		if len(pkt) == 0 {
			continue
		}
		var proto tcpip.NetworkProtocolNumber
		switch header.IPVersion(pkt) {
		case header.IPv4Version:
			proto = header.IPv4ProtocolNumber
		case header.IPv6Version:
			proto = header.IPv6ProtocolNumber
		default:
			continue
		}
		pb := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(pkt)})
		t.ep.InjectInbound(proto, pb)
		pb.DecRef()
	}
	return len(bufs), nil
}

func (t *stackTun) WriteNotify() {
	pkt := t.ep.Read()
	if pkt == nil {
		return
	}
	view := pkt.ToView()
	pkt.DecRef()
	select {
	case t.inbox <- view:
	case <-t.closed:
	}
}

func (t *stackTun) MTU() (int, error)        { return t.mtu, nil }
func (t *stackTun) Name() (string, error)    { return "wg-test", nil }
func (t *stackTun) Events() <-chan wgtun.Event { return t.events }
func (t *stackTun) BatchSize() int           { return 1 }

func (t *stackTun) Close() error {
	t.closeOnce.Do(func() {
		close(t.closed)
		t.stack.RemoveNIC(singtun.DefaultNIC)
		t.ep.Close()
		close(t.events)
	})
	return nil
}

// 起一个 server：建 netstack + 装 WG device + 在 stack 上跑 http server。
func startServer(ctx context.Context, spec serverSpec) (func(), error) {
	tunDev, st, err := newStackTun(spec.innerIP)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.name, err)
	}

	bind := conn.NewStdNetBind(nil)
	dev := device.NewDevice(ctx, tunDev, bind, &device.Logger{
		Verbosef: func(format string, args ...any) { /* quiet */ },
		Errorf: func(format string, args ...any) {
			log.Printf("[%s] wg error: "+format, append([]any{spec.name}, args...)...)
		},
	}, 0)

	privBytes, err := base64.StdEncoding.DecodeString(spec.privateKey)
	if err != nil {
		dev.Close()
		return nil, fmt.Errorf("%s: decode private: %w", spec.name, err)
	}
	peerBytes, err := base64.StdEncoding.DecodeString(spec.peerPubKey)
	if err != nil {
		dev.Close()
		return nil, fmt.Errorf("%s: decode peer pub: %w", spec.name, err)
	}

	ipc := "private_key=" + hex.EncodeToString(privBytes) + "\n" +
		"listen_port=" + strconv.Itoa(spec.listenPort) + "\n" +
		"public_key=" + hex.EncodeToString(peerBytes) + "\n"
	for _, p := range spec.peerAllowedIPs {
		ipc += "allowed_ip=" + p.String() + "\n"
	}
	if err := dev.IpcSet(ipc); err != nil {
		dev.Close()
		return nil, fmt.Errorf("%s: ipc set: %w", spec.name, err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("%s: device up: %w", spec.name, err)
	}

	// 在 netstack 上的 server 内部 IP 起 HTTP server。
	listener, err := gonet.ListenTCP(st, tcpip.FullAddress{
		NIC:  singtun.DefaultNIC,
		Addr: tcpip.AddrFromSlice(spec.innerIP.AsSlice()),
		Port: uint16(spec.httpPort),
	}, ipv4.ProtocolNumber)
	if err != nil {
		dev.Close()
		return nil, fmt.Errorf("%s: listen tcp: %w", spec.name, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})
	mux.HandleFunc("/bigfile", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		// 10MB 全 0
		const total = 10 * 1024 * 1024
		_, _ = io.CopyN(w, zeroReader{}, total)
	})

	srv := &http.Server{Handler: mux}
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("[%s] http serve: %v", spec.name, err)
		}
	}()
	log.Printf("[%s] up: wg listen UDP :%d, http on %s:%d, allowed peer=%s",
		spec.name, spec.listenPort, spec.innerIP, spec.httpPort, spec.peerPubKey)

	return func() {
		_ = srv.Close()
		_ = listener.Close()
		dev.Close()
		_ = tunDev.Close()
	}, nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func main() {
	// -peer-count K：scale-traffic bench 模式，起 K 个 deterministic 派生 server。
	// 默认 0 → 用 hot-reload functional 测试的 default 2 server（兼容现有测试）。
	peerCount := flag.Int("peer-count", 0, "scale mode: spawn K deterministic-derived servers (0 = default 2 hot-reload servers)")
	flag.Parse()

	specs := defaultSpecs
	if *peerCount > 0 {
		specs = makeScaleSpecs(*peerCount)
	}

	// 起前先 bind 探测一下端口可用（防 docker 网络复用之类的边缘情况；
	// 关掉后立刻被 WG bind 抢可能有 race window，但容器里只有我们一个进程要这些端口）。
	for _, s := range specs {
		l, err := net.ListenPacket("udp", net.JoinHostPort("0.0.0.0", strconv.Itoa(s.listenPort)))
		if err != nil {
			log.Fatalf("[%s] port %d not available: %v", s.name, s.listenPort, err)
		}
		l.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	var cleanups []func()
	for _, s := range specs {
		stop, err := startServer(ctx, s)
		if err != nil {
			log.Fatalf("startServer: %v", err)
		}
		cleanups = append(cleanups, stop)
	}

	log.Printf("wg-test-server ready (%d servers)", len(specs))

	// 信号退出。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("shutting down...")
	cancel()
	for _, c := range cleanups {
		c()
	}
}
