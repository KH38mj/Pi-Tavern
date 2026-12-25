package card

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ExportMemorySnapshot is a read-only projection of a visible SQLite memory item
// exported for human inspection (never re-ingested as authoritative state per D03).
type ExportMemorySnapshot struct {
	ID         int64   `json:"id"`
	Category   string  `json:"category"`
	Content    string  `json:"content"`
	Importance int     `json:"importance"`
	Confidence float64 `json:"confidence"`
}

// ExportWorkspaceOptions configures a one-way lossless export into <dataDir>/cards/<cardId>/workspace/.
type ExportWorkspaceOptions struct {
	DataDir          string
	CardID           string
	ParsedCard       *ParsedCard
	SourceCardPath   string
	SidecarRulesJSON []byte
	Memories         []ExportMemorySnapshot
}

// ExportWorkspaceResult summarizes what was written by ExportCardToWorkspace.
type ExportWorkspaceResult struct {
	WorkspaceDir     string   `json:"workspaceDir"`
	FilesWritten     []string `json:"filesWritten"`
	LoreExported     int      `json:"loreExported"`
	SidecarExported  bool     `json:"sidecarExported"`
	MemoriesExported int      `json:"memoriesExported"`
	SourceCardSHA256 string   `json:"sourceCardSha256,omitempty"`
}

var slugUnsafeRe = regexp.MustCompile(`[^a-zA-Z0-9\p{Han}_-]+`)

func slugifyLoreFilename(comment string, idx int) string {
	base := strings.TrimSpace(comment)
	if base == "" {
		base = fmt.Sprintf("entry_%03d", idx+1)
	}
	clean := slugUnsafeRe.ReplaceAllString(base, "_")
	clean = strings.Trim(clean, "_-")
	if clean == "" {
		clean = fmt.Sprintf("entry_%03d", idx+1)
	}
	runes := []rune(clean)
	if len(runes) > 48 {
		clean = string(runes[:48])
	}
	return fmt.Sprintf("%03d-%s.md", idx+1, clean)
}

// ExportCardToWorkspace performs a one-way, non-destructive lossless export of a card's
// WorldInfo entries, optional sidecar declarative bundle, and optional read-only memory snapshot
// into <dataDir>/cards/<cardId>/workspace/. It never modifies the original card file or violates D03.
func ExportCardToWorkspace(opts ExportWorkspaceOptions) (*ExportWorkspaceResult, error) {
	if opts.ParsedCard == nil {
		return nil, fmt.Errorf("workspace export: parsed card is required")
	}
	root, err := WorkspaceDir(opts.DataDir, opts.CardID)
	if err != nil {
		return nil, err
	}
	worldDir := filepath.Join(root, "world")
	if err := os.MkdirAll(worldDir, 0o755); err != nil {
		return nil, err
	}

	res := &ExportWorkspaceResult{
		WorkspaceDir: root,
	}

	if opts.SourceCardPath != "" {
		if raw, err := os.ReadFile(opts.SourceCardPath); err == nil {
			sum := sha256.Sum256(raw)
			res.SourceCardSHA256 = hex.EncodeToString(sum[:])
		}
	}

	writeRel := func(rel string, data []byte) error {
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return err
		}
		res.FilesWritten = append(res.FilesWritten, rel)
		return nil
	}

	// 1. Export WorldInfo entries as lossless Markdown files + entries.json
	var indexLines []string
	indexLines = append(indexLines, fmt.Sprintf("# %s — Read-Only Card Workspace", opts.ParsedCard.Summary.Name))
	indexLines = append(indexLines, "")
	indexLines = append(indexLines, "> **D03 Read-Only Overlay**: This workspace is a one-way static export from the original card.")
	indexLines = append(indexLines, "> Source card files remain immutable. Mutable story memories live exclusively in SQLite `memory_store`.")
	indexLines = append(indexLines, "")
	if opts.ParsedCard.Description != "" {
		indexLines = append(indexLines, "## Character Summary")
		indexLines = append(indexLines, "")
		indexLines = append(indexLines, strings.TrimSpace(opts.ParsedCard.Description))
		indexLines = append(indexLines, "")
	}

	indexLines = append(indexLines, fmt.Sprintf("## WorldInfo Entries (%d)", len(opts.ParsedCard.LoreEntries)))
	indexLines = append(indexLines, "")

	for i, entry := range opts.ParsedCard.LoreEntries {
		fname := slugifyLoreFilename(entry.Comment, i)
		rel := "world/" + fname
		title := strings.TrimSpace(entry.Comment)
		if title == "" {
			title = fmt.Sprintf("Entry #%v", entry.UID)
		}
		var sb strings.Builder
		sb.WriteString("---\n")
		fmt.Fprintf(&sb, "uid: %q\n", fmt.Sprintf("%v", entry.UID))
		fmt.Fprintf(&sb, "comment: %q\n", title)
		fmt.Fprintf(&sb, "world: %q\n", entry.World)
		fmt.Fprintf(&sb, "constant: %v\n", entry.Constant)
		fmt.Fprintf(&sb, "enabled: %v\n", entry.Enabled)
		fmt.Fprintf(&sb, "order: %d\n", entry.Order)
		fmt.Fprintf(&sb, "position: %d\n", entry.Position)
		fmt.Fprintf(&sb, "depth: %d\n", entry.Depth)
		if len(entry.Keys) > 0 {
			keysJSON, _ := json.Marshal(entry.Keys)
			fmt.Fprintf(&sb, "keys: %s\n", string(keysJSON))
		}
		if len(entry.SecondaryKeys) > 0 {
			secJSON, _ := json.Marshal(entry.SecondaryKeys)
			fmt.Fprintf(&sb, "secondaryKeys: %s\n", string(secJSON))
		}
		sb.WriteString("---\n\n")
		fmt.Fprintf(&sb, "# %s\n\n%s\n", title, entry.Content)

		if err := writeRel(rel, []byte(sb.String())); err != nil {
			return nil, err
		}
		res.LoreExported++
		indexLines = append(indexLines, fmt.Sprintf("- [%s](%s) (constant=%v, enabled=%v, keys=%s)", title, rel, entry.Constant, entry.Enabled, strings.Join(entry.Keys, ", ")))
	}

	entriesJSON, err := json.MarshalIndent(opts.ParsedCard.LoreEntries, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeRel("world/entries.json", entriesJSON); err != nil {
		return nil, err
	}

	// 2. Optional sidecar declarative bundle snapshot
	if len(opts.SidecarRulesJSON) > 0 {
		if err := writeRel("sidecar/world_rules.json", opts.SidecarRulesJSON); err != nil {
			return nil, err
		}
		res.SidecarExported = true
		indexLines = append(indexLines, "")
		indexLines = append(indexLines, "## Declarative Sidecar Rules")
		indexLines = append(indexLines, "")
		indexLines = append(indexLines, "- [sidecar/world_rules.json](sidecar/world_rules.json) (read-only copy)")
	}

	// 3. Optional one-way read-only memory snapshot (never re-ingested per D03)
	if len(opts.Memories) > 0 {
		var msb strings.Builder
		msb.WriteString("# Read-Only Memory Snapshot (D03 One-Way Export)\n\n")
		msb.WriteString("> Exported from SQLite `memory_store` for human inspection only. Never treated as authoritative state.\n\n")
		for _, m := range opts.Memories {
			fmt.Fprintf(&msb, "- `[#%d %s | imp=%d conf=%.2f]` %s\n", m.ID, m.Category, m.Importance, m.Confidence, m.Content)
		}
		if err := writeRel("memories/snapshot.md", []byte(msb.String())); err != nil {
			return nil, err
		}
		memJSON, err := json.MarshalIndent(opts.Memories, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := writeRel("memories/snapshot.json", memJSON); err != nil {
			return nil, err
		}
		res.MemoriesExported = len(opts.Memories)
		indexLines = append(indexLines, "")
		indexLines = append(indexLines, fmt.Sprintf("## Read-Only Memory Snapshot (%d items)", len(opts.Memories)))
		indexLines = append(indexLines, "")
		indexLines = append(indexLines, "- [memories/snapshot.md](memories/snapshot.md) (one-way backup only; SQLite remains source of truth)")
	}

	if err := writeRel("index.md", []byte(strings.Join(indexLines, "\n")+"\n")); err != nil {
		return nil, err
	}

	return res, nil
}
