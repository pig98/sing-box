// Reserved + UpdatePeers bind-side regression tests.
//
// Mock conn.Bind records SetReservedForEndpoint / RemoveReservedForEndpoint
// (the latter only via ClientBind type-assert in the implementation) and we
// hand-build peerDiffResult values to exercise every branch of
// applyReservedDiffToBind.
//
// Why this exists: the production bug found by test/reserved/T_RR_6 was that
// the modified-peer reserved update only fired on *ClientBind; StdNetBind
// (the default for server inbound and most client outbound) was silently
// skipped. These tests pin the contract so a future refactor can't re-break
// it without a unit failure.
package wireguard

import (
	"net/netip"
	"testing"

	"github.com/sagernet/wireguard-go/conn"
)

// recordingBind is a no-op conn.Bind that records SetReservedForEndpoint
// calls. It deliberately is NOT a *ClientBind so the ClientBind-only branches
// of applyReservedDiffToBind don't fire — that's how we test the "generic
// Bind / StdNetBind" path.
type recordingBind struct {
	sets []reservedCall
}

type reservedCall struct {
	dst      netip.AddrPort
	reserved [3]byte
}

func (r *recordingBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) { return nil, 0, nil }
func (r *recordingBind) Close() error                                    { return nil }
func (r *recordingBind) SetMark(uint32) error                            { return nil }
func (r *recordingBind) Send([][]byte, conn.Endpoint, int) error         { return nil }
func (r *recordingBind) ParseEndpoint(string) (conn.Endpoint, error)     { return nil, nil }
func (r *recordingBind) BatchSize() int                                  { return 1 }
func (r *recordingBind) SetReservedForEndpoint(dst netip.AddrPort, res [3]byte) {
	r.sets = append(r.sets, reservedCall{dst: dst, reserved: res})
}

func mkPeerEP(pubHex, endpoint string, reserved [3]uint8) peerConfig {
	p := mkPeer(pubHex, endpoint, "", 0, "10.0.0.0/24")
	p.reserved = reserved
	return p
}

func TestApplyReservedDiffToBind_AddedSetsReserved(t *testing.T) {
	bind := &recordingBind{}
	added := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{0, 0, 1})
	diff := peerDiffResult{added: []peerConfig{added}}

	applyReservedDiffToBind(bind, diff)

	if len(bind.sets) != 1 {
		t.Fatalf("expected 1 Set, got %d: %+v", len(bind.sets), bind.sets)
	}
	if bind.sets[0].dst != added.endpoint || bind.sets[0].reserved != [3]byte{0, 0, 1} {
		t.Errorf("Set mismatch: %+v", bind.sets[0])
	}
}

func TestApplyReservedDiffToBind_AddedZeroReservedSkipped(t *testing.T) {
	// peers without reserved don't need a map entry; skip the call so we
	// don't pollute the map with default-zero entries.
	bind := &recordingBind{}
	added := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{})
	diff := peerDiffResult{added: []peerConfig{added}}

	applyReservedDiffToBind(bind, diff)

	if len(bind.sets) != 0 {
		t.Fatalf("zero reserved must not call Set, got %+v", bind.sets)
	}
}

// TestApplyReservedDiffToBind_ModifiedSetsReservedOnGenericBind is THE
// regression for the production bug discovered by test/reserved/T_RR_6:
// modified peers' reserved was only re-registered when bind was *ClientBind,
// so StdNetBind (the default for both server and client when DefaultDialer is
// used) silently kept the stale reserved value across reload.
func TestApplyReservedDiffToBind_ModifiedSetsReservedOnGenericBind(t *testing.T) {
	bind := &recordingBind{} // explicitly NOT a *ClientBind
	old := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{0, 0, 1})
	new := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{0, 0, 9})
	diff := peerDiffResult{modified: []peerModification{{old: old, new: new}}}

	applyReservedDiffToBind(bind, diff)

	if len(bind.sets) != 1 {
		t.Fatalf("expected 1 Set for modified-peer reserved change, got %d", len(bind.sets))
	}
	if bind.sets[0].dst != new.endpoint || bind.sets[0].reserved != [3]byte{0, 0, 9} {
		t.Errorf("Set mismatch: %+v want dst=%v reserved={0,0,9}", bind.sets[0], new.endpoint)
	}
}

func TestApplyReservedDiffToBind_ModifiedClearedSkipsSet(t *testing.T) {
	// reserved was non-zero, now zero. Don't call Set (would overwrite a
	// stale entry with zeros which is itself a no-op + lookup hit, polluting
	// the map). The cleanup path is ClientBind-specific (Remove); for
	// generic Bind the stale entry leaks (see task #195).
	bind := &recordingBind{}
	old := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{0, 0, 1})
	new := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{})
	diff := peerDiffResult{modified: []peerModification{{old: old, new: new}}}

	applyReservedDiffToBind(bind, diff)

	if len(bind.sets) != 0 {
		t.Fatalf("modified→zero must not call Set on generic bind, got %+v", bind.sets)
	}
}

func TestApplyReservedDiffToBind_NoOpForRemovedOnGenericBind(t *testing.T) {
	// Removed peers don't get cleaned up on generic Bind because Remove isn't
	// in the conn.Bind interface. Document the contract (this is the leak
	// tracked in task #195). The test confirms we don't accidentally call
	// SetReservedForEndpoint for removed peers (which would be a different
	// bug — re-adding the entry).
	bind := &recordingBind{}
	removed := mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{0, 0, 1})
	diff := peerDiffResult{removed: []peerConfig{removed}}

	applyReservedDiffToBind(bind, diff)

	if len(bind.sets) != 0 {
		t.Fatalf("removed peer must not trigger Set on generic bind, got %+v", bind.sets)
	}
}

func TestApplyReservedDiffToBind_NilBindNoCrash(t *testing.T) {
	// e.bind can be nil if applyReservedDiffToBind ever runs before Start
	// (defensive — UpdatePeers checks e.device != nil first, but the helper
	// is now public-ish so we guard).
	diff := peerDiffResult{
		added:    []peerConfig{mkPeerEP("aaaa", "1.1.1.1:1", [3]uint8{0, 0, 1})},
		modified: []peerModification{{old: mkPeerEP("bbbb", "2.2.2.2:2", [3]uint8{0, 0, 2}), new: mkPeerEP("bbbb", "2.2.2.2:2", [3]uint8{0, 0, 3})}},
	}
	applyReservedDiffToBind(nil, diff) // must not panic
}
