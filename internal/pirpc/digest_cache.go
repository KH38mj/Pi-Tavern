package pirpc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

const (
	digestStreamBufSize   = 32 * 1024
	maxContentCacheEntryN = 256
)

var digestBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, digestStreamBufSize)
		return &buf
	},
}

// streamFileToHash reads every byte of path from disk and writes it directly
// into h using a pooled buffer, avoiding per-file heap allocations while
// always verifying actual file content.
//
// We use an explicit Read loop rather than io.CopyBuffer because *os.File
// implements io.WriterTo, which causes io.CopyBuffer to bypass the caller's
// pooled buffer and allocate a fresh 32 KiB slice per file.
func streamFileToHash(h hash.Hash, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	bufPtr := digestBufPool.Get().(*[]byte)
	buf := *bufPtr
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			digestBufPool.Put(bufPtr)
			return nil
		}
		if readErr != nil {
			digestBufPool.Put(bufPtr)
			return readErr
		}
	}
}

// hashFileContentWith computes the SHA-256 hex digest of path by reading its
// actual bytes from disk, reusing the provided sha256 hasher and pooled buffer.
// Writer-controlled metadata (size, mode, mtime) is never trusted to skip
// reading content.
func hashFileContentWith(h hash.Hash, path string) (string, error) {
	h.Reset()
	if err := streamFileToHash(h, path); err != nil {
		return "", err
	}
	var sum [sha256.Size]byte
	return hex.EncodeToString(h.Sum(sum[:0])), nil
}

// hashFileContent computes the SHA-256 hex digest of path by reading its
// actual bytes from disk.
func hashFileContent(path string) (string, error) {
	return hashFileContentWith(sha256.New(), path)
}

// readAndHashFile reads a file's actual bytes from disk and returns both the
// raw payload and its SHA-256 digest so callers can fingerprint and parse from
// a single read.
func readAndHashFile(path string) ([]byte, [sha256.Size]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	return raw, sha256.Sum256(raw), nil
}

// Content-addressed parse caches keyed strictly by the SHA-256 of the actual
// bytes just read from disk. Because keys are cryptographic hashes of file
// content (never file metadata), any byte change immediately misses the cache.
var (
	manifestDecodeCacheMu      sync.RWMutex
	manifestDecodeCache        = make(map[[sha256.Size]byte]RuntimeResources)
	runtimeResourcesParseCount atomic.Int64

	mcpValidCacheMu sync.RWMutex
	mcpValidCache   = make(map[[sha256.Size]byte]struct{})
	mcpParseCount   atomic.Int64
)

func resetContentCaches() {
	manifestDecodeCacheMu.Lock()
	manifestDecodeCache = make(map[[sha256.Size]byte]RuntimeResources)
	manifestDecodeCacheMu.Unlock()
	runtimeResourcesParseCount.Store(0)

	mcpValidCacheMu.Lock()
	mcpValidCache = make(map[[sha256.Size]byte]struct{})
	mcpValidCacheMu.Unlock()
	mcpParseCount.Store(0)
}

func decodeRuntimeResourcesManifest(raw []byte, sum [sha256.Size]byte) (RuntimeResources, error) {
	manifestDecodeCacheMu.RLock()
	cached, ok := manifestDecodeCache[sum]
	manifestDecodeCacheMu.RUnlock()
	if ok {
		return cached, nil
	}

	runtimeResourcesParseCount.Add(1)
	var manifest RuntimeResources
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return RuntimeResources{}, fmt.Errorf("runtime resources manifest invalid: %w", err)
	}

	manifestDecodeCacheMu.Lock()
	if len(manifestDecodeCache) >= maxContentCacheEntryN {
		manifestDecodeCache = make(map[[sha256.Size]byte]RuntimeResources)
	}
	manifestDecodeCache[sum] = manifest
	manifestDecodeCacheMu.Unlock()
	return manifest, nil
}

func validateMCPConfigBytes(raw []byte, sum [sha256.Size]byte) error {
	if len(raw) > 1<<20 {
		return errors.New("mcp config exceeds 1 MiB")
	}
	mcpValidCacheMu.RLock()
	_, ok := mcpValidCache[sum]
	mcpValidCacheMu.RUnlock()
	if ok {
		return nil
	}

	mcpParseCount.Add(1)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("mcp config invalid JSON: %w", err)
	}
	if _, ok := doc["mcpServers"].(map[string]any); !ok {
		return errors.New("mcp config must contain an mcpServers object")
	}

	mcpValidCacheMu.Lock()
	if len(mcpValidCache) >= maxContentCacheEntryN {
		mcpValidCache = make(map[[sha256.Size]byte]struct{})
	}
	mcpValidCache[sum] = struct{}{}
	mcpValidCacheMu.Unlock()
	return nil
}
