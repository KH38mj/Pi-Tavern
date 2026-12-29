package agent

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// SetProjectionGate registers a pre-recovery Fail-Closed gate executed before
// Pi RPC turns and GenerateRaw calls so stale/unreconciled projections never send.
func (e *Engine) SetProjectionGate(fn func(context.Context) error) {
	e.projectionGate = fn
}

// AllowLoopbackUpstream reports whether loopback upstreams are explicitly permitted.
func (e *Engine) AllowLoopbackUpstream() bool {
	return e != nil && e.allowLoopback.Load()
}

func (e *Engine) checkProjectionGate(ctx context.Context) error {
	if e != nil && e.projectionGate != nil {
		return e.projectionGate(ctx)
	}
	return nil
}

func (e *Engine) isManagedPiV2Active() bool {
	return e.isManagedPiV2ActiveForVersion(0)
}

func (e *Engine) isManagedPiV2ActiveForVersion(expectedConfigVersion int64) bool {
	if e == nil || strings.TrimSpace(e.dataDir) == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(e.dataDir, "pi-models-managed.json"))
	if err != nil {
		return false
	}
	var marker struct {
		Version                    int    `json:"version"`
		Managed                    bool   `json:"managed"`
		ConfigVersion              int64  `json:"configVersion"`
		SHA256                     string `json:"sha256"`
		ModelsSHA256               string `json:"modelsSha256"`
		CredentialProjectionSHA256 string `json:"credentialProjectionSha256"`
	}
	if json.Unmarshal(raw, &marker) != nil || !marker.Managed || marker.Version < 2 {
		return false
	}
	if expectedConfigVersion > 0 && marker.ConfigVersion != expectedConfigVersion {
		return false
	}
	expectedModelsSHA := marker.ModelsSHA256
	if expectedModelsSHA == "" {
		expectedModelsSHA = marker.SHA256
	}
	if expectedModelsSHA == "" || marker.CredentialProjectionSHA256 == "" {
		return false
	}
	modelsRaw, err := os.ReadFile(filepath.Join(e.dataDir, "pi", "models.json"))
	if err != nil {
		return false
	}
	modelsSum := sha256.Sum256(modelsRaw)
	if hex.EncodeToString(modelsSum[:]) != expectedModelsSHA {
		return false
	}
	authRaw, err := os.ReadFile(filepath.Join(e.dataDir, "pi", "auth.json"))
	if err != nil {
		return false
	}
	authSum := sha256.Sum256(authRaw)
	return hex.EncodeToString(authSum[:]) == marker.CredentialProjectionSHA256
}

func constantTimeStringEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// parseManagedPiRouteModel parses a managed Pi model string "pt-rt-<routeId>/<modelId>".
// It splits on the first '/' after "pt-rt-" so opaque model IDs containing '/' (e.g. "org/model")
// are preserved verbatim.
func parseManagedPiRouteModel(raw string) (routeID, modelID string, isManagedPrefix bool, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "pt-rt-") {
		return "", "", false, false
	}
	rest := strings.TrimPrefix(trimmed, "pt-rt-")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash >= len(rest)-1 {
		return "", "", true, false
	}
	routeID = strings.TrimSpace(rest[:slash])
	modelID = strings.TrimSpace(rest[slash+1:])
	if routeID == "" || modelID == "" {
		return "", "", true, false
	}
	return routeID, modelID, true, true
}

// verifyEffectivePiOutboundConfig proves that Pi's on-disk configuration (pi/models.json and
// pi/auth.json) matches the verified SQLite route identity (API, BaseURL, and current valid
// credential) without ever modifying user files.
// - Fast path: if the v2 managed marker matches verified.ConfigVersion and BOTH models.json and
//   auth.json SHA-256 digests match the marker, the projection is cryptographically proven current.
// - Manual / non-v2 path: inspects the effective provider entry in models.json and auth.json for
//   the resolved outbound model and rejects (ErrManualPiConfigOutOfSync) unless the effective
//   protocol, endpoint, and credential strictly match the current verified SQLite route.
func (e *Engine) verifyEffectivePiOutboundConfig(verified *store.VerifiedOutboundRoute, model string) error {
	if e == nil || verified == nil || strings.TrimSpace(e.dataDir) == "" {
		return nil
	}
	if e.isManagedPiV2ActiveForVersion(verified.ConfigVersion) {
		return nil
	}

	var provKey string
	if rID, _, isManaged, ok := parseManagedPiRouteModel(model); isManaged {
		if !ok || rID != verified.RouteID {
			return store.ErrManualPiConfigOutOfSync
		}
		provKey = "pt-rt-" + verified.RouteID
	} else {
		slash := strings.IndexByte(strings.TrimSpace(model), '/')
		if slash <= 0 {
			return store.ErrManualPiConfigOutOfSync
		}
		provKey = strings.TrimSpace(model[:slash])
	}

	modelsRaw, err := os.ReadFile(filepath.Join(e.dataDir, "pi", "models.json"))
	if err != nil {
		return store.ErrManualPiConfigOutOfSync
	}
	var modelsDoc struct {
		Providers map[string]struct {
			API     string `json:"api"`
			BaseURL string `json:"baseUrl"`
			APIKey  string `json:"apiKey"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(modelsRaw, &modelsDoc); err != nil {
		return store.ErrManualPiConfigOutOfSync
	}
	pDef, exists := modelsDoc.Providers[provKey]
	if !exists {
		return store.ErrManualPiConfigOutOfSync
	}
	if strings.TrimSpace(pDef.API) != strings.TrimSpace(verified.API) {
		return store.ErrManualPiConfigOutOfSync
	}
	if strings.TrimRight(strings.TrimSpace(pDef.BaseURL), "/") != strings.TrimRight(strings.TrimSpace(verified.BaseURL), "/") {
		return store.ErrManualPiConfigOutOfSync
	}

	type authEntryDoc struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	authMap := map[string]authEntryDoc{}
	authRaw, aErr := os.ReadFile(filepath.Join(e.dataDir, "pi", "auth.json"))
	if aErr == nil {
		if err := json.Unmarshal(authRaw, &authMap); err != nil {
			return store.ErrManualPiConfigOutOfSync
		}
	} else if !os.IsNotExist(aErr) {
		return store.ErrManualPiConfigOutOfSync
	}
	authEntry, hasAuth := authMap[provKey]
	modelsKey := strings.TrimSpace(pDef.APIKey)

	switch verified.AuthMode {
	case store.AuthModeRequired:
		expectedKey := verified.Secret
		if expectedKey == "" {
			return store.ErrCredentialMissing
		}
		authMatched := false
		if hasAuth {
			if authEntry.Type != "api_key" || !constantTimeStringEqual(authEntry.Key, expectedKey) {
				return store.ErrManualPiConfigOutOfSync
			}
			authMatched = true
		}
		modelsMatched := false
		if modelsKey != "" {
			if !constantTimeStringEqual(modelsKey, expectedKey) {
				return store.ErrManualPiConfigOutOfSync
			}
			modelsMatched = true
		}
		if !authMatched && !modelsMatched {
			return store.ErrManualPiConfigOutOfSync
		}
	case store.AuthModeNone:
		if hasAuth || modelsKey != "" {
			return store.ErrManualPiConfigOutOfSync
		}
	default:
		return store.ErrInvalidRouteShape
	}
	return nil
}

// resolveDirectAPI resolves the canonical direct HTTP protocol from a verified route
// or legacy cfg.ProviderType. Unknown or Pi-only protocols are explicitly rejected.
func resolveDirectAPI(verified *store.VerifiedOutboundRoute, cfg store.AppSettings) (string, error) {
	if verified != nil {
		if !store.IsDirectSupportedProtocol(verified.API) {
			return "", fmt.Errorf("%w: %s", store.ErrUnsupportedProtocol, verified.API)
		}
		return verified.API, nil
	}
	raw := strings.TrimSpace(cfg.ProviderType)
	if store.IsSupportedProtocol(raw) {
		if !store.IsDirectSupportedProtocol(raw) {
			return "", fmt.Errorf("%w: %s", store.ErrUnsupportedProtocol, raw)
		}
		return raw, nil
	}
	if api, ok := store.NormalizeLegacyProviderToAPI(raw); ok {
		return api, nil
	}
	return "", fmt.Errorf("%w: %s", store.ErrUnsupportedProtocol, raw)
}

func (e *Engine) resolveTurnOutboundRoute(
	ctx context.Context,
	cfg *store.AppSettings,
	modelOverride string,
	usePi bool,
	isSummary bool,
) (*store.VerifiedOutboundRoute, *store.OutboundRouteSnapshot, string, error) {
	state, err := e.store.GetRoutesState(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	hasRouteState := state.ConfigVersion > 1 || len(state.Routes) > 0

	// Step 0: If the archive is enrolled in route management (hasRouteState),
	// verify there is a non-empty active selection BEFORE processing any summary
	// target or model override. Under empty primary selection (§2.2.1), chat,
	// sidecar generate-raw, and summary/archive (both follow_active and explicit)
	// MUST fail closed with ErrNoActiveRoute and 0 outbound packets while keeping
	// any explicit summary configuration intact.
	if hasRouteState && (strings.TrimSpace(state.ActiveSelection.RouteID) == "" || strings.TrimSpace(state.ActiveSelection.ModelID) == "") {
		return nil, nil, "", store.ErrNoActiveRoute
	}

	if isSummary {
		target, sErr := e.store.ResolveSummaryTarget(ctx)
		if errors.Is(sErr, store.ErrSummaryRouteUnresolved) {
			return nil, nil, "", sErr
		}
		if hasRouteState {
			if sErr != nil {
				return nil, nil, "", sErr
			}
			if rv, rErr := e.store.GetRouteView(ctx, target.RouteID); rErr == nil {
				if urlErr := e.validateRuntimeOutboundURL(rv.BaseURL, usePi); urlErr != nil {
					return nil, nil, "", urlErr
				}
			}
			verified, vErr := e.store.VerifyRouteForOutbound(ctx, target.RouteID, nil, e.AllowLoopbackUpstream(), !usePi)
			if vErr != nil {
				return nil, nil, "", vErr
			}
			if strings.TrimSpace(verified.ActiveRouteID) == "" || strings.TrimSpace(verified.ActiveModelID) == "" {
				return nil, nil, "", store.ErrNoActiveRoute
			}
			snap := &store.OutboundRouteSnapshot{
				RouteID:           verified.RouteID,
				CredentialRef:     verified.CredentialRef,
				CredentialVersion: verified.CredentialVersion,
				ConfigVersion:     verified.ConfigVersion,
			}
			applyVerifiedRouteToSettings(cfg, verified)
			model := target.ModelID
			if usePi && (verified.RouteID != store.LegacyRouteID || e.isManagedPiV2Active()) {
				model = formatManagedPiRouteModel(verified.RouteID, model)
			} else if usePi {
				model = resolveRequestedModel(*cfg, model, true)
			}
			if usePi {
				if pErr := e.verifyEffectivePiOutboundConfig(verified, model); pErr != nil {
					return nil, nil, "", pErr
				}
			}
			return verified, snap, model, nil
		}
		return nil, nil, resolveRequestedModel(*cfg, modelOverride, usePi), nil
	}

	// Step 1: Resolve final (targetRouteID, targetModelID) FIRST before building any
	// snapshot or binding endpoint/protocol/credential so cross-route model overrides
	// (e.g. an old window sending "pt-rt-<routeA>/<model>" after global selection moved
	// to routeB) are ALWAYS verified and guarded under the actual outbound route identity.
	override := strings.TrimSpace(modelOverride)
	if override == "default" {
		override = ""
	}
	targetRouteID := state.ActiveSelection.RouteID
	targetModelID := override
	explicitRouteOverride := false
	if hasRouteState {
		if parsedRouteID, parsedModelID, isManaged, ok := parseManagedPiRouteModel(override); isManaged {
			if !ok {
				return nil, nil, "", store.ErrInvalidRouteShape
			}
			targetRouteID = parsedRouteID
			targetModelID = parsedModelID
			explicitRouteOverride = true
		}
	}

	if targetRouteID != "" {
		if rv, rErr := e.store.GetRouteView(ctx, targetRouteID); rErr == nil {
			if urlErr := e.validateRuntimeOutboundURL(rv.BaseURL, usePi); urlErr != nil {
				return nil, nil, "", urlErr
			}
		}
		verified, vErr := e.store.VerifyRouteForOutbound(ctx, targetRouteID, nil, e.AllowLoopbackUpstream(), !usePi)
		if vErr != nil {
			return nil, nil, "", vErr
		}
		if hasRouteState && (strings.TrimSpace(verified.ActiveRouteID) == "" || strings.TrimSpace(verified.ActiveModelID) == "") {
			return nil, nil, "", store.ErrNoActiveRoute
		}
		snap := &store.OutboundRouteSnapshot{
			RouteID:           verified.RouteID,
			CredentialRef:     verified.CredentialRef,
			CredentialVersion: verified.CredentialVersion,
			ConfigVersion:     verified.ConfigVersion,
		}
		applyVerifiedRouteToSettings(cfg, verified)

		var model string
		if verified.RouteID == store.LegacyRouteID && !e.isManagedPiV2Active() && !explicitRouteOverride {
			model = resolveRequestedModel(*cfg, modelOverride, usePi)
		} else {
			model = targetModelID
			if model == "" && targetRouteID == state.ActiveSelection.RouteID {
				model = strings.TrimSpace(state.ActiveSelection.ModelID)
			}
			if model == "" {
				model = strings.TrimSpace(verified.DefaultModel)
			}
			if verified.RouteID != store.LegacyRouteID || explicitRouteOverride {
				if !e.isModelApprovedForRoute(ctx, verified, model, usePi) {
					return nil, nil, "", fmt.Errorf("%w: %s", store.ErrModelNotFound, model)
				}
			}
			if usePi && model != "" {
				model = formatManagedPiRouteModel(verified.RouteID, model)
			}
		}
		if usePi {
			if pErr := e.verifyEffectivePiOutboundConfig(verified, model); pErr != nil {
				return nil, nil, "", pErr
			}
		}
		return verified, snap, model, nil
	}

	if hasRouteState {
		return nil, nil, "", store.ErrNoActiveRoute
	}

	return nil, nil, resolveRequestedModel(*cfg, modelOverride, usePi), nil
}

func applyVerifiedRouteToSettings(cfg *store.AppSettings, v *store.VerifiedOutboundRoute) {
	if cfg == nil || v == nil {
		return
	}
	cfg.BaseURL = v.BaseURL
	cfg.APIKey = v.Secret
	if v.API == "google-generative-ai" {
		cfg.ProviderType = "gemini"
	} else {
		cfg.ProviderType = v.API
	}
}

func formatManagedPiRouteModel(routeID, modelID string) string {
	routeID = strings.TrimSpace(routeID)
	modelID = strings.TrimSpace(modelID)
	if routeID == "" || modelID == "" {
		return modelID
	}
	return "pt-rt-" + routeID + "/" + modelID
}

// isModelApprovedForRoute verifies that bareModel is an approved model on the
// target route (custom routes: declared models or defaultModel; native routes:
// declared overrides/defaultModel, locked Pi native catalog, or live Pi catalog
// in pi_rpc mode). Fails closed when the model is empty, unknown, or the catalog
// is empty.
func (e *Engine) isModelApprovedForRoute(ctx context.Context, verified *store.VerifiedOutboundRoute, bareModel string, usePi bool) bool {
	if verified == nil {
		return false
	}
	bareModel = strings.TrimSpace(bareModel)
	if bareModel == "" {
		return false
	}
	if verified.HasDeclaredModel(bareModel) {
		return true
	}
	if verified.Kind != "native" {
		return false
	}
	nativeProv := strings.TrimSpace(verified.NativeProvider)
	if nativeProv != "" {
		if _, ok := pirpc.FindNativeProviderModel(pirpc.DefaultSourcePolicy(), nativeProv, bareModel); ok {
			return true
		}
	}
	if usePi && e != nil && e.piClient != nil {
		if list, _, err := e.piClient.ListModels(ctx); err == nil {
			provKey := "pt-rt-" + verified.RouteID
			for _, m := range list {
				if m.ModelID == bareModel && (m.Provider == provKey || (nativeProv != "" && m.Provider == nativeProv)) {
					return true
				}
			}
		}
	}
	return false
}

type effectiveModelCaps struct {
	VisionDeclared bool
	SupportsVision bool
	MaxOutput      int
	ContextWindow  int
}

// resolveEffectiveModelCapabilities merges locked Pi native model metadata (for
// native routes) with explicit route model overrides to determine effective
// vision support, max output token cap, and context window.
func resolveEffectiveModelCapabilities(verified *store.VerifiedOutboundRoute, bareModel string) effectiveModelCaps {
	var caps effectiveModelCaps
	if verified == nil {
		return caps
	}
	bareModel = strings.TrimSpace(bareModel)
	if bareModel == "" {
		return caps
	}
	if verified.Kind == "native" && strings.TrimSpace(verified.NativeProvider) != "" {
		if nm, ok := pirpc.FindNativeProviderModel(pirpc.DefaultSourcePolicy(), verified.NativeProvider, bareModel); ok {
			caps.VisionDeclared = true
			caps.SupportsVision = nm.SupportsVision()
			if nm.MaxTokens > 0 {
				caps.MaxOutput = nm.MaxTokens
			}
			if nm.ContextWindow > 0 {
				caps.ContextWindow = nm.ContextWindow
			}
		}
	}
	if spec, explicit, ok := verified.FindModelSpec(bareModel); ok && explicit {
		caps.VisionDeclared = true
		caps.SupportsVision = spec.Vision
		if spec.MaxOutput > 0 {
			caps.MaxOutput = spec.MaxOutput
		}
		if spec.ContextWindow > 0 {
			caps.ContextWindow = spec.ContextWindow
		}
	}
	return caps
}

// verifyOutboundBeforeAttempt re-reads SQLite before EVERY outbound attempt
// (initial packet, retry, tool continuation, sub-request) to enforce empty active
// selection (§2.2.1) and route/credential lifecycle invariants (§4.3).
func (e *Engine) verifyOutboundBeforeAttempt(
	ctx context.Context,
	snap *store.OutboundRouteSnapshot,
	cfg *store.AppSettings,
	directMode bool,
) (*store.VerifiedOutboundRoute, error) {
	if snap == nil {
		return nil, nil
	}
	verified, err := e.store.VerifyRouteForOutbound(ctx, snap.RouteID, snap, e.AllowLoopbackUpstream(), directMode)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(verified.ActiveRouteID) == "" || strings.TrimSpace(verified.ActiveModelID) == "" {
		return nil, store.ErrNoActiveRoute
	}
	applyVerifiedRouteToSettings(cfg, verified)
	return verified, nil
}

// turnOutboundGuard binds a single turn to its initial resolved route/credential/model
// identity and re-verifies SQLite (and effective Pi config for Pi RPC) before every
// outbound send (initial packet, tool continuation, retry) and before committing the turn.
// Once invalidated, the failure is latched for the lifetime of the turn so subsequent
// re-authorization can never resurrect an old in-flight turn.
type turnOutboundGuard struct {
	mu                  sync.Mutex
	engine              *Engine
	snap                *store.OutboundRouteSnapshot
	model               string
	expectedAPI         string
	directMode          bool
	stickyErr           error
	actualAPI           string
	actualThinkingLevel string
}

func (g *turnOutboundGuard) RecordActualResultMeta(api, thinkingLevel string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if strings.TrimSpace(api) != "" {
		g.actualAPI = strings.TrimSpace(api)
	}
	if strings.TrimSpace(thinkingLevel) != "" {
		g.actualThinkingLevel = strings.TrimSpace(thinkingLevel)
	}
	g.mu.Unlock()
}

func (g *turnOutboundGuard) ActualResultMeta() (string, string) {
	if g == nil {
		return "", ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.actualAPI, g.actualThinkingLevel
}

func newTurnOutboundGuard(e *Engine, snap *store.OutboundRouteSnapshot, model string, directMode bool) *turnOutboundGuard {
	if e == nil || snap == nil {
		return nil
	}
	snapCopy := *snap
	return &turnOutboundGuard{
		engine:     e,
		snap:       &snapCopy,
		model:      model,
		directMode: directMode,
	}
}

func (g *turnOutboundGuard) Verify(ctx context.Context, cfg *store.AppSettings) error {
	if g == nil || g.snap == nil {
		return nil
	}
	g.mu.Lock()
	if g.stickyErr != nil {
		err := g.stickyErr
		g.mu.Unlock()
		return err
	}
	g.mu.Unlock()

	if !g.directMode {
		if err := g.engine.checkProjectionGate(ctx); err != nil {
			g.latch(err)
			return err
		}
	}
	verified, err := g.engine.verifyOutboundBeforeAttempt(ctx, g.snap, cfg, g.directMode)
	if err != nil {
		g.latch(err)
		return err
	}
	if !g.directMode && verified != nil {
		if err := g.engine.verifyEffectivePiOutboundConfig(verified, g.model); err != nil {
			g.latch(err)
			return err
		}
	}
	return nil
}

type turnOutboundGuardKey struct{}

func withTurnOutboundGuard(ctx context.Context, g *turnOutboundGuard) context.Context {
	if g == nil {
		return ctx
	}
	return context.WithValue(ctx, turnOutboundGuardKey{}, g)
}

func turnOutboundGuardFromContext(ctx context.Context) *turnOutboundGuard {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(turnOutboundGuardKey{}).(*turnOutboundGuard)
	return g
}

func (g *turnOutboundGuard) latch(err error) {
	if g == nil || err == nil {
		return
	}
	g.mu.Lock()
	if g.stickyErr == nil {
		g.stickyErr = err
	}
	g.mu.Unlock()
}

// ProbeModels probes an upstream endpoint's model listing using explicit canonical API
// and authMode without ever consulting stored credentials.
func (e *Engine) ProbeModels(ctx context.Context, api, baseURL, authMode, apiKey string) ([]string, error) {
	api = strings.TrimSpace(api)
	if !store.IsSupportedProtocol(api) {
		return nil, fmt.Errorf("%w: %s", store.ErrUnsupportedProtocol, api)
	}
	if _, err := e.validateOutboundURL(baseURL); err != nil {
		return nil, err
	}
	authMode = strings.TrimSpace(authMode)
	if authMode == "" {
		authMode = store.AuthModeRequired
	}
	if authMode == store.AuthModeNone {
		if !store.IsLoopbackBaseURL(baseURL) || !e.AllowLoopbackUpstream() {
			return nil, store.ErrInvalidAuthModeScope
		}
		apiKey = ""
	} else if authMode == store.AuthModeRequired {
		if strings.TrimSpace(apiKey) == "" {
			return nil, store.ErrCredentialMissing
		}
	} else {
		return nil, store.ErrInvalidRouteShape
	}

	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch api {
	case "google-generative-ai":
		u := base
		if !strings.Contains(u, "/v1beta") {
			u += "/v1beta"
		}
		u += "/models"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, sanitizeOutboundError(err, apiKey)
		}
		if authMode == store.AuthModeRequired && apiKey != "" {
			req.Header.Set("x-goog-api-key", apiKey)
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := e.httpClient.Do(req)
		if err != nil {
			return nil, sanitizeOutboundError(err, apiKey)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("上游返回 HTTP %d (%s)", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		var body struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return nil, errors.New("上游返回了无效的模型列表响应")
		}
		out := make([]string, 0, len(body.Models))
		for _, m := range body.Models {
			id := strings.TrimPrefix(m.Name, "models/")
			if id != "" {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return out, nil

	case "openai-completions", "openai-responses", "anthropic-messages", "mistral-conversations":
		u := base + "/models"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, sanitizeOutboundError(err, apiKey)
		}
		if authMode == store.AuthModeRequired && apiKey != "" {
			if api == "anthropic-messages" {
				req.Header.Set("x-api-key", apiKey)
				req.Header.Set("anthropic-version", "2023-06-01")
			} else {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
		}
		resp, err := e.httpClient.Do(req)
		if err != nil {
			return nil, sanitizeOutboundError(err, apiKey)
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("上游返回 HTTP %d (%s)", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		var body struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return nil, errors.New("上游返回了无效的模型列表响应")
		}
		out := make([]string, 0, len(body.Data))
		for _, m := range body.Data {
			if m.ID != "" {
				out = append(out, m.ID)
			}
		}
		sort.Strings(out)
		return out, nil

	default:
		return nil, fmt.Errorf("%w: %s", store.ErrUnsupportedProtocol, api)
	}
}
