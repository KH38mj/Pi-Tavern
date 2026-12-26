package card

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	maxScanDepth = 16
	maxScanFiles = 10000
)

func isWithinRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// ScanStats summarizes a high-concurrency directory scan pass.
type ScanStats struct {
	TotalFiles     int           `json:"totalFiles"`
	CharacterCards int           `json:"characterCards"`
	Worldbooks     int           `json:"worldbooks"`
	Presets        int           `json:"presets"`
	SkippedOrErr   int           `json:"skippedOrErr"`
	ElapsedMs      float64       `json:"elapsedMs"`
	Elapsed        time.Duration `json:"-"`
}

// ScanDirectory walks dir concurrently using worker goroutines and returns all discovered summaries.
func ScanDirectory(ctx context.Context, dir string, workers int) ([]CardSummary, ScanStats, error) {
	return ScanCardLibrary(ctx, dir, workers, "")
}

// ScanCardLibrary keeps <managed>/<cardID>/workspace out of the global card
// index, even when a watched directory is an ancestor of the managed root.
func ScanCardLibrary(ctx context.Context, dir string, workers int, managed string) ([]CardSummary, ScanStats, error) {
	inWorkspace := func(path string) bool {
		if managed == "" {
			return false
		}
		rel, err := filepath.Rel(managed, path)
		if err != nil {
			return false
		}
		first, rest, ok := strings.Cut(rel, string(filepath.Separator))
		if !ok || first == ".." {
			return false
		}
		second, _, _ := strings.Cut(rest, string(filepath.Separator))
		return strings.EqualFold(second, "workspace")
	}
	start := time.Now()
	if workers <= 0 {
		workers = runtime.NumCPU() * 2
		if workers < 4 {
			workers = 4
		}
	}

	rootAbs, err := filepath.Abs(dir)
	if err != nil {
		return nil, ScanStats{}, err
	}
	rootReal, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return nil, ScanStats{}, err
	}
	rootReal = filepath.Clean(rootReal)
	rootInfo, err := os.Stat(rootReal)
	if err != nil {
		return nil, ScanStats{}, err
	}
	if !rootInfo.IsDir() {
		return nil, ScanStats{}, fmt.Errorf("scan path is not a directory: %s", dir)
	}

	var paths []string
	err = filepath.WalkDir(rootReal, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, relErr := filepath.Rel(rootReal, path)
		if relErr != nil {
			return nil
		}
		depth := 0
		if rel != "." {
			depth = strings.Count(rel, string(filepath.Separator)) + 1
		}
		if d.IsDir() {
			if depth > maxScanDepth || inWorkspace(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if depth > maxScanDepth {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			resolved, symErr := filepath.EvalSymlinks(path)
			if symErr != nil {
				return nil
			}
			resolved = filepath.Clean(resolved)
			if !isWithinRoot(resolved, rootReal) || inWorkspace(resolved) {
				return nil
			}
			info, statErr := os.Stat(resolved)
			if statErr != nil || info.IsDir() {
				return nil
			}
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".png" || ext == ".json" || ext == ".charx" {
			if len(paths) >= maxScanFiles {
				return fs.SkipAll
			}
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, ScanStats{}, err
	}

	jobs := make(chan string, len(paths))
	for _, p := range paths {
		jobs <- p
	}
	close(jobs)

	var (
		mu        sync.Mutex
		summaries = make([]CardSummary, 0, len(paths))
		stats     = ScanStats{TotalFiles: len(paths)}
		wg        sync.WaitGroup
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case p, ok := <-jobs:
					if !ok {
						return
					}
					pc, err := ParseFile(p)
					mu.Lock()
					if err != nil || pc == nil {
						stats.SkippedOrErr++
						mu.Unlock()
						continue
					}
					h := sha1.Sum([]byte(strings.ToLower(filepath.Clean(p))))
					pc.Summary.ID = hex.EncodeToString(h[:8])
					switch pc.Summary.Kind {
					case KindCharacterCard:
						stats.CharacterCards++
						summaries = append(summaries, pc.Summary)
					case KindWorldbook:
						stats.Worldbooks++
					case KindPreset:
						stats.Presets++
					default:
						stats.SkippedOrErr++
					}
					mu.Unlock()
				}
			}
		}()
	}

	wg.Wait()
	stats.Elapsed = time.Since(start)
	stats.ElapsedMs = float64(stats.Elapsed.Microseconds()) / 1000.0
	return summaries, stats, nil
}
