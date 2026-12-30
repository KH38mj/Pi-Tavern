package webui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/pi-tavern/pi-tavern/internal/agent"
	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/thinking"
	"github.com/pi-tavern/pi-tavern/internal/world"
)

//go:embed static/*
var embeddedStatic embed.FS

// sseStream serializes whole SSE frames plus Flush calls because tool callbacks
// (notably Pi RPC parallel tool calls) may emit on multiple goroutines at once.
// Without a shared lock, net/http can interleave JSON frames or flush mid-frame.
type sseStream struct {
	mu      sync.Mutex
	w       io.Writer
	flusher http.Flusher
}

func newSSEStream(w io.Writer, flusher http.Flusher) *sseStream {
	return &sseStream{w: w, flusher: flusher}
}

func (s *sseStream) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	s.writeFrame("data: " + string(b) + "\n\n")
}

func (s *sseStream) done() {
	s.writeFrame("data: [DONE]\n\n")
}

func turnReuseVersion(t store.Turn) string {
	return agent.TurnReuseVersion(t)
}

func (s *sseStream) writeFrame(frame string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = io.WriteString(s.w, frame)
	s.flusher.Flush()
}

func writeStateMutationError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, store.ErrHistoricalSwipeNeedsFork) || errors.Is(err, store.ErrTurnConflict) {
		status = http.StatusConflict
	}
	writeJSON(w, status, map[string]any{"error": err.Error()})
}

// ErrDialogUnavailable signals headless browser mode to fall back to HTML5 file/folder picker.
var ErrDialogUnavailable = errors.New("native dialog unavailable in headless mode")

// Options configures optional desktop native pickers and managed storage directory.
type Options struct {
	Operator              *DesktopOperator
	DataDir               string
	AllowLoopbackUpstream bool
	PickDirectory         func() (string, error)
	PickFiles             func() ([]string, error)
	// PiRuntime optionally injects a Pi Runtime adapter (tests / SDK backend).
	PiRuntime pirpc.Runtime
	// WebAuthToken enables bearer-token and signed HttpOnly cookie authentication
	// on all /api/* routes (except GET /api/health and POST /api/auth/login).
	WebAuthToken string
}

type piModelsManagedState struct {
	Version int    `json:"version"`
	Managed bool   `json:"managed"`
	SHA256  string `json:"sha256"`
}

// provisionPiModelsFromSettings is the legacy provisioning entrypoint retained
// for callers/tests: it bootstraps a missing managed config and never overwrites
// a hand-authored file.
func provisionPiModelsFromSettings(dataDir string, cfg store.AppSettings) error {
	_, _, _, err := syncManagedPiModels(dataDir, cfg)
	return err
}

func piModelsStatePath(dataDir string) string {
	return filepath.Join(dataDir, "pi-models-managed.json")
}

func modelsSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func readPiModelsManagedState(dataDir string) (piModelsManagedState, bool) {
	raw, err := os.ReadFile(piModelsStatePath(dataDir))
	if err != nil {
		return piModelsManagedState{}, false
	}
	var st piModelsManagedState
	if json.Unmarshal(raw, &st) != nil || !st.Managed || st.SHA256 == "" {
		return piModelsManagedState{}, false
	}
	return st, true
}

func buildPiModelsJSON(cfg store.AppSettings) ([]byte, bool) {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	defaultModel := strings.TrimSpace(cfg.DefaultModel)
	if baseURL == "" || defaultModel == "" {
		return nil, false
	}
	api := "openai-completions"
	switch strings.ToLower(strings.TrimSpace(cfg.ProviderType)) {
	case "", "openai", "openai-completions":
		api = w9OverridePiAPI("openai-completions")
	case "openai-responses":
		api = "openai-responses"
	case "gemini", "google-generative-ai":
		api = "google-generative-ai"
	case "anthropic", "anthropic-messages":
		api = "anthropic-messages"
	case "mistral-conversations":
		api = "mistral-conversations"
	default:
		return nil, false
	}
	split := func(spec string) (string, string) {
		spec = strings.TrimSpace(spec)
		if i := strings.IndexByte(spec, '/'); i > 0 && i < len(spec)-1 {
			return spec[:i], spec[i+1:]
		}
		return "", spec
	}
	opaqueIDs := cfg.ModelsSource == "upstream"
	defaultProvider, defaultID := "tavern", defaultModel
	if !opaqueIDs {
		defaultProvider, defaultID = split(defaultModel)
		if defaultProvider == "" {
			defaultProvider = "tavern"
		}
	}
	type providerDef struct {
		BaseURL string           `json:"baseUrl"`
		API     string           `json:"api"`
		APIKey  string           `json:"apiKey,omitempty"`
		Models  []map[string]any `json:"models"`
	}
	providers := map[string]*providerDef{}
	seen := map[string]bool{}
	addModel := func(provider, id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if provider == "" {
			provider = defaultProvider
		}
		key := provider + "/" + id
		if seen[key] {
			return
		}
		seen[key] = true
		pd := providers[provider]
		if pd == nil {
			pd = &providerDef{BaseURL: baseURL, API: api, APIKey: strings.TrimSpace(cfg.APIKey)}
			providers[provider] = pd
		}
		// Pi defaults custom models to text-only and silently drops both current and replayed images.
		// Pass through the same user attachments as direct mode; the upstream may reject them.
		pd.Models = append(pd.Models, map[string]any{"id": id, "name": id, "input": []string{"text", "image"}})
	}
	addModel(defaultProvider, defaultID)
	for _, m := range cfg.Models {
		if opaqueIDs {
			// Live-fetched upstream IDs are opaque strings: keep embedded slashes
			// inside the model id instead of reinterpreting them as provider prefixes.
			addModel("tavern", m)
			continue
		}
		pr, id := split(m)
		if pr == "" {
			pr = defaultProvider
		}
		if pr == defaultProvider {
			addModel(pr, id)
		}
	}
	raw, err := json.Marshal(map[string]any{"providers": providers})
	if err != nil {
		return nil, false
	}
	return raw, true
}

// inspectPiModelsConfig classifies the isolated Pi projection files without writing:
// "missing", "managed" (created/owned by tavern and unchanged since last sync),
// or "manual" (hand-authored or edited outside the tavern, including manual auth.json).
func inspectPiModelsConfig(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return "missing"
	}
	rawModels, mErr := os.ReadFile(filepath.Join(dataDir, "pi", "models.json"))
	modelsExists := mErr == nil
	rawAuth, aErr := os.ReadFile(filepath.Join(dataDir, "pi", "auth.json"))
	authExists := aErr == nil
	marker, hasMarker := readManagedMarker(dataDir)
	if !modelsExists {
		if !authExists {
			return "missing"
		}
		if hasMarker && marker.Managed && marker.CredentialProjectionSHA256 != "" && modelsSHA256(rawAuth) == marker.CredentialProjectionSHA256 {
			return "managed"
		}
		return "manual"
	}
	if !hasMarker || marker.effectiveModelsSHA256() != modelsSHA256(rawModels) {
		return "manual"
	}
	if authExists {
		if marker.CredentialProjectionSHA256 == "" || modelsSHA256(rawAuth) != marker.CredentialProjectionSHA256 {
			return "manual"
		}
	}
	return "managed"
}

// syncManagedPiModels is called only from explicit settings saves. It never
// overwrites a hand-authored file; a managed file is updated in place when the
// provider URL/key/model list changes so the running Pi instance must reload.
// It also writes and tracks an empty managed pi/auth.json ("{}") in the v1
// marker's CredentialProjectionSHA256 so Pi's AuthStorage does not create an
// untracked auth.json on subsequent catalog/turn runs.
func syncManagedPiModels(dataDir string, cfg store.AppSettings) (kind string, updated bool, notice string, err error) {
	if strings.TrimSpace(dataDir) == "" {
		return "missing", false, "", nil
	}
	projectionReconcileMu.Lock()
	defer projectionReconcileMu.Unlock()

	kind = inspectPiModelsConfig(dataDir)
	if kind == "manual" {
		return "manual", false, manualPiModelsNotice, nil
	}
	desired, ok := buildPiModelsJSON(cfg)
	modelsPath := piModelsFilePath(dataDir)
	authPath := piAuthFilePath(dataDir)
	emptyAuth := []byte(`{}`)
	emptyAuthSHA := modelsSHA256(emptyAuth)

	writeLegacyManaged := func(modelsBytes []byte) (string, bool, string, error) {
		modelsSHA := modelsSHA256(modelsBytes)
		modelsChanged := true
		if kind == "managed" {
			if existing, readErr := os.ReadFile(modelsPath); readErr == nil && string(existing) == string(modelsBytes) {
				modelsChanged = false
			}
		}
		authChanged := true
		if existingAuth, readErr := os.ReadFile(authPath); readErr == nil && string(existingAuth) == string(emptyAuth) {
			authChanged = false
		}
		marker, hasMarker := readManagedMarker(dataDir)
		markerSynced := hasMarker &&
			marker.Managed &&
			marker.Version == 1 &&
			marker.effectiveModelsSHA256() == modelsSHA &&
			marker.CredentialProjectionSHA256 == emptyAuthSHA
		if kind == "managed" && !modelsChanged && !authChanged && markerSynced {
			return "managed", false, "", nil
		}
		if modelsChanged {
			if err = writeFileAtomic(modelsPath, modelsBytes, 0o600); err != nil {
				return kind, false, "", err
			}
		}
		if authChanged {
			if err = writeFileAtomic(authPath, emptyAuth, 0o600); err != nil {
				return kind, false, "", err
			}
		}
		stateRaw, _ := json.Marshal(piManagedMarkerV2{
			Version:                    1,
			Managed:                    true,
			SHA256:                     modelsSHA,
			ModelsSHA256:               modelsSHA,
			CredentialProjectionSHA256: emptyAuthSHA,
		})
		if err = writeFileAtomic(piModelsStatePath(dataDir), stateRaw, 0o600); err != nil {
			return "managed", modelsChanged || authChanged, "", err
		}
		return "managed", modelsChanged || authChanged, "", nil
	}

	if !ok {
		if kind == "managed" {
			return writeLegacyManaged([]byte(`{"providers":{}}`))
		}
		return kind, false, "", nil
	}
	return writeLegacyManaged(desired)
}

func newShortID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func cardStableID(absPath string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(absPath)))
	return hex.EncodeToString(sum[:8])
}

func sanitizeProbeError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, agent.ErrOutboundBlocked) {
		return agent.ErrOutboundBlocked.Error()
	}
	if errors.Is(err, agent.ErrOutboundRedirectBlocked) {
		return agent.ErrOutboundRedirectBlocked.Error()
	}
	msg := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Err != nil {
			msg = "上游请求失败: " + ue.Err.Error()
		} else {
			msg = "上游请求失败"
		}
	}
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		if esc := url.QueryEscape(s); esc != "" && esc != s {
			msg = strings.ReplaceAll(msg, esc, "[REDACTED]")
		}
	}
	if idx := strings.Index(msg, "?key="); idx >= 0 {
		msg = msg[:idx]
	}
	if len(msg) > 256 {
		msg = msg[:256]
	}
	return msg
}

// NewHandler preserves backward compatibility for tests/callers with default options.
func NewHandler(st *store.Store) http.Handler {
	return NewHandlerWithOptions(st, Options{DataDir: "./data"})
}

func projectSessionVarsForView(ctx context.Context, st *store.Store, sess *store.Session) *store.Session {
	if sess == nil {
		return nil
	}
	view := *sess
	view.VarsJSON = st.ProjectSessionVars(ctx, sess.ID, sess.VarsJSON)
	return &view
}

// NewHandlerWithOptions wires embedded static UI + JSON API endpoints + native OS dialogs & drag-drop import.
func NewHandlerWithOptions(st *store.Store, opts Options) http.Handler {
	evalGate := newW9EvalGate()
	eng := agent.NewEngine(st)
	if opts.DataDir != "" {
		eng.SetDataDir(opts.DataDir)
	}
	if opts.AllowLoopbackUpstream {
		eng.SetAllowLoopbackUpstream(true)
	}
	if opts.PiRuntime != nil {
		eng.SetRuntime(opts.PiRuntime)
	}
	managedCardsDir := ""
	var piCli *pirpc.Client
	if opts.DataDir != "" {
		managedCardsDir = filepath.Join(opts.DataDir, "cards")
		_ = os.MkdirAll(managedCardsDir, 0755)
		if cli, err := pirpc.NewClient(opts.DataDir); err == nil {
			piCli = cli
			eng.SetPiClient(piCli)
		}
	}
	applyRuntimePolicy := func(cfg store.AppSettings) {
		if piCli != nil {
			piCli.SetSourcePolicy(pirpc.SourcePolicy{AllowPackaged: cfg.RuntimePolicyVersion > 0, Preference: cfg.RuntimeSource})
		}
	}
	if piCli != nil {
		if cfg, err := st.GetSettings(context.Background(), false); err == nil {
			applyRuntimePolicy(cfg)
		}
	}
	if strings.TrimSpace(opts.DataDir) != "" {
		// Pre-Recovery Outbound Gate: reconcile BP-2/BP-3 managed projections (and
		// first-boot legacy Pi DB migrations without existing managed files) on startup
		// and before every Pi RPC turn; fail closed if recovery cannot complete.
		// Standalone direct mode never touches <dataDir>/pi/ files when missing.
		syncMissingForPi := func(ctx context.Context) bool {
			cfg, err := st.GetSettings(ctx, false)
			if err != nil {
				return false
			}
			return !strings.EqualFold(strings.TrimSpace(cfg.RuntimeMode), "direct")
		}
		_, _, _, _ = ReconcileManagedPiProjection(context.Background(), st, opts.DataDir, piCli, syncMissingForPi(context.Background()))
		eng.SetProjectionGate(func(ctx context.Context) error {
			_, _, _, rErr := ReconcileManagedPiProjection(ctx, st, opts.DataDir, piCli, syncMissingForPi(ctx))
			return rErr
		})
	}

	managedCardsCanonical := ""
	if managedCardsDir != "" {
		if resolved, err := canonicalDirPath(managedCardsDir); err == nil {
			managedCardsCanonical = resolved
		}
	}

	// Auto-sync managed cards dir + previously added watched_dirs in background on boot
	go func() {
		ctx := context.Background()
		if managedCardsDir != "" {
			if summaries, _, err := card.ScanCardLibrary(ctx, managedCardsDir, 0, managedCardsCanonical); err == nil && len(summaries) > 0 {
				_ = st.UpsertCardSummaries(ctx, summaries)
			}
		}
		if dirs, err := st.ListWatchedDirs(ctx); err == nil {
			for _, d := range dirs {
				if summaries, _, err := card.ScanCardLibrary(ctx, d.DirPath, 0, managedCardsCanonical); err == nil {
					_ = st.UpsertCardSummaries(ctx, summaries)
					_ = st.UpsertWatchedDir(ctx, d.DirPath, len(summaries))
				}
			}
		}
	}()

	nativeDesktop := opts.PickDirectory != nil
	resolveApprovedScanDir := func(ctx context.Context, rawDir, rawID string) (string, bool) {
		id := strings.TrimSpace(rawID)
		dir := strings.TrimSpace(rawDir)
		dirs, _ := st.ListWatchedDirs(ctx)
		if id != "" {
			for _, d := range dirs {
				if dirOpaqueID(d.DirPath) == id {
					resolved, err := canonicalDirPath(d.DirPath)
					if err != nil {
						return "", false
					}
					return resolved, true
				}
			}
			return "", false
		}
		if dir == "" {
			return "", false
		}
		// Allow opaque directory IDs passed via the dir field as well.
		for _, d := range dirs {
			if dirOpaqueID(d.DirPath) == dir {
				resolved, err := canonicalDirPath(d.DirPath)
				if err != nil {
					return "", false
				}
				return resolved, true
			}
		}
		resolved, err := canonicalDirPath(dir)
		if err != nil {
			return "", false
		}
		if managedCardsCanonical != "" && sameCanonicalPath(resolved, managedCardsCanonical) {
			return resolved, true
		}
		for _, d := range dirs {
			if wResolved, wErr := canonicalDirPath(d.DirPath); wErr == nil && sameCanonicalPath(resolved, wResolved) {
				return resolved, true
			}
		}
		if nativeDesktop {
			for _, cand := range discoverCommonCardDirs() {
				if cResolved, cErr := canonicalDirPath(cand); cErr == nil && sameCanonicalPath(resolved, cResolved) {
					return resolved, true
				}
			}
		}
		return "", false
	}

	isPathInApprovedDirs := func(ctx context.Context, filePath string) (string, bool) {
		resolved, err := canonicalFilePath(filePath)
		if err != nil {
			return "", false
		}
		if managedCardsCanonical != "" && pathWithinDir(resolved, managedCardsCanonical) {
			return resolved, true
		}
		if dirs, err := st.ListWatchedDirs(ctx); err == nil {
			for _, d := range dirs {
				if wResolved, wErr := canonicalDirPath(d.DirPath); wErr == nil && pathWithinDir(resolved, wResolved) {
					return resolved, true
				}
			}
		}
		return "", false
	}

	scanAndRemember := func(ctx context.Context, dir string) (*card.ScanStats, int, []scanCardReport, error) {
		clean := filepath.Clean(strings.TrimSpace(dir))
		summaries, stats, err := card.ScanCardLibrary(ctx, clean, 0, managedCardsCanonical)
		if err != nil {
			return nil, 0, nil, err
		}
		if err := st.UpsertCardSummaries(ctx, summaries); err != nil {
			return nil, 0, nil, err
		}
		if managedCardsCanonical == "" || !sameCanonicalPath(clean, managedCardsCanonical) {
			_ = st.UpsertWatchedDir(ctx, clean, len(summaries))
		}
		reports := make([]scanCardReport, 0, len(summaries))
		for _, s := range summaries {
			reports = append(reports, scanCardReport{
				ID:            s.ID,
				Name:          s.Name,
				Compatibility: s.Compatibility,
			})
		}
		return &stats, len(summaries), reports, nil
	}

	importLocalFiles := func(ctx context.Context, paths []string) ([]card.CardSummary, error) {
		if managedCardsDir == "" {
			return nil, errors.New("managed cards directory not configured")
		}
		imported := make([]card.CardSummary, 0, len(paths))
		for _, src := range paths {
			ext := strings.ToLower(filepath.Ext(src))
			if ext != ".png" && ext != ".json" && ext != ".charx" {
				continue
			}
			dst := uniqueDestPath(managedCardsDir, filepath.Base(src))
			if filepath.Clean(src) != filepath.Clean(dst) {
				if err := copyFile(src, dst); err != nil {
					continue
				}
			}
			if sum, ok := parseSingleSummary(dst); ok {
				imported = append(imported, sum)
			}
		}
		if len(imported) > 0 {
			if err := st.UpsertCardSummaries(ctx, imported); err != nil {
				return nil, err
			}
		}
		return imported, nil
	}

	mux := http.NewServeMux()
	auth := newWebAuth(opts.WebAuthToken)
	mux.HandleFunc("POST /api/auth/login", auth.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", auth.handleLogout)

	var worlds worldChannel
	mux.HandleFunc("POST /api/sessions/world", func(w http.ResponseWriter, r *http.Request) { worlds.serve(w, r, st, opts.Operator) })
	var worldKnowledge worldKnowledgeChannel
	mux.HandleFunc("POST /api/sessions/world/knowledge", func(w http.ResponseWriter, r *http.Request) { worldKnowledge.serve(w, r, st, opts.Operator) })
	var catchups catchupBook
	mux.HandleFunc("POST /api/sessions/catchup", func(w http.ResponseWriter, r *http.Request) { catchups.serve(w, r, st, eng, opts.Operator) })

	routesAPI := &routesAPIContext{
		st:       st,
		eng:      eng,
		piCli:    piCli,
		op:       opts.Operator,
		catchups: &catchups,
		dataDir:  opts.DataDir,
	}
	mux.HandleFunc("GET /api/routes", routesAPI.handleGetRoutes)
	mux.HandleFunc("POST /api/routes", routesAPI.handlePostRoutes)
	mux.HandleFunc("PUT /api/routes", routesAPI.handlePutRoutes)
	mux.HandleFunc("DELETE /api/routes", routesAPI.handleDeleteRoutes)
	mux.HandleFunc("POST /api/routes/select", routesAPI.handlePostRoutesSelect)
	mux.HandleFunc("POST /api/routes/credentials", routesAPI.handlePostRoutesCredentials)
	mux.HandleFunc("POST /api/routes/probe", routesAPI.handlePostRoutesProbe)

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"engine":       "pi-tavern",
			"nativeDialog": opts.PickDirectory != nil,
		})
	})

	mux.HandleFunc("GET /api/cards", func(w http.ResponseWriter, r *http.Request) {
		cards, err := st.ListCards(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		for i := range cards {
			cards[i] = redactCardSummary(cards[i])
		}
		writeJSON(w, http.StatusOK, map[string]any{"cards": cards})
	})

	mux.HandleFunc("GET /api/cards/dirs", func(w http.ResponseWriter, r *http.Request) {
		dirs, err := st.ListWatchedDirs(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		type watchedDirResp struct {
			ID        string `json:"id"`
			DirPath   string `json:"dirPath"`
			CardCount int    `json:"cardCount"`
			UpdatedAt int64  `json:"updatedAt"`
		}
		dirViews := make([]watchedDirResp, 0, len(dirs))
		known := make(map[string]bool, len(dirs))
		for _, d := range dirs {
			known[strings.ToLower(filepath.Clean(d.DirPath))] = true
			displayPath := d.DirPath
			if !nativeDesktop {
				displayPath = redactDirLabel(d.DirPath)
			}
			dirViews = append(dirViews, watchedDirResp{
				ID:        dirOpaqueID(d.DirPath),
				DirPath:   displayPath,
				CardCount: d.CardCount,
				UpdatedAt: d.UpdatedAt,
			})
		}
		detected := make([]string, 0, 4)
		managedResp := ""
		if nativeDesktop {
			managedResp = managedCardsDir
			for _, cand := range discoverCommonCardDirs() {
				if !known[strings.ToLower(filepath.Clean(cand))] {
					detected = append(detected, cand)
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"dirs":         dirViews,
			"detected":     detected,
			"managedDir":   managedResp,
			"nativeDialog": nativeDesktop,
		})
	})

	mux.HandleFunc("DELETE /api/cards/dirs", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		dir := strings.TrimSpace(r.URL.Query().Get("dir"))
		if id == "" && dir == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing dir"})
			return
		}
		target := ""
		if dirs, err := st.ListWatchedDirs(r.Context()); err == nil {
			for _, d := range dirs {
				dID := dirOpaqueID(d.DirPath)
				if (id != "" && dID == id) || (dir != "" && (dID == dir || filepath.Clean(d.DirPath) == filepath.Clean(dir))) {
					target = d.DirPath
					break
				}
			}
		}
		if target == "" {
			if dir != "" && nativeDesktop {
				target = dir
			} else {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "watched directory not found"})
				return
			}
		}
		if err := st.RemoveWatchedDir(r.Context(), target); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// Native OS Folder Picker -> zero manual path typing!
	mux.HandleFunc("POST /api/cards/pick-dir", func(w http.ResponseWriter, r *http.Request) {
		if opts.PickDirectory == nil {
			writeJSON(w, http.StatusOK, map[string]any{"fallback": "webkitdirectory"})
			return
		}
		chosen, err := opts.PickDirectory()
		if err != nil {
			if errors.Is(err, ErrDialogUnavailable) {
				writeJSON(w, http.StatusOK, map[string]any{"fallback": "webkitdirectory"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if strings.TrimSpace(chosen) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"canceled": true})
			return
		}
		stats, indexed, reports, err := scanAndRemember(r.Context(), chosen)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "card scan failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"dir": chosen, "stats": stats, "indexed": indexed, "reports": reports})
	})

	// Native OS Multi-File Picker -> zero manual path typing!
	mux.HandleFunc("POST /api/cards/pick-files", func(w http.ResponseWriter, r *http.Request) {
		if opts.PickFiles == nil {
			writeJSON(w, http.StatusOK, map[string]any{"fallback": "files"})
			return
		}
		chosen, err := opts.PickFiles()
		if err != nil {
			if errors.Is(err, ErrDialogUnavailable) {
				writeJSON(w, http.StatusOK, map[string]any{"fallback": "files"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if len(chosen) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{"canceled": true})
			return
		}
		imported, err := importLocalFiles(r.Context(), chosen)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "card import failed"})
			return
		}
		respImported := make([]card.CardSummary, len(imported))
		for i, sum := range imported {
			respImported[i] = redactCardSummary(sum)
		}
		writeJSON(w, http.StatusOK, map[string]any{"imported": respImported, "count": len(respImported)})
	})

	// Drag-and-Drop & Browser File/Folder Upload -> saves straight into isolated data/cards/
	mux.HandleFunc("POST /api/cards/upload", func(w http.ResponseWriter, r *http.Request) {
		if managedCardsDir == "" {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "managed cards dir unavailable"})
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid multipart form data"})
			return
		}
		files := r.MultipartForm.File["files"]
		imported := make([]card.CardSummary, 0, len(files))
		rejected := make([]uploadRejection, 0)
		for _, fh := range files {
			base := filepath.Base(fh.Filename)
			ext := strings.ToLower(filepath.Ext(base))
			if ext != ".png" && ext != ".json" && ext != ".charx" {
				rejected = append(rejected, uploadRejection{
					Filename: base,
					Code:     "unsupported_extension",
					Reason:   "仅支持 .png、.json、.charx 角色卡文件",
				})
				continue
			}
			src, err := fh.Open()
			if err != nil {
				rejected = append(rejected, uploadRejection{
					Filename: base,
					Code:     "open_failed",
					Reason:   "无法读取上传文件内容",
				})
				continue
			}
			dstPath := uniqueDestPath(managedCardsDir, base)
			dst, err := os.Create(dstPath)
			if err != nil {
				_ = src.Close()
				rejected = append(rejected, uploadRejection{
					Filename: base,
					Code:     "write_failed",
					Reason:   "无法保存上传文件到托管目录",
				})
				continue
			}
			_, copyErr := io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
			if copyErr != nil {
				_ = os.Remove(dstPath)
				rejected = append(rejected, uploadRejection{
					Filename: base,
					Code:     "copy_failed",
					Reason:   "上传文件写入不完整",
				})
				continue
			}
			if sum, rejCode, rejReason, ok := parseSingleSummaryWithReason(dstPath); ok {
				imported = append(imported, sum)
			} else {
				_ = os.Remove(dstPath)
				rejected = append(rejected, uploadRejection{
					Filename: base,
					Code:     rejCode,
					Reason:   rejReason,
				})
			}
		}
		if len(imported) > 0 {
			if err := st.UpsertCardSummaries(r.Context(), imported); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "card index write failed"})
				return
			}
		}
		respImported := make([]card.CardSummary, len(imported))
		for i, sum := range imported {
			respImported[i] = redactCardSummary(sum)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"imported": respImported,
			"count":    len(respImported),
			"rejected": rejected,
		})
	})

	// Scan an approved mounted or auto-detected directory (used by 1-click SillyTavern discovery & refresh buttons)
	mux.HandleFunc("POST /api/cards/scan", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Dir string `json:"dir"`
			ID  string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || (strings.TrimSpace(req.Dir) == "" && strings.TrimSpace(req.ID) == "") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing dir"})
			return
		}
		approvedDir, ok := resolveApprovedScanDir(r.Context(), req.Dir, req.ID)
		if !ok {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "directory is not in approved card directories"})
			return
		}
		stats, indexed, reports, err := scanAndRemember(r.Context(), approvedDir)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "card scan failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"stats": stats, "indexed": indexed, "reports": reports})
	})

	mux.HandleFunc("GET /api/cards/avatar", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			http.NotFound(w, r)
			return
		}
		filePath, err := st.GetCardPath(r.Context(), id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		resolvedPath, ok := isPathInApprovedDirs(r.Context(), filePath)
		if !ok {
			http.Error(w, "card path outside approved directories", http.StatusForbidden)
			return
		}
		switch strings.ToLower(filepath.Ext(resolvedPath)) {
		case ".png":
			w.Header().Set("Cache-Control", "public, max-age=86400")
			http.ServeFile(w, r, resolvedPath)
		case ".charx":
			avatarBytes, ct, _, aErr := card.ExtractCharxAvatar(resolvedPath)
			if aErr != nil || len(avatarBytes) == 0 || ct == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = w.Write(avatarBytes)
		default:
			http.NotFound(w, r)
		}
	})

	mux.HandleFunc("GET /api/cards/detail", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		if id == store.ScratchCardID {
			writeJSON(w, http.StatusOK, map[string]any{
				"card": &card.ParsedCard{
					Summary: card.CardSummary{
						ID:   store.ScratchCardID,
						Name: store.ScratchActiveName,
					},
				},
				"greetings":        []string{},
				"worldbookEntries": []card.LoreEntrySummary{},
				"hasAvatar":        false,
				"isScratch":        true,
			})
			return
		}
		filePath, err := st.GetCardPath(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
			return
		}
		parsed, err := card.ParseFile(filePath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "card parse failed"})
			return
		}
		parsed.Summary = redactCardSummary(parsed.Summary)
		parsed.Summary.ID = id
		parsed.RawJSON = nil

		greetings := make([]string, 0, 1+len(parsed.AltGreetings))
		if strings.TrimSpace(parsed.FirstMessage) != "" {
			greetings = append(greetings, parsed.FirstMessage)
		}
		for _, g := range parsed.AltGreetings {
			if strings.TrimSpace(g) != "" {
				greetings = append(greetings, g)
			}
		}
		// Strip heavy full Content when sending inspector summary list to browser,
		// but keep worldbook entries queryable via TavernHelper.getWorldbook / lorebook APIs.
		worldbookEntries := make([]card.LoreEntrySummary, len(parsed.LoreEntries))
		copy(worldbookEntries, parsed.LoreEntries)
		for i := range parsed.LoreEntries {
			parsed.LoreEntries[i].Content = ""
		}
		hasAvatar := strings.ToLower(filepath.Ext(filePath)) == ".png"
		if !hasAvatar && parsed.Compatibility != nil && parsed.Compatibility.HasEmbeddedAvatar {
			hasAvatar = true
		}
		wsMode, _ := st.GetCardWorkspaceMode(r.Context(), id)
		wsAvail := card.HasValidWorkspace(opts.DataDir, id)
		writeJSON(w, http.StatusOK, map[string]any{
			"card":                parsed,
			"scriptSourceVersion": scriptSourceVersion(id, parsed.TavernScripts),
			"greetings":           greetings,
			"worldbookEntries":    worldbookEntries,
			"hasAvatar":           hasAvatar,
			"compatibility":       parsed.Compatibility,
			"workspaceMode":       wsMode,
			"workspaceAvailable":  wsAvail,
		})
	})

	mux.HandleFunc("GET /api/cards/sidecar", func(w http.ResponseWriter, r *http.Request) {
		handleCardSidecarGet(w, r, st, opts.DataDir)
	})
	mux.HandleFunc("PUT /api/cards/sidecar", func(w http.ResponseWriter, r *http.Request) {
		handleCardSidecarPut(w, r, st, opts.DataDir)
	})
	mux.HandleFunc("GET /api/cards/workspace", func(w http.ResponseWriter, r *http.Request) {
		handleCardWorkspaceGet(w, r, st, opts.DataDir)
	})
	mux.HandleFunc("PUT /api/cards/workspace/mode", func(w http.ResponseWriter, r *http.Request) {
		handleCardWorkspaceModePut(w, r, st, opts.DataDir)
	})
	mux.HandleFunc("POST /api/cards/workspace/export", func(w http.ResponseWriter, r *http.Request) {
		handleCardWorkspaceExportPost(w, r, st, opts.DataDir)
	})

	mux.HandleFunc("POST /api/pi/extension-ui-response", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionId"`
			pirpc.ExtensionUIResponse
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id or sessionId"})
			return
		}
		if !eng.RespondExtensionUI(req.ID, req.SessionID, req.ExtensionUIResponse) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "dialog no longer pending"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/pi/status", func(w http.ResponseWriter, r *http.Request) {
		cfg, _ := st.GetSettings(r.Context(), false)
		applyRuntimePolicy(cfg)
		eff := "direct"
		if eng.UsePiRPC(cfg) {
			eff = "pi_rpc"
		}
		var status any
		if piCli != nil {
			status = piCli.GetStatus(r.Context())
		} else {
			status = map[string]any{"available": false, "error": "piClient disabled"}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"pi":                   status,
			"effectiveRuntimeMode": eff,
		})
	})

	mux.HandleFunc("GET /api/pi/models", func(w http.ResponseWriter, r *http.Request) {
		if cfg, err := st.GetSettings(r.Context(), false); err == nil {
			applyRuntimePolicy(cfg)
		}
		var piModelsRaw []pirpc.ModelInfo
		activeModel := ""
		var err error
		piMode := false
		if cfg, cErr := st.GetSettings(r.Context(), true); cErr == nil {
			piMode = eng.UsePiRPC(cfg)
		}
		if piMode {
			if piCli == nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": "本机 Pi RPC 未初始化"})
				return
			}
			piModelsRaw, activeModel, err = piCli.ListModels(r.Context())
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
				return
			}
		}
		var stInfo pirpc.Status
		if piCli != nil {
			stInfo = piCli.GetStatus(r.Context())
		}
		rs, rErr := st.GetRoutesState(r.Context())
		piKind := inspectPiModelsConfig(opts.DataDir)
		var models []pirpc.ModelInfo
		var configVersion int64
		var activeSelection store.RouteSelectionView
		if rErr == nil {
			configVersion = rs.ConfigVersion
			activeSelection = rs.ActiveSelection
			var routeActive string
			models, routeActive = buildRouteAwareModelCatalog(&rs, piModelsRaw, piMode, eng.AllowLoopbackUpstream())
			if piKind != "manual" && routeActive != "" {
				activeModel = routeActive
			}
		} else {
			models = piModelsRaw
		}
		if models == nil {
			models = []pirpc.ModelInfo{}
		}
		if activeModel != "" {
			stInfo.ActiveModel = activeModel
		}
		flat := make([]string, 0, len(models))
		for _, m := range models {
			flat = append(flat, m.ID)
		}
		effMode := "direct"
		if piMode {
			effMode = "pi_rpc"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"piModels":             models,
			"models":               flat,
			"activeModel":          activeModel,
			"pi":                   stInfo,
			"piModelsConfig":       piKind,
			"configVersion":        configVersion,
			"activeSelection":      activeSelection,
			"effectiveRuntimeMode": effMode,
		})
	})

	mux.HandleFunc("GET /api/settings/reading", func(w http.ResponseWriter, r *http.Request) {
		prefs, err := st.ReadingSettings(r.Context())
		if err != nil {
			http.Error(w, "reading settings unavailable", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, prefs)
	})
	mux.HandleFunc("POST /api/settings/reading", func(w http.ResponseWriter, r *http.Request) {
		var prefs store.ReadingSettings
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
		if err != nil || json.Unmarshal(data, &prefs) != nil || !prefs.Valid() {
			http.Error(w, "invalid reading settings", http.StatusBadRequest)
			return
		}
		if err := st.SaveReadingSettings(r.Context(), prefs); err != nil {
			http.Error(w, "reading settings unavailable", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, prefs)
	})

	mux.HandleFunc("GET /api/settings/palettes", func(w http.ResponseWriter, r *http.Request) {
		handleGetPalettes(w, r, st)
	})
	mux.HandleFunc("POST /api/settings/palettes", func(w http.ResponseWriter, r *http.Request) {
		handlePostPalettes(w, r, st)
	})

	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := st.GetSettings(r.Context(), false)
		if err == nil {
			applyRuntimePolicy(cfg)
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		eff := "direct"
		if eng.UsePiRPC(cfg) {
			eff = "pi_rpc"
		}
		var status any
		// Restoring a story needs the selected mode and local preferences, not
		// a runtime health probe. Pi still validates before discovery or use.
		if piCli != nil && r.URL.Query().Get("startup") != "1" {
			status = piCli.GetStatus(r.Context())
		}
		resp := map[string]any{
			"settings":             cfg,
			"effectiveRuntimeMode": eff,
			"pi":                   status,
			"piModelsConfig":       inspectPiModelsConfig(opts.DataDir),
		}
		if rs, rErr := st.GetRoutesState(r.Context()); rErr == nil {
			resp["configVersion"] = rs.ConfigVersion
			resp["activeSelection"] = rs.ActiveSelection
		}
		writeJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var next store.AppSettings
		if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		if pt := strings.TrimSpace(next.ProviderType); pt != "" {
			_, isLegacy := store.NormalizeLegacyProviderToAPI(pt)
			isP3AnthropicPi := strings.EqualFold(pt, "anthropic") && strings.EqualFold(strings.TrimSpace(next.RuntimeMode), "pi_rpc")
			if !isLegacy && !store.IsSupportedProtocol(pt) && !isP3AnthropicPi {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_protocol"})
				return
			}
		}
		// Multi-route isolation (§4.1): when multi-route config exists, old form submissions
		// only update global RP/runtime preferences and never overwrite legacy provider/key fields.
		if multi, mErr := st.HasMultipleOrCustomRoutes(r.Context()); mErr == nil && multi {
			curr, _ := st.GetSettings(r.Context(), false)
			next.ProviderType = curr.ProviderType
			next.BaseURL = curr.BaseURL
			next.APIKey = ""
			next.DefaultModel = curr.DefaultModel
			next.Models = curr.Models
			next.ModelsSource = curr.ModelsSource
			next.SummaryModel = curr.SummaryModel
		}
		saved, err := st.SaveSettings(r.Context(), next)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		applyRuntimePolicy(saved)
		eff := "direct"
		piModelsConfig := inspectPiModelsConfig(opts.DataDir)
		piModelsUpdated := false
		piModelsNotice := ""
		if eng.UsePiRPC(saved) {
			eff = "pi_rpc"
			rs, rsErr := st.GetRoutesState(r.Context())
			hasManagedRoutes := rsErr == nil && (len(rs.Routes) > 0 || rs.ConfigVersion > 1)
			if hasManagedRoutes {
				kind, updated, notice, pErr := ReconcileManagedPiProjection(r.Context(), st, opts.DataDir, piCli, true)
				if pErr != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "写入隔离 Pi 配置失败: " + pErr.Error()})
					return
				}
				piModelsConfig, piModelsUpdated, piModelsNotice = kind, updated, notice
			} else {
				full, _ := st.GetSettings(r.Context(), true)
				kind, updated, notice, pErr := syncManagedPiModels(opts.DataDir, full)
				if pErr != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "写入隔离 Pi 配置失败: " + pErr.Error()})
					return
				}
				if updated && piCli != nil {
					piCli.RetireAllWorkers()
				}
				piModelsConfig, piModelsUpdated, piModelsNotice = kind, updated, notice
			}
		}
		var status any
		if piCli != nil {
			status = piCli.GetStatus(r.Context())
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"settings":             saved,
			"effectiveRuntimeMode": eff,
			"pi":                   status,
			"piModelsConfig":       piModelsConfig,
			"piModelsUpdated":      piModelsUpdated,
			"piModelsNotice":       piModelsNotice,
		})
	})

	mux.HandleFunc("POST /api/settings/models", func(w http.ResponseWriter, r *http.Request) {
		if !allowsTrustedRouteOp(r, opts.Operator, http.MethodPost, false) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "denied"})
			return
		}
		var probe store.AppSettings
		_ = json.NewDecoder(r.Body).Decode(&probe)
		if pt := strings.TrimSpace(probe.ProviderType); pt != "" {
			_, isLegacy := store.NormalizeLegacyProviderToAPI(pt)
			if !isLegacy && !store.IsDirectSupportedProtocol(pt) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_protocol"})
				return
			}
		}
		if strings.TrimSpace(probe.APIKey) != "" {
			if err := store.ValidateCredentialSecret(probe.APIKey); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_credential_syntax"})
				return
			}
		}
		stored, _ := st.GetSettings(r.Context(), true)
		rs, rsErr := st.GetRoutesState(r.Context())
		hasRoutes := rsErr == nil && (len(rs.Routes) > 0 || rs.ConfigVersion > 1)
		multi, _ := st.HasMultipleOrCustomRoutes(r.Context())

		if strings.TrimSpace(probe.BaseURL) == "" {
			if hasRoutes {
				if !multi {
					if rv, rvErr := st.GetRouteView(r.Context(), store.LegacyRouteID); rvErr == nil {
						probe.BaseURL = rv.BaseURL
					}
				}
			} else {
				probe.BaseURL = stored.BaseURL
			}
		}
		if strings.TrimSpace(probe.BaseURL) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请先填写上游地址"})
			return
		}

		// Outbound credential resolution:
		// - Explicit apiKey in request is always used directly (no borrowing).
		// - When routes are active (including single migrated rt_legacy_v1), NEVER read
		//   stale app_settings['main'].apiKey. Resolve strictly from SQLite route_credentials
		//   for the matching legacy route scope, failing closed on revoked/missing credentials
		//   (0 outbound packets, no anonymous downgrade) while preserving explicit auth_mode='none'.
		// - When multi-route config is active, never borrow any stored credential.
		redactSecrets := []string{probe.APIKey, stored.APIKey}
		if strings.TrimSpace(probe.APIKey) == "" {
			if hasRoutes {
				if !multi {
					if rv, rvErr := st.GetRouteView(r.Context(), store.LegacyRouteID); rvErr == nil {
						targetProto := strings.TrimSpace(probe.ProviderType)
						if targetProto == "" {
							targetProto = rv.API
						}
						if store.CredentialScopeMatches(rv.BaseURL, rv.API, probe.BaseURL, targetProto) {
							verified, vErr := st.VerifyRouteForOutbound(r.Context(), store.LegacyRouteID, nil, eng.AllowLoopbackUpstream(), false)
							if vErr != nil {
								writeRouteStoreError(w, vErr)
								return
							}
							if verified.AuthMode == store.AuthModeRequired {
								probe.APIKey = verified.Secret
								redactSecrets = append(redactSecrets, verified.Secret)
							}
						}
					}
				}
			} else if store.CredentialScopeMatches(stored.BaseURL, stored.ProviderType, probe.BaseURL, probe.ProviderType) {
				probe.APIKey = stored.APIKey
			}
		}
		// Probing is read-only: it queries the entered upstream endpoint and never
		// falls back to cached Pi lists or mutates saved settings.
		models, err := eng.FetchModels(r.Context(), probe)
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, agent.ErrInvalidOutboundURL) || errors.Is(err, agent.ErrOutboundBlocked) || errors.Is(err, store.ErrUnsupportedProtocol) {
				status = http.StatusBadRequest
			}
			writeJSON(w, status, map[string]any{"error": sanitizeProbeError(err, redactSecrets...)})
			return
		}
		if models == nil {
			models = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"models": models})
	})

	// Real-time SSE Agent Streaming + Tool Execution Loop (card_lore / update_vars / memory_store + Multimodal Images)
	mux.HandleFunc("POST /api/chat/stream", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID        string   `json:"sessionId"`
			Content          string   `json:"content"`
			Model            string   `json:"model"`
			RouteID          string   `json:"routeId"`
			ConfigVersion    int64    `json:"configVersion"`
			Regenerate       bool     `json:"regenerate"`
			ReuseTurnID      int64    `json:"reuseTurnId"`
			ReuseTurnVersion string   `json:"reuseTurnVersion"`
			CatchupScope     string   `json:"catchupScope"`
			StrictView       bool     `json:"strictView"`
			Present          []string `json:"present"`
			ThinkingLevel    *string  `json:"thinkingLevel"`
			Images           []struct {
				DataURL  string `json:"dataUrl"`
				Data     string `json:"data"`
				MimeType string `json:"mimeType"`
				Name     string `json:"name"`
			} `json:"images"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}

		turnCtx := r.Context()
		var evalErr error
		turnCtx, evalErr = evalGate.attachContext(turnCtx, r)
		if evalErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": evalErr.Error()})
			return
		}
		if req.StrictView {
			if !opts.Operator.Allows(r) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "denied"})
				return
			}
			turnCtx = agent.WithTurnView(turnCtx, agent.TurnView{
				Strict:  true,
				Present: append([]string(nil), req.Present...),
			})
		}
		if req.CatchupScope != "" {
			a, ok := catchups.lookup(req.SessionID, req.CatchupScope)
			hasUserPayload := strings.TrimSpace(req.Content) != "" || len(req.Images) > 0
			if !ok || req.Regenerate || !opts.Operator.Allows(r) || (!hasUserPayload && req.ReuseTurnID <= 0) {
				writeJSON(w, 403, map[string]string{"error": "denied"})
				return
			}
			turnCtx = agent.WithCatchup(turnCtx, a)
		}
		if req.ThinkingLevel != nil && !thinking.Valid(*req.ThinkingLevel) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未知的思考强度"})
			return
		}
		if req.ConfigVersion < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid configVersion"})
			return
		}
		if req.ConfigVersion > 0 || strings.TrimSpace(req.RouteID) != "" {
			rs, rsErr := st.GetRoutesState(r.Context())
			if rsErr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "routes_unavailable"})
				return
			}
			if req.ConfigVersion > 0 && rs.ConfigVersion != req.ConfigVersion {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":         "stale_selection",
					"code":          "stale_selection",
					"configVersion": rs.ConfigVersion,
				})
				return
			}
			if rid := strings.TrimSpace(req.RouteID); rid != "" && rs.ActiveSelection.RouteID != rid {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error":         "stale_selection",
					"code":          "stale_selection",
					"configVersion": rs.ConfigVersion,
				})
				return
			}
		}
		if req.ReuseTurnID < 0 || (req.ReuseTurnID == 0 && strings.TrimSpace(req.ReuseTurnVersion) != "") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid reuseTurnId"})
			return
		}
		if req.ReuseTurnID > 0 && strings.TrimSpace(req.ReuseTurnVersion) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "reuseTurnVersion is required when reuseTurnId is set"})
			return
		}
		if req.ReuseTurnID > 0 && (req.Regenerate || strings.TrimSpace(req.Content) != "" || len(req.Images) > 0) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "reuseTurnId cannot be combined with regenerate, content, or images"})
			return
		}
		var parsedImgs []store.MediaAttachment
		for _, rawIm := range req.Images {
			src := strings.TrimSpace(rawIm.DataURL)
			if src == "" && strings.TrimSpace(rawIm.Data) != "" {
				mt := strings.TrimSpace(rawIm.MimeType)
				if mt == "" {
					mt = "image/png"
				}
				if strings.HasPrefix(rawIm.Data, "data:") {
					src = rawIm.Data
				} else {
					src = "data:" + mt + ";base64," + rawIm.Data
				}
			}
			if src == "" {
				continue
			}
			att, err := store.ParseDataURL(src, rawIm.Name)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			parsedImgs = append(parsedImgs, att)
		}

		var userTurn *store.Turn
		if req.ReuseTurnID > 0 {
			reuseTarget := agent.TurnReuseTarget{
				SessionID: req.SessionID,
				TurnID:    req.ReuseTurnID,
				Version:   strings.TrimSpace(req.ReuseTurnVersion),
			}
			turns, err := st.ListTurns(r.Context(), req.SessionID)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			if err := agent.ValidateTurnReuseSnapshot(req.SessionID, turns, reuseTarget); err != nil {
				writeJSON(w, http.StatusConflict, map[string]any{
					"error": err.Error(),
					"code":  "retry_turn_stale",
				})
				return
			}
			turnCtx = agent.WithTurnReuse(turnCtx, reuseTarget)
		} else if !req.Regenerate && (strings.TrimSpace(req.Content) != "" || len(parsedImgs) > 0) {
			stateStr := ""
			if len(parsedImgs) > 0 {
				if sb, sErr := json.Marshal(store.TurnState{Images: parsedImgs}); sErr == nil {
					stateStr = string(sb)
				}
			}
			ut, err := st.AppendTurn(r.Context(), req.SessionID, "user", strings.TrimSpace(req.Content), stateStr)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			userTurn = ut
		}

		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "streaming unsupported"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")

		stream := newSSEStream(w, flusher)
		if userTurn != nil {
			stream.send(map[string]any{"type": "user_turn", "turn": userTurn})
		}

		err := eng.RunTurnWithThinking(turnCtx, req.SessionID, req.Model, req.Regenerate, req.ThinkingLevel, func(ev agent.StreamEvent) {
			stream.send(ev)
		})
		if err != nil {
			ev := agent.StreamEvent{Type: "error", Error: err.Error()}
			switch {
			case errors.Is(err, agent.ErrReuseTurnStale):
				ev.Code = "retry_turn_stale"
			case errors.Is(err, store.ErrModelNotFound):
				ev.Code = "model_not_found"
			case errors.Is(err, store.ErrCapabilityUnsupported) || strings.Contains(err.Error(), "capability_unsupported"):
				ev.Code = "capability_unsupported"
			case errors.Is(err, contextbudget.ErrLocal) || errors.Is(err, contextbudget.ErrProvider) || strings.Contains(err.Error(), "context_length_exceeded"):
				ev.Code = "context_length_exceeded"
			case errors.Is(err, store.ErrCredentialRevoked):
				ev.Code = "credential_revoked"
			case errors.Is(err, store.ErrCredentialMissing):
				ev.Code = "credential_missing"
			case errors.Is(err, store.ErrNoActiveRoute):
				ev.Code = "no_active_route"
			case errors.Is(err, store.ErrRouteNotFound):
				ev.Code = "route_not_found"
			}
			stream.send(ev)
		}
		stream.done()
	})

	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		sessions, err := st.ListSessions(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions})
	})

	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			CardID        string `json:"cardId"`
			Title         string `json:"title"`
			GreetingIndex int    `json:"greetingIndex"`
			Ephemeral     *bool  `json:"ephemeral"`
			ScratchPrompt string `json:"scratchPrompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		cardID := strings.TrimSpace(req.CardID)
		if cardID == "" || cardID == store.ScratchCardID {
			isEph := true
			if req.Ephemeral != nil {
				isEph = *req.Ephemeral
			}
			title := strings.TrimSpace(req.Title)
			if title == "" {
				title = "灵感随手聊"
			}
			var sess *store.Session
			var err error
			if isEph {
				sess, err = st.CreateEphemeralSession(r.Context(), store.EphemeralPrefix+newShortID(), store.ScratchCardID, store.ScratchActiveName, title, "", "{}", req.ScratchPrompt)
			} else {
				sess, err = st.CreateSession(r.Context(), newShortID(), store.ScratchCardID, title, "", "{}")
				if err == nil && strings.TrimSpace(req.ScratchPrompt) != "" {
					sess, _ = st.UpdateSessionScratchPrompt(r.Context(), sess.ID, req.ScratchPrompt, "")
				}
			}
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			turns, _ := st.ListTurns(r.Context(), sess.ID)
			writeJSON(w, http.StatusOK, map[string]any{"session": sess, "turns": turns})
			return
		}

		filePath, err := st.GetCardPath(r.Context(), cardID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "card not found"})
			return
		}
		parsed, err := card.ParseFile(filePath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		greetings := make([]string, 0, 1+len(parsed.AltGreetings))
		if strings.TrimSpace(parsed.FirstMessage) != "" {
			greetings = append(greetings, parsed.FirstMessage)
		}
		for _, g := range parsed.AltGreetings {
			if strings.TrimSpace(g) != "" {
				greetings = append(greetings, g)
			}
		}
		swipeIdx := 0
		if len(greetings) > 0 {
			if req.GreetingIndex >= 0 && req.GreetingIndex < len(greetings) {
				swipeIdx = req.GreetingIndex
			}
		}
		isEph := req.Ephemeral != nil && *req.Ephemeral
		title := strings.TrimSpace(req.Title)
		if title == "" {
			if isEph {
				title = fmt.Sprintf("无痕试玩 #%d", req.GreetingIndex+1)
			} else {
				title = fmt.Sprintf("开场白 #%d", req.GreetingIndex+1)
			}
		}
		initVarsJSON := "{}"
		var initMap map[string]any
		if m, ok := lorevm.BuildInitialSessionVars(parsed); ok {
			initMap = m
			if b, err := json.Marshal(initMap); err == nil {
				initVarsJSON = string(b)
			}
		}
		if len(greetings) > 0 {
			cfg, _ := st.GetSettings(r.Context(), false)
			uName, _, _, _ := st.ResolveEffectivePersona(r.Context(), nil, cfg)
			env := &macros.Env{
				UserName: uName,
				CharName: parsed.Summary.Name,
				Vars:     initMap,
			}
			for i := range greetings {
				greetings[i] = macros.SubstituteParams(greetings[i], env)
			}
		}
		var sess *store.Session
		if isEph {
			sess, err = st.CreateEphemeralSessionWithSwipes(r.Context(), store.EphemeralPrefix+newShortID(), cardID, parsed.Summary.Name, title, greetings, swipeIdx, initVarsJSON, req.ScratchPrompt)
		} else {
			sess, err = st.CreateSessionWithSwipes(r.Context(), newShortID(), cardID, title, greetings, swipeIdx, initVarsJSON)
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		turns, _ := st.ListTurns(r.Context(), sess.ID)
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "turns": turns})
	})

	mux.HandleFunc("POST /api/sessions/promote", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			Title     string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		sess, turns, err := st.PromoteSession(r.Context(), req.SessionID, newShortID(), req.Title)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "turns": turns})
	})

	mux.HandleFunc("POST /api/sessions/reset", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID     string `json:"sessionId"`
			GreetingIndex int    `json:"greetingIndex"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		curr, err := st.GetSession(r.Context(), req.SessionID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		if !store.IsEphemeralSession(curr.ID) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "only ephemeral sessions support reset"})
			return
		}
		greetings := []string{}
		swipeIdx := 0
		initVarsJSON := "{}"
		if curr.CardID != store.ScratchCardID {
			if filePath, err := st.GetCardPath(r.Context(), curr.CardID); err == nil {
				if parsed, err := card.ParseFile(filePath); err == nil {
					greetings = make([]string, 0, 1+len(parsed.AltGreetings))
					if strings.TrimSpace(parsed.FirstMessage) != "" {
						greetings = append(greetings, parsed.FirstMessage)
					}
					for _, g := range parsed.AltGreetings {
						if strings.TrimSpace(g) != "" {
							greetings = append(greetings, g)
						}
					}
					if len(greetings) > 0 && req.GreetingIndex >= 0 && req.GreetingIndex < len(greetings) {
						swipeIdx = req.GreetingIndex
					}
					var initMap map[string]any
					if m, ok := lorevm.BuildInitialSessionVars(parsed); ok {
						initMap = m
						if b, err := json.Marshal(initMap); err == nil {
							initVarsJSON = string(b)
						}
					}
					if len(greetings) > 0 {
						cfg, _ := st.GetSettings(r.Context(), false)
						uName, _, _, _ := st.ResolveEffectivePersona(r.Context(), curr, cfg)
						env := &macros.Env{
							UserName: uName,
							CharName: parsed.Summary.Name,
							Vars:     initMap,
						}
						for i := range greetings {
							greetings[i] = macros.SubstituteParams(greetings[i], env)
						}
					}
				}
			}
		}
		sess, turns, err := st.ResetEphemeralSessionWithSwipes(r.Context(), curr.ID, greetings, swipeIdx, initVarsJSON)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"session": sess, "turns": turns})
	})

	mux.HandleFunc("POST /api/sessions/scratch-prompt", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID     string `json:"sessionId"`
			ScratchPrompt string `json:"scratchPrompt"`
			Title         string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		sess, err := st.UpdateSessionScratchPrompt(r.Context(), req.SessionID, req.ScratchPrompt, req.Title)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"session": sess})
	})

	mux.HandleFunc("POST /api/sessions/lore-overrides", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID         string `json:"sessionId"`
			LoreOverridesJSON string `json:"loreOverridesJson"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		sess, err := st.UpdateSessionLoreOverrides(r.Context(), req.SessionID, req.LoreOverridesJSON)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "session": sess})
	})

	mux.HandleFunc("GET /api/sessions/detail", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		sess, err := st.GetSession(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		// Auto-hydrate [InitVar] for existing sessions that were created with empty "{}" vars
		if strings.TrimSpace(sess.VarsJSON) == "" || strings.TrimSpace(sess.VarsJSON) == "{}" {
			if cardPath, err := st.GetCardPath(r.Context(), sess.CardID); err == nil {
				if parsed, err := card.ParseFile(cardPath); err == nil {
					if initMap, ok := lorevm.BuildInitialSessionVars(parsed); ok {
						if b, err := json.Marshal(initMap); err == nil {
							if spec, specErr := st.SessionWorldSpec(r.Context(), sess.ID); specErr == nil {
								initJSON := string(b)
								if spec != nil {
									initJSON = world.StripOwnedPathsJSON(spec, initJSON)
								}
								sess.VarsJSON = initJSON
								_ = st.UpdateSessionVars(r.Context(), sess.ID, sess.VarsJSON)
							}
						}
					}
				}
			}
		}
		turns, err := st.ListTurns(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		chapters, _ := st.ListSessionChapters(r.Context(), id)
		extEntries, activeWBs := st.ResolveActiveWorldbookEntries(r.Context(), sess)
		cfg, _ := st.GetSettings(r.Context(), false)
		effName, effDesc, effAvatar, effPersona := st.ResolveEffectivePersona(r.Context(), sess, cfg)
		writeJSON(w, http.StatusOK, map[string]any{
			"session":            projectSessionVarsForView(r.Context(), st, sess),
			"turns":              turns,
			"chapters":           chapters,
			"externalWorldbooks": activeWBs,
			"externalEntries":    extEntries,
			"effectivePersona": map[string]any{
				"name":        effName,
				"description": effDesc,
				"avatar":      effAvatar,
				"persona":     effPersona,
			},
		})
	})

	mux.HandleFunc("GET /api/sessions/chapters", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		chapters, err := st.ListSessionChapters(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		turns, _ := st.ListTurns(r.Context(), id)
		cfg, _ := st.GetSettings(r.Context(), false)
		coldCut := 0
		if cfg.MagicContextEnabled {
			_, coldCut = store.SelectChapterPrefix(turns, chapters)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"chapters":    chapters,
			"totalTurns":  len(turns),
			"coldCutIdx":  coldCut,
			"hotTurns":    len(turns) - coldCut,
			"magicConfig": map[string]any{"enabled": cfg.MagicContextEnabled, "idleRollupEnabled": cfg.IdleRollupEnabled, "hotWindowTurns": cfg.HotWindowTurns, "rollupChunkTurns": cfg.RollupChunkTurns},
		})
	})

	mux.HandleFunc("POST /api/sessions/chapters/rollup", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		ch, err := eng.RollupSessionChapter(r.Context(), req.SessionID, true)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		chapters, _ := st.ListSessionChapters(r.Context(), req.SessionID)
		writeJSON(w, http.StatusOK, map[string]any{"chapter": ch, "chapters": chapters})
	})

	mux.HandleFunc("POST /api/sessions/chapters/update", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			ChapterID int64  `json:"chapterId"`
			Title     string `json:"title"`
			Summary   string `json:"summary"`
			StateNote string `json:"stateNote"`
			Hooks     string `json:"hooks"`
			Pinned    bool   `json:"pinned"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" || req.ChapterID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		ch, err := st.UpdateSessionChapter(r.Context(), req.SessionID, req.ChapterID, req.Title, req.Summary, req.StateNote, req.Hooks, req.Pinned)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		chapters, _ := st.ListSessionChapters(r.Context(), req.SessionID)
		writeJSON(w, http.StatusOK, map[string]any{"chapter": ch, "chapters": chapters})
	})

	mux.HandleFunc("POST /api/sessions/chapters/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			ChapterID int64  `json:"chapterId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" || req.ChapterID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		if err := st.DeleteSessionChapter(r.Context(), req.SessionID, req.ChapterID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		chapters, _ := st.ListSessionChapters(r.Context(), req.SessionID)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "chapters": chapters})
	})

	mux.HandleFunc("POST /api/sessions/chapters/flashback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			Query     string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		turns, err := st.ListTurns(r.Context(), req.SessionID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		chapters, _ := st.ListSessionChapters(r.Context(), req.SessionID)
		cfg, _ := st.GetSettings(r.Context(), false)
		coldCut := 0
		if cfg.MagicContextEnabled {
			_, coldCut = store.SelectChapterPrefix(turns, chapters)
		}
		searchLimit := coldCut
		if searchLimit <= 0 {
			// Allow testing BM25 retrieval across all turns before the first chapter freeze;
			// coldCutIdx still reports the real injected prefix (0).
			searchLimit = len(turns)
		}
		hits := store.SearchColdTurns(turns, searchLimit, req.Query, 3)
		writeJSON(w, http.StatusOK, map[string]any{"hits": hits, "coldCutIdx": coldCut})
	})

	mux.HandleFunc("POST /api/sessions/turn", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			Role      string `json:"role"`
			Content   string `json:"content"`
			StateJSON string `json:"stateJson"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" || strings.TrimSpace(req.Content) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		role := req.Role
		if role == "" {
			role = "user"
		}
		turn, err := st.AppendTurn(r.Context(), req.SessionID, role, req.Content, req.StateJSON)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turn": turn})
	})

	var leases pageLeaseBook
	mux.HandleFunc("POST /api/sessions/message-state", func(w http.ResponseWriter, r *http.Request) { leases.serve(w, r, st, opts.Operator) })
	mux.HandleFunc("POST /api/sessions/vars", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			VarsJSON  string `json:"varsJson"`
			Source    string `json:"source"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		beforeJSON := ""
		if cur, gErr := st.GetSession(r.Context(), req.SessionID); gErr == nil && cur != nil {
			beforeJSON = cur.VarsJSON
		}
		if err := st.UpdateSessionVars(r.Context(), req.SessionID, req.VarsJSON); err != nil {
			if errors.Is(err, world.ErrWorldOwnedPath) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
				return
			}
			if errors.Is(err, store.ErrWorldSpecCorrupt) {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "session world spec corrupt"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to update session vars"})
			return
		}
		source := strings.TrimSpace(req.Source)
		if source == "" {
			source = "manual"
		}
		if beforeJSON != "" {
			_, _ = st.RecordVariableEvent(r.Context(), store.VariableEvent{
				SessionID:  req.SessionID,
				Source:     source,
				BeforeJSON: beforeJSON,
				AfterJSON:  req.VarsJSON,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /api/sessions/vars/events", func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		limit := 50
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 200 {
				limit = parsed
			}
		}
		if r.URL.Query().Has("runId") {
			changes, err := st.CommittedVariableChanges(r.Context(), sessionID, r.URL.Query().Get("runId"))
			if err != nil {
				writeJSON(w, 500, map[string]any{"error": "variable changes unavailable"})
				return
			}
			writeJSON(w, 200, map[string]any{"events": changes})
			return
		}
		events, err := st.ListVariableEvents(r.Context(), sessionID, limit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	})

	mux.HandleFunc("GET /api/turn/transactions", func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		q := r.URL.Query()
		if q.Has("runId") || q.Has("after") {
			run := strings.TrimSpace(q.Get("runId"))
			var after int64
			var err error
			if q.Has("after") {
				after, err = strconv.ParseInt(q.Get("after"), 10, 64)
			}
			if run == "" || len(run) > 128 || after < 0 || err != nil || len(q["runId"]) != 1 || len(q["after"]) > 1 {
				writeJSON(w, 400, map[string]any{"error": "invalid run cursor"})
				return
			}
			updates, err := st.TurnProgressAfter(r.Context(), sessionID, run, after)
			if err != nil {
				writeJSON(w, 500, map[string]any{"error": "turn diagnostics unavailable"})
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, 200, map[string]any{"transactions": updates})
			return
		}
		limit := 50
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 200 {
				limit = parsed
			}
		}
		txs, err := st.ListTurnTransactions(r.Context(), sessionID, limit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "turn diagnostics unavailable"})
			return
		}
		// Explicit projection: a transaction also holds full recovery state,
		// arbitrary preset bindings and potentially raw legacy errors.
		items := make([]map[string]any, 0, len(txs))
		for _, tx := range txs {
			kind := tx.Kind
			if kind != "send" && kind != "regenerate" {
				kind = "other"
			}
			items = append(items, map[string]any{
				"runId": tx.RunID, "sessionId": tx.SessionID, "kind": kind, "status": tx.Status,
				"baseRevision": tx.BaseRevision, "turnId": tx.TurnID, "createdAt": tx.CreatedAt,
				"updatedAt": tx.UpdatedAt, "revokedAt": tx.RevokedAt,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"transactions": items})
	})

	mux.HandleFunc("GET /api/turn/audit", func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		limit := 100
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 500 {
				limit = parsed
			}
		}
		audits, err := st.ListTurnAudit(r.Context(), sessionID, limit)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "turn diagnostics unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"audit": audits})
	})

	mux.HandleFunc("POST /api/sessions/vars/rollback", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			EventID   int64  `json:"eventId"`
			UseAfter  bool   `json:"useAfter"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" || req.EventID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId or eventId"})
			return
		}
		ev, nextVars, err := st.RollbackVariableEvent(r.Context(), strings.TrimSpace(req.SessionID), req.EventID, req.UseAfter)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		sess, _ := st.GetSession(r.Context(), req.SessionID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": ev, "varsJson": nextVars, "session": sess})
	})

	mux.HandleFunc("GET /api/usage", func(w http.ResponseWriter, r *http.Request) {
		sid := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sid == "" {
			writeJSON(w, 400, map[string]string{"error": "missing sessionId"})
			return
		}
		sess, err := st.GetSession(r.Context(), sid)
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "session not found"})
			return
		}
		items := []store.UsageAttempt{}
		runs := []store.RunActivity{}
		if !store.IsEphemeralSession(sid) && sess.CardID != store.ScratchCardID {
			items, err = st.ListUsage(r.Context(), sid, 100)
			if err == nil {
				runs, err = st.ListRunActivity(r.Context(), sid)
			}
			if err != nil {
				writeJSON(w, 500, map[string]string{"error": "usage unavailable"})
				return
			}
		}
		writeJSON(w, 200, map[string]any{"attempts": items, "activity": runs})
	})
	mux.HandleFunc("GET /api/memories", func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if sessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		sess, err := st.GetSession(r.Context(), sessionID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		if store.IsEphemeralSession(sessionID) || sess.CardID == store.ScratchCardID {
			writeJSON(w, http.StatusOK, map[string]any{"memories": []store.MemoryItem{}, "ephemeral": true, "cardId": sess.CardID})
			return
		}
		limit := 100
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 && parsed <= 300 {
				limit = parsed
			}
		}
		items, err := st.ManagedMemories(r.Context(), sess.CardID, sess.ID, strings.TrimSpace(r.URL.Query().Get("query")), limit, r.URL.Query().Get("includeHidden") == "1")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"memories": items, "ephemeral": false, "cardId": sess.CardID})
	})

	mux.HandleFunc("POST /api/memories", func(w http.ResponseWriter, r *http.Request) {
		var input store.MemoryChange
		input.Revision = -1
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768))
		d.DisallowUnknownFields()
		if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || input.Revision < 0 || input.SessionID == "" || input.ID <= 0 {
			writeJSON(w, 400, map[string]string{"error": "无效的记忆修订"})
			return
		}
		if err := st.ReviseMemory(r.Context(), input); err != nil {
			if errors.Is(err, store.ErrTurnConflict) {
				writeJSON(w, 409, map[string]string{"error": "请刷新后确认记忆版本、状态及内容"})
			} else {
				writeJSON(w, 500, map[string]string{"error": "记忆修订失败"})
			}
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "revision": input.Revision + 1})
	})
	mux.HandleFunc("DELETE /api/memories", func(w http.ResponseWriter, r *http.Request) {
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		id, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
		if sessionID == "" || id <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId or id"})
			return
		}
		sess, err := st.GetSession(r.Context(), sessionID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
			return
		}
		if store.IsEphemeralSession(sessionID) || sess.CardID == store.ScratchCardID {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "临时无痕会话不写入长期记忆库"})
			return
		}
		deleted, err := st.DeleteMemoryForSession(r.Context(), sess.CardID, sess.ID, id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
	})

	mux.HandleFunc("DELETE /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		if err := st.DeleteSession(r.Context(), id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// Floor (Turn) micro-operations: Edit, Delete/Truncate, Multi-version Swipe, and Fork Branch
	mux.HandleFunc("PUT /api/turns", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID      int64  `json:"id"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid turn id"})
			return
		}
		turn, err := st.UpdateTurnContent(r.Context(), req.ID, req.Content)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turn": turn})
	})

	mux.HandleFunc("DELETE /api/turns", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
		if id <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid id"})
			return
		}
		trunc := r.URL.Query().Get("truncate") == "1"
		if err := st.DeleteTurn(r.Context(), id, trunc); err != nil {
			writeStateMutationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/turns/swipes", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID         int64    `json:"id"`
			Swipes     []string `json:"swipes"`
			SwipeIndex int      `json:"swipeIndex"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 || len(req.Swipes) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		turn, sess, err := st.ReplaceTurnSwipes(r.Context(), req.ID, req.Swipes, req.SwipeIndex)
		if err != nil {
			writeStateMutationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turn": turn, "session": sess})
	})

	mux.HandleFunc("POST /api/turns/swipe", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID    int64 `json:"id"`
			Index int   `json:"index"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		turn, sess, err := st.SwitchTurnSwipeWithSession(r.Context(), req.ID, req.Index)
		if err != nil {
			writeStateMutationError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turn": turn, "session": projectSessionVarsForView(r.Context(), st, sess)})
	})

	mux.HandleFunc("POST /api/sessions/fork", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID  string `json:"sessionId"`
			UpToTurnID int64  `json:"upToTurnId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		forked, err := st.ForkSession(r.Context(), newShortID(), req.SessionID, req.UpToTurnID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		turns, _ := st.ListTurns(r.Context(), forked.ID)
		writeJSON(w, http.StatusOK, map[string]any{"session": projectSessionVarsForView(r.Context(), st, forked), "turns": turns})
	})

	// SillyTavern Preset (.json) management
	mux.HandleFunc("GET /api/presets", func(w http.ResponseWriter, r *http.Request) {
		list, err := st.ListPresets(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"presets": list})
	})

	mux.HandleFunc("POST /api/presets/upload", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		files := r.MultipartForm.File["files"]
		var savedList []*store.SavedPreset
		var lastParseErr error
		for _, fh := range files {
			f, err := fh.Open()
			if err != nil {
				lastParseErr = err
				continue
			}
			raw, _ := io.ReadAll(f)
			f.Close()
			baseName := strings.TrimSuffix(filepath.Base(fh.Filename), filepath.Ext(fh.Filename))
			parsed, err := card.ParsePresetBytes(raw, baseName)
			if err != nil {
				lastParseErr = err
				continue
			}
			sp, err := st.UpsertParsedPreset(r.Context(), parsed)
			if err == nil {
				savedList = append(savedList, sp)
			} else {
				lastParseErr = err
			}
		}
		if len(savedList) == 0 {
			errMsg := "未识别到有效的酒馆预设 (.json)"
			if lastParseErr != nil {
				errMsg = lastParseErr.Error()
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": errMsg})
			return
		}
		first := savedList[0]
		updatedCfg, _ := st.UpdateSettingsPreferences(r.Context(), func(cfg *store.AppSettings) {
			cfg.ActivePresetName = first.Name
			cfg.StylePrompt = first.StylePrompt
			if first.Temperature > 0 {
				cfg.Temperature = first.Temperature
			}
		})
		allPresets, _ := st.ListPresets(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"imported": savedList,
			"presets":  allPresets,
			"settings": updatedCfg,
		})
	})

	mux.HandleFunc("POST /api/presets/entries", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name    string             `json:"name"`
			Entries []card.PresetEntry `json:"entries"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效"})
			return
		}
		saved, err := st.UpdatePresetEntries(r.Context(), strings.TrimSpace(body.Name), body.Entries)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, _ := st.GetSettings(r.Context(), false)
		if cfg.ActivePresetName == saved.Name {
			cfg, _ = st.UpdateSettingsPreferences(r.Context(), func(next *store.AppSettings) {
				next.StylePrompt = saved.StylePrompt
			})
		}
		allPresets, _ := st.ListPresets(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"preset":   saved,
			"presets":  allPresets,
			"settings": cfg,
		})
	})

	mux.HandleFunc("DELETE /api/presets", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing name"})
			return
		}
		_ = st.DeletePreset(r.Context(), name)
		allPresets, _ := st.ListPresets(r.Context())
		cfg, _ := st.GetSettings(r.Context(), false)
		if cfg.ActivePresetName == name {
			// If it was a built-in preset, refresh stylePrompt back to factory default; otherwise clear activePresetName
			var restored *store.SavedPreset
			for i := range allPresets {
				if allPresets[i].Name == name {
					restored = &allPresets[i]
					break
				}
			}
			cfg, _ = st.UpdateSettingsPreferences(r.Context(), func(next *store.AppSettings) {
				if restored != nil {
					next.StylePrompt = restored.StylePrompt
				} else {
					next.ActivePresetName = ""
				}
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"presets":  allPresets,
			"settings": cfg,
		})
	})

	// =========================================================================
	// 1. User Persona Library & Session Persona Binding
	// =========================================================================
	mux.HandleFunc("GET /api/personas", func(w http.ResponseWriter, r *http.Request) {
		list, err := st.ListPersonas(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"personas": list})
	})

	mux.HandleFunc("POST /api/personas", func(w http.ResponseWriter, r *http.Request) {
		var p store.Persona
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式无效"})
			return
		}
		saved, err := st.UpsertPersona(r.Context(), p)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		all, _ := st.ListPersonas(r.Context())
		cfg, _ := st.GetSettings(r.Context(), false)
		writeJSON(w, http.StatusOK, map[string]any{
			"persona":  saved,
			"personas": all,
			"settings": cfg,
		})
	})

	mux.HandleFunc("DELETE /api/personas", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		if err := st.DeletePersona(r.Context(), id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		all, _ := st.ListPersonas(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "personas": all})
	})

	mux.HandleFunc("POST /api/sessions/persona", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"sessionId"`
			PersonaID string `json:"personaId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		sess, err := st.UpdateSessionPersona(r.Context(), req.SessionID, req.PersonaID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, _ := st.GetSettings(r.Context(), false)
		effName, effDesc, effAvatar, effPersona := st.ResolveEffectivePersona(r.Context(), sess, cfg)
		writeJSON(w, http.StatusOK, map[string]any{
			"session": sess,
			"effectivePersona": map[string]any{
				"name":        effName,
				"description": effDesc,
				"avatar":      effAvatar,
				"persona":     effPersona,
			},
		})
	})

	// =========================================================================
	// 2. External Standalone Worldbooks (.json) Upload, Global Toggle & Session Mount
	// =========================================================================
	mux.HandleFunc("GET /api/worldbooks", func(w http.ResponseWriter, r *http.Request) {
		inc := r.URL.Query().Get("entries") == "1"
		list, err := st.ListWorldbooks(r.Context(), inc)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"worldbooks": list})
	})

	mux.HandleFunc("POST /api/worldbooks/upload", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		files := r.MultipartForm.File["files"]
		globalFlag := r.FormValue("global") == "1" || r.FormValue("global") == "true"
		sessionID := strings.TrimSpace(r.FormValue("sessionId"))
		var imported []*store.StandaloneWorldbook
		var lastErr error
		for _, fh := range files {
			f, err := fh.Open()
			if err != nil {
				lastErr = err
				continue
			}
			raw, _ := io.ReadAll(f)
			f.Close()
			baseName := strings.TrimSuffix(filepath.Base(fh.Filename), filepath.Ext(fh.Filename))
			wbName, entries, err := card.ParseWorldbookBytes(raw, baseName)
			if err != nil {
				lastErr = err
				continue
			}
			wb, err := st.UpsertWorldbook(r.Context(), "", wbName, entries, globalFlag)
			if err != nil {
				lastErr = err
				continue
			}
			imported = append(imported, wb)
		}
		if len(imported) == 0 {
			errMsg := "未识别到有效的独立世界书 (.json)"
			if lastErr != nil {
				errMsg = lastErr.Error()
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": errMsg})
			return
		}
		var updatedSess *store.Session
		var extEntries []card.LoreEntrySummary
		if sessionID != "" && !globalFlag {
			if currSess, sErr := st.GetSession(r.Context(), sessionID); sErr == nil && currSess != nil {
				nextIDs := append([]string(nil), currSess.WorldbookIDs...)
				for _, im := range imported {
					nextIDs = append(nextIDs, im.ID)
				}
				updatedSess, _ = st.UpdateSessionWorldbooks(r.Context(), sessionID, nextIDs)
				extEntries, _ = st.ResolveActiveWorldbookEntries(r.Context(), updatedSess)
			}
		} else if sessionID != "" {
			if currSess, sErr := st.GetSession(r.Context(), sessionID); sErr == nil && currSess != nil {
				updatedSess = currSess
				extEntries, _ = st.ResolveActiveWorldbookEntries(r.Context(), updatedSess)
			}
		}
		all, _ := st.ListWorldbooks(r.Context(), false)
		writeJSON(w, http.StatusOK, map[string]any{
			"imported":        imported,
			"worldbooks":      all,
			"session":         updatedSess,
			"externalEntries": extEntries,
		})
	})

	mux.HandleFunc("POST /api/worldbooks/toggle", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID            string `json:"id"`
			GlobalEnabled bool   `json:"globalEnabled"`
			SessionID     string `json:"sessionId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		wb, err := st.SetWorldbookGlobal(r.Context(), req.ID, req.GlobalEnabled)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		all, _ := st.ListWorldbooks(r.Context(), false)
		var extEntries []card.LoreEntrySummary
		if strings.TrimSpace(req.SessionID) != "" {
			if sess, sErr := st.GetSession(r.Context(), req.SessionID); sErr == nil && sess != nil {
				extEntries, _ = st.ResolveActiveWorldbookEntries(r.Context(), sess)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"worldbook":       wb,
			"worldbooks":      all,
			"externalEntries": extEntries,
		})
	})

	mux.HandleFunc("DELETE /api/worldbooks", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		if err := st.DeleteWorldbook(r.Context(), id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		all, _ := st.ListWorldbooks(r.Context(), false)
		var extEntries []card.LoreEntrySummary
		if sessionID != "" {
			if sess, sErr := st.GetSession(r.Context(), sessionID); sErr == nil && sess != nil {
				extEntries, _ = st.ResolveActiveWorldbookEntries(r.Context(), sess)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"worldbooks":      all,
			"externalEntries": extEntries,
		})
	})

	mux.HandleFunc("POST /api/sessions/worldbooks", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID    string   `json:"sessionId"`
			WorldbookIDs []string `json:"worldbookIds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.SessionID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing sessionId"})
			return
		}
		sess, err := st.UpdateSessionWorldbooks(r.Context(), req.SessionID, req.WorldbookIDs)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		extEntries, activeWBs := st.ResolveActiveWorldbookEntries(r.Context(), sess)
		writeJSON(w, http.StatusOK, map[string]any{
			"session":            sess,
			"externalWorldbooks": activeWBs,
			"externalEntries":    extEntries,
		})
	})

	// =========================================================================
	// 4. SillyTavern `.jsonl` Chat Import & Export
	// =========================================================================
	mux.HandleFunc("GET /api/sessions/export", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing id"})
			return
		}
		raw, fileName, err := st.ExportSillyTavernJSONL(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fileName))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})

	mux.HandleFunc("POST /api/sessions/import-jsonl", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		targetCardID := strings.TrimSpace(r.FormValue("cardId"))
		files := r.MultipartForm.File["files"]
		if len(files) == 0 {
			if fh := r.MultipartForm.File["file"]; len(fh) > 0 {
				files = fh
			}
		}
		if len(files) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请选择要导入的 .jsonl 聊天记录文件"})
			return
		}
		var importedSessions []*store.Session
		var firstTurns []store.Turn
		var lastErr error
		for i, fh := range files {
			f, err := fh.Open()
			if err != nil {
				lastErr = err
				continue
			}
			raw, _ := io.ReadAll(f)
			f.Close()
			baseTitle := strings.TrimSuffix(filepath.Base(fh.Filename), filepath.Ext(fh.Filename))
			sess, turns, err := st.ImportSillyTavernJSONL(r.Context(), newShortID(), raw, targetCardID, baseTitle)
			if err != nil {
				lastErr = err
				continue
			}
			importedSessions = append(importedSessions, sess)
			if i == 0 {
				firstTurns = turns
			}
		}
		if len(importedSessions) == 0 {
			errMsg := "导入 .jsonl 存档失败"
			if lastErr != nil {
				errMsg = lastErr.Error()
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": errMsg})
			return
		}
		allSessions, _ := st.ListSessions(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{
			"imported": importedSessions,
			"session":  importedSessions[0],
			"turns":    firstTurns,
			"sessions": allSessions,
		})
	})

	// Sidecar single-shot LLM endpoint for TavernHelper.generate() / generateRaw() / generateQuietPrompt()
	mux.HandleFunc("POST /api/agent/generate-raw", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID      string                    `json:"sessionId"`
			Prompt         string                    `json:"prompt"`
			UserInput      string                    `json:"userInput"`
			SystemPrompt   string                    `json:"systemPrompt"`
			OrderedPrompts []agent.GenerateRawPrompt `json:"orderedPrompts"`
			Injects        []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"injects"`
			Model       string   `json:"model"`
			Temperature *float64 `json:"temperature"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid payload"})
			return
		}
		ordered := make([]agent.GenerateRawPrompt, 0, len(req.OrderedPrompts)+len(req.Injects))
		for _, op := range req.OrderedPrompts {
			ordered = append(ordered, op)
		}
		for _, inj := range req.Injects {
			if strings.TrimSpace(inj.Content) != "" {
				role := inj.Role
				if role == "" {
					role = "system"
				}
				ordered = append(ordered, agent.GenerateRawPrompt{Role: role, Content: inj.Content})
			}
		}
		text, err := eng.GenerateRaw(r.Context(), agent.GenerateRawRequest{
			SessionID:      req.SessionID,
			SystemPrompt:   req.SystemPrompt,
			UserInput:      req.UserInput,
			Prompt:         req.Prompt,
			OrderedPrompts: ordered,
			Model:          req.Model,
			Temperature:    req.Temperature,
		})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"text": text})
	})

	subFS, _ := fs.Sub(embeddedStatic, "static")
	staticServer := http.FileServer(http.FS(subFS))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Sandboxed card frames have an opaque ("null") origin. ES module imports
		// (including rewritten local MVU shims) require CORS on the module response.
		if strings.HasPrefix(r.URL.Path, "/vendor/") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		staticServer.ServeHTTP(w, r)
	}))
	return closableHandler{
		Handler: protectBrowserAPI(auth.middleware(mux)),
		closeFn: func() error {
			eng.Close()
			if piCli != nil {
				piCli.Close()
			}
			return nil
		},
	}
}

type closableHandler struct {
	http.Handler
	closeFn func() error
}

func (h closableHandler) Close() error {
	if h.closeFn != nil {
		return h.closeFn()
	}
	return nil
}

// Opaque-origin card frames only use the explicit postMessage bridge. Reject
// direct browser access to API routes, including simple cross-origin requests
// that do not require a CORS preflight. Native/CLI clients without browser
// origin metadata continue to work.
func protectBrowserAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wrap the entire mux so path canonicalization cannot bypass this check.
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(path.Clean(r.URL.Path), "/api/") {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			origin := r.Header.Get("Origin")
			site := r.Header.Get("Sec-Fetch-Site")
			if (origin != "" && origin != scheme+"://"+r.Host) || site == "cross-site" || site == "same-site" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "cross-origin browser API access denied"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func parseSingleSummary(filePath string) (card.CardSummary, bool) {
	sum, _, _, ok := parseSingleSummaryWithReason(filePath)
	return sum, ok
}

func uniqueDestPath(dir, fileName string) string {
	safe := filepath.Base(fileName)
	dst := filepath.Join(dir, safe)
	if _, err := os.Stat(dst); os.IsNotExist(err) {
		return dst
	}
	ext := filepath.Ext(safe)
	stem := strings.TrimSuffix(safe, ext)
	return filepath.Join(dir, fmt.Sprintf("%s_%s%s", stem, newShortID()[:6], ext))
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// discoverCommonCardDirs checks standard cross-platform SillyTavern locations (zero user-specific hardcoding)
// so new GitHub users can mount their existing library in 1 click without browsing.
func discoverCommonCardDirs() []string {
	candidates := make([]string, 0, 12)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, "SillyTavern", "data", "default-user", "characters"),
			filepath.Join(home, "Documents", "SillyTavern", "data", "default-user", "characters"),
			filepath.Join(home, "Downloads", "SillyTavern", "data", "default-user", "characters"),
		)
	}
	if runtime.GOOS == "windows" {
		for _, drive := range []string{"C:\\", "D:\\", "E:\\", "F:\\"} {
			candidates = append(candidates,
				filepath.Join(drive, "SillyTavern", "data", "default-user", "characters"),
				filepath.Join(drive, "SillyTavern-Launcher", "SillyTavern", "data", "default-user", "characters"),
			)
		}
	}
	found := make([]string, 0, 4)
	seen := make(map[string]bool)
	for _, p := range candidates {
		clean := filepath.Clean(p)
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		if info, err := os.Stat(clean); err == nil && info.IsDir() {
			seen[key] = true
			found = append(found, clean)
		}
	}
	return found
}

func dirOpaqueID(dirPath string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(dirPath)))
	return hex.EncodeToString(sum[:8])
}

func redactCardSummary(sum card.CardSummary) card.CardSummary {
	if sum.FilePath != "" {
		base := filepath.Base(sum.FilePath)
		if base == "." || base == string(filepath.Separator) {
			sum.FilePath = ""
		} else {
			sum.FilePath = base
		}
	}
	return sum
}

func redactDirLabel(dirPath string) string {
	base := filepath.Base(filepath.Clean(dirPath))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "watched-dir"
	}
	return base
}

func canonicalDirPath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("path is not a directory")
	}
	return filepath.Clean(resolved), nil
}

func canonicalFilePath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("path is a directory")
	}
	return filepath.Clean(resolved), nil
}

func sameCanonicalPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func pathWithinDir(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
