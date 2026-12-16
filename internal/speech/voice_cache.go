package speech

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	defaultVoiceCacheMaxEntries = 128
	defaultVoiceCacheMaxBytes   = 32 << 20 // 32 MB
)

var (
	ErrVoiceSealMismatch   = errors.New("speech: voice reference seal hash mismatch")
	ErrInvalidVoicePath    = errors.New("speech: invalid voice reference path")
	ErrInvalidVoiceSegment = errors.New("speech: invalid voice path segment")
	ErrEmptyVoiceWAV       = errors.New("speech: empty voice reference wav")
)

// VoiceRefEntry holds a verified voice reference WAV clip and its transcript in memory.
type VoiceRefEntry struct {
	TenantID   string
	VoiceID    string
	SealHash   string
	Transcript string
	WAVBytes   []byte
}

type voiceRefKey struct {
	tenantID string
	voiceID  string
	sealHash string
}

type voiceRefNode struct {
	key   voiceRefKey
	entry VoiceRefEntry
	size  int64
}

// VoiceRefCache is a concurrency-safe bounded LRU cache for verified voice reference WAV clips.
type VoiceRefCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	totalBytes int64
	hits       int64
	misses     int64
	ll         *list.List
	items      map[voiceRefKey]*list.Element
}

// NewVoiceRefCache creates a bounded LRU cache with default limits of 128 entries and 32 MB.
func NewVoiceRefCache(maxEntries int, maxBytes int64) *VoiceRefCache {
	if maxEntries <= 0 {
		maxEntries = defaultVoiceCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultVoiceCacheMaxBytes
	}
	return &VoiceRefCache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		ll:         list.New(),
		items:      make(map[voiceRefKey]*list.Element, maxEntries),
	}
}

func cloneVoiceRefEntry(in VoiceRefEntry) VoiceRefEntry {
	out := in
	if len(in.WAVBytes) > 0 {
		out.WAVBytes = make([]byte, len(in.WAVBytes))
		copy(out.WAVBytes, in.WAVBytes)
	}
	return out
}

// Put inserts or updates a voice reference entry in the LRU cache and evicts oldest entries if limits are exceeded.
func (c *VoiceRefCache) Put(entry VoiceRefEntry) {
	if c == nil {
		return
	}
	normHash := strings.ToLower(strings.TrimSpace(entry.SealHash))
	entry.SealHash = normHash
	cloned := cloneVoiceRefEntry(entry)
	entrySize := int64(len(cloned.WAVBytes))

	c.mu.Lock()
	defer c.mu.Unlock()

	if entrySize > c.maxBytes {
		return
	}

	key := voiceRefKey{
		tenantID: cloned.TenantID,
		voiceID:  cloned.VoiceID,
		sealHash: normHash,
	}
	if elem, ok := c.items[key]; ok {
		node := elem.Value.(*voiceRefNode)
		c.totalBytes -= node.size
		node.entry = cloned
		node.size = entrySize
		c.totalBytes += entrySize
		c.ll.MoveToFront(elem)
	} else {
		elem := c.ll.PushFront(&voiceRefNode{
			key:   key,
			entry: cloned,
			size:  entrySize,
		})
		c.items[key] = elem
		c.totalBytes += entrySize
	}

	c.evictLocked()
}

func (c *VoiceRefCache) evictLocked() {
	for len(c.items) > c.maxEntries || c.totalBytes > c.maxBytes {
		back := c.ll.Back()
		if back == nil {
			break
		}
		node := back.Value.(*voiceRefNode)
		c.ll.Remove(back)
		delete(c.items, node.key)
		c.totalBytes -= node.size
	}
}

// GetOrLoad returns a cached entry with zero disk I/O on hit, or loads and SHA-256 verifies refWAVPath on miss.
func (c *VoiceRefCache) GetOrLoad(tenantID, voiceID, refWAVPath, expectedSealHash, transcript string) (VoiceRefEntry, bool, error) {
	if c == nil {
		return VoiceRefEntry{}, false, errors.New("speech: nil voice ref cache")
	}
	normExpected := strings.ToLower(strings.TrimSpace(expectedSealHash))

	c.mu.Lock()
	if normExpected != "" {
		key := voiceRefKey{tenantID: tenantID, voiceID: voiceID, sealHash: normExpected}
		if elem, ok := c.items[key]; ok {
			c.ll.MoveToFront(elem)
			c.hits++
			entry := cloneVoiceRefEntry(elem.Value.(*voiceRefNode).entry)
			c.mu.Unlock()
			return entry, true, nil
		}
	} else {
		for elem := c.ll.Front(); elem != nil; elem = elem.Next() {
			node := elem.Value.(*voiceRefNode)
			if node.key.tenantID == tenantID && node.key.voiceID == voiceID {
				c.ll.MoveToFront(elem)
				c.hits++
				entry := cloneVoiceRefEntry(node.entry)
				c.mu.Unlock()
				return entry, true, nil
			}
		}
	}
	c.misses++
	c.mu.Unlock()

	cleanPath, err := validateRefWAVPath(refWAVPath, tenantID)
	if err != nil {
		return VoiceRefEntry{}, false, err
	}

	if fi, lErr := os.Lstat(cleanPath); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return VoiceRefEntry{}, false, ErrInvalidVoicePath
	}

	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return VoiceRefEntry{}, false, err
	}
	if len(raw) == 0 {
		return VoiceRefEntry{}, false, ErrEmptyVoiceWAV
	}

	sum := sha256.Sum256(raw)
	actualHash := hex.EncodeToString(sum[:])
	if normExpected != "" && actualHash != normExpected {
		return VoiceRefEntry{}, false, fmt.Errorf("%w: got %s, want %s", ErrVoiceSealMismatch, actualHash, normExpected)
	}

	entry := VoiceRefEntry{
		TenantID:   tenantID,
		VoiceID:    voiceID,
		SealHash:   actualHash,
		Transcript: transcript,
		WAVBytes:   raw,
	}
	c.Put(entry)
	return cloneVoiceRefEntry(entry), false, nil
}

// Invalidate removes all cached entries belonging to (tenantID, voiceID).
func (c *VoiceRefCache) Invalidate(tenantID, voiceID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	for elem := c.ll.Front(); elem != nil; {
		next := elem.Next()
		node := elem.Value.(*voiceRefNode)
		if node.key.tenantID == tenantID && node.key.voiceID == voiceID {
			c.ll.Remove(elem)
			delete(c.items, node.key)
			c.totalBytes -= node.size
		}
		elem = next
	}
}

// Stats returns the current cached entry count, total cached WAV bytes, and cumulative hit/miss counts.
func (c *VoiceRefCache) Stats() (entries int, totalBytes int64, hits int64, misses int64) {
	if c == nil {
		return 0, 0, 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items), c.totalBytes, c.hits, c.misses
}

// SaveVoiceRefWAV validates tenantID and voiceID segments, atomically writes wavBytes with 0600 permissions
// to ${audioDir}/voices/${tenantID}/${voiceID}.wav, and returns the path and SHA-256 hex seal hash.
func SaveVoiceRefWAV(audioDir, tenantID, voiceID string, wavBytes []byte) (refPath string, sealHash string, err error) {
	baseDir := strings.TrimSpace(audioDir)
	if baseDir == "" || strings.ContainsRune(baseDir, 0) {
		return "", "", ErrInvalidVoicePath
	}
	if !isSafeVoiceSegment(tenantID) || !isSafeVoiceSegment(voiceID) {
		return "", "", ErrInvalidVoiceSegment
	}
	if len(wavBytes) == 0 {
		return "", "", ErrEmptyVoiceWAV
	}

	cleanBase := filepath.Clean(baseDir)
	tenantDir := filepath.Join(cleanBase, "voices", tenantID)
	targetPath := filepath.Join(tenantDir, voiceID+".wav")

	rel, relErr := filepath.Rel(cleanBase, targetPath)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", ErrInvalidVoicePath
	}

	if err := os.MkdirAll(tenantDir, 0o700); err != nil {
		return "", "", err
	}

	tmp, err := os.CreateTemp(tenantDir, ".voice-ref-*.tmp")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
			return
		}
	}

	if err := tmp.Chmod(0o600); err != nil {
		if cErr := tmp.Close(); cErr != nil {
			cleanupTmp()
			return "", "", err
		}
		cleanupTmp()
		return "", "", err
	}
	if _, err := tmp.Write(wavBytes); err != nil {
		if cErr := tmp.Close(); cErr != nil {
			cleanupTmp()
			return "", "", err
		}
		cleanupTmp()
		return "", "", err
	}
	if err := tmp.Sync(); err != nil {
		if cErr := tmp.Close(); cErr != nil {
			cleanupTmp()
			return "", "", err
		}
		cleanupTmp()
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return "", "", err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		cleanupTmp()
		return "", "", err
	}

	sum := sha256.Sum256(wavBytes)
	return targetPath, hex.EncodeToString(sum[:]), nil
}

func isSafeVoiceSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsRune(seg, 0) || strings.Contains(seg, "..") || strings.ContainsAny(seg, `/\`) {
		return false
	}
	return filepath.Base(seg) == seg
}

func validateRefWAVPath(rawPath, tenantID string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", ErrInvalidVoicePath
	}
	if strings.Contains(trimmed, "\\") {
		return "", ErrInvalidVoicePath
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == ".." {
			return "", ErrInvalidVoicePath
		}
	}
	cleaned := filepath.Clean(trimmed)
	for _, part := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if part == ".." {
			return "", ErrInvalidVoicePath
		}
	}
	if strings.ToLower(filepath.Ext(cleaned)) != ".wav" {
		return "", ErrInvalidVoicePath
	}
	if tid := strings.TrimSpace(tenantID); tid != "" {
		if !isSafeVoiceSegment(tid) {
			return "", ErrInvalidVoicePath
		}
		dir := filepath.Dir(cleaned)
		if filepath.Base(dir) != tid || filepath.Base(filepath.Dir(dir)) != "voices" {
			return "", ErrInvalidVoicePath
		}
	}
	return cleaned, nil
}
