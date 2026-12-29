package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func isFactoryDefaultSettings(cfg AppSettings) bool {
	if strings.TrimSpace(cfg.BaseURL) == "http://127.0.0.1:8790/v1" && strings.TrimSpace(cfg.APIKey) == "" {
		if strings.TrimSpace(cfg.DefaultModel) == "gemini-4-carbon" && strings.TrimSpace(cfg.ModelsSource) == "" {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(cfg.RuntimeMode), "pi_rpc") && strings.TrimSpace(cfg.ModelsSource) == "" {
			return true
		}
	}
	return false
}

func splitFirstSlash(spec string) (string, string) {
	spec = strings.TrimSpace(spec)
	if i := strings.IndexByte(spec, '/'); i > 0 && i < len(spec)-1 {
		return spec[:i], spec[i+1:]
	}
	return "", spec
}

func mapLegacyProviderTypeForMigration(providerType, runtimeMode string) (string, bool) {
	if api, ok := NormalizeLegacyProviderToAPI(providerType); ok {
		return api, true
	}
	if IsSupportedProtocol(providerType) {
		return strings.TrimSpace(providerType), true
	}
	if strings.EqualFold(strings.TrimSpace(providerType), "anthropic") &&
		strings.EqualFold(strings.TrimSpace(runtimeMode), "pi_rpc") {
		return "anthropic-messages", true
	}
	return "", false
}

func buildLegacyRoutePlan(cfg AppSettings) (
	ok bool,
	api string,
	baseURL string,
	authMode string,
	defaultModel string,
	overrides RouteModelOverrides,
	summaryStatus string,
	summaryModel string,
	summaryUnresolvedRaw string,
) {
	if isFactoryDefaultSettings(cfg) {
		return false, "", "", "", "", RouteModelOverrides{}, SummaryStatusFollowActive, "", ""
	}
	api, apiOK := mapLegacyProviderTypeForMigration(cfg.ProviderType, cfg.RuntimeMode)
	if !apiOK {
		return false, "", "", "", "", RouteModelOverrides{}, SummaryStatusFollowActive, "", ""
	}
	baseURL, err := ValidateBaseURLSyntax(cfg.BaseURL, true)
	if err != nil {
		return false, "", "", "", "", RouteModelOverrides{}, SummaryStatusFollowActive, "", ""
	}

	directMode := strings.EqualFold(strings.TrimSpace(cfg.RuntimeMode), "direct")
	opaqueIDs := directMode || strings.EqualFold(strings.TrimSpace(cfg.ModelsSource), "upstream")

	if strings.TrimSpace(cfg.APIKey) != "" {
		authMode = AuthModeRequired
	} else if directMode && IsLoopbackBaseURL(baseURL) {
		authMode = AuthModeNone
	} else {
		authMode = AuthModeRequired
	}

	rawDefault := strings.TrimSpace(cfg.DefaultModel)
	rawSummary := strings.TrimSpace(cfg.SummaryModel)

	seenModels := make(map[string]bool)
	addModel := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seenModels[id] {
			return
		}
		seenModels[id] = true
		overrides.Models = append(overrides.Models, CustomModelSpec{
			ID:     id,
			Name:   id,
			Vision: true,
		})
	}

	if opaqueIDs {
		defaultModel = rawDefault
		if defaultModel != "" {
			addModel(defaultModel)
		}
		for _, m := range cfg.Models {
			addModel(m)
		}
		switch {
		case rawSummary == "":
			summaryStatus = SummaryStatusFollowActive
		case directMode:
			summaryStatus = SummaryStatusExplicit
			summaryModel = rawSummary
			addModel(rawSummary)
		default:
			// Managed Pi with ModelsSource == "upstream":
			// Only resolve if rawSummary matches DefaultModel or is in Models;
			// otherwise isolate as unresolved per §5.1.1.
			if rawSummary == rawDefault || seenModels[rawSummary] {
				summaryStatus = SummaryStatusExplicit
				summaryModel = rawSummary
			} else {
				summaryStatus = SummaryStatusUnresolved
				summaryUnresolvedRaw = rawSummary
			}
		}
	} else {
		// Managed Pi with ModelsSource == "": split first "/" for provider prefix.
		defProv, defID := splitFirstSlash(rawDefault)
		if defProv == "" {
			defProv = "tavern"
		}
		overrides.LegacyProvider = defProv
		defaultModel = defID
		if defaultModel != "" {
			addModel(defaultModel)
		}
		for _, m := range cfg.Models {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			pr, id := splitFirstSlash(m)
			if pr == "" || pr == defProv {
				addModel(id)
			} else {
				overrides.LegacySkipped = append(overrides.LegacySkipped, m)
			}
		}
		if rawSummary == "" {
			summaryStatus = SummaryStatusFollowActive
		} else {
			sumProv, sumID := splitFirstSlash(rawSummary)
			if rawSummary == rawDefault || sumProv == "" || sumProv == defProv {
				summaryStatus = SummaryStatusExplicit
				summaryModel = sumID
				addModel(sumID)
			} else {
				summaryStatus = SummaryStatusUnresolved
				summaryUnresolvedRaw = rawSummary
			}
		}
	}

	return true, api, baseURL, authMode, defaultModel, overrides, summaryStatus, summaryModel, summaryUnresolvedRaw
}

// migrateLegacyRoutes runs idempotently inside Store.Open within a single BEGIN IMMEDIATE transaction.
// It never mutates app_settings['main'] so downgrade to an older binary remains intact.
func (s *Store) migrateLegacyRoutes() error {
	ctx := context.Background()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var existingSchema int64
		err := conn.QueryRowContext(ctx, `SELECT schema_version FROM route_selection WHERE id = 1`).Scan(&existingSchema)
		if err == nil && existingSchema >= 1 {
			// Already migrated: strict no-op.
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		now := time.Now().UnixMilli()
		var rawSettings string
		err = conn.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = 'main'`).Scan(&rawSettings)
		if errors.Is(err, sql.ErrNoRows) || strings.TrimSpace(rawSettings) == "" {
			_, err = conn.ExecContext(ctx, `
				INSERT INTO route_selection (
					id, active_route_id, active_model_id,
					summary_status, summary_route_id, summary_model_id, summary_unresolved_raw,
					config_version, schema_version, updated_at
				) VALUES (1, NULL, '', 'follow_active', NULL, '', '', 1, 1, ?)
			`, now)
			return err
		}
		if err != nil {
			return err
		}

		cfg := DefaultAppSettings()
		if err := json.Unmarshal([]byte(rawSettings), &cfg); err != nil {
			_, err = conn.ExecContext(ctx, `
				INSERT INTO route_selection (
					id, active_route_id, active_model_id,
					summary_status, summary_route_id, summary_model_id, summary_unresolved_raw,
					config_version, schema_version, updated_at
				) VALUES (1, NULL, '', 'follow_active', NULL, '', '', 1, 1, ?)
			`, now)
			return err
		}

		ok, api, baseURL, authMode, defaultModel, overrides, sumStatus, sumModel, sumUnresolved := buildLegacyRoutePlan(cfg)
		if !ok {
			_, err = conn.ExecContext(ctx, `
				INSERT INTO route_selection (
					id, active_route_id, active_model_id,
					summary_status, summary_route_id, summary_model_id, summary_unresolved_raw,
					config_version, schema_version, updated_at
				) VALUES (1, NULL, '', 'follow_active', NULL, '', '', 1, 1, ?)
			`, now)
			return err
		}

		overridesJSON, _ := json.Marshal(overrides)
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO provider_routes (
				id, display_name, kind, native_provider, provider_brand,
				api, base_url, auth_mode, credential_ref, default_model,
				model_overrides_json, compat_json, version, created_at, updated_at
			) VALUES (?, '默认线路', 'custom', '', '', ?, ?, ?, NULL, ?, ?, '{}', 1, ?, ?)
		`, LegacyRouteID, api, baseURL, authMode, defaultModel, string(overridesJSON), now, now); err != nil {
			return err
		}

		if strings.TrimSpace(cfg.APIKey) != "" {
			credRef, err := newRandomCredentialRef()
			if err != nil {
				return err
			}
			canonEndpoint := CanonicalEndpointForRoute("custom", "", baseURL)
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO route_credentials (
					credential_ref, route_id, canonical_endpoint, canonical_api,
					secret_value, credential_version, revoked_at, updated_at
				) VALUES (?, ?, ?, ?, ?, 1, 0, ?)
			`, credRef, LegacyRouteID, canonEndpoint, api, cfg.APIKey, now); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE provider_routes SET credential_ref = ?, updated_at = ? WHERE id = ?
			`, credRef, now, LegacyRouteID); err != nil {
				return err
			}
		}

		var activeRouteArg any = nil
		activeModelArg := ""
		if defaultModel != "" {
			activeRouteArg = LegacyRouteID
			activeModelArg = defaultModel
		}
		var sumRouteArg any = nil
		if sumStatus == SummaryStatusExplicit {
			sumRouteArg = LegacyRouteID
		}

		_, err = conn.ExecContext(ctx, `
			INSERT INTO route_selection (
				id, active_route_id, active_model_id,
				summary_status, summary_route_id, summary_model_id, summary_unresolved_raw,
				config_version, schema_version, updated_at
			) VALUES (1, ?, ?, ?, ?, ?, ?, 1, 1, ?)
		`, activeRouteArg, activeModelArg, sumStatus, sumRouteArg, sumModel, sumUnresolved, now)
		return err
	})
}

// syncLegacyRouteFromSettings keeps rt_legacy_v1 synchronized when SaveSettings is
// called in legacy single-config mode (0 routes or only rt_legacy_v1). When multiple
// routes or non-legacy routes exist, this is a strict no-op so old forms never overwrite
// multi-route credentials or selections.
//
// Crucially, saving non-credential preferences (explicitNewKey == false && explicitClear == false)
// NEVER touches route_credentials, credential_ref, auth_mode, revoked_at, or credential_version,
// so revoked or rotated credentials can never be resurrected or reverted from app_settings['main'].
func (s *Store) syncLegacyRouteFromSettings(ctx context.Context, prev, cfg AppSettings, explicitNewKey, explicitClear bool) error {
	multi, err := s.HasMultipleOrCustomRoutes(ctx)
	if err != nil || multi {
		return err
	}
	ok, api, baseURL, authMode, defaultModel, overrides, sumStatus, sumModel, sumUnresolved := buildLegacyRoutePlan(cfg)
	if !ok {
		return nil
	}
	providerFieldsChanged := strings.TrimSpace(prev.ProviderType) != strings.TrimSpace(cfg.ProviderType) ||
		strings.TrimSpace(prev.BaseURL) != strings.TrimSpace(cfg.BaseURL) ||
		strings.TrimSpace(prev.DefaultModel) != strings.TrimSpace(cfg.DefaultModel) ||
		strings.TrimSpace(prev.ModelsSource) != strings.TrimSpace(cfg.ModelsSource) ||
		strings.TrimSpace(prev.SummaryModel) != strings.TrimSpace(cfg.SummaryModel) ||
		strings.TrimSpace(prev.RuntimeMode) != strings.TrimSpace(cfg.RuntimeMode) ||
		!stringSliceEqual(prev.Models, cfg.Models)
	if !explicitNewKey && !explicitClear && !providerFieldsChanged {
		// Pure preference save (e.g. cacheTtlSeconds, temperature, hotWindowTurns):
		// leave rt_legacy_v1, its credential state, and route_selection untouched.
		return nil
	}
	now := time.Now().UnixMilli()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}
		var (
			currAPI      string
			currBaseURL  string
			currAuthMode string
			currCredRef  sql.NullString
		)
		err = conn.QueryRowContext(ctx, `
			SELECT api, base_url, auth_mode, credential_ref
			FROM provider_routes
			WHERE id = ?
		`, LegacyRouteID).Scan(&currAPI, &currBaseURL, &currAuthMode, &currCredRef)
		if errors.Is(err, sql.ErrNoRows) {
			// Fresh DB using legacy SaveSettings or deleted legacy route: do not auto-create rt_legacy_v1.
			return nil
		}
		if err != nil {
			return err
		}

		var prevCredVer int64
		_ = conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(credential_version), 0) FROM route_credentials WHERE route_id = ?`, LegacyRouteID).Scan(&prevCredVer)

		scopeChanged := CanonicalEndpointForRoute("custom", "", currBaseURL) != CanonicalEndpointForRoute("custom", "", baseURL) ||
			strings.TrimSpace(currAPI) != strings.TrimSpace(api)

		overridesJSON, _ := json.Marshal(overrides)

		// Determine credential & auth_mode transition without EVER resurrecting revoked/old keys.
		switch {
		case scopeChanged:
			// Endpoint or protocol changed: detach old credential.
			if _, err := conn.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = NULL WHERE id = ?`, LegacyRouteID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM route_credentials WHERE route_id = ?`, LegacyRouteID); err != nil {
				return err
			}
			nextAuth := AuthModeRequired
			if !explicitNewKey && authMode == AuthModeNone {
				nextAuth = AuthModeNone
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE provider_routes
				SET api = ?, base_url = ?, auth_mode = ?, default_model = ?,
				    model_overrides_json = ?, version = version + 1, updated_at = ?
				WHERE id = ?
			`, api, baseURL, nextAuth, defaultModel, string(overridesJSON), now, LegacyRouteID); err != nil {
				return err
			}
			if explicitNewKey && ValidateCredentialSecret(cfg.APIKey) == nil {
				credRef, err := newRandomCredentialRef()
				if err != nil {
					return err
				}
				canonEndpoint := CanonicalEndpointForRoute("custom", "", baseURL)
				if _, err := conn.ExecContext(ctx, `
					INSERT INTO route_credentials (
						credential_ref, route_id, canonical_endpoint, canonical_api,
						secret_value, credential_version, revoked_at, updated_at
					) VALUES (?, ?, ?, ?, ?, ?, 0, ?)
				`, credRef, LegacyRouteID, canonEndpoint, api, cfg.APIKey, prevCredVer+1, now); err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `
					UPDATE provider_routes SET auth_mode = 'required', credential_ref = ?, updated_at = ? WHERE id = ?
				`, credRef, now, LegacyRouteID); err != nil {
					return err
				}
			}

		case explicitClear:
			// Explicit __CLEAR__: revoke existing credential (monotonically bumping credential_version)
			// and keep auth_mode = 'required' unless direct loopback anonymous mode was intended.
			if currCredRef.Valid && currCredRef.String != "" {
				if _, err := conn.ExecContext(ctx, `
					UPDATE route_credentials
					SET revoked_at = ?, secret_value = '', credential_version = ?, updated_at = ?
					WHERE route_id = ? AND credential_ref = ?
				`, now, prevCredVer+1, now, LegacyRouteID, currCredRef.String); err != nil {
					return err
				}
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE provider_routes
				SET api = ?, base_url = ?, default_model = ?,
				    model_overrides_json = ?, version = version + 1, updated_at = ?
				WHERE id = ?
			`, api, baseURL, defaultModel, string(overridesJSON), now, LegacyRouteID); err != nil {
				return err
			}

		case explicitNewKey:
			// Explicit new key supplied: rotate monotonically with fresh credential_ref.
			if err := ValidateCredentialSecret(cfg.APIKey); err != nil {
				return err
			}
			credRef, err := newRandomCredentialRef()
			if err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = NULL WHERE id = ?`, LegacyRouteID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM route_credentials WHERE route_id = ?`, LegacyRouteID); err != nil {
				return err
			}
			canonEndpoint := CanonicalEndpointForRoute("custom", "", baseURL)
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO route_credentials (
					credential_ref, route_id, canonical_endpoint, canonical_api,
					secret_value, credential_version, revoked_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, 0, ?)
			`, credRef, LegacyRouteID, canonEndpoint, api, cfg.APIKey, prevCredVer+1, now); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE provider_routes
				SET api = ?, base_url = ?, auth_mode = 'required', credential_ref = ?, default_model = ?,
				    model_overrides_json = ?, version = version + 1, updated_at = ?
				WHERE id = ?
			`, api, baseURL, credRef, defaultModel, string(overridesJSON), now, LegacyRouteID); err != nil {
				return err
			}

		default:
			// Same scope, no explicit key change: preserve auth_mode, credential_ref, and route_credentials verbatim!
			if _, err := conn.ExecContext(ctx, `
				UPDATE provider_routes
				SET default_model = ?, model_overrides_json = ?, version = version + 1, updated_at = ?
				WHERE id = ?
			`, defaultModel, string(overridesJSON), now, LegacyRouteID); err != nil {
				return err
			}
		}

		var activeRouteArg any = nil
		activeModelArg := ""
		if defaultModel != "" {
			activeRouteArg = LegacyRouteID
			activeModelArg = defaultModel
		}
		var sumRouteArg any = nil
		if sumStatus == SummaryStatusExplicit {
			sumRouteArg = LegacyRouteID
		}

		_, err = conn.ExecContext(ctx, `
			UPDATE route_selection
			SET active_route_id = ?, active_model_id = ?,
			    summary_status = ?, summary_route_id = ?, summary_model_id = ?, summary_unresolved_raw = ?,
			    config_version = ?, updated_at = ?
			WHERE id = 1
		`, activeRouteArg, activeModelArg, sumStatus, sumRouteArg, sumModel, sumUnresolved, currConfigVer+1, now)
		return err
	})
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
