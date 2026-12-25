package card

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// CharxEntry describes a safe relative file bundled inside a .charx archive.
type CharxEntry struct {
	Path           string `json:"path"`
	Size           uint64 `json:"size"`
	CompressedSize uint64 `json:"compressedSize,omitempty"`
}

const (
	maxCharxCompressionRatio = 100
	charxRatioCheckMinBytes  = 64 * 1024
)

// extractCharxJSONAndEntries reads card.json and indexes safe relative entries
// from a .charx archive without extracting any files to disk.
func extractCharxJSONAndEntries(path string) ([]byte, []CharxEntry, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, nil, err
	}
	defer zr.Close()

	var cardJSON []byte
	var entries []CharxEntry
	seen := make(map[string]bool)

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Name == "card.json" {
			rc, err := f.Open()
			if err != nil {
				return nil, nil, err
			}
			raw, readErr := io.ReadAll(io.LimitReader(rc, 32*1024*1024+1))
			_ = rc.Close()
			if readErr != nil {
				return nil, nil, readErr
			}
			if len(raw) > 32*1024*1024 {
				return nil, nil, errors.New("card.json exceeds size limit")
			}
			cardJSON = raw
			continue
		}
		norm, err := workspace.ValidateVirtualPath(f.Name)
		if err != nil {
			continue
		}
		if seen[norm] {
			continue
		}
		seen[norm] = true
		entries = append(entries, CharxEntry{
			Path:           norm,
			Size:           f.UncompressedSize64,
			CompressedSize: f.CompressedSize64,
		})
	}
	if len(cardJSON) == 0 {
		return nil, nil, errors.New("card.json not found in .charx archive")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return cardJSON, entries, nil
}

// ReadCharxEntry streams a single validated entry from a .charx ZIP archive
// with decompression size and compression-ratio caps, leaving zero files on disk.
func ReadCharxEntry(charxPath, entryPath string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(charxPath) == "" {
		return nil, errors.New("charx archive is not available")
	}
	normTarget, err := workspace.ValidateVirtualPath(entryPath)
	if err != nil {
		return nil, err
	}
	if maxBytes <= 0 || maxBytes > workspace.MaxCharxEntryBytes {
		maxBytes = workspace.MaxCharxEntryBytes
	}
	zr, err := zip.OpenReader(charxPath)
	if err != nil {
		return nil, errors.New("charx archive could not be opened")
	}
	defer zr.Close()

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		norm, vErr := workspace.ValidateVirtualPath(f.Name)
		if vErr != nil || norm != normTarget {
			continue
		}
		if f.UncompressedSize64 > uint64(maxBytes) {
			return nil, fmt.Errorf("archive entry exceeds size limit (%d bytes)", maxBytes)
		}
		if f.UncompressedSize64 >= charxRatioCheckMinBytes && f.CompressedSize64 > 0 {
			if f.UncompressedSize64/f.CompressedSize64 > maxCharxCompressionRatio {
				return nil, errors.New("archive entry rejected: suspicious compression ratio")
			}
		}
		rc, err := f.Open()
		if err != nil {
			return nil, errors.New("archive entry could not be read")
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, maxBytes+1))
		_ = rc.Close()
		if readErr != nil {
			return nil, errors.New("archive entry read failed")
		}
		if int64(len(raw)) > maxBytes {
			return nil, fmt.Errorf("archive entry exceeds size limit (%d bytes)", maxBytes)
		}
		if len(raw) >= charxRatioCheckMinBytes && f.CompressedSize64 > 0 {
			if uint64(len(raw))/f.CompressedSize64 > maxCharxCompressionRatio {
				return nil, errors.New("archive entry rejected: suspicious compression ratio")
			}
		}
		return raw, nil
	}
	return nil, errors.New("archive entry not found")
}
