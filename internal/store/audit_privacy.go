package store

import (
	"regexp"
	"strconv"
	"strings"
)

// The execution ledger needs exact identifiers for idempotency. Diagnostics
// only correlate calls via the same opaque reference used in activity events.
func auditReference(raw string) string {
	if raw == "" {
		return ""
	}
	return toolActivityCallID(raw)
}
func auditTool(name string) string {
	switch name {
	case "", "vars_patch", "memory_save", "memory_forget", "card_lore", "recall_history", "memory_store", "update_vars", "workspace_list", "workspace_read", "workspace_search":
		return name
	}
	return "other"
}
func auditReason(reason string) string {
	if strings.HasPrefix(reason, "runtime resource approval revoked") {
		return "runtime resource approval revoked"
	}
	switch reason {
	case "turn aborted before commit", "synchronous command", "version conflict", "interrupted: process restarted before commit":
		return reason
	}
	return "revoked"
}
func auditDetail(action, detail string) string {
	if action == "revoke" || action == "recover_revoke" {
		return auditReason(detail)
	}
	if action == "commit" {
		return auditCommitDetail(detail)
	}
	switch detail {
	case "completed", "failed", "interrupted", "version conflict", "same args duplicate call", "transaction not staging", "tool not in allowed list", "not allowed", "different args for duplicate call id":
		return detail
	}
	return ""
}

var commitAuditDetail = regexp.MustCompile(`^turn_id=([1-9][0-9]{0,18}) ops=(0|[1-9][0-9]{0,18})$`)

// Commit summaries are written as exact bounded decimals so readers can keep
// correlation without accepting legacy free-form detail.
func auditCommitDetail(detail string) string {
	m := commitAuditDetail.FindStringSubmatch(detail)
	if m == nil {
		return ""
	}
	if _, err := strconv.ParseInt(m[1], 10, 64); err != nil {
		return ""
	}
	if _, err := strconv.ParseInt(m[2], 10, 64); err != nil {
		return ""
	}
	return detail
}

var opaqueAuditRef = regexp.MustCompile(`^call:[a-f0-9]{64}$`)

// Old saves contain raw call IDs, arbitrary tool names, error strings, and
// the full tool allowlist. Don't mutate those saves on a read.
func (a TurnAudit) public() TurnAudit {
	if !opaqueAuditRef.MatchString(a.CallID) {
		a.CallID = auditReference(a.CallID)
	}
	a.ToolName = auditTool(a.ToolName)
	switch a.Action {
	case "begin", "stage", "tool_allowed", "tool_denied", "tool_complete", "tool_replayed", "call_id_conflict", "commit", "commit_rejected", "revoke", "recover_revoke":
	default:
		a.Action = "unknown"
	}
	a.Detail = auditDetail(a.Action, a.Detail)
	return a
}
