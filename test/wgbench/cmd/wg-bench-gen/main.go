// wg-bench-gen 生成用于 WG endpoint 规模测试的 config。
//
// 两种输出格式（-format）：
//   - singbox（默认）：sing-box JSON config
//   - wgquick：标准 wg-quick / wg setconf 格式（[Interface] + [Peer]...）
//
// 设计要点：
//   - peer 数 N 由 -n 控制
//   - 同 seed 派生出来的 keypair 完全确定，方便对比/复现；sing-box bench 跟
//     kernel WG bench 用相同 seed 跑相同 N 时，peer 集合完全一致
//   - peer.endpoint 指 127.0.0.1:9 (UDP discard) —— 没人响应，不会真握手
//   - -keepalive 用来生成"持久 keepalive"版的 config，给 hot-reload 测试用：
//     v1 (无 keepalive) → v2 (全部 25s keepalive)
//
// 用法：
//   wg-bench-gen -format singbox  -n 10000 -seed bench -out /tmp/v1.json
//   wg-bench-gen -format wgquick  -n 10000 -seed kernel -out /tmp/v1.conf
//   wg-bench-gen -format wgquick  -n 10000 -seed kernel -keepalive 25 -out /tmp/v2.conf

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/crypto/curve25519"
)

// privFromSeed 用 seed+idx 派生一个 32 字节 curve25519 私钥（已 clamp）。
// 重跑结果完全一致。
func privFromSeed(seed string, idx int) []byte {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", seed, idx)))
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	return h[:]
}

func pubFromPriv(priv []byte) []byte {
	pub, err := curve25519.X25519(priv, curve25519.Basepoint)
	if err != nil {
		panic(err)
	}
	return pub
}

type peerJSON struct {
	PublicKey                   string   `json:"public_key"`
	Address                     string   `json:"address"`
	Port                        int      `json:"port"`
	AllowedIPs                  []string `json:"allowed_ips"`
	PersistentKeepaliveInterval int      `json:"persistent_keepalive_interval,omitempty"`
}

type endpointJSON struct {
	Type       string     `json:"type"`
	Tag        string     `json:"tag"`
	System     bool       `json:"system"`
	Name       string     `json:"name,omitempty"`
	PrivateKey string     `json:"private_key"`
	Address    []string   `json:"address"`
	MTU        int        `json:"mtu,omitempty"`
	Peers      []peerJSON `json:"peers"`
}

type outboundJSON struct {
	Type string `json:"type"`
	Tag  string `json:"tag"`
}

type inboundJSON struct {
	Type       string `json:"type"`
	Tag        string `json:"tag"`
	Listen     string `json:"listen"`
	ListenPort int    `json:"listen_port"`
}

type logJSON struct {
	Level     string `json:"level"`
	Timestamp bool   `json:"timestamp"`
}

type routeRuleJSON struct {
	IPCidr   []string `json:"ip_cidr"`
	Outbound string   `json:"outbound"`
}

type routeJSON struct {
	Final string          `json:"final"`
	Rules []routeRuleJSON `json:"rules,omitempty"`
}

type configJSON struct {
	Log       logJSON        `json:"log"`
	Inbounds  []inboundJSON  `json:"inbounds"`
	Outbounds []outboundJSON `json:"outbounds"`
	Endpoints []endpointJSON `json:"endpoints"`
	Route     routeJSON      `json:"route"`
}

// peerSpec 为两个格式共用的中间表示。
type peerSpec struct {
	PublicKeyB64 string
	AllowedIP    string
	Endpoint     string // host:port
	Keepalive    int
}

func generatePeers(seed string, n, keepalive int) []peerSpec {
	specs := make([]peerSpec, n)
	for i := 0; i < n; i++ {
		remotePriv := privFromSeed(seed+"-remote", i)
		remotePub := pubFromPriv(remotePriv)
		specs[i] = peerSpec{
			PublicKeyB64: base64.StdEncoding.EncodeToString(remotePub),
			AllowedIP:    fmt.Sprintf("10.%d.%d.%d/32", (i>>16)&0xff, (i>>8)&0xff, i&0xff),
			Endpoint:     "127.0.0.1:9", // UDP discard
			Keepalive:    keepalive,
		}
	}
	return specs
}

func writeSingbox(out string, clientPrivB64 string, peers []peerSpec, scaleMode bool) error {
	peerObjs := make([]peerJSON, len(peers))
	for i, p := range peers {
		// 默认 dummy peer endpoint = 127.0.0.1:9（UDP discard）
		addr, port := "127.0.0.1", 9
		// scale mode 下 active peer 的 endpoint 已经在 peerSpec.Endpoint 里
		if p.Endpoint != "127.0.0.1:9" && p.Endpoint != "" {
			// "host:port" 拆出来
			for j := len(p.Endpoint) - 1; j >= 0; j-- {
				if p.Endpoint[j] == ':' {
					addr = p.Endpoint[:j]
					portN, _ := strconv.Atoi(p.Endpoint[j+1:])
					port = portN
					break
				}
			}
		}
		peerObjs[i] = peerJSON{
			PublicKey:                   p.PublicKeyB64,
			Address:                     addr,
			Port:                        port,
			AllowedIPs:                  []string{p.AllowedIP},
			PersistentKeepaliveInterval: p.Keepalive,
		}
	}
	route := routeJSON{Final: "direct"}
	if scaleMode {
		// 把发到 10.100.0.0/16 的流量（curl → server-K 的 inner IP）路由到 wg-bench endpoint
		route.Rules = []routeRuleJSON{
			{IPCidr: []string{"10.100.0.0/16"}, Outbound: "wg-bench"},
		}
	}
	cfg := configJSON{
		// info 级别——bench 需要 "sing-box started" 这行（INFO 级）作 ready 标记。
		Log: logJSON{Level: "info", Timestamp: true},
		Inbounds: []inboundJSON{
			{Type: "mixed", Tag: "in", Listen: "127.0.0.1", ListenPort: 7890},
		},
		Outbounds: []outboundJSON{
			{Type: "direct", Tag: "direct"},
		},
		Endpoints: []endpointJSON{{
			Type:       "wireguard",
			Tag:        "wg-bench",
			System:     false,
			PrivateKey: clientPrivB64,
			Address:    []string{"10.255.255.254/8"},
			Peers:      peerObjs,
		}},
		Route: route,
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(cfg)
}

// writeEndpointsSingbox 生成 endpoint-scale 模式的 config：N 个 endpoint，每个 1 dummy peer。
//
// 每个 endpoint:
//   - 独立 private_key（sha256("ep-{seed}-{idx}-priv") 派生）
//   - tag = wg-{idx:06d}（保证字符串有序、好定位）
//   - 共享 inner address 10.255.255.254/8（每个 endpoint 有自己独立的 gVisor stack，
//     address 不冲突）
//   - 1 个 dummy peer：pubkey 派生，endpoint=127.0.0.1:9 (UDP discard)，
//     allowed_ips=10.{idx_high}.{idx_low}.0/24（每个 endpoint 内部唯一即可，跨 endpoint 不冲突，
//     因为各自 gVisor stack 独立）
//   - keepalive 由 -keepalive 控制
//   - mtu 由 -endpoint-mtu 控制（0 = 不写 mtu 字段，sing-box 默认 1408）
//   - system: true 时给每个 endpoint name=wgb{idx} 避免 TUN 名冲突（Linux 限制 15 字符）
//
// 没 route.rules（这个 bench 不测路由）。
// [nvpn-hotreload endpoint-scale bench]
func writeEndpointsSingbox(out string, n int, seed string, keepalive, endpointMTU int, system bool) error {
	endpoints := make([]endpointJSON, n)
	for i := 0; i < n; i++ {
		priv := privFromSeed(seed+"-ep-priv", i)
		remotePriv := privFromSeed(seed+"-ep-remote", i)
		remotePub := pubFromPriv(remotePriv)
		allowedIP := fmt.Sprintf("10.%d.%d.0/24", (i>>8)&0xff, i&0xff)
		// system=true 下每个 TUN device 是 OS 实体，需要唯一 IP；gVisor 下共享 10.255.255.254/8
		// 即可（每个 stack 私有，OS 不感知）。
		var addr string
		if system {
			// 唯一 /32：10.X.Y.Z/32 from idx
			addr = fmt.Sprintf("10.%d.%d.%d/32", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
		} else {
			addr = "10.255.255.254/8"
		}
		ep := endpointJSON{
			Type:       "wireguard",
			Tag:        fmt.Sprintf("wg-%06d", i),
			System:     system,
			PrivateKey: base64.StdEncoding.EncodeToString(priv),
			Address:    []string{addr},
			MTU:        endpointMTU,
			Peers: []peerJSON{{
				PublicKey:                   base64.StdEncoding.EncodeToString(remotePub),
				Address:                     "127.0.0.1",
				Port:                        9, // UDP discard
				AllowedIPs:                  []string{allowedIP},
				PersistentKeepaliveInterval: keepalive,
			}},
		}
		if system {
			// Linux TUN 名字最多 15 字符，wgb{idx} 最长 wgb999999 = 9 字符，安全
			ep.Name = fmt.Sprintf("wgb%d", i)
		}
		endpoints[i] = ep
	}
	cfg := configJSON{
		Log: logJSON{Level: "info", Timestamp: true},
		Inbounds: []inboundJSON{
			{Type: "mixed", Tag: "in", Listen: "127.0.0.1", ListenPort: 7890},
		},
		Outbounds: []outboundJSON{
			{Type: "direct", Tag: "direct"},
		},
		Endpoints: endpoints,
		Route:     routeJSON{Final: "direct"},
	}
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(cfg)
}

func writeWGQuick(out string, clientPrivB64 string, peers []peerSpec) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	// 注意：`wg setconf` 不识别 [Interface] 段里 Address 字段（那是 wg-quick 的扩展），
	// 但识别 PrivateKey / ListenPort。地址要单独用 `ip address add` 配。
	fmt.Fprintf(f, "[Interface]\n")
	fmt.Fprintf(f, "PrivateKey = %s\n", clientPrivB64)
	fmt.Fprintf(f, "ListenPort = 51820\n")
	for _, p := range peers {
		fmt.Fprintf(f, "\n[Peer]\n")
		fmt.Fprintf(f, "PublicKey = %s\n", p.PublicKeyB64)
		fmt.Fprintf(f, "Endpoint = %s\n", p.Endpoint)
		fmt.Fprintf(f, "AllowedIPs = %s\n", p.AllowedIP)
		if p.Keepalive > 0 {
			fmt.Fprintf(f, "PersistentKeepalive = %d\n", p.Keepalive)
		}
	}
	return nil
}

// scaleClientPriv 跟 wg-test-server 用同一份派生（"wg-scale-client-0"），保证 server 端
// allowed peer pubkey 跟我们这边 client identity 对得上。
// [nvpn-hotreload scale-traffic bench]
func scaleClientPriv() []byte {
	h := sha256.Sum256([]byte("wg-scale-client-0"))
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	return h[:]
}

// scaleServerPub 跟 wg-test-server 的 scalePrivFromIdx 派生一致。
// idx ∈ [0, K) 对应 server-idx 的 pubkey。
// [nvpn-hotreload scale-traffic bench]
func scaleServerPub(idx int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("wg-scale-server-%d", idx)))
	h[0] &= 248
	h[31] &= 127
	h[31] |= 64
	return base64.StdEncoding.EncodeToString(pubFromPriv(h[:]))
}

func main() {
	n := flag.Int("n", 100, "number of peers (single-endpoint mode) — ignored when -endpoints > 0")
	seed := flag.String("seed", "bench", "seed for deterministic key derivation")
	keepalive := flag.Int("keepalive", 0, "persistent_keepalive_interval (s), 0 = disabled")
	format := flag.String("format", "singbox", "output format: singbox | wgquick")
	out := flag.String("out", "config.json", "output file path")
	activePeers := flag.Int("active-peers", 0,
		"scale-traffic mode: first K peers use real server keys (must match wg-test-server -peer-count K), get real endpoint=127.0.0.1:(51901+idx) + allowed_ips=10.100.idx.0/24 + route rule 10.100.0.0/16→wg endpoint; remaining N-K peers are dummies")
	keepaliveActive := flag.Int("keepalive-active", -1,
		"scale-traffic mode: keepalive override for the first K active peers; -1 = use -keepalive value")
	endpoints := flag.Int("endpoints", 0,
		"endpoint-scale mode: generate N WireGuard endpoints, each with its own private_key + 1 dummy peer. 0 = disabled (use single-endpoint -n mode)")
	endpointMTU := flag.Int("endpoint-mtu", 0,
		"endpoint-scale mode: per-endpoint MTU (0 = default). Use a non-zero value in v2 to trigger Endpoint.Create per endpoint on reload (testing modify path)")
	endpointSystem := flag.Bool("endpoint-system", false,
		"endpoint-scale mode: set system=true on each endpoint (real OS TUN device, requires NET_ADMIN + sing-box built WITHOUT with_gvisor)")
	flag.Parse()

	// 互斥：-endpoints 跟 -n 不能同时用
	if *endpoints > 0 {
		if *activePeers > 0 {
			fmt.Fprintln(os.Stderr, "-endpoints mode does not support -active-peers (only dummy peers)")
			os.Exit(2)
		}
		if *endpoints > 5_000_000 {
			fmt.Fprintf(os.Stderr, "endpoints out of range: %d\n", *endpoints)
			os.Exit(2)
		}
		if err := writeEndpointsSingbox(*out, *endpoints, *seed, *keepalive, *endpointMTU, *endpointSystem); err != nil {
			fmt.Fprintf(os.Stderr, "write %s: %v\n", *out, err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "generated mode=endpoints n=%d keepalive=%d mtu=%d system=%v → %s\n",
			*endpoints, *keepalive, *endpointMTU, *endpointSystem, *out)
		return
	}

	if *n < 1 || *n > 5_000_000 {
		fmt.Fprintf(os.Stderr, "n out of range: %d\n", *n)
		os.Exit(2)
	}
	if *activePeers < 0 || *activePeers > *n {
		fmt.Fprintf(os.Stderr, "active-peers out of range: %d (must be 0..%d)\n", *activePeers, *n)
		os.Exit(2)
	}

	// scale 模式 client 用固定派生 priv；非 scale 模式（active-peers=0）保持原 seed 派生
	var clientPriv []byte
	if *activePeers > 0 {
		clientPriv = scaleClientPriv()
	} else {
		clientPriv = privFromSeed(*seed+"-client", 0)
	}
	clientPrivB64 := base64.StdEncoding.EncodeToString(clientPriv)
	peers := generatePeers(*seed, *n, *keepalive)

	// 重写前 K 个 peer 为 active（指向真 server）
	kaActive := *keepalive
	if *keepaliveActive >= 0 {
		kaActive = *keepaliveActive
	}
	for i := 0; i < *activePeers; i++ {
		peers[i].PublicKeyB64 = scaleServerPub(i)
		peers[i].Endpoint = fmt.Sprintf("127.0.0.1:%d", 51901+i)
		peers[i].AllowedIP = fmt.Sprintf("10.100.%d.0/24", i)
		peers[i].Keepalive = kaActive
	}

	var err error
	switch *format {
	case "singbox":
		err = writeSingbox(*out, clientPrivB64, peers, *activePeers > 0)
	case "wgquick":
		err = writeWGQuick(*out, clientPrivB64, peers)
	default:
		fmt.Fprintf(os.Stderr, "unknown format: %s (want singbox|wgquick)\n", *format)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", *out, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "generated format=%s n=%d active=%d keepalive=%d → %s\n",
		*format, *n, *activePeers, *keepalive, *out)
}

