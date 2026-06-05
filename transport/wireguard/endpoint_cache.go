// Endpoint cache: snapshot peer endpoints to disk so a restart can preload
// them and force-handshake every peer immediately, skipping the 25s wait
// for the client-side persistent_keepalive timer.
//
// Background
//
// WG session state (keypair + monotonic nonce) lives in wg-go's in-process
// memory. After sing-box restart that state is gone, and the server has no
// idea where any client currently sits behind NAT. Until each client's
// persistent_keepalive fires (default 25s) the server can do nothing — its
// outbound queue has nowhere to send to, incoming encrypted data can't be
// decrypted, no handshake initiation is triggered.
//
// This cache:
//   1. Periodically dumps {peer_pubkey → last_observed_endpoint addr:port}
//      to a JSON file (atomic write).
//   2. On Endpoint.Start, loads the file, prepopulates each matching peer's
//      endpoint via Peer.SetEndpointFromPacket, then triggers
//      Peer.SendHandshakeInitiation to kick off a fresh handshake to that
//      address right away. NAT stable → session up in ~1 RTT.
//
// Trade-offs
//
//   - If the NAT mapping changed during the restart window, the force
//     handshake is sent into the void. wg-go silently fails it (REKEY_TIMEOUT
//     5s) and falls back to the normal "wait for client" path — same 25s
//     worst case as the pre-feature behaviour. No regression.
//   - We do NOT persist session keys / nonces (would need deep wg-go
//     surgery, see graceful-restart "form B" notes in docs). That means even
//     in the happy path there IS still a re-handshake, just much faster.
//   - Dump frequency is a coarse 30s tick. A peer whose endpoint roamed
//     within that window since the last dump may have a slightly stale
//     entry on disk, which falls into the "NAT changed" fallback above.
//
// File format (v1):
//
//   {
//     "version": 1,
//     "saved_at": "2026-06-05T10:00:00Z",
//     "peers": [
//       {"public_key": "<base64>", "endpoint": "1.2.3.4:51820", "last_seen": "..."}
//     ]
//   }
//
// Backward-compatibility: unknown fields are ignored; unknown version → log
// warning and skip restore (don't fail startup). Atomic write via temp file
// + fsync + rename so a partial write never leaves an unparseable file at
// the target path.
package wireguard

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// endpointCacheVersion bumps on incompatible file-format change. Loaders
// reject files with a higher version (they may include fields we don't yet
// understand and silently dropping them could corrupt state on next save).
const endpointCacheVersion = 1

// endpointCacheFileV1 mirrors the JSON on disk. Public for tests in the same
// package; not exposed outside transport/wireguard.
type endpointCacheFileV1 struct {
	Version int                        `json:"version"`
	SavedAt time.Time                  `json:"saved_at"`
	Peers   []endpointCacheFileV1Peer  `json:"peers"`
}

type endpointCacheFileV1Peer struct {
	PublicKey string    `json:"public_key"` // base64-encoded NoisePublicKey
	Endpoint  string    `json:"endpoint"`   // netip.AddrPort String form: "1.2.3.4:51820" / "[::1]:80"
	LastSeen  time.Time `json:"last_seen,omitempty"`
}

// CachedPeerEndpoint is the in-memory shape used by the rest of this package.
// Key by hex-encoded pubkey (matches peerConfig.publicKeyHex).
type CachedPeerEndpoint struct {
	Endpoint netip.AddrPort
	LastSeen time.Time
}

// LoadEndpointCache reads + parses the cache file at path. Returns a map keyed
// by hex-encoded public key. A missing file is NOT an error — returns nil, nil
// (typical first-startup case). Parse errors / unknown version are returned so
// callers can log + skip restore without failing.
//
// Entries with malformed pubkey or endpoint are dropped silently (logged at
// caller's discretion); the rest of the file is still usable.
func LoadEndpointCache(path string) (map[string]CachedPeerEndpoint, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var file endpointCacheFileV1
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	if file.Version > endpointCacheVersion {
		return nil, errors.New("endpoint cache: unsupported version")
	}
	out := make(map[string]CachedPeerEndpoint, len(file.Peers))
	for _, entry := range file.Peers {
		pkBytes, err := base64.StdEncoding.DecodeString(entry.PublicKey)
		if err != nil || len(pkBytes) != 32 {
			continue
		}
		ap, err := netip.ParseAddrPort(entry.Endpoint)
		if err != nil || !ap.IsValid() {
			continue
		}
		out[hex.EncodeToString(pkBytes)] = CachedPeerEndpoint{
			Endpoint: ap,
			LastSeen: entry.LastSeen,
		}
	}
	return out, nil
}

// SaveEndpointCache atomically writes the snapshot to disk: temp file in the
// same directory → fsync → rename. The rename is atomic on POSIX as long as
// source and destination are on the same filesystem, which is why the temp
// file lives next to path rather than in /tmp.
//
// Stable sort on pubkey so byte-identical state produces byte-identical files
// (helpful for diff'ing snapshots and for tests).
//
// Empty snapshot still writes a valid file (records a "saved at" stamp).
func SaveEndpointCache(path string, snapshot map[string]CachedPeerEndpoint) error {
	now := time.Now()
	file := endpointCacheFileV1{
		Version: endpointCacheVersion,
		SavedAt: now,
		Peers:   make([]endpointCacheFileV1Peer, 0, len(snapshot)),
	}
	for pkHex, entry := range snapshot {
		pkBytes, err := hex.DecodeString(pkHex)
		if err != nil || len(pkBytes) != 32 {
			continue
		}
		if !entry.Endpoint.IsValid() {
			continue
		}
		lastSeen := entry.LastSeen
		if lastSeen.IsZero() {
			lastSeen = now
		}
		file.Peers = append(file.Peers, endpointCacheFileV1Peer{
			PublicKey: base64.StdEncoding.EncodeToString(pkBytes),
			Endpoint:  entry.Endpoint.String(),
			LastSeen:  lastSeen,
		})
	}
	sort.Slice(file.Peers, func(i, j int) bool {
		return file.Peers[i].PublicKey < file.Peers[j].PublicKey
	})
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".endpoint-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		// If anything below errors out before rename, drop the temp file so
		// it doesn't accumulate. After successful rename we keep cleanupTmp
		// false because tmpPath no longer exists.
		if cleanupTmp {
			os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanupTmp = false
	return nil
}
