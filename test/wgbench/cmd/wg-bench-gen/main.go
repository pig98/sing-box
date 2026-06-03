// wg-bench-gen 生成用于 sing-box WG endpoint 规模测试的 config。
//
// 设计要点：
//   - peer 数 N 由 -n 控制
//   - 同 seed 派生出来的 keypair 完全确定，方便对比/复现
//   - peer.endpoint 指 127.0.0.1:9 (UDP discard) —— 没人响应，sing-box 不会主动握手
//     （sing-box WG peer 只在 outbound 流量命中其 allowed_ips 时才发起握手）
//   - 因此这个 benchmark 测的是「N peer 配置好之后 idle 状态的内存/CPU/启动时间」，
//     不是吞吐。吞吐要真握手 + 真数据，另一个测试做。
//   - -keepalive 用来生成"持久 keepalive"版的 config，给 hot-reload 测试用：
//     v1 (无 keepalive) → v2 (全部 25s keepalive)，UpdatePeers fast-path 路径，
//     测 N peer 规模下 reload 总耗时。
//
// 用法：
//   wg-bench-gen -n 10000 -seed bench -out /tmp/v1.json
//   wg-bench-gen -n 10000 -seed bench -keepalive 25 -out /tmp/v2.json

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

func main() {
	n := flag.Int("n", 100, "number of peers")
	seed := flag.String("seed", "bench", "seed for deterministic key derivation")
	keepalive := flag.Int("keepalive", 0, "persistent_keepalive_interval (s), 0 = disabled")
	out := flag.String("out", "config.json", "output file path")
	flag.Parse()

	if *n < 1 || *n > 5_000_000 {
		fmt.Fprintf(os.Stderr, "n out of range: %d\n", *n)
		os.Exit(2)
	}

	clientPriv := privFromSeed(*seed+"-client", 0)

	peers := make([]peerJSON, *n)
	for i := 0; i < *n; i++ {
		remotePriv := privFromSeed(*seed+"-remote", i)
		remotePub := pubFromPriv(remotePriv)
		// allowed_ips 每 peer 一个 /32，从 10.0.0.0 起递增（10.0.0.0..10.255.255.255
		// 共 16M 个 /32，够 5w peer 用）
		ip := fmt.Sprintf("10.%d.%d.%d/32", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
		peers[i] = peerJSON{
			PublicKey:                   base64.StdEncoding.EncodeToString(remotePub),
			Address:                     "127.0.0.1",
			Port:                        9, // UDP discard，没人响应 → sing-box 不会自动 retry storm
			AllowedIPs:                  []string{ip},
			PersistentKeepaliveInterval: *keepalive,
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
			PrivateKey: base64.StdEncoding.EncodeToString(clientPriv),
			// 10.0.0.0/8 包含所有 peer 的 /32，避免 device 拒绝
			Address: []string{"10.255.255.254/8"},
			Peers:   peers,
		}},
		Route: routeJSON{Final: "direct"},
	}

	f, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open %s: %v\n", *out, err)
		os.Exit(1)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "encode: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "generated n=%d keepalive=%d → %s\n", *n, *keepalive, *out)
}
