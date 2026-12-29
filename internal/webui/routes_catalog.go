package webui

import (
	"context"
	"fmt"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// routeCatalogEligibility evaluates whether a route can be selected and invoked
// in the current runtime mode without performing any outbound network requests.
func routeCatalogEligibility(rt store.ProviderRouteView, piMode bool, allowLoopback bool) (credReady bool, selectable bool, reason string) {
	protoOK := store.IsSupportedProtocol(rt.API) && (piMode || store.IsDirectSupportedProtocol(rt.API))
	if !protoOK {
		reason = "unsupported_protocol"
	}

	switch rt.AuthMode {
	case store.AuthModeNone:
		if piMode {
			credReady = false
			if reason == "" {
				reason = "pi_auth_required"
			}
		} else if rt.Kind == "custom" && store.IsLoopbackBaseURL(rt.BaseURL) && allowLoopback {
			credReady = true
		} else {
			credReady = false
			if reason == "" {
				reason = "invalid_auth_mode_scope"
			}
		}
	default:
		credReady = rt.CredentialStatus == store.CredentialStatusConfigured
		if !credReady && reason == "" {
			if rt.CredentialStatus == store.CredentialStatusRevoked {
				reason = "credential_revoked"
			} else {
				reason = "credential_missing"
			}
		}
	}

	selectable = protoOK && credReady
	return credReady, selectable, reason
}

// buildRouteAwareModelCatalog merges SQLite provider_routes (single source of truth)
// with live Pi RPC catalog entries (when in pi_rpc mode) into a deterministic,
// route-scoped model catalog that distinguishes:
//   - catalogVisible (visible in catalog without probing or inference)
//   - credentialReady (credentials configured, or allowed anonymous loopback in direct mode)
//   - selectable (protocol supported in current runtime mode AND credentialReady)
//   - active (matches route_selection activeSelection)
func buildRouteAwareModelCatalog(
	rs *store.RoutesStateView,
	piModels []pirpc.ModelInfo,
	piMode bool,
	allowLoopback bool,
) ([]pirpc.ModelInfo, string) {
	piByProvider := make(map[string][]pirpc.ModelInfo)
	for _, m := range piModels {
		piByProvider[m.Provider] = append(piByProvider[m.Provider], m)
	}

	nativeCatalog := pirpc.LoadNativeProviderCatalog(pirpc.DefaultSourcePolicy())
	consumedProviders := make(map[string]bool)
	out := make([]pirpc.ModelInfo, 0, len(piModels)+len(rs.Routes))

	for _, rt := range rs.Routes {
		provKey := "pt-rt-" + rt.RouteID
		consumedProviders[provKey] = true
		if rt.Kind == "native" && strings.TrimSpace(rt.NativeProvider) != "" {
			consumedProviders[strings.TrimSpace(rt.NativeProvider)] = true
		}

		credReady, selectable, reason := routeCatalogEligibility(rt, piMode, allowLoopback)

		// Index Pi models for this route (managed pt-rt-<routeId> takes precedence over nativeProvider
		// and locked Pi built-in native catalog).
		piByModelID := make(map[string]pirpc.ModelInfo)
		piOrder := make([]string, 0)
		addPiCandidate := func(m pirpc.ModelInfo) {
			mid := strings.TrimSpace(m.ModelID)
			if mid == "" {
				return
			}
			if _, exists := piByModelID[mid]; !exists {
				piOrder = append(piOrder, mid)
				piByModelID[mid] = m
			}
		}
		for _, m := range piByProvider[provKey] {
			addPiCandidate(m)
		}
		if rt.Kind == "native" && strings.TrimSpace(rt.NativeProvider) != "" {
			nativeProv := strings.TrimSpace(rt.NativeProvider)
			for _, m := range piByProvider[nativeProv] {
				addPiCandidate(m)
			}
			for _, nm := range nativeCatalog[nativeProv] {
				addPiCandidate(nm.ToModelInfo(provKey))
			}
		}

		// Index explicit route model overrides.
		explicitSpecByID := make(map[string]store.CustomModelSpec, len(rt.ModelOverrides.Models))
		overrideOrder := make([]string, 0, len(rt.ModelOverrides.Models))
		for _, spec := range rt.ModelOverrides.Models {
			mid := strings.TrimSpace(spec.ID)
			if mid == "" {
				continue
			}
			if _, exists := explicitSpecByID[mid]; !exists {
				overrideOrder = append(overrideOrder, mid)
				explicitSpecByID[mid] = spec
			}
		}

		seen := make(map[string]bool)
		emitModel := func(mid string) {
			mid = strings.TrimSpace(mid)
			if mid == "" || seen[mid] {
				return
			}
			seen[mid] = true

			piInfo, hasPi := piByModelID[mid]
			spec, hasSpec := explicitSpecByID[mid]

			name := mid
			if hasPi && strings.TrimSpace(piInfo.Name) != "" {
				name = piInfo.Name
			}
			if hasSpec && strings.TrimSpace(spec.Name) != "" {
				name = spec.Name
			}

			ctxWin := 0
			if hasPi && piInfo.ContextWindow > 0 {
				ctxWin = piInfo.ContextWindow
			}
			if hasSpec && spec.ContextWindow > 0 {
				ctxWin = spec.ContextWindow
			}

			maxOut := 0
			if hasPi && piInfo.MaxOutput > 0 {
				maxOut = piInfo.MaxOutput
			}
			if hasSpec && spec.MaxOutput > 0 {
				maxOut = spec.MaxOutput
			}

			reasoning := false
			if hasPi {
				reasoning = piInfo.Reasoning
			}
			if hasSpec {
				reasoning = spec.Thinking
			}

			var input []string
			if hasSpec {
				if spec.Vision {
					input = []string{"text", "image"}
				} else {
					input = []string{"text"}
				}
			} else if hasPi && len(piInfo.Input) > 0 {
				input = append([]string(nil), piInfo.Input...)
			} else if strings.TrimSpace(rt.DefaultModel) == mid {
				input = []string{"text", "image"}
			} else {
				input = []string{"text"}
			}

			source := "route"
			if hasPi {
				if piInfo.Source != "" {
					source = piInfo.Source
				} else {
					source = "pi"
				}
			}

			api := rt.API
			if api == "" && hasPi {
				api = piInfo.API
			}

			out = append(out, pirpc.ModelInfo{
				ID:                 provKey + "/" + mid,
				Provider:           provKey,
				ModelID:            mid,
				Name:               name,
				ContextWindow:      ctxWin,
				MaxOutput:          maxOut,
				Reasoning:          reasoning,
				Input:              input,
				Source:             source,
				RouteID:            rt.RouteID,
				RouteName:          rt.DisplayName,
				RouteKind:          rt.Kind,
				API:                api,
				CredentialStatus:   rt.CredentialStatus,
				CatalogVisible:     true,
				CredentialReady:    credReady,
				Selectable:         selectable,
				UnselectableReason: reason,
				Active:             rs.ActiveSelection.RouteID == rt.RouteID && rs.ActiveSelection.ModelID == mid,
			})
		}

		// Deterministic order: explicit overrides -> live Pi catalog -> defaultModel.
		for _, mid := range overrideOrder {
			emitModel(mid)
		}
		for _, mid := range piOrder {
			emitModel(mid)
		}
		if dm := strings.TrimSpace(rt.DefaultModel); dm != "" {
			emitModel(dm)
		}
	}

	// Preserve any unmanaged / manual / profile Pi models so non-managed Pi setups continue working.
	for _, m := range piModels {
		if consumedProviders[m.Provider] {
			continue
		}
		entry := m
		entry.CatalogVisible = true
		entry.CredentialReady = true
		entry.Selectable = piMode
		if !piMode {
			entry.UnselectableReason = "pi_rpc_required"
		}
		out = append(out, entry)
	}

	activeModel := ""
	if rs != nil && strings.TrimSpace(rs.ActiveSelection.RouteID) != "" && strings.TrimSpace(rs.ActiveSelection.ModelID) != "" {
		activeModel = "pt-rt-" + strings.TrimSpace(rs.ActiveSelection.RouteID) + "/" + strings.TrimSpace(rs.ActiveSelection.ModelID)
	}
	return out, activeModel
}

// validateNativeSelectionModel verifies that a native route selection refers to a known model
// (either explicitly declared on the route or present in the live Pi catalog when in pi_rpc mode).
// Custom routes are strictly validated inside store.SelectRoute's SQLite transaction.
func (rc *routesAPIContext) validateNativeSelectionModel(ctx context.Context, in store.SelectRouteInput) error {
	var (
		piLoaded bool
		piModels []pirpc.ModelInfo
	)
	loadPiModels := func() []pirpc.ModelInfo {
		if piLoaded {
			return piModels
		}
		piLoaded = true
		if !in.DirectMode && rc.piCli != nil {
			if list, _, err := rc.piCli.ListModels(ctx); err == nil {
				piModels = list
			}
		}
		return piModels
	}

	checkTarget := func(routeID, modelID string) error {
		routeID = strings.TrimSpace(routeID)
		modelID = strings.TrimSpace(modelID)
		if routeID == "" || modelID == "" {
			return nil
		}
		rt, err := rc.st.GetRouteView(ctx, routeID)
		if err != nil {
			// Let store.SelectRoute handle ErrRouteNotFound atomically inside tx.
			return nil
		}
		if rt.Kind != "native" {
			return nil
		}
		if rt.HasDeclaredModel(modelID) {
			return nil
		}
		nativeProv := strings.TrimSpace(rt.NativeProvider)
		if nativeProv != "" {
			if _, ok := pirpc.FindNativeProviderModel(pirpc.DefaultSourcePolicy(), nativeProv, modelID); ok {
				return nil
			}
		}
		if !in.DirectMode {
			models := loadPiModels()
			provKey := "pt-rt-" + rt.RouteID
			for _, m := range models {
				if m.ModelID == modelID && (m.Provider == provKey || (nativeProv != "" && m.Provider == nativeProv)) {
					return nil
				}
			}
		}
		return fmt.Errorf("%w: %s", store.ErrModelNotFound, modelID)
	}

	if err := checkTarget(in.RouteID, in.ModelID); err != nil {
		return err
	}
	if in.SummaryMode == store.SummaryStatusExplicit {
		if err := checkTarget(in.SummaryRouteID, in.SummaryModelID); err != nil {
			return err
		}
	}
	return nil
}
