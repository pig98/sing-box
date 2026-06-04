// Reserved + hot-reload regression tests.
//
// Covers the interaction between UpdatePeers' delta-only path and the
// reserved-routing fields:
//
//  1. diffPeers must classify a peer whose only change is reserved as
//     "modified" (not "no-op"), so the bind-side reservedForEndpoint map
//     gets re-registered.
//  2. generateIpcLinesUpdate must NOT emit reserved on the IPC wire —
//     reserved is tracked out-of-band in bind.reservedForEndpoint, never via
//     wireguard-go's peer-IPC.
//  3. equalContent must compare reserved as part of identity so any flip
//     surfaces as modified.
package wireguard

import (
	"strings"
	"testing"
)

// mkPeerReserved builds a peerConfig like mkPeer but with a reserved triple.
// Lives next to mkPeer in endpoint_diff_test.go which is in the same package.
func mkPeerReserved(pubHex, endpoint, psk string, keepalive uint16, reserved [3]uint8, allowedIPs ...string) peerConfig {
	p := mkPeer(pubHex, endpoint, psk, keepalive, allowedIPs...)
	p.reserved = reserved
	return p
}

func TestDiffPeers_ReservedChanged(t *testing.T) {
	// same pubkey, endpoint, allowed_ips — only reserved differs.
	a := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0, 0, 1}, "10.0.0.0/24")
	a2 := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0, 0, 2}, "10.0.0.0/24")

	d := diffPeers([]peerConfig{a}, []peerConfig{a2})
	if len(d.modified) != 1 {
		t.Fatalf("expected 1 modified, got %+v", d)
	}
	mod := d.modified[0]
	if mod.old.reserved != ([3]uint8{0, 0, 1}) || mod.new.reserved != ([3]uint8{0, 0, 2}) {
		t.Fatalf("reserved diff lost: old=%v new=%v", mod.old.reserved, mod.new.reserved)
	}
	if len(d.added) != 0 || len(d.removed) != 0 {
		t.Fatalf("expected only modified, got %+v", d)
	}
}

func TestDiffPeers_ReservedSame_NoDiff(t *testing.T) {
	a := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0xAA, 0xBB, 0xCC}, "10.0.0.0/24")
	d := diffPeers([]peerConfig{a}, []peerConfig{a})
	if len(d.added)+len(d.removed)+len(d.modified) != 0 {
		t.Fatalf("expected no diff, got %+v", d)
	}
}

func TestDiffPeers_ReservedZeroToNonZero(t *testing.T) {
	// Boundary: peer joins with no reserved, gets one assigned via reload.
	// Should land in modified so the bind map gets the new entry.
	a := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{}, "10.0.0.0/24")
	a2 := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0xFF, 0xFF, 0xFF}, "10.0.0.0/24")
	d := diffPeers([]peerConfig{a}, []peerConfig{a2})
	if len(d.modified) != 1 {
		t.Fatalf("expected 1 modified (zero→nonzero), got %+v", d)
	}
}

func TestDiffPeers_ReservedNonZeroToZero(t *testing.T) {
	// Boundary: peer's reserved is cleared via reload — also modified, so
	// the bind map entry gets cleared too (the UpdatePeers branch that
	// detects old!=0 && new==0 needs this to fire).
	a := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{1, 2, 3}, "10.0.0.0/24")
	a2 := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{}, "10.0.0.0/24")
	d := diffPeers([]peerConfig{a}, []peerConfig{a2})
	if len(d.modified) != 1 {
		t.Fatalf("expected 1 modified (nonzero→zero), got %+v", d)
	}
}

func TestPeerConfig_EqualContent_ReservedIsPartOfIdentity(t *testing.T) {
	// equalContent powers the no-op shortcut. If it ignores reserved, a
	// reserved-only change would be silently dropped during reload.
	a := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0, 0, 1}, "10.0.0.0/24")
	b := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0, 0, 2}, "10.0.0.0/24")
	if a.equalContent(b) {
		t.Fatal("equalContent must return false when reserved differs")
	}
	// same reserved → should still equal.
	c := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0, 0, 1}, "10.0.0.0/24")
	if !a.equalContent(c) {
		t.Fatal("equalContent must return true when reserved matches")
	}
}

func TestGenerateIpcLinesUpdate_ReservedNotInIPC(t *testing.T) {
	// Reserved must NEVER be emitted on the wireguard-go peer IPC wire.
	// wg-go doesn't know about reserved at all; it's tracked separately on
	// bind.reservedForEndpoint. Putting it on the IPC would either be a
	// silent no-op (best case) or cause an unknown-field error (worst).
	old := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0, 0, 1}, "10.0.0.0/24")
	new := mkPeerReserved("aaaa", "1.1.1.1:1", "", 0, [3]uint8{0xFF, 0xFF, 0xFF}, "10.0.0.0/24")
	mod := peerModification{old: old, new: new}
	ipc := mod.generateIpcLinesUpdate()

	if strings.Contains(strings.ToLower(ipc), "reserved") {
		t.Fatalf("IPC must not contain 'reserved', got:\n%s", ipc)
	}
	// And since the only diff IS reserved, the IPC should be just the
	// pubkey + update_only header — no field lines at all.
	for _, badField := range []string{"endpoint=", "preshared_key=", "persistent_keepalive_interval=", "replace_allowed_ips=", "allowed_ip="} {
		if strings.Contains(ipc, badField) {
			t.Errorf("reserved-only diff emitted unrelated IPC field %q in:\n%s", badField, ipc)
		}
	}
}
