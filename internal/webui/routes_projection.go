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
	"strings"

	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

const (
	manualPiModelsNotice = "检测到手工维护的 Pi models.json，已保留原文件未自动覆盖；如需让设置生效请手动更新其中的模型地址或密钥。"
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

		modelEntries := make([]map[string]any, 0, len(r.ModelOverrides.Models)+1)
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

		for _, ms := range r.ModelOverrides.Models {
			addModelSpec(ms)
		}
		if dm := strings.TrimSpace(r.DefaultModel); dm != "" && !seenModel[dm] {
			addModelSpec(store.CustomModelSpec{ID: dm, Name: dm, Vision: true})
		}

		pDef := map[string]any{
			"api":    r.API,
			"models": modelEntries,
		}
		if strings.TrimSpace(r.BaseURL) != "" {
			pDef["baseUrl"] = strings.TrimSpace(r.BaseURL)
		}
		if cm := compatToMap(&r.Compat); len(cm) > 0 {
			pDef["compat"] = cm
		}

		// Auth projection boundary:
		// Only project literal, non-revoked, version-matched secrets for auth_mode="required".
		// NEVER project dummy keys for auth_mode="none" or revoked/missing routes.
		if r.AuthMode == store.AuthModeRequired && strings.TrimSpace(rec.Secret) != "" {
			if store.ValidateCredentialSecret(rec.Secret) == nil {
				pDef["apiKey"] = rec.Secret
				authMap[provKey] = map[string]any{
					"type":   "api_key",
					"apiKey": rec.Secret,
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

// writeFileAtomic writes data to a same-directory temporary file, fsyncs it,
// atomically renames it over targetPath, and fsyncs the parent directory.
func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := targetPath + "." + hex.EncodeToString(rnd[:]) + ".tmp"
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

func cleanTmpFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// InspectManagedProjection classifies the on-disk projection state against SQLite V_db:
// - "missing": models.json does not exist
// - "managed": BP-1 clean (V_marker == V_db and hashes match)
// - "managed_stale": BP-2 (marker.managed==true, V_marker != V_db or v1 marker, disk matches marker)
// - "managed_pending_marker": BP-3 (marker.managed==true, V_marker < V_db, disk matches expected(V_db))
// - "manual": BP-5 (models.json exists and matches neither marker nor expected(V_db))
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

	rawModels, err := os.ReadFile(piModelsFilePath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return "missing", expected, nil
		}
		return "missing", expected, err
	}
	diskModelsSHA := modelsSHA256(rawModels)
	diskAuthSHA := ""
	if rawAuth, aErr := os.ReadFile(piAuthFilePath(dataDir)); aErr == nil {
		diskAuthSHA = modelsSHA256(rawAuth)
	}

	marker, hasMarker := readManagedMarker(dataDir)
	if !hasMarker {
		return "manual", expected, nil
	}

	markerModelsSHA := marker.effectiveModelsSHA256()

	// BP-1: Clean managed state (marker v2 matches V_db and disk hashes match).
	if marker.Version >= 2 &&
		marker.ConfigVersion == configVer &&
		diskModelsSHA == markerModelsSHA &&
		diskModelsSHA == expected.ModelsSHA256 &&
		diskAuthSHA == marker.CredentialProjectionSHA256 &&
		diskAuthSHA == expected.AuthSHA256 {
		return "managed", expected, nil
	}

	// BP-3: Projection already replaced with V_db, marker update crashed before rename.
	// Must be recognized as managed_pending_marker, NEVER misclassified as "manual"!
	if marker.Managed &&
		(marker.ConfigVersion < configVer || marker.Version < 2) &&
		diskModelsSHA == expected.ModelsSHA256 &&
		(diskAuthSHA == expected.AuthSHA256 || diskAuthSHA == "") {
		return "managed_pending_marker", expected, nil
	}

	// BP-2: SQLite committed V_new, crash happened before projection files were replaced.
	// Disk still matches old marker hash, or v1 downgrade rewrote managed file.
	if marker.Managed && diskModelsSHA == markerModelsSHA {
		return "managed_stale", expected, nil
	}

	// BP-5: Genuine hand-authored/externally edited manual file.
	return "manual", expected, nil
}

// ReconcileManagedPiProjection performs deterministic crash-safe reconciliation (BP-1..BP-5)
// and retires Pi workers whenever the projection or marker is updated.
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
	cleanTmpFiles(dataDir)
	cleanTmpFiles(filepath.Join(dataDir, "pi"))

	state, expected, err := InspectManagedProjection(ctx, st, dataDir)
	if err != nil {
		return "missing", false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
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

	case "managed":
		return "managed", false, "", nil

	case "managed_pending_marker":
		// BP-3 recovery: ensure auth.json is also up to date, then atomically write v2 marker.
		if rawAuth, aErr := os.ReadFile(piAuthFilePath(dataDir)); aErr != nil || modelsSHA256(rawAuth) != expected.AuthSHA256 {
			if err := writeFileAtomic(piAuthFilePath(dataDir), expected.AuthBytes, 0o600); err != nil {
				return state, false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
			}
		}
		if err := writeMarker(); err != nil {
			return state, false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if piCli != nil {
			piCli.RetireAllWorkers()
		}
		return "managed", true, "", nil

	case "managed_stale":
		// BP-2 recovery: atomically replace projection files, then marker v2, then retire workers.
		if err := writeFileAtomic(piModelsFilePath(dataDir), expected.ModelsBytes, 0o600); err != nil {
			return state, false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if err := writeFileAtomic(piAuthFilePath(dataDir), expected.AuthBytes, 0o600); err != nil {
			return state, false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if err := writeMarker(); err != nil {
			return state, false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if piCli != nil {
			piCli.RetireAllWorkers()
		}
		return "managed", true, "", nil

	case "missing":
		if !syncIfMissing {
			return "missing", false, "", nil
		}
		if err := writeFileAtomic(piModelsFilePath(dataDir), expected.ModelsBytes, 0o600); err != nil {
			return "missing", false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if err := writeFileAtomic(piAuthFilePath(dataDir), expected.AuthBytes, 0o600); err != nil {
			return "missing", false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if err := writeMarker(); err != nil {
			return "missing", false, "", fmt.Errorf("%w: %v", store.ErrProjectionSyncPending, err)
		}
		if piCli != nil {
			piCli.RetireAllWorkers()
		}
		return "managed", true, "", nil

	default:
		return "manual", false, manualPiModelsNotice, nil
	}
}
