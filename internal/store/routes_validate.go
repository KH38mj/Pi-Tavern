package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	neturl "net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	ErrInvalidRouteShape       = errors.New("invalid_shape")
	ErrUnsupportedProtocol     = errors.New("unsupported_protocol")
	ErrInvalidAuthModeScope    = errors.New("invalid_auth_mode_scope")
	ErrInvalidCredentialSyntax = errors.New("invalid_credential_syntax")
	ErrRouteNotFound           = errors.New("route_not_found")
	ErrRevisionConflict        = errors.New("revision_conflict")
	ErrNoActiveRoute           = errors.New("no_active_route")
	ErrCredentialMissing       = errors.New("credential_missing")
	ErrCredentialRevoked       = errors.New("credential_revoked")
	ErrCredentialScopeMismatch = errors.New("credential_scope_mismatch")
	ErrSummaryRouteUnresolved  = errors.New("summary_route_unresolved")
	ErrProjectionSyncPending   = errors.New("projection_sync_pending")
	ErrManualPiConfigOutOfSync = errors.New("manual_pi_config_out_of_sync")
	ErrModelNotFound           = errors.New("model_not_found")
	ErrCapabilityUnsupported   = errors.New("capability_unsupported")
)

const (
	MaxRouteModels       = 256
	MaxRoutePayloadBytes = 256 * 1024
	MaxModelOutputTokens = 1000000
)

var (
	supportedProtocols = map[string]bool{
		"openai-completions":    true,
		"openai-responses":      true,
		"google-generative-ai":  true,
		"anthropic-messages":    true,
		"mistral-conversations": true,
	}
	directSupportedProtocols = map[string]bool{
		"openai-completions":   true,
		"openai-responses":     true,
		"google-generative-ai": true,
	}
	envVarRefRe = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*`)
)

// IsSupportedProtocol reports whether api is in the canonical P1 protocol whitelist.
func IsSupportedProtocol(api string) bool {
	return supportedProtocols[strings.TrimSpace(api)]
}

// IsDirectSupportedProtocol reports whether api is supported by the standalone Direct HTTP engine.
func IsDirectSupportedProtocol(api string) bool {
	return directSupportedProtocols[strings.TrimSpace(api)]
}

// NormalizeLegacyProviderToAPI maps legacy AppSettings.ProviderType ("", "openai", "gemini")
// to canonical P1 API identifiers. Unknown values return ("", false).
func NormalizeLegacyProviderToAPI(providerType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "", "openai":
		return "openai-completions", true
	case "gemini":
		return "google-generative-ai", true
	default:
		return "", false
	}
}

// IsLoopbackBaseURL reports whether raw is a valid http/https URL targeting a
// loopback IP (127.0.0.0/8, ::1) or localhost / *.localhost, with no opaque part or userinfo.
func IsLoopbackBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	u, err := neturl.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.User != nil {
		return false
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().IsLoopback()
	}
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func containsEnvExpansionSyntax(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	return envVarRefRe.MatchString(trimmed)
}

// ValidateCredentialSecret enforces literal-only API keys: rejects empty values,
// command execution prefixes ("!"), environment variable expansion syntax ($VAR / ${VAR}),
// and control characters.
func ValidateCredentialSecret(secret string) error {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return fmt.Errorf("%w: empty apiKey", ErrInvalidCredentialSyntax)
	}
	if hasControlChars(secret) {
		return fmt.Errorf("%w: control characters not allowed", ErrInvalidCredentialSyntax)
	}
	if strings.HasPrefix(trimmed, "!") {
		return fmt.Errorf("%w: command execution syntax (!) is forbidden", ErrInvalidCredentialSyntax)
	}
	if containsEnvExpansionSyntax(trimmed) {
		return fmt.Errorf("%w: environment variable expansion syntax is forbidden", ErrInvalidCredentialSyntax)
	}
	return nil
}

// RouteCompat holds the P1-verified compatibility whitelist for a route or model.
type RouteCompat struct {
	SupportsDeveloperRole   *bool  `json:"supportsDeveloperRole,omitempty"`
	SupportsReasoningEffort *bool  `json:"supportsReasoningEffort,omitempty"`
	SupportsStore           *bool  `json:"supportsStore,omitempty"`
	MaxTokensField          string `json:"maxTokensField,omitempty"`
	RequiresToolResultName  *bool  `json:"requiresToolResultName,omitempty"`
	RequiresThinkingAsText  *bool  `json:"requiresThinkingAsText,omitempty"`
}

func (c *RouteCompat) Validate() error {
	if c == nil {
		return nil
	}
	if c.MaxTokensField != "" && c.MaxTokensField != "max_tokens" && c.MaxTokensField != "max_completion_tokens" {
		return fmt.Errorf("%w: invalid maxTokensField", ErrInvalidRouteShape)
	}
	return nil
}

// CustomModelSpec defines one whitelisted model entry on a custom route.
type CustomModelSpec struct {
	ID            string       `json:"id"`
	Name          string       `json:"name,omitempty"`
	ContextWindow int          `json:"contextWindow,omitempty"`
	MaxOutput     int          `json:"maxOutput,omitempty"`
	Vision        bool         `json:"vision,omitempty"`
	Thinking      bool         `json:"thinking,omitempty"`
	Compat        *RouteCompat `json:"compat,omitempty"`
}

// RouteModelOverrides holds structured model declarations/overrides stored in model_overrides_json.
type RouteModelOverrides struct {
	Models         []CustomModelSpec `json:"models,omitempty"`
	LegacyProvider string            `json:"legacyProvider,omitempty"`
	LegacySkipped  []string          `json:"legacySkipped,omitempty"`
}

func ValidateDisplayName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	runes := utf8.RuneCountInString(trimmed)
	if runes < 1 || runes > 64 || hasControlChars(trimmed) {
		return "", fmt.Errorf("%w: displayName must be 1..64 printable chars", ErrInvalidRouteShape)
	}
	return trimmed, nil
}

func ValidateBaseURLSyntax(raw string, required bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if required {
			return "", fmt.Errorf("%w: baseUrl is required", ErrInvalidRouteShape)
		}
		return "", nil
	}
	if hasControlChars(trimmed) || containsEnvExpansionSyntax(trimmed) {
		return "", fmt.Errorf("%w: baseUrl contains forbidden characters or env syntax", ErrInvalidRouteShape)
	}
	u, err := neturl.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return "", fmt.Errorf("%w: invalid baseUrl", ErrInvalidRouteShape)
	}
	return trimmed, nil
}

func ValidateCustomModels(models []CustomModelSpec) ([]CustomModelSpec, error) {
	if len(models) > MaxRouteModels {
		return nil, fmt.Errorf("%w: too many models (max %d)", ErrInvalidRouteShape, MaxRouteModels)
	}
	out := make([]CustomModelSpec, 0, len(models))
	seen := make(map[string]bool, len(models))
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		idRunes := utf8.RuneCountInString(id)
		if idRunes < 1 || idRunes > 256 || hasControlChars(id) || containsEnvExpansionSyntax(id) {
			return nil, fmt.Errorf("%w: invalid model id", ErrInvalidRouteShape)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = id
		}
		if utf8.RuneCountInString(name) > 128 || hasControlChars(name) || containsEnvExpansionSyntax(name) {
			return nil, fmt.Errorf("%w: invalid model name", ErrInvalidRouteShape)
		}
		if !validContextWindow(m.ContextWindow) {
			return nil, fmt.Errorf("%w: invalid contextWindow", ErrInvalidRouteShape)
		}
		if m.MaxOutput != 0 && (m.MaxOutput < 1 || m.MaxOutput > MaxModelOutputTokens) {
			return nil, fmt.Errorf("%w: invalid maxOutput", ErrInvalidRouteShape)
		}
		if err := m.Compat.Validate(); err != nil {
			return nil, err
		}
		out = append(out, CustomModelSpec{
			ID:            id,
			Name:          name,
			ContextWindow: m.ContextWindow,
			MaxOutput:     m.MaxOutput,
			Vision:        m.Vision,
			Thinking:      m.Thinking,
			Compat:        m.Compat,
		})
	}
	return out, nil
}

// DecodeStrictJSONObject decodes a UTF-8, BOM-free JSON object with no duplicate keys
// and no trailing tokens. Returns ErrInvalidRouteShape on any violation.
func DecodeStrictJSONObject(raw []byte, maxBytes int) (map[string]any, error) {
	if len(raw) == 0 || (maxBytes > 0 && len(raw) > maxBytes) {
		return nil, fmt.Errorf("%w: empty or oversized payload", ErrInvalidRouteShape)
	}
	if !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return nil, fmt.Errorf("%w: invalid utf-8 or BOM", ErrInvalidRouteShape)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	val, err := decodeStrictJSONValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalidRouteShape)
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: root must be object", ErrInvalidRouteShape)
	}
	return obj, nil
}

func decodeStrictJSONValue(dec *json.Decoder, depth int) (any, error) {
	if depth > 16 {
		return nil, fmt.Errorf("%w: nesting too deep", ErrInvalidRouteShape)
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%w: malformed json", ErrInvalidRouteShape)
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := make(map[string]any)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("%w: malformed object key", ErrInvalidRouteShape)
			}
			key, ok := keyTok.(string)
			if !ok {
				return nil, fmt.Errorf("%w: non-string key", ErrInvalidRouteShape)
			}
			if _, exists := obj[key]; exists {
				return nil, fmt.Errorf("%w: duplicate key %q", ErrInvalidRouteShape, key)
			}
			val, err := decodeStrictJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[key] = val
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return nil, fmt.Errorf("%w: unclosed object", ErrInvalidRouteShape)
		}
		return obj, nil
	case '[':
		arr := make([]any, 0)
		for dec.More() {
			val, err := decodeStrictJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') {
			return nil, fmt.Errorf("%w: unclosed array", ErrInvalidRouteShape)
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("%w: unexpected delimiter", ErrInvalidRouteShape)
	}
}

// ParseRouteCompatMap strictly validates a compat JSON object against the P1 whitelist.
func ParseRouteCompatMap(raw any) (*RouteCompat, error) {
	if raw == nil {
		return nil, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: compat must be object", ErrInvalidRouteShape)
	}
	out := &RouteCompat{}
	for k, v := range obj {
		switch k {
		case "supportsDeveloperRole":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: compat.%s must be bool", ErrInvalidRouteShape, k)
			}
			out.SupportsDeveloperRole = &b
		case "supportsReasoningEffort":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: compat.%s must be bool", ErrInvalidRouteShape, k)
			}
			out.SupportsReasoningEffort = &b
		case "supportsStore":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: compat.%s must be bool", ErrInvalidRouteShape, k)
			}
			out.SupportsStore = &b
		case "requiresToolResultName":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: compat.%s must be bool", ErrInvalidRouteShape, k)
			}
			out.RequiresToolResultName = &b
		case "requiresThinkingAsText":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: compat.%s must be bool", ErrInvalidRouteShape, k)
			}
			out.RequiresThinkingAsText = &b
		case "maxTokensField":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: compat.maxTokensField must be string", ErrInvalidRouteShape)
			}
			out.MaxTokensField = s
		default:
			return nil, fmt.Errorf("%w: unknown compat field %q", ErrInvalidRouteShape, k)
		}
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}
