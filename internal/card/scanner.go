package card

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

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
	start := time.Now()
	if workers <= 0 {
		workers = runtime.NumCPU() * 2
		if workers < 4 {
			workers = 4
		}
	}

	var paths []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".png" || ext == ".json" || ext == ".charx" {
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
