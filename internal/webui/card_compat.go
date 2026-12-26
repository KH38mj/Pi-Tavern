package webui

import (
	"os"
	"path/filepath"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

// uploadRejection reports a structured reason why an uploaded file was not imported.
type uploadRejection struct {
	Filename string `json:"filename"`
	Code     string `json:"code"`
	Reason   string `json:"reason"`
}

// scanCardReport summarizes parse-time compatibility diagnostics returned by POST /api/cards/scan.
type scanCardReport struct {
	ID            string                        `json:"id"`
	Name          string                        `json:"name"`
	Compatibility *card.CardCompatibilityReport `json:"compatibility,omitempty"`
}

// parseSingleSummaryWithReason parses one candidate card file and, when it is not
// importable as a character card, returns a structured rejection code and a generic
// reason that never echoes raw parser errors, host paths, or upload paths.
func parseSingleSummaryWithReason(filePath string) (card.CardSummary, string, string, bool) {
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() {
		return card.CardSummary{}, "unreadable", "无法读取已上传的文件", false
	}
	parsed, err := card.ParseFile(filePath)
	if err != nil {
		return card.CardSummary{}, "parse_error", "文件无法解析为角色卡（格式无效、超出大小限制或归档不合规）", false
	}
	if parsed.Summary.Kind != card.KindCharacterCard {
		return card.CardSummary{}, "not_character_card", "文件解析为 " + string(parsed.Summary.Kind) + " 而非角色卡", false
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		abs = filePath
	}
	sum := parsed.Summary
	sum.ID = cardStableID(abs)
	sum.FilePath = abs
	sum.FileSize = info.Size()
	sum.ModTimeUnixNano = info.ModTime().UnixNano()
	return sum, "", "", true
}
