package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// allowsTrustedRouteOp enforces the P1 §4.1 / §4.1.1 trust boundary for route mutations,
// credential mutations, and outbound probes:
// - Desktop mode (op != nil): requires exact DesktopOperator header, origin, Sec-Fetch-Site, loopback.
// - Local --web mode (op == nil): requires loopback RemoteAddr + same-origin (rejects LAN visitors,
//   cross-origin requests, and sandboxed Origin: null iframes).
func allowsTrustedRouteOp(r *http.Request, op *DesktopOperator, method string, requireJSON bool) bool {
	if r == nil || r.Method != method {
		return false
	}
	if op != nil {
		return op.AllowsMethod(r, method, requireJSON)
	}
	if !operatorLoopback(r.RemoteAddr) {
		return false
	}
	if origins := r.Header.Values("Origin"); len(origins) > 0 {
		if len(origins) != 1 || origins[0] == "" || origins[0] == "null" {
			return false
		}
		u, err := url.Parse(origins[0])
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return false
		}
		if !strings.EqualFold(u.Host, r.Host) || !store.IsLoopbackBaseURL(origins[0]) {
			return false
		}
	}
	if sites := r.Header.Values("Sec-Fetch-Site"); len(sites) > 0 {
		if len(sites) != 1 {
			return false
		}
		if sites[0] != "same-origin" && sites[0] != "none" {
			return false
		}
	}
	return true
}

func writeRouteStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrUnsupportedProtocol):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_protocol"})
	case errors.Is(err, store.ErrInvalidAuthModeScope):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_auth_mode_scope"})
	case errors.Is(err, store.ErrInvalidCredentialSyntax):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_credential_syntax"})
	case errors.Is(err, store.ErrInvalidRouteShape):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
	case errors.Is(err, store.ErrRouteNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "route_not_found"})
	case errors.Is(err, store.ErrRevisionConflict):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "revision_conflict"})
	case errors.Is(err, store.ErrCredentialScopeMismatch):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "credential_scope_mismatch"})
	case errors.Is(err, store.ErrCredentialMissing), errors.Is(err, store.ErrCredentialRevoked):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "credential_required"})
	case errors.Is(err, store.ErrModelNotFound):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "model_not_found"})
	case errors.Is(err, store.ErrCapabilityUnsupported):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "capability_unsupported"})
	case errors.Is(err, agent.ErrInvalidOutboundURL), errors.Is(err, agent.ErrOutboundBlocked):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_outbound_url"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "routes_unavailable"})
	}
}

func readStrictJSONBody(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, store.MaxRoutePayloadBytes))
	if err != nil {
		return nil, store.ErrInvalidRouteShape
	}
	return store.DecodeStrictJSONObject(raw, store.MaxRoutePayloadBytes)
}

func jsonInt64Field(obj map[string]any, key string) (int64, bool, error) {
	v, exists := obj[key]
	if !exists {
		return 0, false, nil
	}
	num, ok := v.(json.Number)
	if !ok {
		return 0, true, store.ErrInvalidRouteShape
	}
	n, err := num.Int64()
	if err != nil {
		return 0, true, store.ErrInvalidRouteShape
	}
	return n, true, nil
}

func jsonStringField(obj map[string]any, key string) (string, bool, error) {
	v, exists := obj[key]
	if !exists {
		return "", false, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", true, store.ErrInvalidRouteShape
	}
	return s, true, nil
}

func parseCustomModelsArray(raw any) ([]store.CustomModelSpec, error) {
	if raw == nil {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, store.ErrInvalidRouteShape
	}
	if len(arr) > store.MaxRouteModels {
		return nil, store.ErrInvalidRouteShape
	}
	out := make([]store.CustomModelSpec, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, store.ErrInvalidRouteShape
		}
		var spec store.CustomModelSpec
		for k, v := range m {
			switch k {
			case "id":
				s, ok := v.(string)
				if !ok {
					return nil, store.ErrInvalidRouteShape
				}
				spec.ID = s
			case "name":
				s, ok := v.(string)
				if !ok {
					return nil, store.ErrInvalidRouteShape
				}
				spec.Name = s
			case "contextWindow":
				num, ok := v.(json.Number)
				if !ok {
					return nil, store.ErrInvalidRouteShape
				}
				n, err := num.Int64()
				if err != nil {
					return nil, store.ErrInvalidRouteShape
				}
				spec.ContextWindow = int(n)
			case "maxOutput":
				num, ok := v.(json.Number)
				if !ok {
					return nil, store.ErrInvalidRouteShape
				}
				n, err := num.Int64()
				if err != nil {
					return nil, store.ErrInvalidRouteShape
				}
				spec.MaxOutput = int(n)
			case "vision":
				b, ok := v.(bool)
				if !ok {
					return nil, store.ErrInvalidRouteShape
				}
				spec.Vision = b
			case "thinking":
				b, ok := v.(bool)
				if !ok {
					return nil, store.ErrInvalidRouteShape
				}
				spec.Thinking = b
			case "compat":
				cm, err := store.ParseRouteCompatMap(v)
				if err != nil {
					return nil, err
				}
				spec.Compat = cm
			default:
				return nil, store.ErrInvalidRouteShape
			}
		}
		out = append(out, spec)
	}
	return out, nil
}

func checkAllowedKeys(obj map[string]any, allowed map[string]bool) error {
	for k := range obj {
		if !allowed[k] {
			return store.ErrInvalidRouteShape
		}
	}
	return nil
}

type routesAPIContext struct {
	st       *store.Store
	eng      *agent.Engine
	piCli    *pirpc.Client
	op       *DesktopOperator
	catchups *catchupBook
	dataDir  string
}

func (rc *routesAPIContext) syncProjectionAfterMutation(ctx context.Context) (string, bool, string) {
	if strings.TrimSpace(rc.dataDir) == "" {
		return "missing", false, ""
	}
	cfg, err := rc.st.GetSettings(ctx, false)
	if err == nil && strings.EqualFold(strings.TrimSpace(cfg.RuntimeMode), "direct") {
		// Standalone direct mode never touches <dataDir>/pi/ files (§5.1).
		return inspectPiModelsConfig(rc.dataDir), false, ""
	}
	kind, updated, notice, pErr := ReconcileManagedPiProjection(ctx, rc.st, rc.dataDir, rc.piCli, true)
	if pErr != nil {
		return kind, updated, "托管 Pi 投影同步待恢复，出站前将自动重试或阻断。"
	}
	return kind, updated, notice
}

func (rc *routesAPIContext) handleGetRoutes(w http.ResponseWriter, r *http.Request) {
	state, err := rc.st.GetRoutesState(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "routes_unavailable"})
		return
	}
	piKind, _, _ := InspectManagedProjection(r.Context(), rc.st, rc.dataDir)
	if piKind == "legacy_managed" {
		piKind = "managed"
	}
	piNotice := ""
	if piKind == "manual" {
		piNotice = manualPiModelsNotice
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configVersion":   state.ConfigVersion,
		"schemaVersion":   state.SchemaVersion,
		"activeSelection": state.ActiveSelection,
		"routes":          state.Routes,
		"piModelsConfig":  piKind,
		"piModelsNotice":  piNotice,
	})
}

func (rc *routesAPIContext) handlePostRoutes(w http.ResponseWriter, r *http.Request) {
	if !allowsTrustedRouteOp(r, rc.op, http.MethodPost, true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
		return
	}
	obj, err := readStrictJSONBody(w, r)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	allowed := map[string]bool{
		"configVersion": true, "displayName": true, "kind": true,
		"nativeProvider": true, "providerBrand": true, "api": true,
		"baseUrl": true, "authMode": true, "defaultModel": true,
		"models": true, "compat": true, "apiKey": true,
	}
	if err := checkAllowedKeys(obj, allowed); err != nil {
		writeRouteStoreError(w, err)
		return
	}

	var in store.CreateRouteInput
	if v, ok, err := jsonInt64Field(obj, "configVersion"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		in.ConfigVersion = v
	}
	if v, _, err := jsonStringField(obj, "displayName"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.DisplayName = v
	}
	if v, _, err := jsonStringField(obj, "kind"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.Kind = v
	}
	if v, _, err := jsonStringField(obj, "nativeProvider"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.NativeProvider = v
	}
	if v, _, err := jsonStringField(obj, "providerBrand"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.ProviderBrand = v
	}
	if v, _, err := jsonStringField(obj, "api"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.API = v
	}
	if v, _, err := jsonStringField(obj, "baseUrl"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.BaseURL = v
	}
	if v, _, err := jsonStringField(obj, "authMode"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.AuthMode = v
	}
	if v, _, err := jsonStringField(obj, "defaultModel"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.DefaultModel = v
	}
	if v, _, err := jsonStringField(obj, "apiKey"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.APIKey = v
	}
	if rawModels, exists := obj["models"]; exists {
		models, err := parseCustomModelsArray(rawModels)
		if err != nil {
			writeRouteStoreError(w, err)
			return
		}
		in.Models = models
	}
	if rawCompat, exists := obj["compat"]; exists {
		cm, err := store.ParseRouteCompatMap(rawCompat)
		if err != nil {
			writeRouteStoreError(w, err)
			return
		}
		in.Compat = cm
	}

	// Validate outbound URL against SSRF policy before persisting when baseUrl is non-empty.
	if strings.TrimSpace(in.BaseURL) != "" {
		if _, err := rc.eng.ValidateOutboundURL(in.BaseURL); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_outbound_url"})
			return
		}
	}

	route, configVer, err := rc.st.CreateRoute(r.Context(), in)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	piKind, piUpdated, piNotice := rc.syncProjectionAfterMutation(r.Context())
	if rc.piCli != nil {
		rc.piCli.RetireAllWorkers()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configVersion":   configVer,
		"route":           route,
		"piModelsConfig":  piKind,
		"piModelsUpdated": piUpdated,
		"piModelsNotice":  piNotice,
	})
}

func (rc *routesAPIContext) handlePutRoutes(w http.ResponseWriter, r *http.Request) {
	if !allowsTrustedRouteOp(r, rc.op, http.MethodPut, true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
		return
	}
	obj, err := readStrictJSONBody(w, r)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	allowed := map[string]bool{
		"routeId": true, "version": true, "displayName": true,
		"providerBrand": true, "api": true, "baseUrl": true,
		"authMode": true, "defaultModel": true, "models": true, "compat": true,
	}
	if err := checkAllowedKeys(obj, allowed); err != nil {
		writeRouteStoreError(w, err)
		return
	}

	var in store.UpdateRouteInput
	if v, ok, err := jsonStringField(obj, "routeId"); err != nil || !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
		return
	} else {
		in.RouteID = v
	}
	if v, ok, err := jsonInt64Field(obj, "version"); err != nil || !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
		return
	} else {
		in.Version = v
	}
	if v, ok, err := jsonStringField(obj, "displayName"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		in.DisplayName = &v
	}
	if v, ok, err := jsonStringField(obj, "providerBrand"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		in.ProviderBrand = &v
	}
	if v, ok, err := jsonStringField(obj, "api"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		in.API = &v
	}
	if v, ok, err := jsonStringField(obj, "baseUrl"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		if strings.TrimSpace(v) != "" {
			if _, uErr := rc.eng.ValidateOutboundURL(v); uErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_outbound_url"})
				return
			}
		}
		in.BaseURL = &v
	}
	if v, ok, err := jsonStringField(obj, "authMode"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		in.AuthMode = &v
		in.AuthModeExplicit = true
	}
	if v, ok, err := jsonStringField(obj, "defaultModel"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else if ok {
		in.DefaultModel = &v
	}
	if rawModels, exists := obj["models"]; exists {
		models, err := parseCustomModelsArray(rawModels)
		if err != nil {
			writeRouteStoreError(w, err)
			return
		}
		in.Models = &models
	}
	if rawCompat, exists := obj["compat"]; exists {
		cm, err := store.ParseRouteCompatMap(rawCompat)
		if err != nil {
			writeRouteStoreError(w, err)
			return
		}
		in.Compat = cm
		in.CompatExplicit = true
	}

	res, err := rc.st.UpdateRoute(r.Context(), in)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	if res.CredentialDetached || res.BudgetCleared {
		rc.catchups.revokeAll(r.Context(), rc.st)
	}
	piKind, piUpdated, piNotice := rc.syncProjectionAfterMutation(r.Context())
	if rc.piCli != nil {
		rc.piCli.RetireAllWorkers()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configVersion":      res.ConfigVersion,
		"route":              res.Route,
		"credentialDetached": res.CredentialDetached,
		"budgetCleared":      res.BudgetCleared,
		"piModelsConfig":     piKind,
		"piModelsUpdated":    piUpdated,
		"piModelsNotice":     piNotice,
	})
}

func (rc *routesAPIContext) handleDeleteRoutes(w http.ResponseWriter, r *http.Request) {
	routeID := strings.TrimSpace(r.URL.Query().Get("routeId"))
	verStr := strings.TrimSpace(r.URL.Query().Get("version"))
	hasQuery := routeID != "" || verStr != ""

	if !allowsTrustedRouteOp(r, rc.op, http.MethodDelete, !hasQuery) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
		return
	}

	var version int64
	if hasQuery {
		v, err := strconv.ParseInt(verStr, 10, 64)
		if err != nil || routeID == "" || v < 1 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
			return
		}
		version = v
	} else {
		obj, err := readStrictJSONBody(w, r)
		if err != nil {
			writeRouteStoreError(w, err)
			return
		}
		if err := checkAllowedKeys(obj, map[string]bool{"routeId": true, "version": true}); err != nil {
			writeRouteStoreError(w, err)
			return
		}
		id, okID, errID := jsonStringField(obj, "routeId")
		v, okV, errV := jsonInt64Field(obj, "version")
		if errID != nil || errV != nil || !okID || !okV {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
			return
		}
		routeID, version = id, v
	}

	res, err := rc.st.DeleteRoute(r.Context(), routeID, version)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	rc.catchups.revokeAll(r.Context(), rc.st)
	piKind, piUpdated, piNotice := rc.syncProjectionAfterMutation(r.Context())
	if rc.piCli != nil {
		rc.piCli.RetireAllWorkers()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"configVersion":   res.ConfigVersion,
		"activeSelection": res.ActiveSelection,
		"piModelsConfig":  piKind,
		"piModelsUpdated": piUpdated,
		"piModelsNotice":  piNotice,
	})
}

func (rc *routesAPIContext) handlePostRoutesSelect(w http.ResponseWriter, r *http.Request) {
	if !allowsTrustedRouteOp(r, rc.op, http.MethodPost, true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
		return
	}
	obj, err := readStrictJSONBody(w, r)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	allowed := map[string]bool{
		"configVersion": true, "routeId": true, "modelId": true,
		"summaryMode": true, "summaryRouteId": true, "summaryModelId": true,
	}
	if err := checkAllowedKeys(obj, allowed); err != nil {
		writeRouteStoreError(w, err)
		return
	}

	var in store.SelectRouteInput
	if v, ok, err := jsonInt64Field(obj, "configVersion"); err != nil || !ok || v < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
		return
	} else {
		in.ConfigVersion = v
	}
	if v, _, err := jsonStringField(obj, "routeId"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.RouteID = v
	}
	if v, _, err := jsonStringField(obj, "modelId"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.ModelID = v
	}
	if v, _, err := jsonStringField(obj, "summaryMode"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.SummaryMode = v
	}
	if v, _, err := jsonStringField(obj, "summaryRouteId"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.SummaryRouteID = v
	}
	if v, _, err := jsonStringField(obj, "summaryModelId"); err != nil {
		writeRouteStoreError(w, err)
		return
	} else {
		in.SummaryModelID = v
	}

	if cfg, err := rc.st.GetSettings(r.Context(), false); err == nil {
		in.DirectMode = !rc.eng.UsePiRPC(cfg)
	}

	if err := rc.validateNativeSelectionModel(r.Context(), in); err != nil {
		writeRouteStoreError(w, err)
		return
	}

	res, err := rc.st.SelectRoute(r.Context(), in)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	catchupRevoked := rc.catchups.revokeAll(r.Context(), rc.st)
	writeJSON(w, http.StatusOK, map[string]any{
		"configVersion":   res.ConfigVersion,
		"activeSelection": res.ActiveSelection,
		"budgetCleared":   res.BudgetCleared,
		"catchupRevoked":  catchupRevoked,
	})
}

func (rc *routesAPIContext) handlePostRoutesCredentials(w http.ResponseWriter, r *http.Request) {
	if !allowsTrustedRouteOp(r, rc.op, http.MethodPost, true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
		return
	}
	obj, err := readStrictJSONBody(w, r)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	allowed := map[string]bool{
		"routeId": true, "version": true, "action": true, "apiKey": true,
	}
	if err := checkAllowedKeys(obj, allowed); err != nil {
		writeRouteStoreError(w, err)
		return
	}
	routeID, okID, errID := jsonStringField(obj, "routeId")
	version, okV, errV := jsonInt64Field(obj, "version")
	action, okAct, errAct := jsonStringField(obj, "action")
	apiKey, hasKey, errKey := jsonStringField(obj, "apiKey")
	if errID != nil || errV != nil || errAct != nil || errKey != nil || !okID || !okV || !okAct {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
		return
	}

	var res store.CredentialMutationResult
	switch action {
	case "set":
		if !hasKey {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_credential_syntax"})
			return
		}
		res, err = rc.st.SetRouteCredential(r.Context(), routeID, version, apiKey)
	case "revoke":
		if hasKey && apiKey != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
			return
		}
		res, err = rc.st.RevokeRouteCredential(r.Context(), routeID, version)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
		return
	}
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	rc.catchups.revokeAll(r.Context(), rc.st)
	piKind, piUpdated, piNotice := rc.syncProjectionAfterMutation(r.Context())
	if rc.piCli != nil {
		rc.piCli.RetireAllWorkers()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"configVersion":     res.ConfigVersion,
		"routeId":           res.RouteID,
		"authMode":          res.AuthMode,
		"credentialRef":     res.CredentialRef,
		"credentialStatus":  res.CredentialStatus,
		"credentialVersion": res.CredentialVersion,
		"piModelsConfig":    piKind,
		"piModelsUpdated":   piUpdated,
		"piModelsNotice":    piNotice,
	})
}

func (rc *routesAPIContext) handlePostRoutesProbe(w http.ResponseWriter, r *http.Request) {
	if !allowsTrustedRouteOp(r, rc.op, http.MethodPost, true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
		return
	}
	obj, err := readStrictJSONBody(w, r)
	if err != nil {
		writeRouteStoreError(w, err)
		return
	}
	allowed := map[string]bool{
		"mode": true, "routeId": true, "api": true,
		"baseUrl": true, "authMode": true, "apiKey": true,
	}
	if err := checkAllowedKeys(obj, allowed); err != nil {
		writeRouteStoreError(w, err)
		return
	}

	mode, _, errMode := jsonStringField(obj, "mode")
	routeID, hasRouteID, errRID := jsonStringField(obj, "routeId")
	api, hasAPI, errAPI := jsonStringField(obj, "api")
	baseURL, hasBaseURL, errBase := jsonStringField(obj, "baseUrl")
	authMode, hasAuthMode, errAuth := jsonStringField(obj, "authMode")
	apiKey, hasAPIKey, errKey := jsonStringField(obj, "apiKey")
	if errMode != nil || errRID != nil || errAPI != nil || errBase != nil || errAuth != nil || errKey != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
		return
	}

	if mode == "" {
		if strings.TrimSpace(routeID) != "" {
			mode = "stored"
		} else {
			mode = "draft"
		}
	}

	switch mode {
	case "stored":
		// Strictly mutually exclusive: stored mode only accepts routeId (no overriding url/api/authMode/apiKey).
		if strings.TrimSpace(routeID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
			return
		}
		if hasBaseURL || hasAPI || hasAuthMode || hasAPIKey {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "credential_scope_mismatch"})
			return
		}
		verified, err := rc.st.VerifyRouteForOutbound(r.Context(), routeID, nil, rc.eng.AllowLoopbackUpstream(), false)
		if err != nil {
			writeRouteStoreError(w, err)
			return
		}
		models, err := rc.eng.ProbeModels(r.Context(), verified.API, verified.BaseURL, verified.AuthMode, verified.Secret)
		if err != nil {
			if errors.Is(err, agent.ErrInvalidOutboundURL) || errors.Is(err, agent.ErrOutboundBlocked) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_outbound_url"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":  "upstream_probe_failed",
				"detail": sanitizeProbeError(err, verified.Secret),
			})
			return
		}
		if models == nil {
			models = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"models":  models,
			"api":     verified.API,
			"routeId": verified.RouteID,
		})

	case "draft":
		// Strictly mutually exclusive: draft mode NEVER consults route_credentials or app_settings.
		if hasRouteID && strings.TrimSpace(routeID) != "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
			return
		}
		if !store.IsSupportedProtocol(api) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_protocol"})
			return
		}
		if _, err := rc.eng.ValidateOutboundURL(baseURL); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_outbound_url"})
			return
		}
		if authMode == "" {
			authMode = store.AuthModeRequired
		}
		if authMode != store.AuthModeRequired && authMode != store.AuthModeNone {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
			return
		}
		if authMode == store.AuthModeNone {
			if !store.IsLoopbackBaseURL(baseURL) || !rc.eng.AllowLoopbackUpstream() || strings.TrimSpace(apiKey) != "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_auth_mode_scope"})
				return
			}
		} else {
			if strings.TrimSpace(apiKey) == "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "credential_required"})
				return
			}
			if err := store.ValidateCredentialSecret(apiKey); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_credential_syntax"})
				return
			}
		}
		models, err := rc.eng.ProbeModels(r.Context(), api, baseURL, authMode, apiKey)
		if err != nil {
			if errors.Is(err, agent.ErrInvalidOutboundURL) || errors.Is(err, agent.ErrOutboundBlocked) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_outbound_url"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":  "upstream_probe_failed",
				"detail": sanitizeProbeError(err, apiKey),
			})
			return
		}
		if models == nil {
			models = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"models":  models,
			"api":     api,
			"routeId": "",
		})

	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_shape"})
	}
}
