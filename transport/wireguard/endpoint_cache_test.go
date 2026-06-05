// Endpoint cache load/save tests. Covers the on-disk format, atomic-write
// semantics, error paths (missing / corrupted / unsupported-version), and
// round-trip stability.
package wireguard

import (
	"encoding/base64"
	"encoding/hex"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pk builds a hex-encoded NoisePublicKey from a 32-byte fill byte. Lets each
// test name its peers without copy-pasting 64 hex chars.
func pk(b byte) string {
	pkBytes := make([]byte, 32)
	for i := range pkBytes {
		pkBytes[i] = b
	}
	return hex.EncodeToString(pkBytes)
}

func ap(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

func TestEndpointCache_SaveLoad_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "endpoint-cache.json")

	snapshot := map[string]CachedPeerEndpoint{
		pk(0x01): {Endpoint: ap("1.2.3.4:51820"), LastSeen: time.Now().Truncate(time.Second)},
		pk(0x02): {Endpoint: ap("[2001:db8::1]:51820"), LastSeen: time.Now().Truncate(time.Second)},
	}
	if err := SaveEndpointCache(path, snapshot); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := LoadEndpointCache(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(loaded))
	}
	for k, want := range snapshot {
		got, ok := loaded[k]
		if !ok {
			t.Errorf("missing key %s", k)
			continue
		}
		if got.Endpoint != want.Endpoint {
			t.Errorf("key %s endpoint: got %v want %v", k, got.Endpoint, want.Endpoint)
		}
		// LastSeen is preserved at second granularity through JSON RFC3339.
		if !got.LastSeen.Equal(want.LastSeen) {
			t.Errorf("key %s last_seen: got %v want %v", k, got.LastSeen, want.LastSeen)
		}
	}
}

func TestEndpointCache_LoadMissingFile_NoError(t *testing.T) {
	// First-run path: file doesn't exist yet. Must return (nil, nil), NOT an
	// error — otherwise startup would warn about a normal condition.
	dir := t.TempDir()
	loaded, err := LoadEndpointCache(filepath.Join(dir, "nope.json"))
	if err != nil {
		t.Fatalf("expected nil err on missing file, got %v", err)
	}
	if loaded != nil {
		t.Errorf("expected nil map, got %v", loaded)
	}
}

func TestEndpointCache_LoadCorruptedFile_Error(t *testing.T) {
	// Random bytes — JSON parse fails. We MUST return error so caller logs
	// + skips restore (not silently treat as empty cache, which could mask
	// disk corruption).
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEndpointCache(path); err == nil {
		t.Fatal("expected error from corrupted JSON, got nil")
	}
}

func TestEndpointCache_LoadUnsupportedVersion_Error(t *testing.T) {
	// File written by a NEWER sing-box that bumped the format. Refuse to
	// load so the new fields we don't know about aren't silently dropped on
	// next save.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	if err := os.WriteFile(path, []byte(`{"version": 999, "peers": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEndpointCache(path); err == nil {
		t.Fatal("expected error from version=999, got nil")
	}
}

func TestEndpointCache_LoadMalformedEntries_DropsBadOnesOnly(t *testing.T) {
	// A file with a mix of valid and bad entries: bad pubkey, bad endpoint.
	// Loader keeps the valid ones, silently skips the bad — letting a
	// partially-corrupted file remain mostly useful.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	goodPK := base64.StdEncoding.EncodeToString(make([]byte, 32))
	content := `{
        "version": 1,
        "saved_at": "2026-06-05T00:00:00Z",
        "peers": [
            {"public_key": "` + goodPK + `", "endpoint": "1.2.3.4:51820"},
            {"public_key": "not-base64-pubkey", "endpoint": "1.2.3.4:51820"},
            {"public_key": "` + goodPK + `", "endpoint": "garbage-endpoint"}
        ]
    }`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEndpointCache(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected 1 valid entry, got %d", len(loaded))
	}
}

func TestEndpointCache_SaveAtomicReplace(t *testing.T) {
	// Two consecutive saves to the same path: the second must wholly
	// replace the first (no stale fragments, no partial overlap). We check
	// this by ensuring after save #2 the file contains ONLY peer #2's data.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")

	first := map[string]CachedPeerEndpoint{pk(0x01): {Endpoint: ap("1.1.1.1:51820"), LastSeen: time.Now()}}
	if err := SaveEndpointCache(path, first); err != nil {
		t.Fatal(err)
	}
	second := map[string]CachedPeerEndpoint{pk(0x02): {Endpoint: ap("2.2.2.2:51820"), LastSeen: time.Now()}}
	if err := SaveEndpointCache(path, second); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEndpointCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasFirst := loaded[pk(0x01)]; hasFirst {
		t.Errorf("first-save key leaked into second-save file")
	}
	if _, hasSecond := loaded[pk(0x02)]; !hasSecond {
		t.Errorf("second-save key missing after replace")
	}
}

func TestEndpointCache_SaveAtomicNoLeftoverTempFile(t *testing.T) {
	// After a successful save, the temp file (named .endpoint-cache-*.tmp)
	// MUST not linger in the cache directory — otherwise repeated saves
	// would accumulate cruft indefinitely.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	snapshot := map[string]CachedPeerEndpoint{pk(0x03): {Endpoint: ap("3.3.3.3:51820"), LastSeen: time.Now()}}
	if err := SaveEndpointCache(path, snapshot); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".endpoint-cache-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestEndpointCache_SaveEmpty_StillValidFile(t *testing.T) {
	// Saving an empty snapshot (e.g. brand-new server with no peer state
	// yet) must produce a parseable file. Load then verifies it round-trips
	// to an empty map.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	if err := SaveEndpointCache(path, map[string]CachedPeerEndpoint{}); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEndpointCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 0 {
		t.Errorf("expected empty map, got %d entries", len(loaded))
	}
}

func TestEndpointCache_SaveDeterministic_Ordering(t *testing.T) {
	// Stable sort by pubkey is part of the contract — two saves of the same
	// snapshot must produce byte-identical files. Useful for snapshot diffs
	// and for keeping unit tests reproducible.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	snapshot := map[string]CachedPeerEndpoint{
		pk(0x09): {Endpoint: ap("9.9.9.9:51820"), LastSeen: time.Unix(1, 0).UTC()},
		pk(0x05): {Endpoint: ap("5.5.5.5:51820"), LastSeen: time.Unix(1, 0).UTC()},
		pk(0x07): {Endpoint: ap("7.7.7.7:51820"), LastSeen: time.Unix(1, 0).UTC()},
	}
	if err := SaveEndpointCache(path, snapshot); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	// Save snapshot will differ by saved_at — to compare ordering substring,
	// just look at sequence of base64 pubkeys in output and verify ascending.
	content := string(first)
	pkOrder := []string{
		base64.StdEncoding.EncodeToString(append(make([]byte, 32))),
	}
	_ = pkOrder
	idx05 := strings.Index(content, base64.StdEncoding.EncodeToString(repeatedByte(0x05, 32)))
	idx07 := strings.Index(content, base64.StdEncoding.EncodeToString(repeatedByte(0x07, 32)))
	idx09 := strings.Index(content, base64.StdEncoding.EncodeToString(repeatedByte(0x09, 32)))
	if !(idx05 < idx07 && idx07 < idx09) {
		t.Errorf("entries not sorted by pubkey: 0x05@%d 0x07@%d 0x09@%d", idx05, idx07, idx09)
	}
}

func TestEndpointCache_SaveDropsInvalidEntries(t *testing.T) {
	// In-memory snapshot may contain malformed keys or zero endpoints (e.g.
	// race between collectEndpointSnapshot and a peer disconnect). Save
	// should silently drop those and write the rest — never produce a file
	// with garbage that Load would then reject.
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	snapshot := map[string]CachedPeerEndpoint{
		"not-hex-key":                            {Endpoint: ap("1.2.3.4:80"), LastSeen: time.Now()},
		"deadbeef":                               {Endpoint: ap("1.2.3.4:80"), LastSeen: time.Now()},                // wrong length
		pk(0x01):                                 {Endpoint: netip.AddrPort{}, LastSeen: time.Now()},                // zero endpoint
		pk(0x02):                                 {Endpoint: ap("4.4.4.4:80"), LastSeen: time.Now()},                // valid
	}
	if err := SaveEndpointCache(path, snapshot); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadEndpointCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(loaded))
	}
	if _, ok := loaded[pk(0x02)]; !ok {
		t.Errorf("expected valid pk(0x02) to be preserved")
	}
}

func repeatedByte(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}
