package webui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

const (
	manualPiModelsNotice = "检测到手工维护的 Pi models.json 或 auth.json，已保留原文件未自动覆盖；当前线路或凭证变更在 Pi 模式下尚未生效，请手动更新其中的模型地址或密钥。"
)

// piManagedMarkerV2 is the v2 structure of <data-dir>/pi-models-managed.json.
// It also remains backward-compatible with reading v1 markers ("sha256").
type piManagedMarkerV2 struct {
	Version                    int    `json:"version"`
	Managed                    bool   `json:"managed"`
	ConfigVersion              int64  `json:"configVersion,omitempty"`
	SHA256                     string `json:"sha256,omitempty"`
	ModelsSHA256               string `json:"modelsSha256,omitempty"`
	CredentialProjectionSHA256 string `json:"credentialProjectionSha256,omitempty"`
	ProjectionDigest           string `json:"projectionDigest,omitempty"`
}

func (m piManagedMarkerV2) effectiveModelsSHA256() string {
	if m.ModelsSHA256 != "" {
		return m.ModelsSHA256
	}
	return m.SHA256
}

func readManagedMarker(dataDir string) (piManagedMarkerV2, bool) {
	if strings.TrimSpace(dataDir) == "" {
		return piManagedMarkerV2{}, false
	}
	raw, err := os.ReadFile(piModelsStatePath(dataDir))
	if err != nil {
		return piManagedMarkerV2{}, false
	}
	var m piManagedMarkerV2
	if json.Unmarshal(raw, &m) != nil || !m.Managed || m.effectiveModelsSHA256() == "" {
		return piManagedMarkerV2{}, false
	}
	return m, true
}

func piModelsFilePath(dataDir string) string {
	return filepath.Join(dataDir, "pi", "models.json")
}

func piAuthFilePath(dataDir string) string {
	return filepath.Join(dataDir, "pi", "auth.json")
}

// managedProjectionBundle holds deterministic bytes and digests for SQLite configVersion.
type managedProjectionBundle struct {
	ConfigVersion    int64
	RouteCount       int
	ModelsBytes      []byte
	AuthBytes        []byte
	ModelsSHA256     string
	AuthSHA256       string
	ProjectionDigest string
}

// BuildManagedPiProjection deterministically constructs <data-dir>/pi/models.json and
// <data-dir>/pi/auth.json from SQLite routes and active (non-revoked) credentials.
// - Each route gets an isolated provider key "pt-rt-<routeId>".
// - auth_mode="none" routes NEVER receive dummy/placeholder apiKeys.
// - Revoked, missing, or scope-mismatched credentials NEVER appear in models.json or auth.json.
func BuildManagedPiProjection(records []store.ProjectionRouteRecord, configVersion int64) (managedProjectionBundle, error) {
	return buildManagedPiProjectionWithCatalog(records, configVersion, pirpc.LoadNativeProviderCatalog(pirpc.DefaultSourcePolicy()))
}

func buildManagedPiProjectionWithCatalog(records []store.ProjectionRouteRecord, configVersion int64, nativeCatalog map[string][]pirpc.NativeModelDef) (managedProjectionBundle, error) {
	sorted := append([]store.ProjectionRouteRecord(nil), records...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Route.RouteID < sorted[j].Route.RouteID
	})

	providers := make(map[string]map[string]any, len(sorted))
	authMap := make(map[string]map[string]any, len(sorted))
	digestH := sha256.New()
	_, _ = fmt.Fprintf(digestH, "v2:%d\n", configVersion)

	for _, rec := range sorted {
		r := rec.Route
		provKey := "pt-rt-" + r.RouteID

		explicitByID := make(map[string]store.CustomModelSpec, len(r.ModelOverrides.Models))
		for _, ms := range r.ModelOverrides.Models {
			if id := strings.TrimSpace(ms.ID); id != "" {
				explicitByID[id] = ms
			}
		}

		modelEntries := make([]map[string]any, 0, len(r.ModelOverrides.Models)+4)
		seenModel := make(map[string]bool)
		addModelSpec := func(spec store.CustomModelSpec) {
			id := strings.TrimSpace(spec.ID)
			if id == "" || seenModel[id] {
				return
			}
			seenModel[id] = true
			name := strings.TrimSpace(spec.Name)
			if name == "" {
				name = id
			}
			input := []string{"text"}
			if spec.Vision {
				input = []string{"text", "image"}
			}
			entry := map[string]any{
				"id":        id,
				"name":      name,
				"input":     input,
				"reasoning": spec.Thinking,
			}
			if spec.ContextWindow > 0 {
				entry["contextWindow"] = spec.ContextWindow
			}
			if spec.MaxOutput > 0 {
				entry["maxTokens"] = spec.MaxOutput
			}
			if spec.Compat != nil {
				if cm := compatToMap(spec.Compat); len(cm) > 0 {
					entry["compat"] = cm
				}
			}
			modelEntries = append(modelEntries, entry)
		}

		fallbackBaseURL := ""
		fallbackAPI := ""
		if r.Kind == "native" && strings.TrimSpace(r.NativeProvider) != "" {
			for _, nm := range nativeCatalog[strings.TrimSpace(r.NativeProvider)] {
				id := strings.TrimSpace(nm.ID)
				if id == "" || seenModel[id] {
					continue
				}
				seenModel[id] = true
				if fallbackBaseURL == "" && strings.TrimSpace(nm.BaseURL) != "" {
					fallbackBaseURL = strings.TrimSpace(nm.BaseURL)
				}
				if fallbackAPI == "" && strings.TrimSpace(nm.API) != "" {
					fallbackAPI = strings.TrimSpace(nm.API)
				}
				entry := nm.ToModelsJSONEntry()
				if spec, hasOverride := explicitByID[id]; hasOverride {
					if strings.TrimSpace(spec.Name) != "" {
						entry["name"] = strings.TrimSpace(spec.Name)
					}
					if spec.ContextWindow > 0 {
						entry["contextWindow"] = spec.ContextWindow
					}
					if spec.MaxOutput > 0 {
						entry["maxTokens"] = spec.MaxOutput
					}
					if spec.Vision {
						entry["input"] = []string{"text", "image"}
					} else {
						entry["input"] = []string{"text"}
					}
					entry["reasoning"] = spec.Thinking
					if spec.Compat != nil {
						if cm := compatToMap(spec.Compat); len(cm) > 0 {
							entry["compat"] = cm
						}
					}
				}
				modelEntries = append(modelEntries, entry)
			}
		}

		for _, ms := range r.ModelOverrides.Models {
			addModelSpec(ms)
		}
		if dm := strings.TrimSpace(r.DefaultModel); dm != "" && !seenModel[dm] {
			addModelSpec(store.CustomModelSpec{ID: dm, Name: dm, Vision: true})
		}

		api := strings.TrimSpace(r.API)
		if api == "" {
			api = fallbackAPI
		}
		if r.RouteID == store.LegacyRouteID {
			api = w9OverridePiAPI(api)
		}
		pDef := map[string]any{
			"api":    api,
			"models": modelEntries,
		}
		baseURL := strings.TrimSpace(r.BaseURL)
		if baseURL == "" {
			baseURL = fallbackBaseURL
		}
		if baseURL != "" {
			pDef["baseUrl"] = baseURL
		}
		if cm := compatToMap(&r.Compat); len(cm) > 0 {
			pDef["compat"] = cm
		}

		// Auth projection boundary:
		// Only project literal, non-revoked, version-matched secrets for auth_mode="required".
		// NEVER project dummy keys for auth_mode="none" or revoked/missing routes.
		// NOTE: Pi's models.json provider entry uses "apiKey", whereas Pi's auth.json
		// ApiKeyCredential entry uses "key" (not "apiKey").
		if r.AuthMode == store.AuthModeRequired && strings.TrimSpace(rec.Secret) != "" {
			if store.ValidateCredentialSecret(rec.Secret) == nil {
				pDef["apiKey"] = rec.Secret
				authMap[provKey] = map[string]any{
					"type": "api_key",
					"key":  rec.Secret,
				}
			}
		}

		providers[provKey] = pDef
		_, _ = fmt.Fprintf(digestH, "%s|%s|%s|%s|%s|%d|%s\n",
			r.RouteID, r.API, r.BaseURL, r.AuthMode, r.CredentialStatus, r.CredentialVersion, r.CredentialRef)
	}

	modelsBytes, err := json.Marshal(map[string]any{"providers": providers})
	if err != nil {
		return managedProjectionBundle{}, err
	}
	authBytes, err := json.Marshal(authMap)
	if err != nil {
		return managedProjectionBundle{}, err
	}

	return managedProjectionBundle{
		ConfigVersion:    configVersion,
		RouteCount:       len(sorted),
		ModelsBytes:      modelsBytes,
		AuthBytes:        authBytes,
		ModelsSHA256:     modelsSHA256(modelsBytes),
		AuthSHA256:       modelsSHA256(authBytes),
		ProjectionDigest: hex.EncodeToString(digestH.Sum(nil)),
	}, nil
}

func compatToMap(c *store.RouteCompat) map[string]any {
	if c == nil {
		return nil
	}
	m := map[string]any{}
	if c.SupportsDeveloperRole != nil {
		m["supportsDeveloperRole"] = *c.SupportsDeveloperRole
	}
	if c.SupportsReasoningEffort != nil {
		m["supportsReasoningEffort"] = *c.SupportsReasoningEffort
	}
	if c.SupportsStore != nil {
		m["supportsStore"] = *c.SupportsStore
	}
	if c.MaxTokensField != "" {
		m["maxTokensField"] = c.MaxTokensField
	}
	if c.RequiresToolResultName != nil {
		m["requiresToolResultName"] = *c.RequiresToolResultName
	}
	if c.RequiresThinkingAsText != nil {
		m["requiresThinkingAsText"] = *c.RequiresThinkingAsText
	}
	return m
}

const projectionTmpMarker = ".pt-proj."

var (
	// activeProjectionTmpFiles tracks in-flight temp file paths created by this process
	// so concurrent reconciliations never delete a file being written.
	activeProjectionTmpFiles sync.Map

	// projectionWriteFileAtomicHook is an optional test-only hook for deterministic
	// cross-platform fault injection in unit tests (nil in production).
	projectionWriteFileAtomicHook func(targetPath string, data []byte, perm os.FileMode) error
)

// writeFileAtomic writes data to a same-directory owned temporary file
// (<targetPath>.pt-proj.<pid>.<12-hex>.tmp), fsyncs it, atomically renames it
// over targetPath, and fsyncs the parent directory.
func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	if hook := projectionWriteFileAtomicHook; hook != nil {
		return hook(targetPath, data, perm)
	}
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := fmt.Sprintf("%s%s%d.%s.tmp", targetPath, projectionTmpMarker, os.Getpid(), hex.EncodeToString(rnd[:]))
	cleanTmp := filepath.Clean(tmpPath)
	activeProjectionTmpFiles.Store(cleanTmp, struct{}{})
	defer activeProjectionTmpFiles.Delete(cleanTmp)

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// parseOwnedProjectionTmpName validates that name strictly matches
// <allowedBase>.pt-proj.<pid>.<12-hex>.tmp and returns the owning pid.
func parseOwnedProjectionTmpName(name string, allowedBases map[string]bool) (int, bool) {
	if !strings.HasSuffix(name, ".tmp") {
		return 0, false
	}
	trimmed := strings.TrimSuffix(name, ".tmp")
	idx := strings.Index(trimmed, projectionTmpMarker)
	if idx <= 0 {
		return 0, false
	}
	base := trimmed[:idx]
	if !allowedBases[base] {
		return 0, false
	}
	rest := trimmed[idx+len(projectionTmpMarker):]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 || dot >= len(rest)-1 {
		return 0, false
	}
	pidStr := rest[:dot]
	randHex := rest[dot+1:]
	if len(randHex) != 12 {
		return 0, false
	}
	for i := 0; i < len(randHex); i++ {
		c := randHex[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return 0, false
		}
	}
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// cleanOwnedOrphanTmpFiles removes ONLY abandoned temporary files provably
// created by Pi-Tavern's projection writer (<allowedBase>.pt-proj.<pid>.<12-hex>.tmp).
// User files (e.g. notes.tmp, draft.tmp, models.json.tmp) and files currently
// being written by this or any live process are NEVER deleted.
func cleanOwnedOrphanTmpFiles(dir string, allowedBases map[string]bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	myPID := os.Getpid()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		pid, ok := parseOwnedProjectionTmpName(e.Name(), allowedBases)
		if !ok {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(dir, e.Name()))
		if _, inFlight := activeProjectionTmpFiles.Load(fullPath); inFlight {
			continue
		}
		if pid == myPID {
			// Same PID and not registered in activeProjectionTmpFiles: never delete
			// unless provably abandoned; conservative check avoids racing with tests
			// or external callers sharing our PID.
			continue
		}
		if isProcessAlive(pid) {
			continue
		}
		_ = os.Remove(fullPath)
	}
}

// InspectManagedProjection classifies the on-disk projection state against SQLite V_db,
// independently verifying ownership of BOTH pi/models.json and pi/auth.json:
// - "missing": neither models.json nor auth.json exists
// - "managed": BP-1 clean (V_marker == V_db and BOTH models.json and auth.json hashes match)
// - "managed_stale": BP-2 (marker.managed==true, BOTH files are provably owned or absent)
// - "managed_pending_marker": BP-3 (marker.managed==true, V_marker < V_db, models.json matches expected(V_db) and auth.json is provably owned or absent)
// - "manual": BP-5 (either models.json or auth.json has unknown/manual ownership; preserve both byte-for-byte)
func InspectManagedProjection(ctx context.Context, st *store.Store, dataDir string) (string, managedProjectionBundle, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "missing", managedProjectionBundle{}, nil
	}
	recs, _, configVer, err := st.ListRoutesForProjection(ctx)
	if err != nil {
		return "missing", managedProjectionBundle{}, err
	}
	expected, err := BuildManagedPiProjection(recs, configVer)
	if err != nil {
		return "missing", managedProjectionBundle{}, err
	}

	rawModels, mErr := os.ReadFile(piModelsFilePath(dataDir))
	modelsExists := mErr == nil
	if mErr != nil && !os.IsNotExist(mErr) {
		return "missing", expected, mErr
	}
	diskModelsSHA := ""
	if modelsExists {
		diskModelsSHA = modelsSHA256(rawModels)
	}

	rawAuth, aErr := os.ReadFile(piAuthFilePath(dataDir))
	authExists := aErr == nil
	if aErr != nil && !os.IsNotExist(aErr) {
		return "missing", expected, aErr
	}
	diskAuthSHA := ""
	if authExists {
		diskAuthSHA = modelsSHA256(rawAuth)
	}

	marker, hasMarker := readManagedMarker(dataDir)
	markerModelsSHA := marker.effectiveModelsSHA256()
	markerHasAuthSHA := hasMarker && marker.Managed && marker.CredentialProjectionSHA256 != ""
	authMatchesMarker := authExists && markerHasAuthSHA && diskAuthSHA == marker.CredentialProjectionSHA256
	authMatchesExpected := authExists && hasMarker && marker.Managed && diskAuthSHA == expected.AuthSHA256
	emptyAuthSHA := modelsSHA256([]byte(`{}`))
	// expectedAuthIsProvable is true ONLY when SQLite's current managed projection
	// produces a non-empty auth.json containing actual pt-rt-<routeId> credentials.
	// A bare 2-byte "{}" is trivial and NEVER proves ownership without a matching
	// marker.CredentialProjectionSHA256.
	expectedAuthIsProvable := expected.RouteCount > 0 && expected.AuthSHA256 != emptyAuthSHA
	authMatchesProvableExpected := authMatchesExpected && expectedAuthIsProvable
	// auth.json may only be overwritten if it does not exist on disk OR its current bytes
	// are provably owned by Pi-Tavern:
	// - For BP-2 / downgrade-reupgrade (models.json still at old marker): auth.json MUST
	//   be absent, match marker.CredentialProjectionSHA256, OR match a provably non-empty
	//   expected.AuthSHA256 from SQLite (e.g. v2 -> old binary wrote v1 models.json + v1
	//   marker without credentialProjectionSha256 while leaving v2 non-empty auth.json on
	//   disk -> re-upgrade recovers cleanly). Never infer ownership from an untracked "{}".
	// - For BP-3 (models.json already replaced with V_db before marker rename): auth.json
	//   may also match expected.AuthSHA256 when the marker already tracks auth.json or routes exist.
	authOwnedForStale := !authExists || authMatchesMarker || authMatchesProvableExpected
	authOwnedForPending := !authExists || authMatchesMarker || (authMatchesExpected && (markerHasAuthSHA || expected.RouteCount > 0))

	if !modelsExists {
		if !authExists {
			return "missing", expected, nil
		}
		if authMatchesMarker {
			return "managed_stale", expected, nil
		}
		return "manual", expected, nil
	}

	if !hasMarker {
		return "manual", expected, nil
	}

	// BP-1: Clean managed state (marker v2 matches V_db and BOTH disk hashes match).
	if marker.Version >= 2 &&
		marker.ConfigVersion == configVer &&
		diskModelsSHA == markerModelsSHA &&
		diskModelsSHA == expected.ModelsSHA256 &&
		authExists &&
		authMatchesMarker &&
		authMatchesExpected {
		return "managed", expected, nil
	}

	// Legacy v1 managed projection (no managed provider_routes have ever been created):
	// syncManagedPiModels wrote <dataDir>/pi/models.json (and tracked pi/auth.json)
	// with a v1 marker from legacy app_settings. Do NOT clobber it with {"providers":{}}
	// on projection-gate reconciliation; once routes are created or deleted
	// (RouteCount > 0 || configVer > 1), v2 reconciliation takes over cleanly.
	// Note: auth.json must be absent (pre-tracking v1) or explicitly match
	// marker.CredentialProjectionSHA256; never infer ownership from untracked "{}".
	if expected.RouteCount == 0 && configVer <= 1 &&
		marker.Version < 2 &&
		marker.Managed &&
		diskModelsSHA == markerModelsSHA &&
		(!authExists || authMatchesMarker) {
		return "legacy_managed", expected, nil
	}

	// BP-3: Projection already replaced with V_db, marker update crashed before rename.
	// Must be recognized as managed_pending_marker only when auth.json is also provably owned or absent.
	if marker.Managed &&
		(marker.ConfigVersion < configVer || marker.Version < 2) &&
		diskModelsSHA == expected.ModelsSHA256 &&
		authOwnedForPending {
		return "managed_pending_marker", expected, nil
	}

	// BP-2: SQLite committed V_new, crash happened before projection files were replaced.
	// Both models.json AND auth.json must be provably owned or absent.
	if marker.Managed &&
		diskModelsSHA == markerModelsSHA &&
		authOwnedForStale {
		return "managed_stale", expected, nil
	}

	// BP-5: Genuine hand-authored/externally edited manual models.json or auth.json.
	return "manual", expected, nil
}

var projectionReconcileMu sync.Mutex

// ReconcileManagedPiProjection performs deterministic crash-safe reconciliation (BP-1..BP-5)
// and retires Pi workers whenever the projection files on disk are updated.
// When syncIfMissing is true, a "missing" state with routes will be projected.
func ReconcileManagedPiProjection(
	ctx context.Context,
	st *store.Store,
	dataDir string,
	piCli *pirpc.Client,
	syncIfMissing bool,
) (kind string, updated bool, notice string, err error) {
	if strings.TrimSpace(dataDir) == "" {
		return "missing", false, "", nil
	}
	projectionReconcileMu.Lock()
	defer projectionReconcileMu.Unlock()

	cleanOwnedOrphanTmpFiles(dataDir, map[string]bool{
		"pi-models-managed.json": true,
	})
	cleanOwnedOrphanTmpFiles(filepath.Join(dataDir, "pi"), map[string]bool{
		"models.json": true,
		"auth.json":   true,
	})

	state, expected, err := InspectManagedProjection(ctx, st, dataDir)
	if err != nil {
		return "missing", false, "", store.ErrProjectionSyncPending
	}

	writeMarker := func() error {
		marker := piManagedMarkerV2{
			Version:                    2,
			Managed:                    true,
			ConfigVersion:              expected.ConfigVersion,
			SHA256:                     expected.ModelsSHA256,
			ModelsSHA256:               expected.ModelsSHA256,
			CredentialProjectionSHA256: expected.AuthSHA256,
			ProjectionDigest:           expected.ProjectionDigest,
		}
		raw, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		return writeFileAtomic(piModelsStatePath(dataDir), raw, 0o600)
	}

	switch state {
	case "manual":
		return "manual", false, manualPiModelsNotice, nil

	case "managed", "legacy_managed":
		return "managed", false, "", nil

	case "managed_pending_marker":
		// BP-3 recovery vs pure configVersion bump (e.g. SelectRoute):
		// Only retire active/spawning workers when models.json or auth.json bytes
		// actually changed relative to the previous managed marker.
		prevMarker, hasPrev := readManagedMarker(dataDir)
		authChanged := false
		if rawAuth, aErr := os.ReadFile(piAuthFilePath(dataDir)); aErr != nil || modelsSHA256(rawAuth) != expected.AuthSHA256 {
			if err := writeFileAtomic(piAuthFilePath(dataDir), expected.AuthBytes, 0o600); err != nil {
				return state, false, "", store.ErrProjectionSyncPending
			}
			authChanged = true
		}
		filesChanged := authChanged ||
			!hasPrev ||
			prevMarker.Version < 2 ||
			prevMarker.effectiveModelsSHA256() != expected.ModelsSHA256 ||
			prevMarker.CredentialProjectionSHA256 != expected.AuthSHA256
		if err := writeMarker(); err != nil {
			return state, false, "", store.ErrProjectionSyncPending
		}
		if filesChanged && piCli != nil {
			piCli.RetireAllWorkers()
		}
		return "managed", true, "", nil

	case "managed_stale":
		// BP-2 recovery: atomically replace projection files, then marker v2, then retire workers.
		if err := writeFileAtomic(piModelsFilePath(dataDir), expected.ModelsBytes, 0o600); err != nil {
			return state, false, "", store.ErrProjectionSyncPending
		}
		if err := writeFileAtomic(piAuthFilePath(dataDir), expected.AuthBytes, 0o600); err != nil {
			return state, false, "", store.ErrProjectionSyncPending
		}
		if err := writeMarker(); err != nil {
			return state, false, "", store.ErrProjectionSyncPending
		}
		if piCli != nil {
			piCli.RetireAllWorkers()
		}
		return "managed", true, "", nil

	case "missing":
		if !syncIfMissing || expected.RouteCount == 0 {
			return "missing", false, "", nil
		}
		if err := writeFileAtomic(piModelsFilePath(dataDir), expected.ModelsBytes, 0o600); err != nil {
			return "missing", false, "", store.ErrProjectionSyncPending
		}
		if err := writeFileAtomic(piAuthFilePath(dataDir), expected.AuthBytes, 0o600); err != nil {
			return "missing", false, "", store.ErrProjectionSyncPending
		}
		if err := writeMarker(); err != nil {
			return "missing", false, "", store.ErrProjectionSyncPending
		}
		if piCli != nil {
			piCli.RetireAllWorkers()
		}
		return "managed", true, "", nil

	default:
		return "manual", false, manualPiModelsNotice, nil
	}
}
