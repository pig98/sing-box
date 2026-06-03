// [nvpn-hotreload] B14j: UpdatePeers delta-only 路径单测。
// 这里直接测 diff 计算 + IPC 行生成，不起真 wireguard-go device。
package wireguard

import (
	"net/netip"
	"strings"
	"testing"
)

func mkPeer(pubHex, endpoint, psk string, keepalive uint16, allowedIPs ...string) peerConfig {
	p := peerConfig{
		publicKeyHex:    pubHex,
		preSharedKeyHex: psk,
		keepalive:       keepalive,
	}
	if endpoint != "" {
		p.endpoint = netip.MustParseAddrPort(endpoint)
	}
	for _, ip := range allowedIPs {
		p.allowedIPs = append(p.allowedIPs, netip.MustParsePrefix(ip))
	}
	return p
}

func TestDiffPeers_NoChange(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	b := mkPeer("bbbb", "2.2.2.2:2", "", 0, "10.1.0.0/24")
	d := diffPeers([]peerConfig{a, b}, []peerConfig{a, b})
	if len(d.added)+len(d.removed)+len(d.modified) != 0 {
		t.Fatalf("expected no diff, got %+v", d)
	}
}

func TestDiffPeers_AddOnly(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	b := mkPeer("bbbb", "2.2.2.2:2", "", 0, "10.1.0.0/24")
	d := diffPeers([]peerConfig{a}, []peerConfig{a, b})
	if len(d.added) != 1 || d.added[0].publicKeyHex != "bbbb" {
		t.Fatalf("expected 1 added (bbbb), got %+v", d)
	}
	if len(d.removed) != 0 || len(d.modified) != 0 {
		t.Fatalf("expected only added, got %+v", d)
	}
}

func TestDiffPeers_RemoveOnly(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	b := mkPeer("bbbb", "2.2.2.2:2", "", 0, "10.1.0.0/24")
	d := diffPeers([]peerConfig{a, b}, []peerConfig{a})
	if len(d.removed) != 1 || d.removed[0].publicKeyHex != "bbbb" {
		t.Fatalf("expected 1 removed (bbbb), got %+v", d)
	}
	if len(d.added) != 0 || len(d.modified) != 0 {
		t.Fatalf("expected only removed, got %+v", d)
	}
}

func TestDiffPeers_ModifyEndpoint(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	a2 := mkPeer("aaaa", "1.1.1.1:9999", "", 0, "10.0.0.0/24") // endpoint port 变
	d := diffPeers([]peerConfig{a}, []peerConfig{a2})
	if len(d.modified) != 1 {
		t.Fatalf("expected 1 modified, got %+v", d)
	}
	mod := d.modified[0]
	if mod.old.endpoint.Port() != 1 || mod.new.endpoint.Port() != 9999 {
		t.Fatalf("expected endpoint port 1→9999, got %v→%v", mod.old.endpoint, mod.new.endpoint)
	}
}

func TestDiffPeers_ModifyKeepalive(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	a2 := mkPeer("aaaa", "1.1.1.1:1", "", 25, "10.0.0.0/24")
	d := diffPeers([]peerConfig{a}, []peerConfig{a2})
	if len(d.modified) != 1 {
		t.Fatalf("expected 1 modified, got %+v", d)
	}
	if d.modified[0].new.keepalive != 25 {
		t.Fatalf("expected keepalive 25, got %d", d.modified[0].new.keepalive)
	}
}

func TestDiffPeers_AllowedIPsReorderSameSet_NoModify(t *testing.T) {
	// 同 set 不同顺序 → equalContent 走 prefixSliceEqualSet (set 比较) → 不算 modify
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24", "10.1.0.0/24")
	a2 := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.1.0.0/24", "10.0.0.0/24")
	d := diffPeers([]peerConfig{a}, []peerConfig{a2})
	if len(d.modified) != 0 {
		t.Fatalf("reorder allowed_ips should NOT be modified, got %+v", d)
	}
}

func TestDiffPeers_Combined(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	b := mkPeer("bbbb", "2.2.2.2:2", "", 0, "10.1.0.0/24")
	c := mkPeer("cccc", "3.3.3.3:3", "", 0, "10.2.0.0/24")
	a2 := mkPeer("aaaa", "1.1.1.1:9999", "", 0, "10.0.0.0/24") // a 改 endpoint
	d := mkPeer("dddd", "4.4.4.4:4", "", 0, "10.3.0.0/24")     // d 新加
	diff := diffPeers([]peerConfig{a, b, c}, []peerConfig{a2, b, d}) // c 删，d 加，a 改

	if len(diff.added) != 1 || diff.added[0].publicKeyHex != "dddd" {
		t.Fatalf("expected added=[dddd], got %+v", diff.added)
	}
	if len(diff.removed) != 1 || diff.removed[0].publicKeyHex != "cccc" {
		t.Fatalf("expected removed=[cccc], got %+v", diff.removed)
	}
	if len(diff.modified) != 1 || diff.modified[0].new.publicKeyHex != "aaaa" {
		t.Fatalf("expected modified=[aaaa], got %+v", diff.modified)
	}
}

func TestGenerateIpcLinesUpdate_OnlyEmitChangedFields(t *testing.T) {
	old := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	new := mkPeer("aaaa", "1.1.1.1:1", "", 25, "10.0.0.0/24") // 只 keepalive 变
	mod := peerModification{old: old, new: new}
	got := mod.generateIpcLinesUpdate()
	// 必须有 update_only=true + keepalive 行
	if !strings.Contains(got, "update_only=true") {
		t.Fatalf("missing update_only=true: %q", got)
	}
	if !strings.Contains(got, "persistent_keepalive_interval=25") {
		t.Fatalf("missing keepalive=25: %q", got)
	}
	// 不应该 emit 没变的 endpoint / allowed_ip
	if strings.Contains(got, "endpoint=") {
		t.Fatalf("should not emit endpoint when unchanged: %q", got)
	}
	if strings.Contains(got, "allowed_ip=") {
		t.Fatalf("should not emit allowed_ip when unchanged: %q", got)
	}
}

func TestGenerateIpcLinesUpdate_AllowedIPsChanged_EmitsReplace(t *testing.T) {
	old := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24")
	new := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/16") // 不同 prefix
	mod := peerModification{old: old, new: new}
	got := mod.generateIpcLinesUpdate()
	if !strings.Contains(got, "replace_allowed_ips=true") {
		t.Fatalf("expected replace_allowed_ips=true on allowed_ips change: %q", got)
	}
	if !strings.Contains(got, "allowed_ip=10.0.0.0/16") {
		t.Fatalf("expected new allowed_ip line: %q", got)
	}
}

func TestGenerateIpcLinesUpdate_EndpointChanged_NoUnnecessaryFields(t *testing.T) {
	old := mkPeer("aaaa", "1.1.1.1:1", "psk1", 25, "10.0.0.0/24")
	new := mkPeer("aaaa", "1.1.1.1:9999", "psk1", 25, "10.0.0.0/24") // 只 endpoint 变
	mod := peerModification{old: old, new: new}
	got := mod.generateIpcLinesUpdate()
	if !strings.Contains(got, "endpoint=1.1.1.1:9999") {
		t.Fatalf("expected new endpoint: %q", got)
	}
	if strings.Contains(got, "preshared_key=") {
		t.Fatalf("psk unchanged, should not emit: %q", got)
	}
	if strings.Contains(got, "persistent_keepalive_interval=") {
		t.Fatalf("keepalive unchanged, should not emit: %q", got)
	}
}

func TestGenerateIpcLinesUpdate_PSKClearing(t *testing.T) {
	old := mkPeer("aaaa", "1.1.1.1:1", "psk1", 0, "10.0.0.0/24")
	new := mkPeer("aaaa", "1.1.1.1:1", "", 0, "10.0.0.0/24") // 删 psk
	mod := peerModification{old: old, new: new}
	got := mod.generateIpcLinesUpdate()
	// 空字符串 preshared_key 给 wireguard-go 是"清掉 psk"
	if !strings.Contains(got, "preshared_key=\n") && !strings.HasSuffix(got, "preshared_key=") {
		t.Fatalf("expected preshared_key= (empty) to clear: %q", got)
	}
}

func TestEqualContent(t *testing.T) {
	a := mkPeer("aaaa", "1.1.1.1:1", "psk", 25, "10.0.0.0/24", "10.1.0.0/24")
	b := mkPeer("aaaa", "1.1.1.1:1", "psk", 25, "10.1.0.0/24", "10.0.0.0/24") // 只是 allowed_ips 顺序变
	if !a.equalContent(b) {
		t.Fatalf("allowed_ips reorder should not change equality")
	}

	c := mkPeer("aaaa", "1.1.1.1:1", "psk", 26, "10.0.0.0/24", "10.1.0.0/24") // keepalive 不同
	if a.equalContent(c) {
		t.Fatalf("keepalive change should break equality")
	}
}
