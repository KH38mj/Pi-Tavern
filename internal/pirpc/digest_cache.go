package pirpc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// coarseClockTick guards against same-tick filesystem writes where a file is
// rewritten with the same byte size and mode within the OS timestamp quantum.
// Files modified within this window bypass the metadata cache and are hashed
// directly from disk.
const coarseClockTick = 20 * time.Millisecond

const maxDigestCacheEntries = 4096

type fileMeta struct {
	size        int64
	modTimeUnix int64
	mode        fs.FileMode
}

func fileMetaFromInfo(info fs.FileInfo) fileMeta {
	return fileMeta{
		size:        info.Size(),
		modTimeUnix: info.ModTime().UnixNano(),
		mode:        info.Mode(),
	}
}

func isModTimeCacheable(modTime, now time.Time) bool {
	return modTime.Before(now.Add(-coarseClockTick))
}

func isMetadataCacheable(modTime, cachedAt, now time.Time) bool {
	return !cachedAt.IsZero() && modTime.Before(cachedAt) && isModTimeCacheable(modTime, now)
}

type cachedFileDigestEntry struct {
	meta     fileMeta
	cachedAt time.Time
	digest   string
}

type fileDigestCache struct {
	mu        sync.RWMutex
	entries   map[string]cachedFileDigestEntry
	diskReads atomic.Int64
	bytesRead atomic.Int64
}

var (
	sharedDigestCache    = newFileDigestCache()
	bundledManifestReads atomic.Int64
)

func newFileDigestCache() *fileDigestCache {
	return &fileDigestCache{
		entries: make(map[string]cachedFileDigestEntry),
	}
}

func (c *fileDigestCache) reset() {
	c.mu.Lock()
	c.entries = make(map[string]cachedFileDigestEntry)
	c.mu.Unlock()
	c.diskReads.Store(0)
	c.bytesRead.Store(0)
}

func resetDigestCache() {
	sharedDigestCache.reset()
	bundledManifestReads.Store(0)
}

func cachedFileDigest(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return cachedFileDigestWithInfo(path, info)
}

func cachedFileDigestWithInfo(path string, info fs.FileInfo) (string, error) {
	if info == nil {
		return "", errors.New("missing file info")
	}
	if info.IsDir() {
		return "", errors.New("path is a directory")
	}
	cleanPath := filepath.Clean(path)
	meta := fileMetaFromInfo(info)
	now := time.Now()
	if info.Mode().IsRegular() {
		sharedDigestCache.mu.RLock()
		entry, ok := sharedDigestCache.entries[cleanPath]
		sharedDigestCache.mu.RUnlock()
		if ok && entry.meta == meta && isMetadataCacheable(info.ModTime(), entry.cachedAt, now) {
			return entry.digest, nil
		}
	}

	digest, n, err := hashFileForCache(cleanPath)
	if err != nil {
		return "", err
	}
	sharedDigestCache.diskReads.Add(1)
	sharedDigestCache.bytesRead.Add(n)

	if info.Mode().IsRegular() && isModTimeCacheable(info.ModTime(), now) {
		sharedDigestCache.mu.Lock()
		if len(sharedDigestCache.entries) >= maxDigestCacheEntries {
			sharedDigestCache.entries = make(map[string]cachedFileDigestEntry)
		}
		sharedDigestCache.entries[cleanPath] = cachedFileDigestEntry{
			meta:     meta,
			cachedAt: now,
			digest:   digest,
		}
		sharedDigestCache.mu.Unlock()
	}
	return digest, nil
}

func hashFileForCache(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
