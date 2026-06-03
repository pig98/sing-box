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
	PrivateKey string     `json:"private_key"`
	Address    []string   `json:"address"`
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

type routeJSON struct {
	Final string `json:"final"`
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

func writeSingbox(out string, clientPrivB64 string, peers []peerSpec) error {
	peerObjs := make([]peerJSON, len(peers))
	for i, p := range peers {
		peerObjs[i] = peerJSON{
			PublicKey:                   p.PublicKeyB64,
			Address:                     "127.0.0.1",
			Port:                        9,
			AllowedIPs:                  []string{p.AllowedIP},
			PersistentKeepaliveInterval: p.Keepalive,
		}
	}
	cfg := configJSON{
		// info 级别——bench 需要 "sing-box started" 这行（INFO 级）作 ready 标记。
		// idle 状态 sing-box 启动后不打周期日志，CPU 开销可忽略。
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
		Route: routeJSON{Final: "direct"},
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

func main() {
	n := flag.Int("n", 100, "number of peers")
	seed := flag.String("seed", "bench", "seed for deterministic key derivation")
	keepalive := flag.Int("keepalive", 0, "persistent_keepalive_interval (s), 0 = disabled")
	format := flag.String("format", "singbox", "output format: singbox | wgquick")
	out := flag.String("out", "config.json", "output file path")
	flag.Parse()

	if *n < 1 || *n > 5_000_000 {
		fmt.Fprintf(os.Stderr, "n out of range: %d\n", *n)
		os.Exit(2)
	}

	clientPriv := privFromSeed(*seed+"-client", 0)
	clientPrivB64 := base64.StdEncoding.EncodeToString(clientPriv)
	peers := generatePeers(*seed, *n, *keepalive)

	var err error
	switch *format {
	case "singbox":
		err = writeSingbox(*out, clientPrivB64, peers)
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
	fmt.Fprintf(os.Stderr, "generated format=%s n=%d keepalive=%d → %s\n", *format, *n, *keepalive, *out)
}

