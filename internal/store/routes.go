package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	LegacyRouteID = "rt_legacy_v1"

	AuthModeRequired = "required"
	AuthModeNone     = "none"

	CredentialStatusNotRequired = "not_required"
	CredentialStatusMissing     = "missing"
	CredentialStatusConfigured  = "configured"
	CredentialStatusRevoked     = "revoked"

	SummaryStatusFollowActive = "follow_active"
	SummaryStatusExplicit     = "explicit"
	SummaryStatusUnresolved   = "unresolved"
)

// ProviderRouteView is the public redacted DTO for a single provider route.
// It NEVER contains secret_value or apiKey.
type ProviderRouteView struct {
	RouteID           string              `json:"routeId"`
	DisplayName       string              `json:"displayName"`
	Kind              string              `json:"kind"`
	NativeProvider    string              `json:"nativeProvider"`
	ProviderBrand     string              `json:"providerBrand"`
	API               string              `json:"api"`
	BaseURL           string              `json:"baseUrl"`
	AuthMode          string              `json:"authMode"`
	CredentialRef     string              `json:"credentialRef"`
	CredentialStatus  string              `json:"credentialStatus"`
	CredentialVersion int64               `json:"credentialVersion"`
	DefaultModel      string              `json:"defaultModel"`
	ModelOverrides    RouteModelOverrides `json:"modelOverrides"`
	Compat            RouteCompat         `json:"compat"`
	Version           int64               `json:"version"`
	CreatedAt         int64               `json:"createdAt"`
	UpdatedAt         int64               `json:"updatedAt"`
}

// RouteSelectionView is the public DTO for route_selection (id=1).
// Database NULLs are serialized as empty strings "".
type RouteSelectionView struct {
	RouteID              string `json:"routeId"`
	ModelID              string `json:"modelId"`
	SummaryStatus        string `json:"summaryStatus"`
	SummaryRouteID       string `json:"summaryRouteId"`
	SummaryModelID       string `json:"summaryModelId"`
	SummaryUnresolvedRaw string `json:"summaryUnresolvedRaw"`
}

// RoutesStateView is the public redacted DTO returned by GET /api/routes.
type RoutesStateView struct {
	ConfigVersion   int64               `json:"configVersion"`
	SchemaVersion   int64               `json:"schemaVersion"`
	ActiveSelection RouteSelectionView  `json:"activeSelection"`
	Routes          []ProviderRouteView `json:"routes"`
}

// CreateRouteInput carries validated fields for POST /api/routes.
type CreateRouteInput struct {
	ConfigVersion  int64
	DisplayName    string
	Kind           string
	NativeProvider string
	ProviderBrand  string
	API            string
	BaseURL        string
	AuthMode       string
	DefaultModel   string
	Models         []CustomModelSpec
	Compat         *RouteCompat
	APIKey         string
}

// UpdateRouteInput carries validated fields for PUT /api/routes.
type UpdateRouteInput struct {
	RouteID           string
	Version           int64
	DisplayName       *string
	ProviderBrand     *string
	API               *string
	BaseURL           *string
	AuthMode          *string
	AuthModeExplicit  bool
	DefaultModel      *string
	Models            *[]CustomModelSpec
	Compat            *RouteCompat
	CompatExplicit    bool
}

// UpdateRouteResult describes the outcome of UpdateRoute.
type UpdateRouteResult struct {
	ConfigVersion      int64
	Route              ProviderRouteView
	CredentialDetached bool
	BudgetCleared      bool
}

// DeleteRouteResult describes the outcome of DeleteRoute.
type DeleteRouteResult struct {
	ConfigVersion   int64
	ActiveSelection RouteSelectionView
	BudgetCleared   bool
}

// SelectRouteInput carries validated fields for POST /api/routes/select.
type SelectRouteInput struct {
	ConfigVersion   int64
	RouteID         string
	ModelID         string
	SummaryMode     string // "" (unchanged) | "follow_active" | "explicit"
	SummaryRouteID  string
	SummaryModelID  string
	DirectMode      bool
}

// SelectRouteResult describes the outcome of SelectRoute.
type SelectRouteResult struct {
	ConfigVersion   int64
	ActiveSelection RouteSelectionView
	BudgetCleared   bool
}

// CredentialMutationResult describes the outcome of SetRouteCredential / RevokeRouteCredential.
type CredentialMutationResult struct {
	ConfigVersion     int64
	RouteID           string
	AuthMode          string
	CredentialRef     string
	CredentialStatus  string
	CredentialVersion int64
}

// OutboundRouteSnapshot pins the immutable route & credential identity at turn start.
type OutboundRouteSnapshot struct {
	RouteID           string
	CredentialRef     string
	CredentialVersion int64
	ConfigVersion     int64
}

// VerifiedOutboundRoute is the result of Fail-Closed SQLite verification before outbound send.
type VerifiedOutboundRoute struct {
	RouteID           string
	DisplayName       string
	Kind              string
	NativeProvider    string
	API               string
	BaseURL           string
	AuthMode          string
	CredentialRef     string
	CredentialVersion int64
	ConfigVersion     int64
	ActiveRouteID     string
	ActiveModelID     string
	Secret            string
	DefaultModel      string
	ModelOverrides    RouteModelOverrides
}

// DeclaredModelCount returns the number of distinct models declared on this route
// (explicit modelOverrides.models plus defaultModel if non-empty).
func (r ProviderRouteView) DeclaredModelCount() int {
	return declaredModelCount(r.DefaultModel, r.ModelOverrides)
}

// HasDeclaredModel reports whether modelID is explicitly declared in modelOverrides.models
// or equals defaultModel (exact opaque match, never splitting on '/').
func (r ProviderRouteView) HasDeclaredModel(modelID string) bool {
	_, ok := findDeclaredModelSpec(modelID, r.DefaultModel, r.ModelOverrides)
	return ok
}

// FindModelSpec looks up the CustomModelSpec for modelID on this route.
// Returns (spec, true) if found in modelOverrides.models (with exact declared capabilities)
// or if matching defaultModel (synthesizing default spec matching Pi projection).
func (r ProviderRouteView) FindModelSpec(modelID string) (CustomModelSpec, bool) {
	return findDeclaredModelSpec(modelID, r.DefaultModel, r.ModelOverrides)
}

// HasDeclaredModel reports whether modelID is declared on this verified route.
func (v VerifiedOutboundRoute) HasDeclaredModel(modelID string) bool {
	_, ok := findDeclaredModelSpec(modelID, v.DefaultModel, v.ModelOverrides)
	return ok
}

// FindModelSpec looks up the CustomModelSpec for modelID on this verified route.
// Returns (spec, explicit, ok) where explicit is true if the model was explicitly
// declared in modelOverrides.models (carrying explicit vision/thinking/window caps).
func (v VerifiedOutboundRoute) FindModelSpec(modelID string) (CustomModelSpec, bool, bool) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return CustomModelSpec{}, false, false
	}
	for _, m := range v.ModelOverrides.Models {
		if strings.TrimSpace(m.ID) == modelID {
			return m, true, true
		}
	}
	if strings.TrimSpace(v.DefaultModel) == modelID {
		return CustomModelSpec{ID: modelID, Name: modelID, Vision: true}, false, true
	}
	return CustomModelSpec{}, false, false
}

func declaredModelCount(defaultModel string, overrides RouteModelOverrides) int {
	seen := make(map[string]struct{}, len(overrides.Models)+1)
	for _, m := range overrides.Models {
		if id := strings.TrimSpace(m.ID); id != "" {
			seen[id] = struct{}{}
		}
	}
	if dm := strings.TrimSpace(defaultModel); dm != "" {
		seen[dm] = struct{}{}
	}
	return len(seen)
}

func findDeclaredModelSpec(modelID, defaultModel string, overrides RouteModelOverrides) (CustomModelSpec, bool) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return CustomModelSpec{}, false
	}
	for _, m := range overrides.Models {
		if strings.TrimSpace(m.ID) == modelID {
			return m, true
		}
	}
	if strings.TrimSpace(defaultModel) == modelID {
		return CustomModelSpec{ID: modelID, Name: modelID, Vision: true}, true
	}
	return CustomModelSpec{}, false
}

// SummaryTargetResult is returned by ResolveSummaryTarget.
type SummaryTargetResult struct {
	Status        string
	RouteID       string
	ModelID       string
	UnresolvedRaw string
}

// ProjectionRouteRecord is an internal-only record used for deterministic Pi projection.
type ProjectionRouteRecord struct {
	Route             ProviderRouteView
	Secret            string
	CanonicalEndpoint string
	CanonicalAPI      string
}

func newRandomRouteID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "rt_" + hex.EncodeToString(b[:]), nil
}

func newRandomCredentialRef() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "cred_" + hex.EncodeToString(b[:]), nil
}

// CanonicalEndpointForRoute returns NormalizeCredentialEndpoint(baseURL) for custom routes
// or custom-endpoint native routes, and "native:<nativeProvider>" for native default endpoints.
func CanonicalEndpointForRoute(kind, nativeProvider, baseURL string) string {
	norm := NormalizeCredentialEndpoint(baseURL)
	if norm != "" {
		return norm
	}
	if kind == "native" && strings.TrimSpace(nativeProvider) != "" {
		return "native:" + strings.ToLower(strings.TrimSpace(nativeProvider))
	}
	return ""
}

func (s *Store) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	return nil
}

func (s *Store) migrateRoutesSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS provider_routes (
		id                   TEXT PRIMARY KEY CHECK (length(id) > 0),
		display_name         TEXT NOT NULL CHECK (length(trim(display_name)) BETWEEN 1 AND 64),
		kind                 TEXT NOT NULL CHECK (kind IN ('native', 'custom')),
		native_provider      TEXT NOT NULL DEFAULT '',
		provider_brand       TEXT NOT NULL DEFAULT '',
		api                  TEXT NOT NULL CHECK (api IN (
								 'openai-completions',
								 'openai-responses',
								 'google-generative-ai',
								 'anthropic-messages',
								 'mistral-conversations'
							 )),
		base_url             TEXT NOT NULL DEFAULT '',
		auth_mode            TEXT NOT NULL DEFAULT 'required'
							 CHECK (auth_mode IN ('required', 'none')),
		credential_ref       TEXT UNIQUE DEFAULT NULL
							 CHECK (credential_ref IS NULL OR credential_ref LIKE 'cred_%'),
		default_model        TEXT NOT NULL DEFAULT '',
		model_overrides_json TEXT NOT NULL DEFAULT '{}',
		compat_json          TEXT NOT NULL DEFAULT '{}',
		version              INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
		created_at           INTEGER NOT NULL,
		updated_at           INTEGER NOT NULL,
		CHECK ((kind = 'native' AND length(native_provider) > 0)
			OR (kind = 'custom' AND native_provider = '' AND length(base_url) > 0)),
		CHECK (auth_mode = 'required' OR (kind = 'custom' AND credential_ref IS NULL)),
		FOREIGN KEY (id, credential_ref)
			REFERENCES route_credentials(route_id, credential_ref)
			ON DELETE RESTRICT
	);

	CREATE TABLE IF NOT EXISTS route_credentials (
		credential_ref     TEXT PRIMARY KEY CHECK (credential_ref LIKE 'cred_%'),
		route_id           TEXT NOT NULL UNIQUE,
		canonical_endpoint TEXT NOT NULL CHECK (length(canonical_endpoint) > 0),
		canonical_api      TEXT NOT NULL CHECK (canonical_api IN (
							   'openai-completions',
							   'openai-responses',
							   'google-generative-ai',
							   'anthropic-messages',
							   'mistral-conversations'
						   )),
		secret_value       TEXT NOT NULL,
		credential_version INTEGER NOT NULL DEFAULT 1 CHECK (credential_version >= 1),
		revoked_at         INTEGER NOT NULL DEFAULT 0 CHECK (revoked_at >= 0),
		updated_at         INTEGER NOT NULL,
		UNIQUE (route_id, credential_ref),
		CHECK ((revoked_at = 0 AND length(secret_value) > 0)
			OR (revoked_at > 0 AND secret_value = '')),
		FOREIGN KEY (route_id) REFERENCES provider_routes(id) ON DELETE RESTRICT
	);

	CREATE TABLE IF NOT EXISTS route_selection (
		id                     INTEGER PRIMARY KEY CHECK (id = 1),
		active_route_id        TEXT DEFAULT NULL CHECK (active_route_id IS NULL OR length(active_route_id) > 0),
		active_model_id        TEXT NOT NULL DEFAULT '',
		summary_status         TEXT NOT NULL DEFAULT 'follow_active'
							   CHECK (summary_status IN ('follow_active', 'explicit', 'unresolved')),
		summary_route_id       TEXT DEFAULT NULL CHECK (summary_route_id IS NULL OR length(summary_route_id) > 0),
		summary_model_id       TEXT NOT NULL DEFAULT '',
		summary_unresolved_raw TEXT NOT NULL DEFAULT '',
		config_version         INTEGER NOT NULL DEFAULT 1 CHECK (config_version >= 1),
		schema_version         INTEGER NOT NULL DEFAULT 1 CHECK (schema_version >= 1),
		updated_at             INTEGER NOT NULL,
		CHECK (active_route_id IS NOT NULL OR active_model_id = ''),
		CHECK (
			(summary_status = 'follow_active'
				AND summary_route_id IS NULL
				AND summary_model_id = ''
				AND summary_unresolved_raw = '')
			OR
			(summary_status = 'explicit'
				AND summary_route_id IS NOT NULL
				AND length(summary_model_id) > 0
				AND summary_unresolved_raw = '')
			OR
			(summary_status = 'unresolved'
				AND summary_route_id IS NULL
				AND summary_model_id = ''
				AND length(trim(summary_unresolved_raw)) > 0)
		),
		FOREIGN KEY (active_route_id)  REFERENCES provider_routes(id) ON DELETE RESTRICT,
		FOREIGN KEY (summary_route_id) REFERENCES provider_routes(id) ON DELETE RESTRICT
	);
	`
	_, err := s.db.Exec(schema)
	return err
}

func scanRouteRow(scanner interface{ Scan(dest ...any) error }) (ProviderRouteView, error) {
	var (
		v                ProviderRouteView
		credRef          sql.NullString
		overridesRaw     string
		compatRaw        string
		cCredRef         sql.NullString
		cVersion         sql.NullInt64
		cRevokedAt       sql.NullInt64
		cHasSecret       sql.NullInt64
	)
	err := scanner.Scan(
		&v.RouteID, &v.DisplayName, &v.Kind, &v.NativeProvider, &v.ProviderBrand,
		&v.API, &v.BaseURL, &v.AuthMode, &credRef, &v.DefaultModel,
		&overridesRaw, &compatRaw, &v.Version, &v.CreatedAt, &v.UpdatedAt,
		&cCredRef, &cVersion, &cRevokedAt, &cHasSecret,
	)
	if err != nil {
		return ProviderRouteView{}, err
	}
	if credRef.Valid {
		v.CredentialRef = credRef.String
	}
	if cVersion.Valid {
		v.CredentialVersion = cVersion.Int64
	}
	_ = json.Unmarshal([]byte(overridesRaw), &v.ModelOverrides)
	_ = json.Unmarshal([]byte(compatRaw), &v.Compat)
	v.CredentialStatus = computeCredentialStatus(v.AuthMode, v.CredentialRef, cCredRef.Valid, cRevokedAt.Int64, cHasSecret.Int64 > 0)
	return v, nil
}

func computeCredentialStatus(authMode, routeCredRef string, hasCredRow bool, revokedAt int64, hasSecret bool) string {
	if authMode == AuthModeNone && routeCredRef == "" && !hasCredRow {
		return CredentialStatusNotRequired
	}
	if routeCredRef == "" || !hasCredRow {
		return CredentialStatusMissing
	}
	if revokedAt > 0 {
		return CredentialStatusRevoked
	}
	if hasSecret {
		return CredentialStatusConfigured
	}
	return CredentialStatusMissing
}

const routeViewSelectSQL = `
	SELECT r.id, r.display_name, r.kind, r.native_provider, r.provider_brand,
	       r.api, r.base_url, r.auth_mode, r.credential_ref, r.default_model,
	       r.model_overrides_json, r.compat_json, r.version, r.created_at, r.updated_at,
	       c.credential_ref, c.credential_version, c.revoked_at,
	       CASE WHEN c.secret_value IS NOT NULL AND length(c.secret_value) > 0 THEN 1 ELSE 0 END
	FROM provider_routes r
	LEFT JOIN route_credentials c ON c.route_id = r.id
`

func readSelectionTx(ctx context.Context, conn *sql.Conn) (RouteSelectionView, int64, int64, error) {
	var (
		sel           RouteSelectionView
		activeID      sql.NullString
		summaryID     sql.NullString
		configVersion int64
		schemaVersion int64
	)
	err := conn.QueryRowContext(ctx, `
		SELECT active_route_id, active_model_id, summary_status, summary_route_id,
		       summary_model_id, summary_unresolved_raw, config_version, schema_version
		FROM route_selection WHERE id = 1
	`).Scan(
		&activeID, &sel.ModelID, &sel.SummaryStatus, &summaryID,
		&sel.SummaryModelID, &sel.SummaryUnresolvedRaw, &configVersion, &schemaVersion,
	)
	if err != nil {
		return sel, 0, 0, err
	}
	if activeID.Valid {
		sel.RouteID = activeID.String
	}
	if summaryID.Valid {
		sel.SummaryRouteID = summaryID.String
	}
	return sel, configVersion, schemaVersion, nil
}

// GetRoutesState returns the full redacted routes state (zero secrets).
func (s *Store) GetRoutesState(ctx context.Context) (RoutesStateView, error) {
	var out RoutesStateView
	out.Routes = []ProviderRouteView{}
	var activeID, summaryID sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT active_route_id, active_model_id, summary_status, summary_route_id,
		       summary_model_id, summary_unresolved_raw, config_version, schema_version
		FROM route_selection WHERE id = 1
	`).Scan(
		&activeID, &out.ActiveSelection.ModelID, &out.ActiveSelection.SummaryStatus, &summaryID,
		&out.ActiveSelection.SummaryModelID, &out.ActiveSelection.SummaryUnresolvedRaw,
		&out.ConfigVersion, &out.SchemaVersion,
	)
	if err != nil {
		return out, err
	}
	if activeID.Valid {
		out.ActiveSelection.RouteID = activeID.String
	}
	if summaryID.Valid {
		out.ActiveSelection.SummaryRouteID = summaryID.String
	}

	rows, err := s.db.QueryContext(ctx, routeViewSelectSQL+` ORDER BY r.created_at ASC, r.id ASC`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanRouteRow(rows)
		if err != nil {
			return out, err
		}
		out.Routes = append(out.Routes, v)
	}
	return out, rows.Err()
}

// GetRouteView returns one redacted route view by ID.
func (s *Store) GetRouteView(ctx context.Context, routeID string) (ProviderRouteView, error) {
	v, err := scanRouteRow(s.db.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, strings.TrimSpace(routeID)))
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderRouteView{}, ErrRouteNotFound
	}
	return v, err
}

// clearBudgetInTx zeroes ContextWindow and ContextRetry in app_settings['main'].
func clearBudgetInTx(ctx context.Context, conn *sql.Conn) (bool, error) {
	var raw string
	err := conn.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = 'main'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var cfg AppSettings
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		return false, nil
	}
	if cfg.ContextWindow == 0 && !cfg.ContextRetry {
		return false, nil
	}
	cfg.ContextWindow = 0
	cfg.ContextRetry = false
	updated, err := json.Marshal(cfg)
	if err != nil {
		return false, err
	}
	_, err = conn.ExecContext(ctx, `UPDATE app_settings SET value = ? WHERE key = 'main'`, string(updated))
	return err == nil, err
}

// CreateRoute atomically creates a new provider route (and optional initial credential).
func (s *Store) CreateRoute(ctx context.Context, in CreateRouteInput) (ProviderRouteView, int64, error) {
	displayName, err := ValidateDisplayName(in.DisplayName)
	if err != nil {
		return ProviderRouteView{}, 0, err
	}
	kind := strings.TrimSpace(in.Kind)
	if kind != "native" && kind != "custom" {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: kind must be native or custom", ErrInvalidRouteShape)
	}
	api := strings.TrimSpace(in.API)
	if !IsSupportedProtocol(api) {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, api)
	}
	nativeProvider := strings.TrimSpace(in.NativeProvider)
	providerBrand := strings.TrimSpace(in.ProviderBrand)
	if hasControlChars(nativeProvider) || containsEnvExpansionSyntax(nativeProvider) || hasControlChars(providerBrand) {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: invalid provider field", ErrInvalidRouteShape)
	}
	baseURL, err := ValidateBaseURLSyntax(in.BaseURL, kind == "custom")
	if err != nil {
		return ProviderRouteView{}, 0, err
	}
	if kind == "native" && nativeProvider == "" {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: nativeProvider required for native route", ErrInvalidRouteShape)
	}
	if kind == "custom" && nativeProvider != "" {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: nativeProvider must be empty for custom route", ErrInvalidRouteShape)
	}
	authMode := strings.TrimSpace(in.AuthMode)
	if authMode == "" {
		authMode = AuthModeRequired
	}
	if authMode != AuthModeRequired && authMode != AuthModeNone {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: invalid authMode", ErrInvalidRouteShape)
	}
	if authMode == AuthModeNone {
		if kind != "custom" || !IsLoopbackBaseURL(baseURL) || strings.TrimSpace(in.APIKey) != "" {
			return ProviderRouteView{}, 0, fmt.Errorf("%w: authMode=none requires custom loopback route without apiKey", ErrInvalidAuthModeScope)
		}
	}
	if strings.TrimSpace(in.APIKey) != "" {
		if err := ValidateCredentialSecret(in.APIKey); err != nil {
			return ProviderRouteView{}, 0, err
		}
	}
	defaultModel := strings.TrimSpace(in.DefaultModel)
	if utf8Len(defaultModel) > 256 || hasControlChars(defaultModel) || containsEnvExpansionSyntax(defaultModel) {
		return ProviderRouteView{}, 0, fmt.Errorf("%w: invalid defaultModel", ErrInvalidRouteShape)
	}
	models, err := ValidateCustomModels(in.Models)
	if err != nil {
		return ProviderRouteView{}, 0, err
	}
	if err := in.Compat.Validate(); err != nil {
		return ProviderRouteView{}, 0, err
	}

	routeID, err := newRandomRouteID()
	if err != nil {
		return ProviderRouteView{}, 0, err
	}
	overridesJSON, _ := json.Marshal(RouteModelOverrides{Models: models})
	compatVal := RouteCompat{}
	if in.Compat != nil {
		compatVal = *in.Compat
	}
	compatJSON, _ := json.Marshal(compatVal)
	now := time.Now().UnixMilli()

	var (
		created       ProviderRouteView
		newConfigVer  int64
	)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}
		if in.ConfigVersion > 0 && in.ConfigVersion != currConfigVer {
			return ErrRevisionConflict
		}
		_, err = conn.ExecContext(ctx, `
			INSERT INTO provider_routes (
				id, display_name, kind, native_provider, provider_brand,
				api, base_url, auth_mode, credential_ref, default_model,
				model_overrides_json, compat_json, version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, 1, ?, ?)
		`, routeID, displayName, kind, nativeProvider, providerBrand,
			api, baseURL, authMode, defaultModel,
			string(overridesJSON), string(compatJSON), now, now)
		if err != nil {
			return err
		}
		if strings.TrimSpace(in.APIKey) != "" {
			credRef, err := newRandomCredentialRef()
			if err != nil {
				return err
			}
			canonEndpoint := CanonicalEndpointForRoute(kind, nativeProvider, baseURL)
			_, err = conn.ExecContext(ctx, `
				INSERT INTO route_credentials (
					credential_ref, route_id, canonical_endpoint, canonical_api,
					secret_value, credential_version, revoked_at, updated_at
				) VALUES (?, ?, ?, ?, ?, 1, 0, ?)
			`, credRef, routeID, canonEndpoint, api, in.APIKey, now)
			if err != nil {
				return err
			}
			_, err = conn.ExecContext(ctx, `
				UPDATE provider_routes SET credential_ref = ?, updated_at = ? WHERE id = ?
			`, credRef, now, routeID)
			if err != nil {
				return err
			}
		}
		newConfigVer = currConfigVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_selection SET config_version = ?, updated_at = ? WHERE id = 1
		`, newConfigVer, now); err != nil {
			return err
		}
		created, err = scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, routeID))
		return err
	})
	return created, newConfigVer, err
}

// UpdateRoute atomically updates whitelisted route metadata with CAS on route.version.
// Changing baseUrl or api detaches any existing credential and resets auth_mode to 'required'
// unless authMode='none' is explicitly supplied for a valid custom loopback URL.
func (s *Store) UpdateRoute(ctx context.Context, in UpdateRouteInput) (UpdateRouteResult, error) {
	routeID := strings.TrimSpace(in.RouteID)
	if routeID == "" || in.Version < 1 {
		return UpdateRouteResult{}, fmt.Errorf("%w: routeId and version required", ErrInvalidRouteShape)
	}
	var res UpdateRouteResult
	now := time.Now().UnixMilli()
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		curr, err := scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, routeID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRouteNotFound
		}
		if err != nil {
			return err
		}
		if curr.Version != in.Version {
			return ErrRevisionConflict
		}
		sel, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}

		nextName := curr.DisplayName
		if in.DisplayName != nil {
			nextName, err = ValidateDisplayName(*in.DisplayName)
			if err != nil {
				return err
			}
		}
		nextBrand := curr.ProviderBrand
		if in.ProviderBrand != nil {
			b := strings.TrimSpace(*in.ProviderBrand)
			if hasControlChars(b) {
				return fmt.Errorf("%w: invalid providerBrand", ErrInvalidRouteShape)
			}
			nextBrand = b
		}
		nextAPI := curr.API
		if in.API != nil {
			a := strings.TrimSpace(*in.API)
			if !IsSupportedProtocol(a) {
				return fmt.Errorf("%w: %s", ErrUnsupportedProtocol, a)
			}
			nextAPI = a
		}
		nextBaseURL := curr.BaseURL
		if in.BaseURL != nil {
			nextBaseURL, err = ValidateBaseURLSyntax(*in.BaseURL, curr.Kind == "custom")
			if err != nil {
				return err
			}
		}
		nextDefaultModel := curr.DefaultModel
		if in.DefaultModel != nil {
			dm := strings.TrimSpace(*in.DefaultModel)
			if utf8Len(dm) > 256 || hasControlChars(dm) || containsEnvExpansionSyntax(dm) {
				return fmt.Errorf("%w: invalid defaultModel", ErrInvalidRouteShape)
			}
			nextDefaultModel = dm
		}
		nextOverrides := curr.ModelOverrides
		if in.Models != nil {
			validated, err := ValidateCustomModels(*in.Models)
			if err != nil {
				return err
			}
			nextOverrides.Models = validated
		}
		nextCompat := curr.Compat
		if in.CompatExplicit {
			if in.Compat != nil {
				if err := in.Compat.Validate(); err != nil {
					return err
				}
				nextCompat = *in.Compat
			} else {
				nextCompat = RouteCompat{}
			}
		}

		endpointChanged := NormalizeCredentialEndpoint(nextBaseURL) != NormalizeCredentialEndpoint(curr.BaseURL)
		apiChanged := nextAPI != curr.API
		scopeChanged := endpointChanged || apiChanged

		nextAuthMode := curr.AuthMode
		if scopeChanged {
			// Default reset to required when baseUrl or api changes (§4.2, §5.1.3).
			nextAuthMode = AuthModeRequired
			if in.AuthModeExplicit && in.AuthMode != nil {
				m := strings.TrimSpace(*in.AuthMode)
				if m != AuthModeRequired && m != AuthModeNone {
					return fmt.Errorf("%w: invalid authMode", ErrInvalidRouteShape)
				}
				nextAuthMode = m
			}
		} else if in.AuthModeExplicit && in.AuthMode != nil {
			m := strings.TrimSpace(*in.AuthMode)
			if m != AuthModeRequired && m != AuthModeNone {
				return fmt.Errorf("%w: invalid authMode", ErrInvalidRouteShape)
			}
			nextAuthMode = m
		}

		if nextAuthMode == AuthModeNone {
			if curr.Kind != "custom" || !IsLoopbackBaseURL(nextBaseURL) {
				return fmt.Errorf("%w: authMode=none requires custom loopback route", ErrInvalidAuthModeScope)
			}
			// If route currently holds a credential and we're switching to none without scope change,
			// reject per SQL-R10 / §5.1.3 unless credential is detached via scope change.
			if !scopeChanged && curr.CredentialRef != "" {
				return fmt.Errorf("%w: cannot set authMode=none while credential is attached", ErrInvalidAuthModeScope)
			}
		}

		if scopeChanged && curr.CredentialRef != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = NULL WHERE id = ?`, routeID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `DELETE FROM route_credentials WHERE route_id = ?`, routeID); err != nil {
				return err
			}
			res.CredentialDetached = true
		}

		overridesJSON, _ := json.Marshal(nextOverrides)
		compatJSON, _ := json.Marshal(nextCompat)
		if _, err := conn.ExecContext(ctx, `
			UPDATE provider_routes
			SET display_name = ?, provider_brand = ?, api = ?, base_url = ?,
			    auth_mode = ?, default_model = ?, model_overrides_json = ?,
			    compat_json = ?, version = version + 1, updated_at = ?
			WHERE id = ?
		`, nextName, nextBrand, nextAPI, nextBaseURL, nextAuthMode, nextDefaultModel,
			string(overridesJSON), string(compatJSON), now, routeID); err != nil {
			return err
		}

		if scopeChanged && sel.RouteID == routeID {
			cleared, err := clearBudgetInTx(ctx, conn)
			if err != nil {
				return err
			}
			res.BudgetCleared = cleared
		}

		res.ConfigVersion = currConfigVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_selection SET config_version = ?, updated_at = ? WHERE id = 1
		`, res.ConfigVersion, now); err != nil {
			return err
		}
		res.Route, err = scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, routeID))
		return err
	})
	return res, err
}

// DeleteRoute atomically deletes a route per §2.2.1 rule 3:
// - Explicit summary on deleted route -> summary_status='unresolved', summary_unresolved_raw='deleted:<id>/<model>'
// - Active route -> active_route_id=NULL, active_model_id='' + budget cleared
// - Unlink credential_ref, delete route_credentials, delete provider_routes, bump config_version.
func (s *Store) DeleteRoute(ctx context.Context, routeID string, version int64) (DeleteRouteResult, error) {
	routeID = strings.TrimSpace(routeID)
	if routeID == "" || version < 1 {
		return DeleteRouteResult{}, fmt.Errorf("%w: routeId and version required", ErrInvalidRouteShape)
	}
	var res DeleteRouteResult
	now := time.Now().UnixMilli()
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var currVer int64
		err := conn.QueryRowContext(ctx, `SELECT version FROM provider_routes WHERE id = ?`, routeID).Scan(&currVer)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRouteNotFound
		}
		if err != nil {
			return err
		}
		if currVer != version {
			return ErrRevisionConflict
		}
		sel, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}

		if sel.SummaryStatus == SummaryStatusExplicit && sel.SummaryRouteID == routeID {
			unresolvedRaw := "deleted:" + routeID + "/" + sel.SummaryModelID
			if _, err := conn.ExecContext(ctx, `
				UPDATE route_selection
				SET summary_status = 'unresolved',
				    summary_route_id = NULL,
				    summary_model_id = '',
				    summary_unresolved_raw = ?,
				    updated_at = ?
				WHERE id = 1
			`, unresolvedRaw, now); err != nil {
				return err
			}
		}

		if sel.RouteID == routeID {
			if _, err := conn.ExecContext(ctx, `
				UPDATE route_selection
				SET active_route_id = NULL,
				    active_model_id = '',
				    updated_at = ?
				WHERE id = 1
			`, now); err != nil {
				return err
			}
			cleared, err := clearBudgetInTx(ctx, conn)
			if err != nil {
				return err
			}
			res.BudgetCleared = cleared
		}

		if _, err := conn.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = NULL WHERE id = ?`, routeID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM route_credentials WHERE route_id = ?`, routeID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM provider_routes WHERE id = ?`, routeID); err != nil {
			return err
		}

		res.ConfigVersion = currConfigVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_selection SET config_version = ?, updated_at = ? WHERE id = 1
		`, res.ConfigVersion, now); err != nil {
			return err
		}
		res.ActiveSelection, _, _, err = readSelectionTx(ctx, conn)
		return err
	})
	return res, err
}

// SelectRoute atomically updates active and/or summary selection per §2.2.1 rule 4.
func (s *Store) SelectRoute(ctx context.Context, in SelectRouteInput) (SelectRouteResult, error) {
	routeID := strings.TrimSpace(in.RouteID)
	modelID := strings.TrimSpace(in.ModelID)
	summaryMode := strings.TrimSpace(in.SummaryMode)
	sumRouteID := strings.TrimSpace(in.SummaryRouteID)
	sumModelID := strings.TrimSpace(in.SummaryModelID)

	if routeID == "" && modelID != "" {
		return SelectRouteResult{}, fmt.Errorf("%w: modelId must be empty when routeId is empty", ErrInvalidRouteShape)
	}
	if routeID != "" && modelID == "" {
		return SelectRouteResult{}, fmt.Errorf("%w: modelId is required when routeId is set", ErrInvalidRouteShape)
	}
	switch summaryMode {
	case "":
		if sumRouteID != "" || sumModelID != "" {
			return SelectRouteResult{}, fmt.Errorf("%w: summaryMode required when setting summary target", ErrInvalidRouteShape)
		}
	case SummaryStatusFollowActive:
		if sumRouteID != "" || sumModelID != "" {
			return SelectRouteResult{}, fmt.Errorf("%w: summaryRouteId and summaryModelId must be empty for follow_active", ErrInvalidRouteShape)
		}
	case SummaryStatusExplicit:
		if sumRouteID == "" || sumModelID == "" {
			return SelectRouteResult{}, fmt.Errorf("%w: summaryRouteId and summaryModelId required for explicit", ErrInvalidRouteShape)
		}
	default:
		return SelectRouteResult{}, fmt.Errorf("%w: invalid summaryMode", ErrInvalidRouteShape)
	}

	var res SelectRouteResult
	now := time.Now().UnixMilli()
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		sel, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}
		if in.ConfigVersion > 0 && in.ConfigVersion != currConfigVer {
			return ErrRevisionConflict
		}

		var activeArg any = nil
		if routeID != "" {
			r, err := scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, routeID))
			if errors.Is(err, sql.ErrNoRows) {
				return ErrRouteNotFound
			}
			if err != nil {
				return err
			}
			if !IsSupportedProtocol(r.API) || (in.DirectMode && !IsDirectSupportedProtocol(r.API)) {
				return fmt.Errorf("%w: %s", ErrUnsupportedProtocol, r.API)
			}
			if r.Kind == "custom" && !r.HasDeclaredModel(modelID) {
				return fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
			}
			activeArg = routeID
		}

		nextSumStatus := sel.SummaryStatus
		var nextSumRoute any = nil
		if sel.SummaryRouteID != "" {
			nextSumRoute = sel.SummaryRouteID
		}
		nextSumModel := sel.SummaryModelID
		nextSumUnresolved := sel.SummaryUnresolvedRaw

		if summaryMode == SummaryStatusFollowActive {
			nextSumStatus = SummaryStatusFollowActive
			nextSumRoute = nil
			nextSumModel = ""
			nextSumUnresolved = ""
		} else if summaryMode == SummaryStatusExplicit {
			sr, err := scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, sumRouteID))
			if errors.Is(err, sql.ErrNoRows) {
				return ErrRouteNotFound
			}
			if err != nil {
				return err
			}
			if !IsSupportedProtocol(sr.API) || (in.DirectMode && !IsDirectSupportedProtocol(sr.API)) {
				return fmt.Errorf("%w: %s", ErrUnsupportedProtocol, sr.API)
			}
			if sr.Kind == "custom" && !sr.HasDeclaredModel(sumModelID) {
				return fmt.Errorf("%w: %s", ErrModelNotFound, sumModelID)
			}
			nextSumStatus = SummaryStatusExplicit
			nextSumRoute = sumRouteID
			nextSumModel = sumModelID
			nextSumUnresolved = ""
		}

		res.ConfigVersion = currConfigVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_selection
			SET active_route_id = ?, active_model_id = ?,
			    summary_status = ?, summary_route_id = ?, summary_model_id = ?, summary_unresolved_raw = ?,
			    config_version = ?, updated_at = ?
			WHERE id = 1
		`, activeArg, modelID, nextSumStatus, nextSumRoute, nextSumModel, nextSumUnresolved, res.ConfigVersion, now); err != nil {
			return err
		}

		if sel.RouteID != routeID || sel.ModelID != modelID {
			cleared, err := clearBudgetInTx(ctx, conn)
			if err != nil {
				return err
			}
			res.BudgetCleared = cleared
		}

		res.ActiveSelection, _, _, err = readSelectionTx(ctx, conn)
		return err
	})
	return res, err
}

// SetRouteCredential atomically writes/rotates a credential with a fresh credential_ref
// and monotonically increasing credential_version (never resetting to 1 after revoke/rotation).
func (s *Store) SetRouteCredential(ctx context.Context, routeID string, version int64, apiKey string) (CredentialMutationResult, error) {
	routeID = strings.TrimSpace(routeID)
	if routeID == "" || version < 1 {
		return CredentialMutationResult{}, fmt.Errorf("%w: routeId and version required", ErrInvalidRouteShape)
	}
	if err := ValidateCredentialSecret(apiKey); err != nil {
		return CredentialMutationResult{}, err
	}
	newRef, err := newRandomCredentialRef()
	if err != nil {
		return CredentialMutationResult{}, err
	}
	var res CredentialMutationResult
	now := time.Now().UnixMilli()
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		curr, err := scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, routeID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRouteNotFound
		}
		if err != nil {
			return err
		}
		if curr.Version != version {
			return ErrRevisionConflict
		}
		_, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}

		var prevCredVer int64
		_ = conn.QueryRowContext(ctx, `SELECT credential_version FROM route_credentials WHERE route_id = ?`, routeID).Scan(&prevCredVer)
		nextCredVer := prevCredVer + 1
		if nextCredVer < 1 {
			nextCredVer = 1
		}

		if _, err := conn.ExecContext(ctx, `UPDATE provider_routes SET credential_ref = NULL WHERE id = ?`, routeID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM route_credentials WHERE route_id = ?`, routeID); err != nil {
			return err
		}

		canonEndpoint := CanonicalEndpointForRoute(curr.Kind, curr.NativeProvider, curr.BaseURL)
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO route_credentials (
				credential_ref, route_id, canonical_endpoint, canonical_api,
				secret_value, credential_version, revoked_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 0, ?)
		`, newRef, routeID, canonEndpoint, curr.API, apiKey, nextCredVer, now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE provider_routes
			SET auth_mode = 'required', credential_ref = ?, version = version + 1, updated_at = ?
			WHERE id = ?
		`, newRef, now, routeID); err != nil {
			return err
		}
		newConfigVer := currConfigVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_selection SET config_version = ?, updated_at = ? WHERE id = 1
		`, newConfigVer, now); err != nil {
			return err
		}

		res = CredentialMutationResult{
			ConfigVersion:     newConfigVer,
			RouteID:           routeID,
			AuthMode:          AuthModeRequired,
			CredentialRef:     newRef,
			CredentialStatus:  CredentialStatusConfigured,
			CredentialVersion: nextCredVer,
		}
		return nil
	})
	return res, err
}

// RevokeRouteCredential atomically revokes a route's credential, clearing secret_value,
// bumping credential_version, and keeping auth_mode = 'required' (never downgrading to 'none').
func (s *Store) RevokeRouteCredential(ctx context.Context, routeID string, version int64) (CredentialMutationResult, error) {
	routeID = strings.TrimSpace(routeID)
	if routeID == "" || version < 1 {
		return CredentialMutationResult{}, fmt.Errorf("%w: routeId and version required", ErrInvalidRouteShape)
	}
	var res CredentialMutationResult
	now := time.Now().UnixMilli()
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		curr, err := scanRouteRow(conn.QueryRowContext(ctx, routeViewSelectSQL+` WHERE r.id = ?`, routeID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRouteNotFound
		}
		if err != nil {
			return err
		}
		if curr.Version != version {
			return ErrRevisionConflict
		}
		if curr.AuthMode != AuthModeRequired || curr.CredentialRef == "" {
			return fmt.Errorf("%w: cannot revoke route without required credential", ErrInvalidRouteShape)
		}
		_, currConfigVer, _, err := readSelectionTx(ctx, conn)
		if err != nil {
			return err
		}
		var prevCredVer int64
		if err := conn.QueryRowContext(ctx, `SELECT credential_version FROM route_credentials WHERE route_id = ?`, routeID).Scan(&prevCredVer); err != nil {
			return ErrCredentialMissing
		}
		nextCredVer := prevCredVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_credentials
			SET revoked_at = ?, secret_value = '', credential_version = ?, updated_at = ?
			WHERE route_id = ? AND credential_ref = ?
		`, now, nextCredVer, now, routeID, curr.CredentialRef); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE provider_routes
			SET auth_mode = 'required', version = version + 1, updated_at = ?
			WHERE id = ?
		`, now, routeID); err != nil {
			return err
		}
		newConfigVer := currConfigVer + 1
		if _, err := conn.ExecContext(ctx, `
			UPDATE route_selection SET config_version = ?, updated_at = ? WHERE id = 1
		`, newConfigVer, now); err != nil {
			return err
		}
		res = CredentialMutationResult{
			ConfigVersion:     newConfigVer,
			RouteID:           routeID,
			AuthMode:          AuthModeRequired,
			CredentialRef:     curr.CredentialRef,
			CredentialStatus:  CredentialStatusRevoked,
			CredentialVersion: nextCredVer,
		}
		return nil
	})
	return res, err
}

// VerifyRouteForOutbound executes the exact §2.2.1 LEFT JOIN query and dual-branch Fail-Closed
// verification before any outbound request (chat, tool continuation, summary, or stored probe).
func (s *Store) VerifyRouteForOutbound(
	ctx context.Context,
	routeID string,
	snapshot *OutboundRouteSnapshot,
	allowLoopback bool,
	directMode bool,
) (*VerifiedOutboundRoute, error) {
	routeID = strings.TrimSpace(routeID)
	if routeID == "" {
		return nil, ErrNoActiveRoute
	}
	var (
		configVer     int64
		activeRouteID sql.NullString
		activeModelID string
	)
	if err := s.db.QueryRowContext(ctx, `
		SELECT config_version, active_route_id, active_model_id
		FROM route_selection
		WHERE id = 1
	`).Scan(&configVer, &activeRouteID, &activeModelID); err != nil {
		return nil, err
	}
	activeRID := strings.TrimSpace(activeRouteID.String)
	if !activeRouteID.Valid {
		activeRID = ""
	}
	activeMID := strings.TrimSpace(activeModelID)

	var (
		rID            string
		rDisplayName   string
		rKind          string
		rNativeProv    string
		rAPI           string
		rBaseURL       string
		rAuthMode      string
		rCredRef       sql.NullString
		rDefaultModel  string
		rOverridesRaw  string
		cRouteID       sql.NullString
		cCredRef       sql.NullString
		cCanonEndpoint sql.NullString
		cCanonAPI      sql.NullString
		cCredVer       sql.NullInt64
		cRevokedAt     sql.NullInt64
		cSecret        sql.NullString
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT r.id, r.display_name, r.kind, r.native_provider, r.api, r.base_url, r.auth_mode, r.credential_ref,
		       r.default_model, r.model_overrides_json,
		       c.route_id, c.credential_ref, c.canonical_endpoint, c.canonical_api,
		       c.credential_version, c.revoked_at, c.secret_value
		FROM provider_routes r
		LEFT JOIN route_credentials c ON c.route_id = r.id
		WHERE r.id = ?
	`, routeID).Scan(
		&rID, &rDisplayName, &rKind, &rNativeProv, &rAPI, &rBaseURL, &rAuthMode, &rCredRef,
		&rDefaultModel, &rOverridesRaw,
		&cRouteID, &cCredRef, &cCanonEndpoint, &cCanonAPI,
		&cCredVer, &cRevokedAt, &cSecret,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRouteNotFound
	}
	if err != nil {
		return nil, err
	}

	if rID != routeID {
		return nil, ErrRouteNotFound
	}
	if !IsSupportedProtocol(rAPI) || (directMode && !IsDirectSupportedProtocol(rAPI)) {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, rAPI)
	}

	var overrides RouteModelOverrides
	_ = json.Unmarshal([]byte(rOverridesRaw), &overrides)

	switch rAuthMode {
	case AuthModeNone:
		// Branch A: Explicit anonymous local loopback custom route.
		if rKind != "custom" || rCredRef.Valid || cCredRef.Valid || cRouteID.Valid {
			return nil, ErrInvalidAuthModeScope
		}
		if !IsLoopbackBaseURL(rBaseURL) || !allowLoopback {
			return nil, ErrInvalidAuthModeScope
		}
		if snapshot != nil {
			if snapshot.RouteID != rID || snapshot.CredentialRef != "" || snapshot.CredentialVersion != 0 {
				return nil, ErrCredentialScopeMismatch
			}
			if activeRID == "" || activeMID == "" {
				return nil, ErrNoActiveRoute
			}
		}
		return &VerifiedOutboundRoute{
			RouteID:           rID,
			DisplayName:       rDisplayName,
			Kind:              rKind,
			NativeProvider:    rNativeProv,
			API:               rAPI,
			BaseURL:           rBaseURL,
			AuthMode:          AuthModeNone,
			CredentialRef:     "",
			CredentialVersion: 0,
			ConfigVersion:     configVer,
			ActiveRouteID:     activeRID,
			ActiveModelID:     activeMID,
			Secret:            "",
			DefaultModel:      rDefaultModel,
			ModelOverrides:    overrides,
		}, nil

	case AuthModeRequired:
		// Branch B: Authenticated route (Fail-Closed on any missing/revoked/mismatch).
		if !rCredRef.Valid || rCredRef.String == "" || !cCredRef.Valid || cCredRef.String == "" {
			return nil, ErrCredentialMissing
		}
		if !cRouteID.Valid || cRouteID.String != rID || cCredRef.String != rCredRef.String {
			return nil, ErrCredentialScopeMismatch
		}
		if !cRevokedAt.Valid || cRevokedAt.Int64 > 0 {
			return nil, ErrCredentialRevoked
		}
		if !cSecret.Valid || strings.TrimSpace(cSecret.String) == "" {
			return nil, ErrCredentialMissing
		}
		expectedEndpoint := CanonicalEndpointForRoute(rKind, rNativeProv, rBaseURL)
		if !cCanonEndpoint.Valid || cCanonEndpoint.String != expectedEndpoint {
			return nil, ErrCredentialScopeMismatch
		}
		if !cCanonAPI.Valid || cCanonAPI.String != rAPI {
			return nil, ErrCredentialScopeMismatch
		}
		if snapshot != nil {
			if snapshot.RouteID != rID || snapshot.CredentialRef != cCredRef.String || snapshot.CredentialVersion != cCredVer.Int64 {
				return nil, ErrCredentialScopeMismatch
			}
			if activeRID == "" || activeMID == "" {
				return nil, ErrNoActiveRoute
			}
		}
		return &VerifiedOutboundRoute{
			RouteID:           rID,
			DisplayName:       rDisplayName,
			Kind:              rKind,
			NativeProvider:    rNativeProv,
			API:               rAPI,
			BaseURL:           rBaseURL,
			AuthMode:          AuthModeRequired,
			CredentialRef:     cCredRef.String,
			CredentialVersion: cCredVer.Int64,
			ConfigVersion:     configVer,
			ActiveRouteID:     activeRID,
			ActiveModelID:     activeMID,
			Secret:            cSecret.String,
			DefaultModel:      rDefaultModel,
			ModelOverrides:    overrides,
		}, nil

	default:
		return nil, ErrInvalidAuthModeScope
	}
}

// ResolveSummaryTarget enforces Branch C and empty-selection Fail-Closed (§2.2.1):
// if the archive is route-managed and activeSelection is empty, summary resolution
// fails closed with ErrNoActiveRoute while preserving any explicit summary config;
// if summary_status == 'unresolved', it returns ErrSummaryRouteUnresolved with the
// preserved raw target string.
func (s *Store) ResolveSummaryTarget(ctx context.Context) (SummaryTargetResult, error) {
	state, err := s.GetRoutesState(ctx)
	if err != nil {
		return SummaryTargetResult{}, err
	}
	sel := state.ActiveSelection
	hasRouteState := state.ConfigVersion > 1 || len(state.Routes) > 0
	if hasRouteState && (strings.TrimSpace(sel.RouteID) == "" || strings.TrimSpace(sel.ModelID) == "") {
		return SummaryTargetResult{Status: sel.SummaryStatus}, ErrNoActiveRoute
	}
	switch sel.SummaryStatus {
	case SummaryStatusUnresolved:
		return SummaryTargetResult{
			Status:        SummaryStatusUnresolved,
			UnresolvedRaw: sel.SummaryUnresolvedRaw,
		}, fmt.Errorf("%w: %s", ErrSummaryRouteUnresolved, sel.SummaryUnresolvedRaw)
	case SummaryStatusExplicit:
		if sel.SummaryRouteID == "" || sel.SummaryModelID == "" {
			return SummaryTargetResult{}, ErrNoActiveRoute
		}
		return SummaryTargetResult{
			Status:  SummaryStatusExplicit,
			RouteID: sel.SummaryRouteID,
			ModelID: sel.SummaryModelID,
		}, nil
	case SummaryStatusFollowActive:
		if sel.RouteID == "" || sel.ModelID == "" {
			return SummaryTargetResult{Status: SummaryStatusFollowActive}, ErrNoActiveRoute
		}
		return SummaryTargetResult{
			Status:  SummaryStatusFollowActive,
			RouteID: sel.RouteID,
			ModelID: sel.ModelID,
		}, nil
	default:
		return SummaryTargetResult{}, ErrInvalidRouteShape
	}
}

// ListRoutesForProjection returns all routes with their verified active (non-revoked)
// secrets for deterministic managed Pi projection. Never exposes secrets to HTTP DTOs.
func (s *Store) ListRoutesForProjection(ctx context.Context) ([]ProjectionRouteRecord, RouteSelectionView, int64, error) {
	state, err := s.GetRoutesState(ctx)
	if err != nil {
		return nil, RouteSelectionView{}, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id, r.kind, r.native_provider, r.api, r.base_url, r.auth_mode, r.credential_ref,
		       c.route_id, c.credential_ref, c.canonical_endpoint, c.canonical_api,
		       c.revoked_at, c.secret_value
		FROM provider_routes r
		LEFT JOIN route_credentials c ON c.route_id = r.id
		ORDER BY r.created_at ASC, r.id ASC
	`)
	if err != nil {
		return nil, RouteSelectionView{}, 0, err
	}
	defer rows.Close()

	byID := make(map[string]ProviderRouteView, len(state.Routes))
	for _, r := range state.Routes {
		byID[r.RouteID] = r
	}

	out := make([]ProjectionRouteRecord, 0, len(state.Routes))
	for rows.Next() {
		var (
			rID, rKind, rNative, rAPI, rBase, rAuth string
			rCredRef, cRouteID, cCredRef            sql.NullString
			cCanonEP, cCanonAPI, cSecret            sql.NullString
			cRevokedAt                              sql.NullInt64
		)
		if err := rows.Scan(
			&rID, &rKind, &rNative, &rAPI, &rBase, &rAuth, &rCredRef,
			&cRouteID, &cCredRef, &cCanonEP, &cCanonAPI, &cRevokedAt, &cSecret,
		); err != nil {
			return nil, RouteSelectionView{}, 0, err
		}
		rec := ProjectionRouteRecord{
			Route:             byID[rID],
			CanonicalEndpoint: CanonicalEndpointForRoute(rKind, rNative, rBase),
			CanonicalAPI:      rAPI,
		}
		if rAuth == AuthModeRequired &&
			rCredRef.Valid && rCredRef.String != "" &&
			cCredRef.Valid && cCredRef.String == rCredRef.String &&
			cRouteID.Valid && cRouteID.String == rID &&
			cRevokedAt.Valid && cRevokedAt.Int64 == 0 &&
			cSecret.Valid && strings.TrimSpace(cSecret.String) != "" &&
			cCanonEP.Valid && cCanonEP.String == rec.CanonicalEndpoint &&
			cCanonAPI.Valid && cCanonAPI.String == rAPI {
			rec.Secret = cSecret.String
		}
		out = append(out, rec)
	}
	return out, state.ActiveSelection, state.ConfigVersion, rows.Err()
}

// HasMultipleOrCustomRoutes reports whether the store has more than 1 route or any non-legacy route.
func (s *Store) HasMultipleOrCustomRoutes(ctx context.Context) (bool, error) {
	var total, nonLegacy int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(CASE WHEN id != ? THEN 1 END) FROM provider_routes`, LegacyRouteID).Scan(&total, &nonLegacy); err != nil {
		return false, err
	}
	return total > 1 || nonLegacy > 0, nil
}

func utf8Len(s string) int {
	return len([]rune(s))
}
