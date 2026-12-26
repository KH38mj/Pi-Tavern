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

// ExportWorkspaceOptions configures a one-way lossless export into <dataDir>/cards/<cardId>/workspace/.
// Only card-level static assets (WorldInfo and optional sidecar rules) may be exported here;
// session-scoped SQLite memories must never be written into the card-shared model workspace (D03).
type ExportWorkspaceOptions struct {
	DataDir          string
	CardID           string
	ParsedCard       *ParsedCard
	SourceCardPath   string
	SidecarRulesJSON []byte
}

// ExportWorkspaceResult summarizes what was written by ExportCardToWorkspace.
type ExportWorkspaceResult struct {
	WorkspaceDir     string   `json:"workspaceDir"`
	FilesWritten     []string `json:"filesWritten"`
	LoreExported     int      `json:"loreExported"`
	SidecarExported  bool     `json:"sidecarExported"`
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
// WorldInfo entries and optional sidecar declarative bundle into
// <dataDir>/cards/<cardId>/workspace/. Session-scoped memories are never written into
// the card-shared workspace, and any legacy exported memory snapshots are cleaned up.
// It never modifies the original card file or violates D03.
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

	// 3. Clean up any legacy memory snapshot files from earlier exports so historical
	// session-scoped snapshots cannot linger inside the card-shared workspace.
	legacyMemDir := filepath.Join(root, "memories")
	_ = os.Remove(filepath.Join(legacyMemDir, "snapshot.md"))
	_ = os.Remove(filepath.Join(legacyMemDir, "snapshot.json"))
	_ = os.Remove(legacyMemDir) // succeeds only if empty

	if err := writeRel("index.md", []byte(strings.Join(indexLines, "\n")+"\n")); err != nil {
		return nil, err
	}

	return res, nil
}
