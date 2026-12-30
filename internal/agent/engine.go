package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	neturl "net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/card"
	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/gateway"
	"github.com/pi-tavern/pi-tavern/internal/lorevm"
	"github.com/pi-tavern/pi-tavern/internal/macros"
	"github.com/pi-tavern/pi-tavern/internal/pirpc"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"github.com/pi-tavern/pi-tavern/internal/thinking"
	"github.com/pi-tavern/pi-tavern/internal/world"
	"github.com/pi-tavern/pi-tavern/internal/worldinfo"
)

// TurnRouteMeta reports the actual invoked route, model, protocol, and runtime
// for the current turn (sanitized, zero secrets).
type TurnRouteMeta struct {
	RouteID       string `json:"routeId,omitempty"`
	RouteName     string `json:"routeName,omitempty"`
	ModelID       string `json:"modelId,omitempty"`
	ConfiguredAPI string `json:"configuredApi,omitempty"`
	API           string `json:"api,omitempty"`
	FallbackUsed  bool   `json:"fallbackUsed,omitempty"`
	RuntimeMode   string `json:"runtimeMode,omitempty"`
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

func cloneTurnRouteMeta(m *TurnRouteMeta) *TurnRouteMeta {
	if m == nil {
		return nil
	}
	cp := *m
	return &cp
}

// enforceModelImagePolicy checks the current user message against the resolved
// model's vision capability (failing closed with ErrCapabilityUnsupported) and
// strips historical image attachments from earlier turns in memory so text-only
// routes never receive image payloads while preserving the SQLite archive intact.
func enforceModelImagePolicy(msgs []chatMsg, caps effectiveModelCaps) error {
	if !caps.VisionDeclared || caps.SupportsVision {
		return nil
	}
	lastUserIdx := -1
	for i := len(msgs) - 1; i >= 1; i-- {
		if msgs[i].Role == "user" {
			lastUserIdx = i
			break
		}
	}
	if lastUserIdx >= 1 && len(msgs[lastUserIdx].Images) > 0 {
		return fmt.Errorf("%w: 当前所选模型不支持图像输入", store.ErrCapabilityUnsupported)
	}
	for i := 1; i < len(msgs); i++ {
		if len(msgs[i].Images) > 0 {
			msgs[i].Images = nil
			if strings.TrimSpace(msgs[i].Content) == "" {
				msgs[i].Content = "（历史消息含图片，当前纯文本模型已跳过图片附件）"
			}
		}
	}
	return nil
}

// StreamEvent represents an incremental SSE packet emitted to the workbench UI.
type StreamEvent struct {
	RunID       string                    `json:"runId,omitempty"`
	Type        string                    `json:"type"`                 // "delta" | "reset" | "tool_trace" | "vars_updated" | "chapter_rollup" | "usage" | "done" | "error"
	Delta       string                    `json:"delta,omitempty"`      // streamed text chunk
	ToolName    string                    `json:"toolName,omitempty"`   // "card_lore" | "update_vars" | "memory_store" | "recall_history"
	ToolTitle   string                    `json:"toolTitle,omitempty"`  // concise 1-line CC-Desktop pill label
	ToolDetail  string                    `json:"toolDetail,omitempty"` // expandable body
	VarsJSON    string                    `json:"varsJson,omitempty"`   // updated session vars JSON
	Chapter     *store.SessionChapter     `json:"chapter,omitempty"`    // newly frozen chapter card
	Turn        *store.Turn               `json:"turn,omitempty"`       // persisted assistant turn on "done"
	TurnRoute   *TurnRouteMeta            `json:"turnRoute,omitempty"`  // actual invoked route/model/api metadata
	PromptToks  int                       `json:"promptTokens,omitempty"`
	CachedToks  int                       `json:"cachedTokens,omitempty"`
	CacheRatio  float64                   `json:"cacheRatio,omitempty"`
	Error       string                    `json:"error,omitempty"`
	Code        string                    `json:"code,omitempty"`
	ExtensionUI *pirpc.ExtensionUIRequest `json:"extensionUI,omitempty"`
}

// TraceRecord is stored inside Turn.StateJSON so collapsible CC-Desktop tool pills persist across reloads.
type TraceRecord = store.ToolTrace

type Engine struct {
	prefixes   prefixMonitor
	store      *store.Store
	httpClient *http.Client
	piClient   pirpc.Runtime
	dataDir    string

	allowLoopback  atomic.Bool
	lookupIP       func(ctx context.Context, network, host string) ([]netip.Addr, error)
	projectionGate func(context.Context) error

	uiMu       sync.Mutex
	uiPending  map[string]pendingExtensionUI
	idleRollup *idleRollupScheduler
}

type pendingExtensionUI struct {
	sessionID string
	ch        chan pirpc.ExtensionUIResponse
}

func NewEngine(st *store.Store) *Engine {
	e := &Engine{
		store:      st,
		uiPending:  map[string]pendingExtensionUI{},
		idleRollup: newIdleRollupScheduler(),
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = e.safeDialContext
	tr.Proxy = func(req *http.Request) (*neturl.URL, error) {
		h := req.URL.Hostname()
		if h == "127.0.0.1" || h == "localhost" || h == "::1" {
			return nil, nil
		}
		return http.ProxyFromEnvironment(req)
	}
	e.httpClient = &http.Client{
		Timeout:   240 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return ErrOutboundRedirectBlocked
		},
	}
	return e
}

// SetAllowLoopbackUpstream enables or disables outbound LLM requests to loopback
// addresses (127.0.0.0/8, ::1) for local servers such as Ollama or LM Studio.
// Private LAN, link-local, unspecified, and multicast addresses remain blocked.
func (e *Engine) SetAllowLoopbackUpstream(allow bool) {
	e.allowLoopback.Store(allow)
}

func (e *Engine) SetPiClient(c *pirpc.Client) {
	e.piClient = c
}

// SetDataDir configures the isolated Tavern data directory used to resolve
// per-card read-only workspaces, declarative hooks.json, and W5 sidecar manifests
// (<dataDir>/cards/<cardId>/workspace/).
func (e *Engine) SetDataDir(dir string) {
	e.dataDir = strings.TrimSpace(dir)
}

func (e *Engine) effectiveDataDir() string {
	if strings.TrimSpace(e.dataDir) != "" {
		return strings.TrimSpace(e.dataDir)
	}
	if cli := e.PiClient(); cli != nil {
		if dir := strings.TrimSpace(cli.DataDir()); dir != "" {
			return dir
		}
	}
	if e.store != nil {
		return strings.TrimSpace(e.store.DataDir())
	}
	return ""
}

// SetRuntime injects a Runtime adapter (used by tests and future SDK backend).
func (e *Engine) SetRuntime(r pirpc.Runtime) {
	e.piClient = r
}

func (e *Engine) PiClient() *pirpc.Client {
	c, _ := e.piClient.(*pirpc.Client)
	return c
}

// RespondExtensionUI settles a pending dialog only if the request is still
// active for the same session. Responses after switch/cancel/timeout are rejected.
func (e *Engine) RespondExtensionUI(id, sessionID string, resp pirpc.ExtensionUIResponse) bool {
	e.uiMu.Lock()
	pending, ok := e.uiPending[id]
	if !ok || (sessionID != "" && pending.sessionID != sessionID) {
		e.uiMu.Unlock()
		return false
	}
	delete(e.uiPending, id)
	e.uiMu.Unlock()
	select {
	case pending.ch <- resp:
		return true
	default:
		return false
	}
}

func (e *Engine) waitExtensionUI(ctx context.Context, sessionID string, req pirpc.ExtensionUIRequest, emit func(StreamEvent)) (pirpc.ExtensionUIResponse, bool) {
	if ctx.Err() != nil || req.ID == "" {
		return pirpc.ExtensionUIResponse{Cancelled: true}, true
	}
	ch := make(chan pirpc.ExtensionUIResponse, 1)
	e.uiMu.Lock()
	if e.uiPending == nil {
		e.uiPending = map[string]pendingExtensionUI{}
	}
	e.uiPending[req.ID] = pendingExtensionUI{sessionID: sessionID, ch: ch}
	e.uiMu.Unlock()
	defer func() {
		e.uiMu.Lock()
		if cur, ok := e.uiPending[req.ID]; ok && cur.ch == ch {
			delete(e.uiPending, req.ID)
		}
		e.uiMu.Unlock()
	}()
	emit(StreamEvent{Type: "extension_ui", ExtensionUI: &req})
	var timeout <-chan time.Time
	if req.Timeout > 0 {
		tm := time.NewTimer(time.Duration(req.Timeout) * time.Millisecond)
		defer tm.Stop()
		timeout = tm.C
	}
	select {
	case resp := <-ch:
		return resp, true
	case <-ctx.Done():
		return pirpc.ExtensionUIResponse{Cancelled: true}, true
	case <-timeout:
		return pirpc.ExtensionUIResponse{Cancelled: true}, true
	}
}

// resolveManagedPiModel maps an opaque upstream model id to the managed Pi
// provider key (`tavern/<opaque id>`) that buildPiModelsJSON writes.
func resolveManagedPiModel(cfg store.AppSettings, model string) string {
	model = strings.TrimSpace(model)
	if model == "" || cfg.ModelsSource != "upstream" {
		return model
	}
	if model == strings.TrimSpace(cfg.DefaultModel) {
		return "tavern/" + model
	}
	for _, m := range cfg.Models {
		if strings.TrimSpace(m) == model {
			return "tavern/" + model
		}
	}
	return model
}

// resolveRequestedModel applies the factory placeholder policy consistently for
// chat turns and raw generations. The placeholder only stands in for an
// unselected model: when it is the stored default (legacy settings or the UI
// auto-sending the default select value) managed Pi uses its active model; when
// a caller explicitly requests it over another configured default it must reach
// Pi's resolver instead of being silently rewritten to the active model.
func resolveRequestedModel(cfg store.AppSettings, override string, usePi bool) string {
	raw := strings.TrimSpace(override)
	explicit := raw != "" && raw != "default"
	model := raw
	if !explicit {
		model = strings.TrimSpace(cfg.DefaultModel)
	}
	if !usePi && model == "" {
		model = "gemini-4-carbon"
	}
	if usePi && cfg.ModelsSource != "upstream" && model == "gemini-4-carbon" && !strings.Contains(model, "/") {
		if !explicit || strings.TrimSpace(cfg.DefaultModel) == model {
			model = ""
		}
	}
	if usePi {
		model = resolveManagedPiModel(cfg, model)
	}
	return model
}

func (e *Engine) UsePiRPC(cfg store.AppSettings) bool {
	if e.piClient == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(cfg.RuntimeMode)) {
	case "direct":
		return false
	case "pi_rpc":
		return true
	default:
		// An explicitly configured bundled runtime is a source selection, not a
		// reason to silently fall back to direct/personal Pi when its manifest is
		// missing or corrupted. The explicit "direct" mode above still wins.
		if strings.TrimSpace(os.Getenv(pirpc.EnvPiRuntimeDir)) != "" {
			return true
		}
		policy := pirpc.SourcePolicy{AllowPackaged: cfg.RuntimePolicyVersion > 0, Preference: cfg.RuntimeSource}
		// Explicit bundled selection / a discovered but corrupted packaged runtime
		// must stay on pi_rpc and surface an error, never silently run direct.
		return pirpc.ExpectedPiRuntime(policy)
	}
}

type geminiFunctionCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

type geminiModelPart struct {
	Text             string
	Thought          bool
	ThoughtSignature string
	FunctionCall     *geminiFunctionCall
}

type geminiPartAccumulator struct {
	parts []geminiModelPart
}

// Observe records a single part from a Gemini SSE candidate. allowCoalesce must
// only be true for the first part (index 0) of an SSE event so cross-event
// streaming fragments can still coalesce into the previous event's trailing
// unsigned text/thought part, while independent parts within the same SSE event
// (index > 0) are never merged and never transfer thoughtSignature ownership.
func (a *geminiPartAccumulator) Observe(text string, thought bool, thoughtSignature string, fc *geminiFunctionCall, allowCoalesce bool) {
	if fc != nil {
		var argsCopy json.RawMessage
		if trimmed := bytes.TrimSpace(fc.Args); len(trimmed) > 0 && string(trimmed) != "null" {
			argsCopy = append(json.RawMessage(nil), trimmed...)
		}
		a.parts = append(a.parts, geminiModelPart{
			Text:             text,
			Thought:          thought,
			ThoughtSignature: thoughtSignature,
			FunctionCall: &geminiFunctionCall{
				ID:   fc.ID,
				Name: fc.Name,
				Args: argsCopy,
			},
		})
		return
	}
	if text == "" && !thought && thoughtSignature == "" {
		return
	}
	if allowCoalesce {
		if n := len(a.parts); n > 0 {
			prev := &a.parts[n-1]
			if prev.FunctionCall == nil && prev.Thought == thought && prev.ThoughtSignature == "" {
				prev.Text += text
				if thoughtSignature != "" {
					prev.ThoughtSignature = thoughtSignature
				}
				return
			}
		}
	}
	a.parts = append(a.parts, geminiModelPart{
		Text:             text,
		Thought:          thought,
		ThoughtSignature: thoughtSignature,
	})
}

func (a *geminiPartAccumulator) Snapshot() []geminiModelPart {
	if a == nil || len(a.parts) == 0 {
		return nil
	}
	out := make([]geminiModelPart, len(a.parts))
	copy(out, a.parts)
	return out
}

func serializeGeminiParts(parts []geminiModelPart) []map[string]any {
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		item := map[string]any{}
		if p.Thought {
			item["thought"] = true
		}
		if p.Text != "" {
			item["text"] = p.Text
		}
		if p.FunctionCall != nil {
			var argsVal any = map[string]any{}
			if len(p.FunctionCall.Args) > 0 && json.Valid(p.FunctionCall.Args) {
				argsVal = p.FunctionCall.Args
			}
			fcObj := map[string]any{
				"name": p.FunctionCall.Name,
				"args": argsVal,
			}
			if p.FunctionCall.ID != "" {
				fcObj["id"] = p.FunctionCall.ID
			}
			item["functionCall"] = fcObj
		}
		if p.ThoughtSignature != "" {
			item["thoughtSignature"] = p.ThoughtSignature
		}
		if len(item) > 0 {
			out = append(out, item)
		}
	}
	return out
}

// stepContinuationState carries strictly intra-turn, protocol-specific transient
// metadata from a single model step to the immediately following tool-continuation
// request. It is never persisted to SQLite, emitted in StreamEvents, or shared across turns.
type stepContinuationState struct {
	chatReasoning *gateway.ChatReasoning
	geminiParts   []geminiModelPart
}

type turnCallIDAllocator struct {
	mu       sync.Mutex
	seq      int64
	usedWire map[string]struct{}
}

type turnCallIDAllocatorKey struct{}

// resolvedToolCallID separates protocol-level wire identity from internal
// idempotency identity. Explicit upstream IDs always map into the "upstream:"
// idempotency namespace while omitted IDs always map into the disjoint
// "synthetic:" namespace, so no real upstream ID can ever collide with or
// impersonate a synthetic local ID (regardless of string value or ordering).
type resolvedToolCallID struct {
	wireID         string
	idempotencyKey string
	explicit       bool
}

func withTurnCallIDAllocator(ctx context.Context) context.Context {
	return context.WithValue(ctx, turnCallIDAllocatorKey{}, &turnCallIDAllocator{
		usedWire: make(map[string]struct{}),
	})
}

func reserveExplicitWireCallID(ctx context.Context, upstreamID string) {
	if upstreamID == "" {
		return
	}
	alloc, _ := ctx.Value(turnCallIDAllocatorKey{}).(*turnCallIDAllocator)
	if alloc == nil {
		return
	}
	alloc.mu.Lock()
	alloc.usedWire[upstreamID] = struct{}{}
	alloc.mu.Unlock()
}

// resolveTurnCallID preserves any non-empty upstream call ID verbatim (in the
// "upstream:" idempotency namespace so replay and duplicate-ID conflict checks
// remain exact), and allocates a turn-wide unique synthetic idempotency key in
// the disjoint "synthetic:" namespace (plus a non-colliding wire ID for
// protocols that require one) when upstream omits id.
func resolveTurnCallID(ctx context.Context, upstreamID, prefix string, fallbackIndex int) resolvedToolCallID {
	alloc, _ := ctx.Value(turnCallIDAllocatorKey{}).(*turnCallIDAllocator)
	if upstreamID != "" {
		if alloc != nil {
			alloc.mu.Lock()
			alloc.usedWire[upstreamID] = struct{}{}
			alloc.mu.Unlock()
		}
		return resolvedToolCallID{
			wireID:         upstreamID,
			idempotencyKey: "upstream:" + upstreamID,
			explicit:       true,
		}
	}
	if alloc == nil {
		return resolvedToolCallID{
			wireID:         fmt.Sprintf("%s_%d", prefix, fallbackIndex),
			idempotencyKey: fmt.Sprintf("synthetic:%s:%d", prefix, fallbackIndex),
			explicit:       false,
		}
	}
	alloc.mu.Lock()
	defer alloc.mu.Unlock()
	alloc.seq++
	idemKey := fmt.Sprintf("synthetic:%d", alloc.seq)
	wireSeq := alloc.seq
	var wireID string
	for {
		cand := fmt.Sprintf("%s_%d", prefix, wireSeq)
		if _, exists := alloc.usedWire[cand]; !exists {
			alloc.usedWire[cand] = struct{}{}
			wireID = cand
			break
		}
		wireSeq++
	}
	return resolvedToolCallID{
		wireID:         wireID,
		idempotencyKey: idemKey,
		explicit:       false,
	}
}

type chatMsg struct {
	budgetTail    bool                    // host-created system message also carried by Pi TailContext
	chatReasoning *gateway.ChatReasoning  // transient intra-turn Chat Completions reasoning (never persisted)
	geminiParts   []geminiModelPart       // transient intra-turn Gemini model parts & thoughtSignatures (never persisted)
	geminiCallID  string                  // explicit upstream Gemini functionCall.id, if provided
	Role          string                  `json:"role"`
	Content       string                  `json:"content,omitempty"`
	Images        []store.MediaAttachment `json:"-"`
	ToolCalls     []toolCall              `json:"tool_calls,omitempty"`
	ToolCallID    string                  `json:"tool_call_id,omitempty"`
	Name          string                  `json:"name,omitempty"`
}

func serializeOpenAIMessages(msgs []chatMsg) []map[string]any {
	return serializeOpenAIMessagesForModel(msgs, "")
}

func serializeOpenAIMessagesForModel(msgs []chatMsg, targetModel string) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		item := map[string]any{
			"role": m.Role,
		}
		if len(m.Images) > 0 && m.Role == "user" {
			parts := make([]map[string]any, 0, 1+len(m.Images))
			txt := m.Content
			if strings.TrimSpace(txt) == "" {
				txt = "（请查看附带图片）"
			}
			parts = append(parts, map[string]any{
				"type": "text",
				"text": txt,
			})
			for _, im := range m.Images {
				if strings.TrimSpace(im.Data) == "" {
					continue
				}
				parts = append(parts, map[string]any{
					"type": "image_url",
					"image_url": map[string]any{
						"url": im.DataURL(),
					},
				})
			}
			item["content"] = parts
		} else if m.Content != "" || len(m.ToolCalls) == 0 {
			item["content"] = m.Content
		}
		if m.Role == "assistant" && targetModel != "" && m.chatReasoning != nil {
			m.chatReasoning.ApplyToChatMessage(item, targetModel)
		}
		if len(m.ToolCalls) > 0 {
			item["tool_calls"] = m.ToolCalls
		}
		if m.ToolCallID != "" {
			item["tool_call_id"] = m.ToolCallID
		}
		if m.Name != "" {
			item["name"] = m.Name
		}
		out = append(out, item)
	}
	return out
}

type toolCall struct {
	rawGeminiID    string       // explicit Gemini functionCall.id if upstream sent one; never serialized to OpenAI JSON
	idempotencyKey string       // internal turn idempotency key (disjoint "upstream:<id>" vs "synthetic:<seq>"); never serialized
	explicitID     bool         // true iff upstream provided an explicit non-empty call ID
	omitHostCallID bool         // true for ID-less Gemini calls so host evidence does not expose synthetic IDs
	ID             string       `json:"id"`
	Type           string       `json:"type"`
	Function       toolFunction `json:"function"`
}

func (tc toolCall) authCallID() string {
	if tc.idempotencyKey != "" {
		return tc.idempotencyKey
	}
	return tc.ID
}

func (tc toolCall) hostCallID() string {
	if tc.omitHostCallID {
		return ""
	}
	return tc.ID
}

type toolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

var htmlStripPattern = regexp.MustCompile("(?is)```html[ \\t]*\\r?\\n?[\\s\\S]*?```|<!doctype\\s+html\\b[^>]*>[\\s\\S]*?</html\\s*>")
var statusPlaceholderPattern = regexp.MustCompile(`(?i)<StatusPlaceHolderImpl\s*/?>`)

// RunTurn executes a full Agent turn (up to 4 tool hops + streaming prose) and saves/swipes the final assistant Turn.
func (e *Engine) RunTurn(ctx context.Context, sessionID string, modelOverride string, regenerate bool, emit func(StreamEvent)) error {
	return e.RunTurnWithThinking(ctx, sessionID, modelOverride, regenerate, nil, emit)
}

// RunTurnWithThinking applies a window-local override without mutating settings.
// A nil override uses the saved level; an explicit empty level uses provider defaults.
func (e *Engine) runPlannedTurn(ctx context.Context, sessionID string, modelOverride string, regenerate bool, level *string, send func(StreamEvent), recovery *recoveryAttempt) error {
	emit := func(ev StreamEvent) {
		if ev.Type == "tool_trace" {
			tr := (TraceRecord{ToolName: ev.ToolName, Title: ev.ToolTitle, Detail: ev.ToolDetail}).Public()
			ev = StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail}
		}
		send(ev)
	}
	sess, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("加载会话失败: %w", err)
	}
	worldSpec, err := e.store.SessionWorldSpec(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("加载会话世界声明失败: %w", err)
	}
	var strictView *strictTurnView
	if view := turnViewFromContext(ctx); view.Strict {
		strictView, err = prepareStrictTurnView(ctx, e.store, sessionID, view)
		if err != nil {
			return err
		}
		ctx = withStrictTurnView(ctx, strictView)
	}
	isScratch := sess.CardID == store.ScratchCardID
	var parsedCard *card.ParsedCard
	if isScratch {
		parsedCard = &card.ParsedCard{
			Summary: card.CardSummary{
				ID:   store.ScratchCardID,
				Name: "Assistant",
			},
			SystemPrompt: sess.ScratchPrompt,
		}
	} else {
		cardPath, err := e.store.GetCardPath(ctx, sess.CardID)
		if err != nil {
			return fmt.Errorf("未找到角色卡路径: %w", err)
		}
		parsedCard, err = card.ParseFile(cardPath)
		if err != nil {
			return fmt.Errorf("解析角色卡失败: %w", err)
		}
		parsedCard.Summary.ID = sess.CardID
		parsedCard.LoreEntries = card.ApplyLoreOverrides(parsedCard.LoreEntries, sess.LoreOverridesJSON)
	}

	cfg, err := e.store.GetSettings(ctx, true)
	if err != nil {
		return fmt.Errorf("读取设置失败: %w", err)
	}
	if level != nil {
		if !thinking.Valid(*level) {
			return errors.New("未知的思考强度")
		}
		cfg.ThinkingLevel = *level
	}
	// 1. Resolve session-bound or default User Persona (overrides cfg.UserName & cfg.UserPersona cleanly)
	effUserName, effPersonaDesc, _, _ := e.store.ResolveEffectivePersona(ctx, sess, cfg)
	cfg.UserName = effUserName
	cfg.UserPersona = effPersonaDesc

	// 2. Merge active external Standalone Worldbooks (GlobalEnabled ∪ Session.WorldbookIDs) into parsedCard.LoreEntries
	// and re-apply session-level LoreOverrides so external worldbook entries can also be toggled/edited per session!
	if extEntries, _ := e.store.ResolveActiveWorldbookEntries(ctx, sess); len(extEntries) > 0 {
		mergedLore := make([]card.LoreEntrySummary, 0, len(parsedCard.LoreEntries)+len(extEntries))
		mergedLore = append(mergedLore, parsedCard.LoreEntries...)
		mergedLore = append(mergedLore, extEntries...)
		parsedCard.LoreEntries = card.ApplyLoreOverrides(mergedLore, sess.LoreOverridesJSON)
	}
	activePreset, _ := e.store.GetPreset(ctx, cfg.ActivePresetName)
	outputScript := ""
	if activePreset != nil {
		if strictView == nil {
			outputScript = activePreset.Scripts.OutputPreprocessing
		}
		if len(activePreset.Entries) > 0 {
			cfg.StylePrompt = card.RenderPreHistoryPrompt(activePreset.Entries)
		}
		if activePreset.Temperature > 0 {
			cfg.Temperature = activePreset.Temperature
		}
		samplingCopy := activePreset.Sampling
		cfg.Sampling = &samplingCopy
		if cs := activePreset.Scripts.ChatSquash; strictView == nil && cs != nil && cs.Enabled && cs.EnableStopString && strings.TrimSpace(cs.StopString) != "" {
			stops := []string{strings.TrimSpace(cs.StopString)}
			var parsedStops []string
			if json.Unmarshal([]byte(cs.StopString), &parsedStops) == nil && len(parsedStops) > 0 {
				stops = parsedStops
			}
			existing := append([]string(nil), samplingCopy.Stop...)
			for _, stop := range stops {
				if strings.TrimSpace(stop) != "" {
					existing = append(existing, stop)
				}
			}
			samplingCopy.Stop = existing
			cfg.Sampling = &samplingCopy
		}
		if len(activePreset.RegexScripts) > 0 {
			mergedRx := make([]card.RegexRule, 0, len(parsedCard.RegexScripts)+len(activePreset.RegexScripts))
			mergedRx = append(mergedRx, parsedCard.RegexScripts...)
			mergedRx = append(mergedRx, activePreset.RegexScripts...)
			parsedCard.RegexScripts = mergedRx
		}
	}
	usePi := e.UsePiRPC(cfg)
	if usePi {
		endPiTurn := e.beginInteractiveTurn(sessionID, true)
		defer endPiTurn()
		if err := e.checkProjectionGate(ctx); err != nil {
			return err
		}
	}
	verifiedRoute, routeSnap, model, routeErr := e.resolveTurnOutboundRoute(ctx, &cfg, modelOverride, usePi, false)
	if routeErr != nil {
		return routeErr
	}
	var turnRouteMeta *TurnRouteMeta
	bareModel := model
	if _, parsedModel, isManaged, ok := parseManagedPiRouteModel(model); isManaged && ok {
		bareModel = parsedModel
	}
	modelCaps := resolveEffectiveModelCapabilities(verifiedRoute, bareModel)
	if verifiedRoute != nil {
		rtMode := "direct"
		if usePi {
			rtMode = "pi_rpc"
		}
		turnRouteMeta = &TurnRouteMeta{
			RouteID:       verifiedRoute.RouteID,
			RouteName:     verifiedRoute.DisplayName,
			ModelID:       bareModel,
			ConfiguredAPI: verifiedRoute.API,
			API:           verifiedRoute.API,
			RuntimeMode:   rtMode,
			ThinkingLevel: strings.TrimSpace(cfg.ThinkingLevel),
		}
	}
	scopeBudgetForRoute(&cfg, verifiedRoute, bareModel, model, usePi, modelCaps.ContextWindow)
	var directMaxOutputClampTrace *TraceRecord
	if !usePi && modelCaps.MaxOutput > 0 && cfg.Sampling != nil && cfg.Sampling.MaxTokens != nil && *cfg.Sampling.MaxTokens > modelCaps.MaxOutput {
		origMax := *cfg.Sampling.MaxTokens
		samplingCopy := *cfg.Sampling
		clamped := modelCaps.MaxOutput
		samplingCopy.MaxTokens = &clamped
		cfg.Sampling = &samplingCopy
		apiLabel := ""
		if verifiedRoute != nil {
			apiLabel = verifiedRoute.API
		}
		if apiLabel == "" {
			apiLabel = cfg.ProviderType
		}
		directMaxOutputClampTrace = &TraceRecord{
			ToolName: "protocol_param_compat",
			Title:    "协议参数兼容提示 · 1 项已调整",
			Detail:   fmt.Sprintf("[%s] max_tokens clamped: max_tokens=%d 超过模型硬上限 %d，已截断为 %d", apiLabel, origMax, clamped, clamped),
		}
	}
	if !usePi && strings.TrimSpace(cfg.BaseURL) == "" {
		return errors.New("尚未配置模型接口地址，请点击左下角「设置」选择预设或填入接口")
	}
	if !usePi {
		if _, err := resolveDirectAPI(verifiedRoute, cfg); err != nil {
			return err
		}
	}
	if err := e.validateRuntimeOutboundURL(cfg.BaseURL, usePi); err != nil {
		return err
	}

	reuseTarget, hasReuse := turnReuseFromContext(ctx)
	turns, err := e.store.ListTurns(ctx, sessionID)
	if err != nil {
		return err
	}
	if hasReuse {
		if err := ValidateTurnReuseSnapshot(sessionID, turns, reuseTarget); err != nil {
			return err
		}
	}
	if recovery != nil {
		if err := recovery.pin(turns); err != nil {
			return err
		}
		if len(turns) == 0 || turns[len(turns)-1].Role != "user" || cfg.ContextWindow == 0 || !cfg.MagicContextEnabled || isScratch {
			return store.ErrCatchupDenied
		}
		if _, _, scope := e.CatchupScope(ctx, sessionID); scope != ctx.Value(catchupKey{}).(CatchupApproval).Grant.Scope {
			return store.ErrCatchupDenied
		}
	}
	// When background idle rollup is OFF (default), preserve main's deferred
	// synchronous rollup on the next interactive turn after CacheTTLSeconds.
	if recovery == nil && !regenerate && strictView == nil && cfg.MagicContextEnabled && !cfg.IdleRollupEnabled && cfg.CacheTTLSeconds > 0 {
		if lastAssistant := lastAssistantTurnTime(turns); lastAssistant > 0 && time.Now().UnixMilli()-lastAssistant >= int64(cfg.CacheTTLSeconds)*1000 {
			limitTurns := len(turns)
			if limitTurns > 0 && turns[limitTurns-1].Role == "user" {
				limitTurns--
			}
			if rolled, rErr := e.rollupSessionChapterLimited(w9WithAttemptMeta(ctx, 0, w9AttemptRollup), sessionID, false, limitTurns, false); rErr == nil && rolled != nil {
				emit(StreamEvent{Type: "chapter_rollup", Chapter: rolled})
				if refreshed, lErr := e.store.ListTurns(ctx, sessionID); lErr == nil {
					if hasReuse {
						if err := ValidateTurnReuseSnapshot(sessionID, refreshed, reuseTarget); err != nil {
							return err
						}
					}
					turns = refreshed
				} else if hasReuse {
					return lErr
				}
			}
		}
	}
	promptTurns := turns
	regenTurnID := int64(0)
	if regenerate && len(promptTurns) > 1 && promptTurns[len(promptTurns)-1].Role == "assistant" {
		regenTurnID = promptTurns[len(promptTurns)-1].ID
		promptTurns = promptTurns[:len(promptTurns)-1]
	}
	lastUserMsg := ""
	lastCharMsg := ""
	lastMsg := ""
	chatTexts := make([]string, 0, len(promptTurns))
	chatItems := make([]lorevm.ChatMessageItem, 0, len(promptTurns))
	userName := strings.TrimSpace(cfg.UserName)
	if userName == "" {
		userName = "Player"
	}
	charName := parsedCard.Summary.Name
	for _, t := range promptTurns {
		chatTexts = append(chatTexts, t.Content)
		speaker := charName
		if t.Role == "user" {
			speaker = userName
			lastUserMsg = t.Content
		} else {
			lastCharMsg = t.Content
		}
		lastMsg = t.Content
		chatItems = append(chatItems, lorevm.ChatMessageItem{
			Role:    t.Role,
			Name:    speaker,
			Content: t.Content,
		})
	}

	preVarsJSON := sess.VarsJSON
	preWIStateJSON := e.store.GetSessionWIState(ctx, sessionID)
	if regenerate && len(turns) > 1 && turns[len(turns)-1].Role == "assistant" {
		var prevSt store.TurnState
		if turns[len(turns)-1].StateJSON != "" && json.Unmarshal([]byte(turns[len(turns)-1].StateJSON), &prevSt) == nil {
			if prevSt.PreVarsJSON != "" {
				preVarsJSON = prevSt.PreVarsJSON
			}
			if prevSt.PreWIStateJSON != "" {
				preWIStateJSON = prevSt.PreWIStateJSON
			}
		}
	}

	readVarsJSON := preVarsJSON
	if strictView == nil && worldSpec != nil {
		readVarsJSON = e.store.ProjectSessionVars(ctx, sessionID, preVarsJSON)
	}
	var varsMap map[string]any
	if err := json.Unmarshal([]byte(readVarsJSON), &varsMap); err != nil || varsMap == nil {
		varsMap = make(map[string]any)
	}
	projectedVarsBefore := world.CloneVarsMap(varsMap)
	var wiTimed worldinfo.TimedState
	_ = json.Unmarshal([]byte(preWIStateJSON), &wiTimed)

	macroEnv := &macros.Env{
		UserName:        userName,
		CharName:        charName,
		ModelName:       model,
		Persona:         cfg.UserPersona,
		ChatID:          sessionID,
		Vars:            varsMap,
		LastMessage:     lastMsg,
		LastUserMessage: lastUserMsg,
		LastCharMessage: lastCharMsg,
		LastMessageID:   max(0, len(promptTurns)-1),
		RNG:             macros.DeterministicRNG(sessionID, cfg.ActivePresetName),
	}

	evalCtrl := recallExperimentControlsFromContext(ctx)
	triggerType := "normal"
	if regenerate {
		triggerType = "regenerate"
	}
	var wiRes worldinfo.Result
	if strictView == nil {
		scanEntries := parsedCard.LoreEntries
		if evalCtrl.disableOptionalKeywords() {
			scanEntries = filterConstantLoreEntries(parsedCard.LoreEntries)
		}
		wiRes = worldinfo.CheckWorldInfo(worldinfo.ScanInput{
			Entries:              scanEntries,
			Messages:             chatTexts,
			DefaultScanDepth:     4,
			Recursive:            true,
			MaxRecursionSteps:    6,
			TriggerType:          triggerType,
			PersonaDescription:   cfg.UserPersona,
			CharacterDescription: parsedCard.Description,
			CharacterPersonality: parsedCard.Personality,
			CharacterDepthPrompt: depthPromptText(parsedCard.DepthPrompt),
			Scenario:             parsedCard.Scenario,
			CreatorNotes:         parsedCard.CreatorNotes,
			MacroEnv:             macroEnv,
			Timed:                &wiTimed,
		})
	}
	nextWIStateJSON := preWIStateJSON
	if wiRes.TimedChanged {
		if tb, err := json.Marshal(wiTimed); err == nil {
			nextWIStateJSON = string(tb)
		}
	}
	macroEnv.Outlets = wiRes.Outlets

	pages := newFrozenPages(ctx, e.store, sessionID, promptTurns)
	evalCtx := &lorevm.EvalContext{
		Vars:            varsMap,
		Define:          make(map[string]any),
		Entries:         parsedCard.LoreEntries,
		Messages:        chatItems,
		MessagePage:     pages.read,
		LastUserMessage: lastUserMsg,
		LastCharMessage: lastCharMsg,
		UserName:        userName,
		CharName:        charName,
		ChatID:          sessionID,
	}

	var (
		chapters         []store.SessionChapter
		injectedChapters []store.SessionChapter
		coldCutIdx       int
		hasMVU           = CardHasMVU(parsedCard, varsMap)
	)
	if cfg.MagicContextEnabled && strictView == nil {
		chapters, _ = e.store.ListSessionChapters(ctx, sessionID)
		injectedChapters, coldCutIdx = store.SelectChapterPrefix(promptTurns, chapters)
		// Project only an already validated player prefix. A missing, invalid or
		// unreadable tier two must never displace raw turns or tier-one coverage.
		if len(injectedChapters) >= digestPrefixMinSources && !isScratch && !store.IsEphemeralSession(sessionID) {
			const view, policy = "player", "v1"
			if digests, err := e.store.ListDigests(ctx, sessionID, view, policy); err == nil && len(digests) > 0 {
				injectedChapters = projectDigestPrefix(injectedChapters, digests, sessionID, view, policy, hasMVU)
			}
		}
	}

	wsState := e.resolveCardWorkspace(ctx, sess.CardID)

	// Render dynamic worldbook entries (green-light, recursive, sticky, depth, card depth_prompt, EJS injectPrompt)
	// and keep them at the tail without promising any particular cache hit rate.
	var (
		traces       []TraceRecord
		finalBuilder strings.Builder
		currVarsJSON = preVarsJSON
		varsDirty    = false
		useTools     = !isScratch || coldCutIdx > 0 || len(parsedCard.LoreEntries) > 0
	)
	var presetToolRuntimes []*presetToolRuntime
	if strictView == nil && activePreset != nil && len(activePreset.Scripts.ToolBindings) > 0 {
		var warnings []string
		presetToolRuntimes, warnings = compilePresetToolRuntimes(ctx, activePreset.Scripts.ToolBindings)
		for _, warning := range warnings {
			tr := TraceRecord{ToolName: "preset_tool_binding", Title: "预设工具绑定未装载 · 已跳过", Detail: warning}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
	}
	extraToolDefs := presetToolDefs(presetToolRuntimes)
	extraToolRuntime := presetToolRuntimeMap(presetToolRuntimes)
	allowedTools := turnTxAllowedTools(presetToolRuntimes)
	if strictView != nil {
		allowedTools = append([]string(nil), strictView.allowedTools...)
		allowedTools = filterAllowedToolsForExperiment(allowedTools, evalCtrl)
		useTools = len(allowedTools) > 0
		extraToolDefs = nil
		extraToolRuntime = nil
	} else {
		if wsState.Active {
			useTools = true
		}
		if len(extraToolDefs) > 0 {
			useTools = true
		}
		if evalCtrl.disableRetrievalTools() {
			allowedTools = filterAllowedToolsForExperiment(allowedTools, evalCtrl)
			useTools = len(allowedTools) > 0
		}
	}
	txKind := "send"
	if regenerate {
		txKind = "regenerate"
	}
	turnTx, txErr := e.store.BeginTurnTransaction(ctx, sessionID, txKind, allowedTools)
	if txErr != nil {
		return fmt.Errorf("创建回合事务失败: %w", txErr)
	}
	txActive := true
	defer func() {
		if txActive {
			_ = e.store.RevokeTurnTransaction(context.Background(), turnTx.RunID, "turn aborted before commit")
		}
	}()
	if hasReuse {
		verifyTurns, vErr := e.store.ListTurns(ctx, sessionID)
		if vErr != nil {
			return vErr
		}
		if err := ValidateTurnReuseSnapshot(sessionID, verifyTurns, reuseTarget); err != nil {
			return err
		}
	}
	if !isScratch && !store.IsEphemeralSession(sessionID) {
		emit(StreamEvent{Type: "run_started", RunID: turnTx.RunID, TurnRoute: cloneTurnRouteMeta(turnRouteMeta)})
	}
	if directMaxOutputClampTrace != nil {
		traces = append(traces, *directMaxOutputClampTrace)
		emit(StreamEvent{
			Type:       "tool_trace",
			ToolName:   directMaxOutputClampTrace.ToolName,
			ToolTitle:  directMaxOutputClampTrace.Title,
			ToolDetail: directMaxOutputClampTrace.Detail,
		})
	}
	txCtx := store.WithTurnTransaction(ctx, turnTx)
	txCtx = withTurnContextWindow(txCtx, cfg.ContextWindow)
	if !usePi && modelCaps.MaxOutput > 0 {
		txCtx = withTurnModelMaxOutput(txCtx, modelCaps.MaxOutput)
	}
	if strictView == nil && wsState.Active {
		txCtx = withTurnWorkspaceState(txCtx, wsState)
	}
	if !isScratch {
		txCtx = withAccounting(txCtx, e.store, sessionID, turnTx.RunID, "main")
	}
	ledger := account(txCtx)
	approvalRevoked := false
	if usePi && e.piClient != nil {
		cardVersion := ""
		if parsedCard != nil {
			cardVersion = parsedCard.Summary.Version
		}
		approval, approvalErr := e.piClient.CaptureResourceApprovalForScope(pirpc.ResourceScope{
			CardID:      sess.CardID,
			CardVersion: cardVersion,
			SessionID:   sess.ID,
		})
		if approvalErr != nil {
			return fmt.Errorf("读取运行时资源批准状态失败: %w", approvalErr)
		}
		if approval != nil {
			approvalRevoked = approval.Revoked() != nil
			txCtx = withTurnApprovalCheck(txCtx, approval.Revoked)
			txCtx = withTurnResourceApproval(txCtx, approval)
		}
	}
	txCtx, evalCtrl = e.bindW9TurnNavigationControls(txCtx, evalCtrl, sess, parsedCard, wsState, promptTurns, strictView, allowedTools, approvalRevoked)

	var sysPrompt string
	if strictView != nil {
		// Strict turns derive every model-facing surface from the frozen view.
		sysPrompt = strictView.systemPrompt()
	} else if isScratch {
		sysPrompt = buildScratchSystemPrompt(parsedCard, sess.ScratchPrompt, cfg, wiRes, macroEnv, evalCtx)
	} else {
		sysPrompt = buildStableSystemPromptWithWorkspaceControls(parsedCard, cfg, wiRes, macroEnv, evalCtx, wsState, evalCtrl)
		if extra := strings.TrimSpace(sess.ScratchPrompt); extra != "" {
			sysPrompt += "\n\n<session_scratch_note>\n" + strings.TrimSpace(macros.SubstituteParams(extra, macroEnv)) + "\n</session_scratch_note>"
		}
	}
	if frozenBlock := FormatFrozenChaptersPrefix(injectedChapters, hasMVU); frozenBlock != "" {
		sysPrompt += "\n\n" + frozenBlock
	}
	if cfg.EnableZhuyinCodec {
		sysPrompt = gateway.EncodeNaturalText(sysPrompt)
	}
	var (
		dynamicContextBlock string
		dynamicTitles       []string
	)
	if strictView != nil {
		dynamicContextBlock = strictView.block
	} else {
		dynamicContextBlock, dynamicTitles = renderDynamicWorldInfoTail(parsedCard, wiRes, macroEnv, evalCtx)
	}
	if len(dynamicTitles) > 0 {
		tr := TraceRecord{
			ToolName: "worldinfo_auto",
			Title:    fmt.Sprintf("世界书自动激活 · 命中 %d 条（%s）", len(dynamicTitles), strings.Join(dynamicTitles[:min(4, len(dynamicTitles))], "、")),
			Detail:   dynamicContextBlock,
		}
		traces = append(traces, tr)
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
	}

	// Host-evaluated declarative hooks.json (card workspace + preset-embedded).
	// Evaluated once in Go before the Direct vs. Pi RPC split; never mutates msgs[0].
	var (
		wsHooksCfg     *card.HooksConfig
		presetHooksCfg *card.HooksConfig
		hookEvalIn     hookEvalInput
		hookRes        hookEvalResult
	)
	if strictView == nil && recovery == nil && !isScratch {
		runtimeMode := "direct"
		if usePi {
			runtimeMode = "pi_rpc"
		}
		wsDir, loadedWS, wsErr := loadCardWorkspaceHooks(e.effectiveDataDir(), sess.CardID)
		if wsErr != nil {
			tr := TraceRecord{
				ToolName: "declarative_hooks",
				Title:    "声明式钩子校验失败 · 已拒绝加载工作区 hooks.json",
				Detail:   wsErr.Error(),
			}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		} else {
			wsHooksCfg = loadedWS
		}
		if activePreset != nil {
			if activePreset.Scripts.DeclarativeHooks != nil {
				presetHooksCfg = activePreset.Scripts.DeclarativeHooks
			} else if len(activePreset.Compatibility.DeclarativeHooksWarnings) > 0 {
				tr := TraceRecord{
					ToolName: "declarative_hooks",
					Title:    "声明式钩子校验失败 · 已拒绝加载预设 hooks.json",
					Detail:   strings.Join(activePreset.Compatibility.DeclarativeHooksWarnings, "；"),
				}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
		}
		hookEvalIn = hookEvalInput{
			SessionID:    sessionID,
			CardID:       sess.CardID,
			WorkspaceDir: wsDir,
			RuntimeMode:  runtimeMode,
			TurnDepth:    len(promptTurns),
			LastUserMsg:  lastUserMsg,
			Vars:         varsMap,
			MacroEnv:     macroEnv,
			PriorTurns:   promptTurns,
			Ephemeral:    store.IsEphemeralSession(sessionID),
			Scratch:      isScratch,
			StrictView:   strictView != nil,
			SingleBatch:  recovery != nil,
		}
		hookRes = evaluatePreSendHooks(hookEvalIn, wsHooksCfg, presetHooksCfg)
		if len(hookRes.TailRequired) > 0 {
			reqBlock := strings.Join(hookRes.TailRequired, "\n\n")
			if strings.TrimSpace(dynamicContextBlock) != "" {
				dynamicContextBlock += "\n\n" + reqBlock
			} else {
				dynamicContextBlock = reqBlock
			}
		}
		applyHookSamplingOverrides(&cfg, hookRes)
		if hookRes.hasActivity() {
			tr := hookRes.buildTrace("pre_send")
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
	}
	tail := optionalTail{required: dynamicContextBlock, encoded: cfg.EnableZhuyinCodec}
	// After a catch-up batch commits, retry with the chapter summaries, not
	// raw excerpts from the history this send just paid to archive. Ordinary
	// turns (including the first budget probe) still use normal flashbacks.
	if coldCutIdx > 0 && (recovery == nil || !recovery.afterArchive) && !evalCtrl.disableFlashback() {
		flashQuery := lastUserMsg
		if lastCharMsg != "" {
			runes := []rune(lastCharMsg)
			if len(runes) > 180 {
				flashQuery += " " + string(runes[len(runes)-180:])
			} else {
				flashQuery += " " + lastCharMsg
			}
		}
		if flashBlock, flashHits := BuildColdFlashbackTail(promptTurns, coldCutIdx, flashQuery); flashBlock != "" {
			if strings.TrimSpace(dynamicContextBlock) != "" {
				dynamicContextBlock += "\n\n" + flashBlock
			} else {
				dynamicContextBlock = flashBlock
			}
			floors := make([]string, 0, len(flashHits))
			for _, h := range flashHits {
				floors = append(floors, fmt.Sprintf("#%d", h.Floor))
			}
			tr := TraceRecord{
				ToolName: "memory_flashback",
				Title:    fmt.Sprintf("远古原文闪回 · 命中第 %s 楼", strings.Join(floors, "、")),
				Detail:   flashBlock,
			}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
	}
	// Auto-recall long-term memories relevant to the current user message into the dynamic tail.
	// This never touches the byte-stable system prefix and is audited as a tool trace.
	if !isScratch && !store.IsEphemeralSession(sessionID) && strictView == nil && !evalCtrl.disableMemoryPrefetch() {
		recallQuery := strings.TrimSpace(lastUserMsg)
		if recallQuery != "" {
			if mems, mErr := e.store.SearchMemoriesVisibleExcludingTurn(ctx, parsedCard.Summary.ID, sessionID, regenTurnID, recallQuery, 5); mErr == nil && len(mems) > 0 {
				var mb strings.Builder
				mb.WriteString("<long_term_memories>\n以下为与当前话题相关的长期记忆条目（编号可用于 memory_store forget）：\n")
				ids := make([]string, 0, len(mems))
				for index, m := range mems {
					if ledger != nil {
						ledger.recalls = append(ledger.recalls, store.RecallRef{ID: m.ID, Reason: m.MatchReason})
					}
					fmt.Fprintf(&mb, "- [#%d %s] %s\n", m.ID, m.Category, m.Content)
					ids = append(ids, fmt.Sprintf("#%d", m.ID))
					if index+1 < len(mems) {
						tail.prefixes = append(tail.prefixes, strings.TrimSpace(tail.required+"\n\n"+mb.String()+"</long_term_memories>"))
					}
				}
				mb.WriteString("</long_term_memories>")
				block := mb.String()
				if dynamicContextBlock != tail.required {
					tail.noFlash = strings.TrimSpace(tail.required + "\n\n" + block)
				}
				if strings.TrimSpace(dynamicContextBlock) != "" {
					dynamicContextBlock += "\n\n" + block
				} else {
					dynamicContextBlock = block
				}
				tr := TraceRecord{
					ToolName: "long_term_recall",
					Title:    fmt.Sprintf("长期记忆自动召回 · 命中 %d 条（%s）", len(mems), strings.Join(ids, "、")),
					Detail:   block,
				}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
		}
	}
	if len(hookRes.TailOptional) > 0 {
		optBlock := strings.Join(hookRes.TailOptional, "\n\n")
		if dynamicContextBlock != tail.required {
			tail.noOptHooks = dynamicContextBlock
		}
		if strings.TrimSpace(dynamicContextBlock) != "" {
			dynamicContextBlock += "\n\n" + optBlock
		} else {
			dynamicContextBlock = optBlock
		}
	}
	if evalCtrl != nil {
		var present []string
		if strictView != nil {
			present = append([]string(nil), strictView.present...)
		}
		if cue := evalCtrl.resolveShortCue(txCtx, RecallCueInput{
			SessionID:   sessionID,
			CardID:      sess.CardID,
			LastUserMsg: lastUserMsg,
			StrictView:  strictView != nil,
			Present:     present,
		}); cue != "" {
			cueBlock := "<recall_short_cue>\n" + cue + "\n</recall_short_cue>"
			if strings.TrimSpace(dynamicContextBlock) != "" {
				dynamicContextBlock += "\n\n" + cueBlock
			} else {
				dynamicContextBlock = cueBlock
			}
			if strings.TrimSpace(tail.required) != "" {
				tail.required += "\n\n" + cueBlock
			} else {
				tail.required = cueBlock
			}
		}
	}
	if evalCtx.VarsChanged || macroEnv.VarsChanged {
		if worldSpec != nil {
			nextJSON := world.PersistableVarsAfterChange(worldSpec, currVarsJSON, projectedVarsBefore, varsMap)
			if nextJSON != currVarsJSON {
				currVarsJSON = nextJSON
				varsDirty = true
			}
		} else if nb, err := json.Marshal(varsMap); err == nil {
			currVarsJSON = string(nb)
			varsDirty = true
		}
	}

	hotTurns := promptTurns[coldCutIdx:]
	if strictView != nil {
		// Only the current user turn is model-facing input; untagged history stays out.
		hotTurns = nil
		if n := len(promptTurns); n > 0 && promptTurns[n-1].Role == "user" {
			hotTurns = promptTurns[n-1:]
		}
	}
	msgs := make([]chatMsg, 0, len(hotTurns)+10)
	msgs = append(msgs, chatMsg{Role: "system", Content: sysPrompt})
	totalTurns := len(hotTurns)
	for i, t := range hotTurns {
		depth := totalTurns - 1 - i
		var cleaned string
		if strictView != nil {
			cleaned = t.Content
		} else {
			cleaned = cleanTurnForPrompt(t.Content, t.Role, depth, parsedCard.RegexScripts, macroEnv)
		}
		turnImgs := store.ExtractTurnImages(t.StateJSON)
		if strings.TrimSpace(cleaned) == "" && len(turnImgs) == 0 {
			continue
		}
		if cfg.EnableZhuyinCodec && cleaned != "" {
			cleaned = gateway.EncodeNaturalText(cleaned)
		}
		role := t.Role
		if role != "user" && role != "assistant" {
			role = "user"
		}
		if recovery != nil {
			// The final budget measures the serialized request. Removing a
			// covered floor removes its role and message envelope too. Never
			// credit media bytes; those floors are pinned by the planner.
			row, _ := json.Marshal(chatMsg{Role: role, Content: cleaned})
			recovery.costs[i+coldCutIdx] = contextbudget.TokensForBytes(len(row))
		}
		msgs = append(msgs, chatMsg{Role: role, Content: cleaned, Images: turnImgs})
	}
	if strictView == nil && activePreset != nil && activePreset.Scripts.ChatSquash != nil && activePreset.Scripts.ChatSquash.Enabled {
		nextMsgs, merged, skipped, sqErr := applyPresetChatSquash(msgs, activePreset.Scripts.ChatSquash, macroEnv)
		if sqErr != nil {
			tr := TraceRecord{ToolName: "preset_chat_squash", Title: "ChatSquash 执行失败 · 已保留原历史", Detail: sqErr.Error()}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		} else if skipped {
			tr := TraceRecord{ToolName: "preset_chat_squash", Title: "ChatSquash 已跳过 · 历史含图片以保留多模态附件"}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		} else if merged > 0 {
			msgs = nextMsgs
			tr := TraceRecord{ToolName: "preset_chat_squash", Title: fmt.Sprintf("ChatSquash 对话压缩已执行 · 合并 %d 条历史", merged)}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
	}
	if strictView == nil && activePreset != nil && len(activePreset.Scripts.MessageInjections) > 0 {
		nextMsgs, injCalls, injResults := applyPresetMessageInjections(msgs, activePreset.Scripts.MessageInjections)
		if injCalls > 0 {
			msgs = nextMsgs
			tr := TraceRecord{ToolName: "preset_message_injections", Title: fmt.Sprintf("预设消息注入 · 已注入 %d 个工具调用 / %d 个工具结果", injCalls, injResults)}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
	}
	tail.full = dynamicContextBlock
	if strings.TrimSpace(dynamicContextBlock) != "" {
		tailBlock := dynamicContextBlock
		if cfg.EnableZhuyinCodec {
			tailBlock = gateway.EncodeNaturalText(tailBlock)
		}
		// Insert right before the newest user message (preserving exact history prefix up to the latest turn!)
		if len(msgs) >= 2 && msgs[len(msgs)-1].Role == "user" {
			last := msgs[len(msgs)-1]
			msgs[len(msgs)-1] = chatMsg{Role: "system", Content: tailBlock, budgetTail: true}
			msgs = append(msgs, last)
		} else {
			msgs = append(msgs, chatMsg{Role: "system", Content: tailBlock, budgetTail: true})
		}
	}
	if strictView == nil {
		depthInjects, depthTitles := collectDepthInjections(parsedCard, wiRes, macroEnv, evalCtx)
		if len(depthTitles) > 0 {
			var det strings.Builder
			for _, di := range depthInjects {
				fmt.Fprintf(&det, "[depth=%d role=%s]\n%s\n\n", di.Depth, di.Role, di.Content)
			}
			tr := TraceRecord{
				ToolName: "worldinfo_depth",
				Title:    fmt.Sprintf("深度注入 · 命中 %d 条（%s）", len(depthTitles), strings.Join(depthTitles[:min(4, len(depthTitles))], "、")),
				Detail:   strings.TrimSpace(det.String()),
			}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
		msgs = applyDepthInjections(msgs, depthInjects, cfg.EnableZhuyinCodec)
		msgs = applyPresetPostEntries(msgs, &dynamicContextBlock, activePreset, sessionID, macroEnv, evalCtx, cfg.EnableZhuyinCodec)
	}
	if dynamicContextBlock != tail.full {
		tail.post = strings.TrimPrefix(dynamicContextBlock, strings.TrimSpace(tail.full))
	}
	if strictView == nil && activePreset != nil && strings.TrimSpace(activePreset.Scripts.FinalRequestProcessing) != "" {
		reqProc, reqErr := newPresetRequestProcessor(txCtx, activePreset.Scripts.FinalRequestProcessing)
		if reqErr != nil {
			tr := TraceRecord{ToolName: "preset_request_script", Title: "请求改写脚本编译失败 · 已回退原请求", Detail: reqErr.Error()}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		} else if reqProc != nil {
			var tools []map[string]any
			if useTools {
				tools = append(openAIToolDefs(), extraToolDefs...)
			}
			nextMsgs, changed, pErr := reqProc.Process(txCtx, msgs, model, cfg.UserName, parsedCard.Summary.Name, sessionID, tools)
			if pErr != nil {
				tr := TraceRecord{ToolName: "preset_request_script", Title: "请求改写脚本执行失败 · 已回退原请求", Detail: pErr.Error()}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			} else if changed {
				if !retainBudgetTail(msgs, nextMsgs) {
					if ledger != nil {
						ledger.recalls = nil
					}
					dynamicContextBlock = ""
					tail.full = ""
					hookRes.dropOptionalAppliedRules()
				}
				msgs = nextMsgs
				tr := TraceRecord{ToolName: "preset_request_script", Title: "请求改写脚本已执行 · 已更新本次请求"}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
		}
	}

	for _, entry := range parsedCard.LoreEntries {
		if entry.Enabled && lorevm.HasEJS(entry.Content) {
			pages.freeze()
			break
		}
	}
	txCtx = context.WithValue(txCtx, frozenLoreKey{}, frozenLoreView{pages, chatItems})
	if pages.err != nil {
		return fmt.Errorf("冻结消息变量失败: %w", pages.err)
	}
	checkPrefix := func() {
		if store.IsEphemeralSession(sessionID) || isScratch {
			return
		}
		if why := e.prefixes.compare(sessionID, []any{cfg.RuntimeMode, cfg.RuntimeSource, cfg.ProviderType, cfg.BaseURL, model}, []any{useTools, extraToolDefs}, msgs); why != "" {
			tr := TraceRecord{ToolName: "context_prefix", Title: "宿主前缀变化", Detail: why + "。保留本轮实际值；不代表上游缓存命中情况。"}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		}
	}
	var callFormatter *presetToolCallFormatter
	consumeCalls := false
	if strictView == nil && activePreset != nil && strings.TrimSpace(activePreset.Scripts.OutputToolCallFormatter) != "" {
		if cf, cfErr := newPresetToolCallFormatter(txCtx, activePreset.Scripts.OutputToolCallFormatter); cfErr != nil {
			tr := TraceRecord{ToolName: "preset_tool_formatter", Title: "工具调用格式化脚本编译失败 · 已回退原工具调用", Detail: cfErr.Error()}
			traces = append(traces, tr)
			emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
		} else {
			callFormatter = cf
			consumeCalls = activePreset.Scripts.ConsumeToolCalls
		}
	}
	if recovery != nil {
		recovery.mvu = hasMVU
		recovery.chapters = chapters
		recovery.injected = injectedChapters
		recovery.reads = pages.commit
		recovery.revision = turnTx.BaseRevision
		if activePreset == nil || (activePreset.Scripts.ChatSquash == nil && activePreset.Scripts.FinalRequestProcessing == "") {
			recovery.ledger = ledger
		}
	}
	reportBudget := func(est contextbudget.Estimate) {
		if recovery != nil {
			recovery.estimate = est
		}
		ledger.setEstimate(est)
		emit(StreamEvent{Type: "context_budget", ToolTitle: "上下文预算（估算）", ToolDetail: est.String()})
	}
	txCtx = context.WithValue(txCtx, estimateKey{}, reportBudget)
	reduced := false
	reduce := func(failure error) bool {
		if !e.canReduce(txCtx, cfg, failure, reduced) {
			return false
		}
		local := errors.Is(failure, contextbudget.ErrLocal)
		keptAll := local && (tail.noOptHooks != "" || tail.noFlash != "")
		target, title := tail.next(local)
		smaller, required, ok := tail.shrink(msgs, target)
		if !ok {
			return false
		}
		if target != tail.full {
			hookRes.dropOptionalAppliedRules()
		}
		msgs, dynamicContextBlock = smaller, required
		if ledger != nil {
			if target == tail.required {
				ledger.recalls = nil
			} else if !keptAll {
				ledger.recalls = ledger.recalls[:min(len(ledger.recalls), len(tail.prefixes)+1)]
			}
		}
		tail.full = target
		reduced = target == tail.required
		tr := TraceRecord{ToolName: "context_reduce", Title: title, Detail: "保留剧情、设定、输入和工具记录"}
		traces = append(traces, tr)
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: title, ToolDetail: tr.Detail})
		return true
	}
	if verifiedRoute != nil {
		if err := enforceModelImagePolicy(msgs, modelCaps); err != nil {
			return err
		}
	}
	outboundGuard := newTurnOutboundGuard(e, routeSnap, model, !usePi)
	if outboundGuard != nil && verifiedRoute != nil {
		outboundGuard.expectedAPI = verifiedRoute.API
	}
	if usePi {
		run := func(kind w9AttemptKind) (bool, error) {
			if outboundGuard != nil {
				if err := outboundGuard.Verify(txCtx, &cfg); err != nil {
					return false, err
				}
			} else if err := e.checkProjectionGate(txCtx); err != nil {
				return false, err
			}
			if err := strictView.verify(txCtx, e.store, sessionID); err != nil {
				return false, err
			}
			return e.runTurnViaPiRPC(withTurnOutboundGuard(w9WithAttemptMeta(txCtx, 0, kind), outboundGuard), cfg, model, sess, isScratch, parsedCard, promptTurns, coldCutIdx, sysPrompt, dynamicContextBlock, msgs, &currVarsJSON, &varsDirty, &traces, &finalBuilder, lastUserMsg, outputScript, presetToolRuntimes, emit)
		}
		checkPrefix()
		handled, err := run(w9AttemptMain)
		for err != nil && finalBuilder.Len() == 0 && reduce(err) {
			handled, err = run(w9AttemptRetry)
		}
		if err != nil {
			return err
		}
		if turnRouteMeta != nil && outboundGuard != nil {
			if actualAPI, actualThinking := outboundGuard.ActualResultMeta(); actualAPI != "" || actualThinking != "" {
				if actualAPI != "" {
					turnRouteMeta.API = actualAPI
					turnRouteMeta.FallbackUsed = turnRouteMeta.ConfiguredAPI != "" && actualAPI != turnRouteMeta.ConfiguredAPI
				}
				if actualThinking != "" {
					turnRouteMeta.ThinkingLevel = actualThinking
				}
			}
		}
		if handled {
			// Synchronous Pi commands (for example /switch) did not start an
			// agent run: finish without synthesizing an assistant reply.
			_ = e.store.RevokeTurnTransaction(context.Background(), turnTx.RunID, "synchronous command")
			txActive = false
			emit(StreamEvent{Type: "done", TurnRoute: cloneTurnRouteMeta(turnRouteMeta)})
			return nil
		}
	} else {
		if strictView == nil && activePreset != nil && len(activePreset.Scripts.TavernHelperScripts) > 0 {
			var currentStops []string
			if cfg.Sampling != nil {
				currentStops = cfg.Sampling.Stop
			}
			nextMsgs, nextStops, hooked, skipped, hookWarnings := runPresetTavernHelperHooks(activePreset.Scripts.TavernHelperScripts, model, msgs, currentStops)
			if hooked > 0 {
				if !retainBudgetTail(msgs, nextMsgs) {
					if ledger != nil {
						ledger.recalls = nil
					}
					tail.full = ""
					hookRes.dropOptionalAppliedRules()
				}
				msgs = nextMsgs
				if verifiedRoute != nil {
					if err := enforceModelImagePolicy(msgs, modelCaps); err != nil {
						return err
					}
				}
				if cfg.Sampling == nil {
					samplingCopy := card.PresetSampling{}
					cfg.Sampling = &samplingCopy
				}
				cfg.Sampling.Stop = nextStops
				tr := TraceRecord{ToolName: "preset_tavern_helper", Title: fmt.Sprintf("TavernHelper 请求事件钩子已执行 · %d 个脚本，%d 个跳过", hooked, skipped)}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
			if len(hookWarnings) > 0 {
				tr := TraceRecord{ToolName: "preset_tavern_helper", Title: "TavernHelper 浏览器扩展脚本未在无 DOM 沙箱运行", Detail: strings.Join(hookWarnings, "；")}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
		}
		checkPrefix()
		// Strictly intra-turn protocol state: never persisted on Engine or across turns.
		var turnProto struct {
			responses bool
			baseURL   string
			model     string
		}
		txCtx = withTurnCallIDAllocator(txCtx)
		for step := 0; step < 4; step++ {
			if step > 0 && ledger != nil {
				ledger.purpose = "tool"
			}
			var stepBuilder strings.Builder
			var decoder *gateway.StreamDecoder
			if cfg.EnableZhuyinCodec {
				decoder = gateway.NewStreamDecoder()
			}
			var outProc *presetOutputProcessor
			if strictView == nil && strings.TrimSpace(outputScript) != "" {
				if proc, pErr := newPresetOutputProcessor(txCtx, outputScript); pErr != nil {
					tr := TraceRecord{ToolName: "preset_output_script", Title: "预输出脚本编译失败 · 已回退原文", Detail: pErr.Error()}
					traces = append(traces, tr)
					emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
				} else {
					outProc = proc
				}
			}

			sentOutput := false
			onTextDelta := func(rawDelta string) {
				if rawDelta != "" {
					sentOutput = true
				}
				chunk := rawDelta
				if decoder != nil {
					chunk = decoder.Push(rawDelta)
				}
				if outProc != nil && chunk != "" {
					chunk = outProc.Feed(txCtx, chunk, false)
				}
				if chunk != "" {
					stepBuilder.WriteString(chunk)
					finalBuilder.WriteString(chunk)
					emit(StreamEvent{Type: "delta", Delta: chunk})
				}
			}

			var (
				calls     []toolCall
				stepState stepContinuationState
				promptTok int
				cachedTok int
				callErr   error
			)

			// Retry only the selected protocol. Never return to a failed
			// endpoint or chain an additional transport fallback after retry.
			directAPI, protoErr := resolveDirectAPI(verifiedRoute, cfg)
			if protoErr != nil {
				return protoErr
			}
			isGemini := directAPI == "google-generative-ai"
			w9Proto := w9ForcedProtocol(txCtx)
			usingResponses := !isGemini && (directAPI == "openai-responses" || (turnProto.responses && turnProto.baseURL == cfg.BaseURL && turnProto.model == model))
			if !isGemini && w9Proto != "" {
				usingResponses = (w9Proto == "openai-responses")
			}
			send := e.streamOpenAIOnceWithState
			if isGemini {
				send = e.streamGeminiOnceWithState
			} else if usingResponses {
				send = e.streamOpenAIResponsesOnceWithState
			}
			attempt := func(kind w9AttemptKind) {
				if txCtx.Err() != nil {
					callErr = txCtx.Err()
					return
				}
				if outboundGuard != nil {
					if err := outboundGuard.Verify(txCtx, &cfg); err != nil {
						callErr = err
						return
					}
				}
				if err := checkTurnApproval(txCtx); err != nil {
					callErr = fmt.Errorf("运行时资源批准已撤销: %w", err)
					return
				}
				if err := strictView.verify(txCtx, e.store, sessionID); err != nil {
					callErr = err
					return
				}
				attemptCtx := w9WithAttemptMeta(txCtx, step, kind)
				calls, stepState, promptTok, cachedTok, callErr = send(attemptCtx, cfg, model, msgs, useTools, onTextDelta, extraToolDefs)
			}
			attempt(w9AttemptMain)
			fallbackAllowed := func() bool {
				if w9Proto != "" {
					return false
				}
				return callErr != nil && !sentOutput && useTools && !errors.Is(callErr, contextbudget.ErrProvider) && !errors.Is(callErr, contextbudget.ErrLocal) && !errors.Is(callErr, ErrW9BudgetExceeded)
			}
			if !isGemini {
				if !usingResponses && fallbackAllowed() && strings.Contains(strings.ToLower(callErr.Error()), "/v1/responses") {
					send = e.streamOpenAIResponsesOnceWithState
					usingResponses = true
					attempt(w9AttemptFallback)
				}
				if step == 0 && fallbackAllowed() && isToolUnsupportedErr(callErr) {
					send = e.streamOpenAIOnceWithState
					usingResponses = false
					useTools = false
					attempt(w9AttemptFallback)
				}
			}
			for step == 0 && !sentOutput && callErr != nil && reduce(callErr) {
				attempt(w9AttemptRetry)
			}
			if decoder != nil {
				if tail := decoder.Flush(); tail != "" {
					stepBuilder.WriteString(tail)
					finalBuilder.WriteString(tail)
					emit(StreamEvent{Type: "delta", Delta: tail})
				}
			}
			if outProc != nil {
				if tail := outProc.Feed(txCtx, "", true); tail != "" {
					stepBuilder.WriteString(tail)
					finalBuilder.WriteString(tail)
					emit(StreamEvent{Type: "delta", Delta: tail})
				}
			}

			if callErr != nil {
				return callErr
			}
			if usingResponses {
				turnProto.responses = true
				turnProto.baseURL = cfg.BaseURL
				turnProto.model = model
			}
			if turnRouteMeta != nil {
				actualAPI := "openai-completions"
				if isGemini {
					actualAPI = "google-generative-ai"
				} else if usingResponses {
					actualAPI = "openai-responses"
				}
				turnRouteMeta.API = actualAPI
				turnRouteMeta.FallbackUsed = turnRouteMeta.ConfiguredAPI != "" && actualAPI != turnRouteMeta.ConfiguredAPI
			}
			if strictView != nil && len(strictView.allowedTools) == 0 && len(calls) > 0 {
				return errors.New("严格视角模式禁止工具调用")
			}

			if promptTok > 0 {
				ratio := 0.0
				if cachedTok > 0 && cachedTok <= promptTok {
					ratio = float64(cachedTok) * 100.0 / float64(promptTok)
				}
				emit(StreamEvent{
					Type:       "usage",
					PromptToks: promptTok,
					CachedToks: cachedTok,
					CacheRatio: ratio,
				})
			}

			if len(calls) > 0 && callFormatter != nil {
				formatted, fErr := callFormatter.Format(txCtx, calls, stepBuilder.String())
				if fErr != nil {
					tr := TraceRecord{ToolName: "preset_tool_formatter", Title: "工具调用格式化失败 · 已回退原工具调用", Detail: fErr.Error()}
					traces = append(traces, tr)
					emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
				} else {
					if formatted != "" {
						stepBuilder.WriteString(formatted)
						finalBuilder.WriteString(formatted)
						emit(StreamEvent{Type: "delta", Delta: formatted})
					}
					tr := TraceRecord{ToolName: "preset_tool_formatter", Title: fmt.Sprintf("预设工具调用格式化 · 已处理 %d 个工具调用", len(calls)), Detail: formatted}
					traces = append(traces, tr)
					emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
					if consumeCalls {
						break
					}
				}
			}

			if len(calls) == 0 {
				break
			}

			// Append assistant tool_calls turn carrying ONLY this step's text and
			// strictly intra-turn continuation state (never persisted to history).
			msgs = append(msgs, chatMsg{
				chatReasoning: stepState.chatReasoning,
				geminiParts:   stepState.geminiParts,
				Role:          "assistant",
				Content:       stepBuilder.String(),
				ToolCalls:     calls,
			})
			for _, tc := range calls {
				if outboundGuard != nil {
					if err := outboundGuard.Verify(txCtx, &cfg); err != nil {
						return err
					}
				}
				if err := checkTurnApproval(txCtx); err != nil {
					return fmt.Errorf("运行时资源批准已撤销: %w", err)
				}
				if strictView != nil {
					if err := strictView.verify(txCtx, e.store, sessionID); err != nil {
						return err
					}
				}
				resText, trace, nextVars := e.executeTool(txCtx, sess.ID, sess.CardID, parsedCard, promptTurns, coldCutIdx, currVarsJSON, lastUserMsg, cfg.UserName, tc, extraToolRuntime)
				observeW9HostToolReturn(txCtx, W9HostToolReturnEvidence{
					TurnID:   turnTx.RunID,
					Step:     step,
					CallID:   tc.hostCallID(),
					ToolName: tc.Function.Name,
					Output:   resText,
				})
				if nextVars != "" && nextVars != currVarsJSON {
					currVarsJSON = nextVars
					varsDirty = true
				}
				traces = append(traces, trace)
				emit(StreamEvent{
					Type:       "tool_trace",
					ToolName:   trace.ToolName,
					ToolTitle:  trace.Title,
					ToolDetail: trace.Detail,
				})
				outForModel := resText
				if cfg.EnableZhuyinCodec {
					outForModel = gateway.EncodeNaturalText(outForModel)
				}
				if err := w9RecordToolOutput(txCtx, tc.Function.Name, len(outForModel)); err != nil {
					return err
				}
				msgs = append(msgs, chatMsg{
					geminiCallID: tc.rawGeminiID,
					Role:         "tool",
					ToolCallID:   tc.ID,
					Name:         tc.Function.Name,
					Content:      outForModel,
				})
			}
		}
	}

	if outboundGuard != nil {
		if err := outboundGuard.Verify(txCtx, &cfg); err != nil {
			_ = e.store.RevokeTurnTransaction(context.Background(), turnTx.RunID, "outbound authorization invalidated: "+err.Error())
			txActive = false
			return err
		}
	}
	if err := checkTurnApproval(txCtx); err != nil {
		_ = e.store.RevokeTurnTransaction(context.Background(), turnTx.RunID, "runtime resource approval revoked: "+err.Error())
		txActive = false
		return fmt.Errorf("运行时资源批准已撤销: %w", err)
	}

	finalText := strings.TrimSpace(finalBuilder.String())
	if finalText == "" && len(traces) > 0 {
		finalText = "（已完成世界书与状态更新）"
	}
	if finalText == "" {
		return errors.New("上游返回了空响应（未生成正文）")
	}
	afterTraces, afterAppliedRules := evaluateAfterResponseHooks(hookEvalIn, wsHooksCfg, presetHooksCfg, finalText)
	for _, tr := range afterTraces {
		traces = append(traces, tr)
		emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
	}

	// Auto-settle legacy MVU <UpdateVariable> blocks if emitted by card instructions
	if strictView == nil && strings.Contains(strings.ToLower(finalText), "<updatevariable") {
		var currMap map[string]any
		_ = json.Unmarshal([]byte(currVarsJSON), &currMap)
		cleanedText, nextMap, changed := lorevm.ApplyUpdateVariables(finalText, currMap)
		if strings.TrimSpace(cleanedText) != "" {
			finalText = strings.TrimSpace(cleanedText)
		}
		if changed {
			if nextBytes, err := json.Marshal(nextMap); err == nil {
				if worldSpec != nil {
					if ownErr := world.CheckVarsMutation(worldSpec, currVarsJSON, string(nextBytes)); ownErr != nil {
						tr := TraceRecord{
							ToolName: "mvu_settle",
							Title:    "MVU 脚本变量结算被拒绝（世界状态归属保护）",
							Detail:   ownErr.Error(),
						}
						traces = append(traces, tr)
						emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
						goto skipMVUSettle
					}
				}
				currVarsJSON = string(nextBytes)
				varsDirty = true
				pretty, _ := json.MarshalIndent(nextMap, "", "  ")
				tr := TraceRecord{
					ToolName: "mvu_settle",
					Title:    "MVU 脚本变量自动结算",
					Detail:   string(pretty),
				}
				traces = append(traces, tr)
				emit(StreamEvent{Type: "tool_trace", ToolName: tr.ToolName, ToolTitle: tr.Title, ToolDetail: tr.Detail})
			}
		}
	}
skipMVUSettle:

	var tracesRaw json.RawMessage
	if len(traces) > 0 {
		for i, tr := range traces {
			traces[i] = tr.Public()
		}
		tracesRaw, _ = json.Marshal(traces)
	}

	commitVars := ""
	if varsDirty || currVarsJSON != preVarsJSON {
		commitVars = currVarsJSON
	}
	stateJSON := ""
	if !regenerate {
		var appliedHookRules []string
		if !isScratch && !store.IsEphemeralSession(sessionID) {
			appliedHookRules = append(appliedHookRules, hookRes.AppliedRules...)
			appliedHookRules = append(appliedHookRules, afterAppliedRules...)
		}
		stateBytes, _ := json.Marshal(store.TurnState{
			Traces:           tracesRaw,
			PreVarsJSON:      preVarsJSON,
			PreWIStateJSON:   preWIStateJSON,
			PostVarsJSON:     currVarsJSON,
			PostWIStateJSON:  nextWIStateJSON,
			AppliedHookRules: appliedHookRules,
		})
		stateJSON = string(stateBytes)
	}
	proof, err := pages.seal()
	if err != nil {
		return fmt.Errorf("冻结工具消息变量失败: %w", err)
	}
	payload := store.TurnCommitPayload{
		Message:         proof,
		Content:         finalText,
		StateJSON:       stateJSON,
		Regenerate:      regenerate,
		TracesRaw:       tracesRaw,
		PreVarsJSON:     preVarsJSON,
		PreWIStateJSON:  preWIStateJSON,
		PostVarsJSON:    currVarsJSON,
		PostWIStateJSON: nextWIStateJSON,
		VarsJSON:        currVarsJSON,
		WIStateJSON:     nextWIStateJSON,
		VarsSource:      inferVariableChangeSource(traces),
		VarsReason:      "turn commit",
	}
	saved, err := e.store.CommitTurnTransaction(ctx, turnTx, payload)
	if err != nil {
		_ = e.store.RevokeTurnTransaction(context.Background(), turnTx.RunID, err.Error())
		txActive = false
		return err
	}
	txActive = false
	if !regenerate && strictView == nil && cfg.MagicContextEnabled && cfg.IdleRollupEnabled && cfg.CacheTTLSeconds > 0 {
		e.scheduleIdleRollup(sessionID, time.Duration(cfg.CacheTTLSeconds)*time.Second)
	}
	if commitVars != "" {
		emit(StreamEvent{Type: "vars_updated", VarsJSON: currVarsJSON})
	}
	emit(StreamEvent{Type: "done", Turn: saved, TurnRoute: cloneTurnRouteMeta(turnRouteMeta)})
	return nil
}

// lastAssistantTurnTime returns the created-at timestamp of the newest
// assistant turn, which represents the end of the previous completed exchange.
func lastAssistantTurnTime(turns []store.Turn) int64 {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "assistant" {
			return turns[i].CreatedAt
		}
	}
	return 0
}

func inferVariableChangeSource(traces []TraceRecord) string {
	hasTool, hasMVU := false, false
	for _, tr := range traces {
		switch tr.ToolName {
		case "update_vars":
			hasTool = true
		case "mvu_settle":
			hasMVU = true
		}
	}
	switch {
	case hasTool && hasMVU:
		return "agent_tool+mvu"
	case hasTool:
		return "agent_tool"
	case hasMVU:
		return "mvu"
	default:
		return "runtime"
	}
}

// FetchModels queries /models (OpenAI) or /v1beta/models (Gemini) so users never have to hand-type model IDs.
func (e *Engine) FetchModels(ctx context.Context, cfg store.AppSettings) ([]string, error) {
	api, err := resolveDirectAPI(nil, cfg)
	if err != nil {
		return nil, err
	}
	if _, err := e.validateOutboundURL(cfg.BaseURL); err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if api == "google-generative-ai" {
		url := base
		if !strings.Contains(url, "/v1beta") {
			url += "/v1beta"
		}
		url += "/models"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, sanitizeOutboundError(err, cfg.APIKey)
		}
		if cfg.APIKey != "" {
			req.Header.Set("x-goog-api-key", cfg.APIKey)
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		resp, err := e.httpClient.Do(req)
		if err != nil {
			return nil, sanitizeOutboundError(err, cfg.APIKey)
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
	}

	url := base + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, sanitizeOutboundError(err, cfg.APIKey)
	}
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, sanitizeOutboundError(err, cfg.APIKey)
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
}

func depthPromptText(dp *card.DepthPrompt) string {
	if dp == nil {
		return ""
	}
	return strings.TrimSpace(dp.Prompt)
}

func renderLoreContent(raw string, rules []card.RegexRule, macroEnv *macros.Env, evalCtx *lorevm.EvalContext) string {
	text := raw
	if lorevm.HasEJS(text) && evalCtx != nil {
		text = evalCtx.Eval(text)
	}
	text = macros.SubstituteParams(text, macroEnv)
	if len(rules) > 0 {
		text = macros.GetRegexedString(text, rules, macros.PlacementWorldInfo, macros.RegexParams{
			IsPrompt: true,
			Env:      macroEnv,
		})
	}
	return strings.TrimSpace(text)
}

type depthInjection struct {
	Depth   int
	Role    string
	Content string
}

func mapWIRole(r int) string {
	switch r {
	case 1:
		return "user"
	case 2:
		return "assistant"
	default:
		return "system"
	}
}

func collectDepthInjections(pc *card.ParsedCard, wiRes worldinfo.Result, macroEnv *macros.Env, evalCtx *lorevm.EvalContext) ([]depthInjection, []string) {
	var out []depthInjection
	var titles []string
	for _, item := range wiRes.DepthEntries {
		body := renderLoreContent(item.CleanContent, pc.RegexScripts, macroEnv, evalCtx)
		if body == "" {
			continue
		}
		title := strings.TrimSpace(item.Entry.Comment)
		if title == "" {
			title = fmt.Sprintf("词条 #%v", item.Entry.UID)
		}
		titles = append(titles, title)
		d := item.Entry.Depth
		if d < 0 {
			d = 0
		}
		out = append(out, depthInjection{
			Depth:   d,
			Role:    mapWIRole(item.Entry.Role),
			Content: fmt.Sprintf("### %s\n%s", title, body),
		})
	}
	if pc.DepthPrompt != nil && strings.TrimSpace(pc.DepthPrompt.Prompt) != "" {
		body := renderLoreContent(pc.DepthPrompt.Prompt, pc.RegexScripts, macroEnv, evalCtx)
		if body != "" {
			d := pc.DepthPrompt.Depth
			if d < 0 {
				d = 0
			}
			role := strings.ToLower(strings.TrimSpace(pc.DepthPrompt.Role))
			if role != "user" && role != "assistant" {
				role = "system"
			}
			titles = append(titles, fmt.Sprintf("角色深度提示(@D%d)", d))
			out = append(out, depthInjection{
				Depth:   d,
				Role:    role,
				Content: body,
			})
		}
	}
	if evalCtx != nil && len(evalCtx.Injected) > 0 {
		for _, inj := range evalCtx.Injected {
			pos := strings.ToLower(strings.TrimSpace(inj.Position))
			if pos != "" && pos != "in_chat" {
				continue
			}
			body := strings.TrimSpace(macros.SubstituteParams(inj.Content, macroEnv))
			if body == "" {
				continue
			}
			d := inj.Depth
			if d < 0 {
				d = 0
			}
			role := strings.ToLower(strings.TrimSpace(inj.Role))
			if role != "user" && role != "assistant" {
				role = "system"
			}
			titles = append(titles, fmt.Sprintf("脚本注入(@D%d)", d))
			out = append(out, depthInjection{
				Depth:   d,
				Role:    role,
				Content: body,
			})
		}
	}
	return out, titles
}

func applyDepthInjections(msgs []chatMsg, injects []depthInjection, encode bool) []chatMsg {
	if len(injects) == 0 {
		return msgs
	}
	// Preserve order at same depth, insert from largest depth down to 0 so shallow insertions don't shift deeper indices.
	sort.SliceStable(injects, func(i, j int) bool {
		return injects[i].Depth > injects[j].Depth
	})
	for _, inj := range injects {
		content := inj.Content
		if encode {
			content = gateway.EncodeNaturalText(content)
		}
		pos := len(msgs) - inj.Depth
		if pos < 1 {
			pos = 1 // never insert before root system prompt
		}
		if pos > len(msgs) {
			pos = len(msgs)
		}
		msgs = append(msgs, chatMsg{})
		copy(msgs[pos+1:], msgs[pos:])
		msgs[pos] = chatMsg{Role: inj.Role, Content: content}
	}
	return msgs
}

func renderDynamicWorldInfoTail(pc *card.ParsedCard, wiRes worldinfo.Result, macroEnv *macros.Env, evalCtx *lorevm.EvalContext) (string, []string) {
	var blocks []string
	var titles []string

	for _, item := range wiRes.DynamicActivated {
		body := renderLoreContent(item.CleanContent, pc.RegexScripts, macroEnv, evalCtx)
		if body == "" {
			continue
		}
		title := strings.TrimSpace(item.Entry.Comment)
		if title == "" {
			title = fmt.Sprintf("词条 #%v", item.Entry.UID)
		}
		titles = append(titles, title)
		blocks = append(blocks, fmt.Sprintf("### %s\n%s", title, body))
	}

	if evalCtx != nil && len(evalCtx.Injected) > 0 {
		for _, inj := range evalCtx.Injected {
			pos := strings.ToLower(strings.TrimSpace(inj.Position))
			if pos == "" || pos == "in_chat" {
				continue
			}
			body := strings.TrimSpace(macros.SubstituteParams(inj.Content, macroEnv))
			if body != "" {
				blocks = append(blocks, body)
			}
		}
	}
	if len(blocks) == 0 {
		return "", nil
	}
	return "<worldinfo_active_context>\n以下为当前对话触发的世界书动态设定与实时状态补充：\n\n" + strings.Join(blocks, "\n\n") + "\n</worldinfo_active_context>", titles
}

func buildScratchSystemPrompt(pc *card.ParsedCard, scratchPrompt string, cfg store.AppSettings, wiRes worldinfo.Result, macroEnv *macros.Env, evalCtx *lorevm.EvalContext) string {
	var b strings.Builder
	if sp := strings.TrimSpace(macros.SubstituteParams(scratchPrompt, macroEnv)); sp != "" {
		b.WriteString(sp)
		b.WriteString("\n\n")
	} else {
		b.WriteString("当前处于灵感自由会话模式。请直接、自然地回应用户的创意构思、角色试演、剧情推演或日常提问，无需受任何固定角色卡束缚。\n\n")
	}
	if style := strings.TrimSpace(macros.SubstituteParams(cfg.StylePrompt, macroEnv)); style != "" {
		fmt.Fprintf(&b, "<writing_style_preset>\n%s\n</writing_style_preset>\n\n", style)
	}
	// Inject Constant entries from mounted External Standalone Worldbooks even in Scratch mode!
	maxChars := cfg.ConstantLoreMaxChars
	if maxChars <= 0 {
		maxChars = 24000
	}
	used := 0
	var pinned []string
	for _, list := range [][]worldinfo.ActivatedEntry{wiRes.StaticBeforeChar, wiRes.StaticAfterChar} {
		for _, item := range list {
			var rules []card.RegexRule
			if pc != nil {
				rules = pc.RegexScripts
			}
			clean := renderLoreContent(item.CleanContent, rules, macroEnv, evalCtx)
			if clean == "" {
				continue
			}
			if used+len([]rune(clean)) <= maxChars || item.Entry.IgnoreBudget {
				title := item.Entry.Comment
				if title == "" {
					title = "设定"
				}
				pinned = append(pinned, fmt.Sprintf("### %s\n%s", title, clean))
				used += len([]rune(clean))
			}
		}
	}
	if len(pinned) > 0 {
		fmt.Fprintf(&b, "<worldbook_constant>\n%s\n</worldbook_constant>\n\n", strings.Join(pinned, "\n\n"))
	}
	if up := strings.TrimSpace(cfg.UserPersona); up != "" {
		userName := strings.TrimSpace(cfg.UserName)
		if userName == "" {
			userName = "Player"
		}
		fmt.Fprintf(&b, "<player_persona name=%q>\n%s\n</player_persona>\n", userName, strings.TrimSpace(macros.SubstituteParams(up, macroEnv)))
	}
	return strings.TrimSpace(b.String())
}

func buildStableSystemPrompt(pc *card.ParsedCard, cfg store.AppSettings, wiRes worldinfo.Result, macroEnv *macros.Env, evalCtx *lorevm.EvalContext) string {
	return buildStableSystemPromptWithWorkspace(pc, cfg, wiRes, macroEnv, evalCtx, turnWorkspaceState{
		ConfiguredMode: card.WorkspaceModeLegacy,
		EffectiveMode:  card.WorkspaceModeLegacy,
	})
}

func buildStableSystemPromptWithWorkspace(pc *card.ParsedCard, cfg store.AppSettings, wiRes worldinfo.Result, macroEnv *macros.Env, evalCtx *lorevm.EvalContext, ws turnWorkspaceState) string {
	return buildStableSystemPromptWithWorkspaceControls(pc, cfg, wiRes, macroEnv, evalCtx, ws, nil)
}

func buildStableSystemPromptWithWorkspaceControls(pc *card.ParsedCard, cfg store.AppSettings, wiRes worldinfo.Result, macroEnv *macros.Env, evalCtx *lorevm.EvalContext, ws turnWorkspaceState, evalCtrl *RecallExperimentControls) string {
	charName := pc.Summary.Name
	userName := strings.TrimSpace(cfg.UserName)
	if userName == "" {
		userName = "Player"
	}
	rep := func(s string) string {
		if lorevm.HasEJS(s) && evalCtx != nil {
			s = evalCtx.Eval(s)
		}
		return strings.TrimSpace(macros.SubstituteParams(s, macroEnv))
	}

	var b strings.Builder
	b.WriteString("[PI_TAVERN_CARD_MODE]\n")
	if sp := rep(pc.SystemPrompt); sp != "" {
		b.WriteString(sp)
		b.WriteString("\n\n")
	} else {
		fmt.Fprintf(&b, "你正在扮演角色「%s」，与玩家「%s」进行沉浸式互动叙事。请严格保持角色性格、口吻与世界观设定，切勿跳出角色解释规则。\n\n", charName, userName)
	}
	if style := rep(cfg.StylePrompt); style != "" {
		fmt.Fprintf(&b, "<writing_style_preset>\n%s\n</writing_style_preset>\n\n", style)
	}

	maxChars := cfg.ConstantLoreMaxChars
	if maxChars <= 0 {
		maxChars = 24000
	}
	used := 0
	var pinnedBefore, pinnedAfter, deferredTitles []string
	appendStatic := func(items []worldinfo.ActivatedEntry, dst *[]string) {
		for _, item := range items {
			clean := renderLoreContent(item.CleanContent, pc.RegexScripts, macroEnv, evalCtx)
			if clean == "" {
				continue
			}
			if used+len([]rune(clean)) <= maxChars || item.Entry.IgnoreBudget {
				title := item.Entry.Comment
				if title == "" {
					title = "设定"
				}
				*dst = append(*dst, fmt.Sprintf("### %s\n%s", title, clean))
				used += len([]rune(clean))
			} else if item.Entry.Comment != "" {
				deferredTitles = append(deferredTitles, item.Entry.Comment)
			}
		}
	}
	appendStatic(wiRes.StaticBeforeChar, &pinnedBefore)
	appendStatic(wiRes.StaticAfterChar, &pinnedAfter)

	if len(pinnedBefore) > 0 {
		b.WriteString("<worldbook_constant_before>\n")
		b.WriteString(strings.Join(pinnedBefore, "\n\n"))
		b.WriteString("\n</worldbook_constant_before>\n\n")
	}

	if d := rep(pc.Description); d != "" {
		fmt.Fprintf(&b, "<character_description name=%q>\n%s\n</character_description>\n\n", charName, d)
	}
	if p := rep(pc.Personality); p != "" {
		fmt.Fprintf(&b, "<personality>\n%s\n</personality>\n\n", p)
	}
	if sc := rep(pc.Scenario); sc != "" {
		fmt.Fprintf(&b, "<scenario>\n%s\n</scenario>\n\n", sc)
	}
	if ex := rep(pc.MesExample); ex != "" {
		fmt.Fprintf(&b, "<example_dialogue>\n%s\n</example_dialogue>\n\n", ex)
	}
	if up := strings.TrimSpace(cfg.UserPersona); up != "" {
		fmt.Fprintf(&b, "<player_persona name=%q>\n%s\n</player_persona>\n\n", userName, rep(up))
	}

	if len(pinnedAfter) > 0 {
		b.WriteString("<worldbook_constant>\n")
		b.WriteString(strings.Join(pinnedAfter, "\n\n"))
		b.WriteString("\n</worldbook_constant>\n\n")
	}
	totalPinned := len(pinnedBefore) + len(pinnedAfter)
	if !evalCtrl.disableRetrievalTools() {
		if evalCtrl != nil && strings.TrimSpace(evalCtrl.NeutralNavigationOverride) != "" {
			fmt.Fprintf(&b, "<agent_tools_guide>\n%s\n</agent_tools_guide>\n\n", strings.TrimSpace(evalCtrl.NeutralNavigationOverride))
		} else {
			fmt.Fprintf(&b, "<agent_tools_guide>\n当前角色卡包含 %d 条世界书词条", len(pc.LoreEntries))
			if len(deferredTitles) > 0 && !evalCtrl.disableTitleNavigation() {
				fmt.Fprintf(&b, "（大型设定如：%s 已转入按需检索库）", strings.Join(deferredTitles[:min(10, len(deferredTitles))], "、"))
			} else if len(pc.LoreEntries) > totalPinned {
				fmt.Fprintf(&b, "（其余 %d 条可按需检索）", len(pc.LoreEntries)-totalPinned)
			}
			if evalCtrl.disableMemoryPrefetch() {
				b.WriteString("。遇到地名、人物、势力、规则或历史回忆时，可调用 `card_lore` 进一步查阅设定；当剧情导致角色好感、物品、金钱、状态数值变化时，调用 `update_vars` 结构化更新变量；重要事件用 `memory_store` 记录，续写前若涉及跨楼约定或人物关系可用 `memory_store` 的 search 动作检索长期记忆。")
			} else {
				b.WriteString("。遇到地名、人物、势力、规则或历史回忆时，可调用 `card_lore` 进一步查阅设定；当剧情导致角色好感、物品、金钱、状态数值变化时，调用 `update_vars` 结构化更新变量；重要事件用 `memory_store` 记录，续写前若涉及跨楼约定或人物关系可用 `memory_store` 的 search 动作检索长期记忆（系统也会按当前话题自动召回相关条目）。")
			}
			if ws.Active {
				if ws.EffectiveMode == card.WorkspaceModeFirst {
					b.WriteString("\n当前角色卡已启用只读工作区优先模式（workspace_first）：静态设定文档请优先使用 `workspace_list`、`workspace_read`、`workspace_search` 查阅（已迁移词条在 `card_lore` 中自动去重）；`workspace_*` 严格只读，跨回合可变剧情记忆与事实仍须 exclusively 通过 `memory_store` 事务写入。")
				} else {
					b.WriteString("\n当前角色卡已启用只读工作区混合模式（hybrid）：可使用 `workspace_list`、`workspace_read`、`workspace_search` 查阅静态工作区文档，并与 `card_lore` 传统世界书共存；`workspace_*` 严格只读，跨回合可变剧情记忆仍须通过 `memory_store` 事务写入。")
				}
			}
			b.WriteString("\n</agent_tools_guide>\n\n")
		}
	}
	if phi := rep(pc.PostHistoryInstr); phi != "" {
		fmt.Fprintf(&b, "<author_note>\n%s\n</author_note>\n", phi)
	}
	return strings.TrimSpace(b.String())
}

func cleanTurnForPrompt(raw string, role string, depth int, rules []card.RegexRule, macroEnv *macros.Env) string {
	text := raw
	placement := macros.PlacementAIOutput
	if role == "user" {
		placement = macros.PlacementUserInput
	}
	if len(rules) > 0 {
		d := depth
		text = macros.GetRegexedString(text, rules, placement, macros.RegexParams{
			IsPrompt: true,
			Depth:    &d,
			Env:      macroEnv,
		})
	}
	text = htmlStripPattern.ReplaceAllString(text, "")
	text = statusPlaceholderPattern.ReplaceAllString(text, "")
	text = macros.SubstituteParams(text, macroEnv)
	return strings.TrimSpace(text)
}

// GenerateRawRequest powers TavernHelper.generate() / generateRaw() / SillyTavern.getContext().generateQuietPrompt() sub-brain calls.
type GenerateRawRequest struct {
	SessionID      string              `json:"sessionId,omitempty"`
	SystemPrompt   string              `json:"systemPrompt,omitempty"`
	UserInput      string              `json:"userInput,omitempty"`
	Prompt         string              `json:"prompt,omitempty"`
	OrderedPrompts []GenerateRawPrompt `json:"orderedPrompts,omitempty"`
	Model          string              `json:"model,omitempty"`
	Temperature    *float64            `json:"temperature,omitempty"`
}

type GenerateRawPrompt struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// GenerateRaw performs a sidecar single-shot LLM generation without mutating chat history (used by card TavernHelper scripts).
func (e *Engine) GenerateRaw(ctx context.Context, req GenerateRawRequest) (string, error) {
	cfg, err := e.store.GetSettings(ctx, true)
	if err != nil {
		return "", fmt.Errorf("读取设置失败: %w", err)
	}
	usePi := e.UsePiRPC(cfg)
	if usePi {
		if err := e.checkProjectionGate(ctx); err != nil {
			return "", err
		}
	}
	isSummary := ctx.Value(rollupKey{}) != nil
	verifiedRoute, routeSnap, model, routeErr := e.resolveTurnOutboundRoute(ctx, &cfg, req.Model, usePi, isSummary)
	if routeErr != nil {
		return "", routeErr
	}
	if !usePi && strings.TrimSpace(cfg.BaseURL) == "" {
		return "", errors.New("尚未配置模型接口地址")
	}
	if !usePi {
		if _, err := resolveDirectAPI(verifiedRoute, cfg); err != nil {
			return "", err
		}
	}
	if err := e.validateRuntimeOutboundURL(cfg.BaseURL, usePi); err != nil {
		return "", err
	}
	if req.Temperature != nil && *req.Temperature >= 0 {
		cfg.Temperature = *req.Temperature
	}
	if account(ctx) == nil && req.SessionID != "" && !store.IsEphemeralSession(req.SessionID) {
		if sess, se := e.store.GetSession(ctx, req.SessionID); se == nil && sess.CardID != store.ScratchCardID {
			purpose := "raw"
			if ctx.Value(rollupKey{}) != nil {
				purpose = "rollup"
			}
			ctx = withAccounting(ctx, e.store, req.SessionID, "", purpose)
			ctx = context.WithValue(ctx, estimateKey{}, account(ctx).setEstimate)
		}
	}
	rawBareModel := model
	if _, parsedModel, isManaged, ok := parseManagedPiRouteModel(model); isManaged && ok {
		rawBareModel = parsedModel
	}
	rawCaps := resolveEffectiveModelCapabilities(verifiedRoute, rawBareModel)
	scopeBudgetForRoute(&cfg, verifiedRoute, rawBareModel, model, usePi, rawCaps.ContextWindow)
	if !usePi && rawCaps.MaxOutput > 0 {
		ctx = withTurnModelMaxOutput(ctx, rawCaps.MaxOutput)
	}
	charge, hasCharge := ctx.Value(archiveChargeKey{}).(store.CatchupCharge)
	if hasCharge {
		outCap := charge.Output
		cfg.Sampling = &card.PresetSampling{MaxTokens: &outCap}
		cfg.EnableZhuyinCodec = false
	}

	var msgs []chatMsg
	if strings.TrimSpace(req.SystemPrompt) != "" {
		sys := req.SystemPrompt
		if cfg.EnableZhuyinCodec {
			sys = gateway.EncodeNaturalText(sys)
		}
		msgs = append(msgs, chatMsg{Role: "system", Content: sys})
	}
	for _, op := range req.OrderedPrompts {
		c := strings.TrimSpace(op.Content)
		if c == "" {
			continue
		}
		if cfg.EnableZhuyinCodec {
			c = gateway.EncodeNaturalText(c)
		}
		role := strings.ToLower(strings.TrimSpace(op.Role))
		if role != "system" && role != "assistant" && role != "user" {
			role = "user"
		}
		msgs = append(msgs, chatMsg{Role: role, Content: c})
	}
	promptBody := strings.TrimSpace(req.UserInput)
	if promptBody == "" {
		promptBody = strings.TrimSpace(req.Prompt)
	}
	if promptBody != "" {
		if cfg.EnableZhuyinCodec {
			promptBody = gateway.EncodeNaturalText(promptBody)
		}
		msgs = append(msgs, chatMsg{Role: "user", Content: promptBody})
	}
	if len(msgs) == 0 {
		return "", errors.New("空的副脑生成请求")
	}

	var out strings.Builder
	var decoder *gateway.StreamDecoder
	if cfg.EnableZhuyinCodec {
		decoder = gateway.NewStreamDecoder()
	}
	onDelta := func(chunk string) {
		if decoder != nil {
			chunk = decoder.Push(chunk)
		}
		out.WriteString(chunk)
	}
	if usePi {
		var hist []pirpc.HistoryMsg
		sysText := ""
		userText := ""
		for i, m := range msgs {
			if i == 0 && m.Role == "system" {
				sysText = m.Content
				continue
			}
			if i == len(msgs)-1 && m.Role == "user" {
				userText = m.Content
				continue
			}
			if m.Role == "assistant" {
				hist = append(hist, pirpc.NewAssistantHistoryMsg(m.Content, 0))
			} else {
				hist = append(hist, pirpc.NewUserHistoryMsg(m.Content, 0))
			}
		}
		if userText == "" {
			userText = "请按指令直接输出结果。"
		}
		rawGuard := newTurnOutboundGuard(e, routeSnap, model, false)
		piReq := pirpc.TurnRequest{
			OnEstimate: account(ctx).setEstimate,
			Callbacks: pirpc.StreamCallbacks{
				OnMeter: account(ctx).piEvent,
				OnBeforeRequest: func() error {
					if rawGuard == nil {
						return nil
					}
					cfgCopy := cfg
					return rawGuard.Verify(ctx, &cfgCopy)
				},
				PreSendBudget: func(pirpc.PreSendBudgetInfo) error {
					if rawGuard == nil {
						return nil
					}
					cfgCopy := cfg
					return rawGuard.Verify(ctx, &cfgCopy)
				},
			},
			ContextWindow:   cfg.ContextWindow,
			Model:           model,
			ThinkingLevel:   cfg.ThinkingLevel,
			UserMessage:     userText,
			SystemPrompt:    sysText,
			HistoryMessages: hist,
		}
		if hasCharge {
			outCap := charge.Output
			piReq.SingleBatchInput = charge.Input
			piReq.ProviderParams = &pirpc.ProviderParams{MaxTokens: &outCap}
			piReq.Callbacks.ReserveBatch = func() error { return e.reserveArchive(ctx) }
		}
		res, pErr := e.piClient.RunTurn(ctx, piReq)
		account(ctx).piFinish(ctx, pErr)
		if pErr != nil {
			return "", pErr
		}
		if rawGuard != nil {
			cfgCopy := cfg
			if authErr := rawGuard.Verify(ctx, &cfgCopy); authErr != nil {
				return "", authErr
			}
		}
		txt := res.FinalText
		if decoder != nil {
			txt = decoder.Push(txt) + decoder.Flush()
		}
		return strings.TrimSpace(txt), nil
	}

	var callErr error
	if _, err := e.verifyOutboundBeforeAttempt(ctx, routeSnap, &cfg, true); err != nil {
		return "", err
	}
	directAPI, protoErr := resolveDirectAPI(verifiedRoute, cfg)
	if protoErr != nil {
		return "", protoErr
	}
	switch directAPI {
	case "google-generative-ai":
		_, _, _, callErr = e.streamGeminiOnce(ctx, cfg, model, msgs, false, onDelta, nil)
	case "openai-responses":
		_, _, _, _, callErr = e.streamOpenAIResponsesOnceWithState(ctx, cfg, model, msgs, false, onDelta, nil)
	default:
		_, _, _, callErr = e.streamOpenAIOnce(ctx, cfg, model, msgs, false, onDelta, nil)
	}
	if decoder != nil {
		out.WriteString(decoder.Flush())
	}
	if callErr != nil {
		return "", callErr
	}
	return strings.TrimSpace(out.String()), nil
}

func (e *Engine) executeToolInner(ctx context.Context, sessionID, cardID string, pc *card.ParsedCard, allTurns []store.Turn, coldCutIdx int, currVarsJSON, lastUserMsg, userName string, tc toolCall, extraTools ...map[string]*presetToolRuntime) (string, TraceRecord, string) {
	name := tc.Function.Name
	if strictTurnViewFromContext(ctx) != nil {
		reason := "严格视角禁止进入通用工具路径"
		return "工具调用被拒绝: " + reason, TraceRecord{ToolName: name, Title: "工具调用被拒绝 · " + name, Detail: reason}, ""
	}
	if len(extraTools) > 0 && extraTools[0] != nil {
		if rt, ok := extraTools[0][name]; ok {
			out, err := rt.invoke(ctx, tc.Function.Arguments)
			if err != nil {
				return "预设工具执行失败: " + err.Error(), TraceRecord{ToolName: name, Title: "调用预设工具失败 · " + name, Detail: err.Error()}, ""
			}
			return out, TraceRecord{ToolName: name, Title: "调用预设工具 · " + name, Detail: tc.Function.Arguments}, ""
		}
	}
	switch name {
	case "recall_history":
		var args struct {
			StartFloor int    `json:"start_floor"`
			EndFloor   int    `json:"end_floor"`
			Query      string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		res, tr := executeRecallHistoryTool(allTurns, coldCutIdx, args.StartFloor, args.EndFloor, args.Query)
		return res, tr, ""

	case toolWorkspaceList, toolWorkspaceRead, toolWorkspaceSearch:
		return e.executeWorkspaceTool(ctx, cardID, pc, tc)

	case "card_lore":
		var args struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		q := strings.ToLower(strings.TrimSpace(args.Query))
		terms := strings.FieldsFunc(q, func(r rune) bool {
			return r == ' ' || r == ',' || r == '，' || r == '、' || r == '/'
		})
		if len(terms) == 0 && q != "" {
			terms = []string{q}
		}

		type scored struct {
			e     card.LoreEntrySummary
			score int
		}
		wsState := turnWorkspaceStateFromContext(ctx)
		var hits []scored
		for _, entry := range pc.LoreEntries {
			if !entry.Enabled {
				continue
			}
			if wsState.suppressesLoreEntry(entry) {
				continue
			}
			sc := 0
			titleLow := strings.ToLower(entry.Comment)
			contentLow := strings.ToLower(entry.Content)
			for _, t := range terms {
				if t == "" {
					continue
				}
				if strings.Contains(titleLow, t) {
					sc += 5
				}
				for _, k := range entry.Keys {
					if strings.Contains(strings.ToLower(k), t) || strings.Contains(t, strings.ToLower(k)) {
						sc += 6
					}
				}
				if strings.Contains(contentLow, t) {
					sc += 2
				}
			}
			if sc > 0 {
				hits = append(hits, scored{e: entry, score: sc})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
		if len(hits) > 5 {
			hits = hits[:5]
		}
		if len(hits) == 0 {
			return "未命中相关世界书词条。", TraceRecord{
				ToolName: "card_lore",
				Title:    fmt.Sprintf("查阅世界书 · %s（0 命中）", args.Query),
				Detail:   "未检索到匹配词条",
			}, ""
		}
		loreVarsJSON := currVarsJSON
		if spec, specErr := e.store.SessionWorldSpec(ctx, sessionID); specErr == nil && spec != nil {
			loreVarsJSON = e.store.ProjectSessionVars(ctx, sessionID, currVarsJSON)
		}
		var varsMap map[string]any
		_ = json.Unmarshal([]byte(loreVarsJSON), &varsMap)
		evalCtx := &lorevm.EvalContext{
			Vars:            varsMap,
			Entries:         pc.LoreEntries,
			LastUserMessage: lastUserMsg,
			UserName:        userName,
			CharName:        pc.Summary.Name,
		}
		if view, ok := ctx.Value(frozenLoreKey{}).(frozenLoreView); ok {
			evalCtx.Messages = view.messages
			evalCtx.MessagePage = view.pages.read
		}
		var sb strings.Builder
		var names []string
		for _, h := range hits {
			title := h.e.Comment
			if title == "" {
				title = fmt.Sprintf("#%v", h.e.UID)
			}
			names = append(names, title)
			var body string
			if lorevm.HasEJS(h.e.Content) {
				body = strings.TrimSpace(evalCtx.Eval(h.e.Content))
			} else {
				body = h.e.Content
			}
			if body == "" {
				body = h.e.Preview
			}
			runes := []rune(body)
			if len(runes) > 2800 {
				body = string(runes[:2800]) + "…"
			}
			fmt.Fprintf(&sb, "【%s】\n%s\n\n", title, body)
		}
		res := strings.TrimSpace(sb.String())
		return res, TraceRecord{
			ToolName: "card_lore",
			Title:    fmt.Sprintf("查阅世界书 · %s（命中 %d 条：%s）", args.Query, len(hits), strings.Join(names, "、")),
			Detail:   res,
		}, ""

	case "update_vars":
		var args struct {
			Patch map[string]any `json:"patch"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		spec, specErr := e.store.SessionWorldSpec(ctx, sessionID)
		if specErr != nil {
			out := "工具调用被拒绝: 会话世界声明读取失败"
			return out, TraceRecord{
				ToolName: "update_vars",
				Title:    "更新状态变量被拒绝（会话世界声明缺损）",
				Detail:   specErr.Error(),
			}, ""
		}
		if spec != nil {
			if err := world.CheckPatchOwnership(spec, args.Patch); err != nil {
				out := "工具调用被拒绝: " + err.Error()
				return out, TraceRecord{
					ToolName: "update_vars",
					Title:    "更新状态变量被拒绝（世界状态归属保护）",
					Detail:   err.Error(),
				}, ""
			}
		}
		var base map[string]any
		if err := json.Unmarshal([]byte(currVarsJSON), &base); err != nil || base == nil {
			base = make(map[string]any)
		}
		deepMerge(base, args.Patch)
		nextBytes, _ := json.Marshal(base)
		nextStr := string(nextBytes)
		if tx := store.TurnTransactionFromContext(ctx); tx != nil {
			if err := e.store.StageTurnOperation(ctx, tx, tc.authCallID(), "vars_patch", map[string]any{"before": currVarsJSON, "after": nextStr, "patch": args.Patch}); err != nil {
				return formatStagedStageError(err), TraceRecord{ToolName: name, Title: "暂存变量更新失败", Detail: err.Error()}, ""
			}
		}
		patchPretty, _ := json.MarshalIndent(args.Patch, "", "  ")
		keys := make([]string, 0, len(args.Patch))
		for k := range args.Patch {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "当前最新会话变量: " + nextStr, TraceRecord{
			ToolName: "update_vars",
			Title:    fmt.Sprintf("更新状态变量 · %s", strings.Join(keys, ", ")),
			Detail:   string(patchPretty),
		}, nextStr

	case "memory_store":
		var args struct {
			Action     string  `json:"action"`
			Query      string  `json:"query"`
			Category   string  `json:"category"`
			Content    string  `json:"content"`
			Importance int     `json:"importance"`
			Confidence float64 `json:"confidence"`
			ID         int64   `json:"id"`
		}
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		if strings.EqualFold(args.Action, "save") && strings.TrimSpace(args.Content) != "" {
			if store.IsEphemeralSession(sessionID) || cardID == store.ScratchCardID {
				return "当前为临时无痕会话，已跳过写入正式长期记忆库。", TraceRecord{
					ToolName: "memory_store",
					Title:    "无痕试玩 · 已隔离长期记忆写入",
					Detail:   strings.TrimSpace(args.Content),
				}, ""
			}
			var sourceTurnID int64
			if len(allTurns) > 0 {
				sourceTurnID = allTurns[len(allTurns)-1].ID
			}
			if tx := store.TurnTransactionFromContext(ctx); tx != nil {
				payload := store.StagedMemoryPayload{Category: args.Category, Content: strings.TrimSpace(args.Content), Importance: args.Importance, Confidence: args.Confidence, SourceSessionID: sessionID, SourceTurnID: sourceTurnID}
				if err := e.store.StageTurnOperation(ctx, tx, tc.authCallID(), "memory_save", payload); err != nil {
					return "暂存长期记忆失败: " + err.Error(), TraceRecord{ToolName: "memory_store", Title: "暂存长期记忆失败", Detail: err.Error()}, ""
				}
				return "已暂存长期记忆，将在本回合提交后生效。", TraceRecord{ToolName: "memory_store", Title: "暂存长期记忆（待提交）", Detail: payload.Content}, ""
			}
			item, err := e.store.AddMemoryWithMeta(ctx, cardID, args.Category, strings.TrimSpace(args.Content), sessionID, sourceTurnID, args.Importance, args.Confidence)
			if err != nil {
				return "保存记忆失败: " + err.Error(), TraceRecord{ToolName: "memory_store", Title: "保存记忆失败", Detail: err.Error()}, ""
			}
			return fmt.Sprintf("已记录长期记忆 #%d", item.ID), TraceRecord{
				ToolName: "memory_store",
				Title:    fmt.Sprintf("写入长期记忆 #%d", item.ID),
				Detail:   item.Content,
			}, ""
		}
		if strings.EqualFold(args.Action, "forget") {
			if store.IsEphemeralSession(sessionID) || cardID == store.ScratchCardID {
				return "当前为临时无痕会话，已跳过修改正式长期记忆库。", TraceRecord{
					ToolName: "memory_store",
					Title:    "无痕试玩 · 已隔离长期记忆删除",
					Detail:   fmt.Sprintf("#%d", args.ID),
				}, ""
			}
			if args.ID <= 0 {
				return "forget 需要提供有效的记忆编号 id。", TraceRecord{ToolName: "memory_store", Title: "遗忘长期记忆失败", Detail: "缺少有效 id"}, ""
			}
			if tx := store.TurnTransactionFromContext(ctx); tx != nil {
				ownerSession := sessionID
				if tx.SessionID != "" {
					ownerSession = tx.SessionID
				}
				ok, err := e.store.MemoryVisibleToSession(ctx, cardID, ownerSession, args.ID)
				if err != nil {
					return "删除记忆失败: " + err.Error(), TraceRecord{ToolName: "memory_store", Title: "删除记忆失败", Detail: err.Error()}, ""
				}
				if !ok {
					return fmt.Sprintf("当前会话无权访问长期记忆 #%d。", args.ID), TraceRecord{ToolName: "memory_store", Title: fmt.Sprintf("遗忘长期记忆 #%d（无权访问）", args.ID)}, ""
				}
				if locked, err := e.store.MemoryLocked(ctx, ownerSession, args.ID); err != nil || locked {
					return "该记忆已锁定或暂不可更改。", TraceRecord{ToolName: "memory_store", Title: "记忆受保护，未遗忘"}, ""
				}
				payload := store.StagedMemoryPayload{MemoryID: args.ID, SourceSessionID: sessionID}
				if err := e.store.StageTurnOperation(ctx, tx, tc.authCallID(), "memory_forget", payload); err != nil {
					return "暂存遗忘失败: " + err.Error(), TraceRecord{ToolName: "memory_store", Title: "暂存遗忘长期记忆失败", Detail: err.Error()}, ""
				}
				return fmt.Sprintf("已暂存遗忘长期记忆 #%d，将在本回合提交后生效。", args.ID), TraceRecord{ToolName: "memory_store", Title: fmt.Sprintf("暂存遗忘长期记忆 #%d（待提交）", args.ID)}, ""
			}
			ok, err := e.store.DeleteMemoryForSession(ctx, cardID, sessionID, args.ID)
			if err != nil {
				return "删除记忆失败: " + err.Error(), TraceRecord{ToolName: "memory_store", Title: "删除记忆失败", Detail: err.Error()}, ""
			}
			if !ok {
				return fmt.Sprintf("当前会话无权访问长期记忆 #%d。", args.ID), TraceRecord{
					ToolName: "memory_store",
					Title:    fmt.Sprintf("遗忘长期记忆 #%d（无权访问）", args.ID),
				}, ""
			}
			return fmt.Sprintf("已遗忘长期记忆 #%d", args.ID), TraceRecord{
				ToolName: "memory_store",
				Title:    fmt.Sprintf("遗忘长期记忆 #%d", args.ID),
			}, ""
		}
		var items []store.MemoryItem
		tx := store.TurnTransactionFromContext(ctx)
		var searchErr error
		if tx != nil {
			items, searchErr = e.searchMemoriesForTurn(ctx, tx, cardID, sessionID, args.Query, 8)
		} else {
			items, searchErr = e.store.SearchMemoriesVisible(ctx, cardID, sessionID, args.Query, 8)
		}
		if searchErr != nil {
			return "检索长期记忆失败: " + searchErr.Error(), TraceRecord{ToolName: "memory_store", Title: "检索长期记忆失败", Detail: searchErr.Error()}, ""
		}
		if len(items) == 0 {
			return "暂无匹配的长期记忆。", TraceRecord{
				ToolName: "memory_store",
				Title:    "检索长期记忆（0 条）",
				Detail:   args.Query,
			}, ""
		}
		var sb strings.Builder
		for _, m := range items {
			fmt.Fprintf(&sb, "- [#%d %s] %s\n", m.ID, m.Category, m.Content)
		}
		out := strings.TrimSpace(sb.String())
		return out, TraceRecord{
			ToolName: "memory_store",
			Title:    fmt.Sprintf("检索长期记忆 · 命中 %d 条", len(items)),
			Detail:   out,
		}, ""
	}

	return "未知工具: " + name, TraceRecord{ToolName: name, Title: "调用工具 · " + name, Detail: tc.Function.Arguments}, ""
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if v == nil {
			delete(dst, k)
			continue
		}
		if subSrc, ok := v.(map[string]any); ok {
			if subDst, ok2 := dst[k].(map[string]any); ok2 {
				deepMerge(subDst, subSrc)
				continue
			}
		}
		dst[k] = v
	}
}

// applyPresetSamplingOpenAI maps portable preset sampling fields onto standard
// Chat Completions / Responses parameters. Non-standard sampler fields (top_k,
// min_p, repetition_penalty) are intentionally left to provider-native paths
// instead of being sent blindly to strict OpenAI-compatible endpoints.
func applyPresetSamplingOpenAI(payload map[string]any, sampling *card.PresetSampling, responses bool) {
	if sampling == nil {
		return
	}
	if sampling.TopP != nil {
		payload["top_p"] = *sampling.TopP
	}
	if sampling.FrequencyPenalty != nil {
		payload["frequency_penalty"] = *sampling.FrequencyPenalty
	}
	if sampling.PresencePenalty != nil {
		payload["presence_penalty"] = *sampling.PresencePenalty
	}
	if sampling.MaxTokens != nil && *sampling.MaxTokens > 0 {
		if responses {
			payload["max_output_tokens"] = *sampling.MaxTokens
		} else {
			payload["max_tokens"] = *sampling.MaxTokens
		}
	}
	if len(sampling.Stop) > 0 {
		payload["stop"] = append([]string(nil), sampling.Stop...)
	}
	if sampling.Seed != nil && *sampling.Seed >= 0 {
		payload["seed"] = *sampling.Seed
	}
}

func applyPresetSamplingGemini(genCfg map[string]any, sampling *card.PresetSampling) {
	if sampling == nil {
		return
	}
	if sampling.TopP != nil {
		genCfg["topP"] = *sampling.TopP
	}
	if sampling.TopK != nil && *sampling.TopK > 0 {
		genCfg["topK"] = *sampling.TopK
	}
	if sampling.MaxTokens != nil && *sampling.MaxTokens > 0 {
		genCfg["maxOutputTokens"] = *sampling.MaxTokens
	}
	if sampling.FrequencyPenalty != nil {
		genCfg["frequencyPenalty"] = *sampling.FrequencyPenalty
	}
	if sampling.PresencePenalty != nil {
		genCfg["presencePenalty"] = *sampling.PresencePenalty
	}
	if len(sampling.Stop) > 0 {
		genCfg["stopSequences"] = append([]string(nil), sampling.Stop...)
	}
	if sampling.Seed != nil && *sampling.Seed >= 0 {
		genCfg["seed"] = *sampling.Seed
	}
}

// validateChatCompletionFinishReason treats only explicit successful Chat
// Completions terminal reasons as success; missing reason is handled by callers
// (legacy SSE streams may end with [DONE] alone).
func validateChatCompletionFinishReason(reason string) error {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "", "stop", "tool_calls", "function_call":
		return nil
	default:
		return fmt.Errorf("上游 Chat Completions 以失败或截断终态结束: finish_reason=%s", strings.TrimSpace(reason))
	}
}

// finalizeDirectPayloadMaxOutput ensures every Direct request (Chat Completions,
// Responses / fallback, Gemini, and tool continuations) enforces an effective output
// upper limit when the model declares maxOutput—even when no preset is active or the
// preset omits max_tokens—while never raising a smaller explicit user preset.
func finalizeDirectPayloadMaxOutput(
	ctx context.Context,
	cfg store.AppSettings,
	payload map[string]any,
	target map[string]any,
	field string,
	useTools bool,
) ([]byte, int, error) {
	maxOut := 0
	explicitUserMax := cfg.Sampling != nil && cfg.Sampling.MaxTokens != nil && *cfg.Sampling.MaxTokens > 0
	if explicitUserMax {
		maxOut = *cfg.Sampling.MaxTokens
		if modelCap := turnModelMaxOutputFromContext(ctx); modelCap > 0 && maxOut > modelCap {
			maxOut = modelCap
			target[field] = maxOut
		}
	} else if modelCap := turnModelMaxOutputFromContext(ctx); modelCap > 0 {
		target[field] = modelCap
		probeBody, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, err
		}
		maxOut = resolveDefaultReplyLimit(cfg.ContextWindow, modelCap, len(probeBody), useTools)
		if maxOut > 0 {
			target[field] = maxOut
		} else {
			delete(target, field)
		}
	}
	if enforcedMax := w9EnforcedMaxOutputTokens(ctx, maxOut); enforcedMax != maxOut && enforcedMax > 0 {
		maxOut = enforcedMax
		target[field] = maxOut
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	return rawBody, maxOut, nil
}

func (e *Engine) streamOpenAIOnce(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
	extraTools []map[string]any,
) (resultCalls []toolCall, usedInput, usedRead int, sendErr error) {
	calls, _, inTok, readTok, err := e.streamOpenAIOnceWithState(ctx, cfg, model, msgs, useTools, onDelta, extraTools)
	return calls, inTok, readTok, err
}

func (e *Engine) streamOpenAIOnceWithState(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
	extraTools []map[string]any,
) (resultCalls []toolCall, contState stepContinuationState, usedInput, usedRead int, sendErr error) {
	if _, err := e.validateOutboundURL(cfg.BaseURL); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	url := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/") + "/chat/completions"
	payload := map[string]any{
		"model":          model,
		"messages":       serializeOpenAIMessagesForModel(msgs, model),
		"stream":         true,
		"temperature":    cfg.Temperature,
		"stream_options": map[string]any{"include_usage": true},
	}
	if useTools {
		payload["tools"] = activeOpenAIToolDefs(ctx, extraTools)
	}
	applyPresetSamplingOpenAI(payload, cfg.Sampling, false)
	if effort := thinking.Effort(model, cfg.ThinkingLevel); effort != "" {
		payload["reasoning_effort"] = effort
	}

	rawBody, maxOut, marshalErr := finalizeDirectPayloadMaxOutput(ctx, cfg, payload, payload, "max_tokens", useTools)
	if marshalErr != nil {
		return nil, stepContinuationState{}, 0, 0, marshalErr
	}
	if err := checkPayloadWithReply(ctx, cfg, rawBody, useTools, maxOut); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	if err := e.reserveArchive(ctx); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	w9Resv, w9Err := w9ReserveBeforeSend(ctx, "chat", model, rawBody, maxOut)
	if w9Err != nil {
		return nil, stepContinuationState{}, 0, 0, w9Err
	}
	if resvID := w9Resv.ExternalReservationID(); resvID != "" {
		req.Header.Set("X-Pi-Tavern-W9-Reservation-Id", resvID)
	}
	ledger := account(ctx)
	defer ledger.direct(ctx, "chat", &sendErr, &usedInput, &usedRead)()
	defer func() {
		w9Resv.Settle(W9SendOutcome{Err: sendErr, Usage: ledger.currentUsageSnapshot()})
	}()
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, stepContinuationState{}, 0, 0, sanitizeOutboundError(err, cfg.APIKey)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		ledger.observe(errBytes)
		if explicitOverflow(resp.StatusCode, errBytes) {
			return nil, stepContinuationState{}, 0, 0, contextbudget.ErrProvider
		}
		return nil, stepContinuationState{}, 0, 0, fmt.Errorf("上游 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	reasoningAcc := gateway.NewChatReasoningAccumulator(model)

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "event-stream") {
		// Non-SSE JSON fallback
		var single struct {
			Choices []struct {
				Message struct {
					Content          string     `json:"content"`
					ReasoningContent *string    `json:"reasoning_content"`
					ReasoningText    *string    `json:"reasoning_text"`
					ToolCalls        []toolCall `json:"tool_calls"`
				} `json:"message"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage struct {
				PromptTokens        int `json:"prompt_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		var data json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			return nil, stepContinuationState{}, 0, 0, err
		}
		ledger.observe(data)
		if err := json.Unmarshal(data, &single); err != nil {
			return nil, stepContinuationState{}, 0, 0, err
		}
		if len(single.Choices) > 0 {
			finishReason := ""
			if single.Choices[0].FinishReason != nil {
				finishReason = strings.TrimSpace(*single.Choices[0].FinishReason)
			}
			if finishReason == "" {
				return nil, stepContinuationState{}, 0, 0, fmt.Errorf("上游非流式响应缺少 finish_reason，无法确认完成终态")
			}
			if err := validateChatCompletionFinishReason(finishReason); err != nil {
				return nil, stepContinuationState{}, single.Usage.PromptTokens, single.Usage.PromptTokensDetails.CachedTokens, err
			}
			msg := single.Choices[0].Message
			reasoningAcc.ObserveDelta(msg.ReasoningContent, msg.ReasoningText)
			if msg.Content != "" {
				onDelta(msg.Content)
			}
			return msg.ToolCalls, stepContinuationState{chatReasoning: reasoningAcc.Snapshot()}, single.Usage.PromptTokens, single.Usage.PromptTokensDetails.CachedTokens, nil
		}
		return nil, stepContinuationState{}, 0, 0, fmt.Errorf("上游响应缺少 choices（非流式响应为空）")
	}

	type partialCall struct {
		id   string
		name string
		args strings.Builder
	}
	callMap := make(map[int]*partialCall)
	var promptTok, cachedTok int
	sawDone := false
	finishReason := ""

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	eventName := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(line[6:])
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(line[5:])
		if dataStr == "" {
			continue
		}
		if dataStr == "[DONE]" {
			sawDone = true
			break
		}
		if strings.Contains(dataStr, `"usage`) {
			ledger.observe([]byte(dataStr))
		}
		if strings.EqualFold(eventName, "error") {
			return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("上游流返回错误帧: %s", sseErrorText(dataStr))
		}
		var chunk struct {
			Error   json.RawMessage `json:"error"`
			Choices []struct {
				Delta struct {
					Content          string  `json:"content"`
					ReasoningContent *string `json:"reasoning_content"`
					ReasoningText    *string `json:"reasoning_text"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens        int `json:"prompt_tokens"`
				CachedTokens        int `json:"cached_tokens"`
				PromptTokensDetails struct {
					CachedTokens int `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal([]byte(dataStr), &chunk) != nil {
			continue
		}
		if errText := sseErrorValue(chunk.Error); errText != "" {
			return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("上游流返回错误帧: %s", errText)
		}
		if chunk.Usage != nil && chunk.Usage.PromptTokens > 0 {
			promptTok = chunk.Usage.PromptTokens
			cachedTok = chunk.Usage.PromptTokensDetails.CachedTokens
			if cachedTok == 0 {
				cachedTok = chunk.Usage.CachedTokens
			}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if chunk.Choices[0].FinishReason != nil {
			if fr := strings.TrimSpace(*chunk.Choices[0].FinishReason); fr != "" {
				// Some upstreams append a later stop chunk after an explicit
				// truncation/failure terminal. Failure must win over success;
				// an already-recorded failure must never be overwritten by stop.
				if finishReason == "" {
					finishReason = fr
				} else if validateChatCompletionFinishReason(finishReason) == nil && validateChatCompletionFinishReason(fr) != nil {
					finishReason = fr
				}
			}
		}
		d := chunk.Choices[0].Delta
		reasoningAcc.ObserveDelta(d.ReasoningContent, d.ReasoningText)
		if d.Content != "" {
			onDelta(d.Content)
		}
		for _, tc := range d.ToolCalls {
			pc, ok := callMap[tc.Index]
			if !ok {
				pc = &partialCall{}
				callMap[tc.Index] = pc
			}
			if tc.ID != "" {
				pc.id = tc.ID
			}
			if tc.Function.Name != "" {
				pc.name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				pc.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, stepContinuationState{}, promptTok, cachedTok, err
	}
	if finishReason != "" {
		if err := validateChatCompletionFinishReason(finishReason); err != nil {
			return nil, stepContinuationState{}, promptTok, cachedTok, err
		}
	}
	if !sawDone && finishReason == "" {
		return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("上游流意外结束：未收到 [DONE] 或 finish_reason（连接提前关闭）")
	}

	indices := make([]int, 0, len(callMap))
	for idx := range callMap {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		if c := callMap[idx]; c != nil && c.name != "" && c.id != "" {
			reserveExplicitWireCallID(ctx, c.id)
		}
	}
	outCalls := make([]toolCall, 0, len(indices))
	for i, idx := range indices {
		c := callMap[idx]
		if c.name == "" {
			continue
		}
		resolved := resolveTurnCallID(ctx, c.id, "call", i+1)
		outCalls = append(outCalls, toolCall{
			idempotencyKey: resolved.idempotencyKey,
			explicitID:     resolved.explicit,
			ID:             resolved.wireID,
			Type:           "function",
			Function: toolFunction{
				Name:      c.name,
				Arguments: c.args.String(),
			},
		})
	}
	return outCalls, stepContinuationState{chatReasoning: reasoningAcc.Snapshot()}, promptTok, cachedTok, nil
}

func (e *Engine) streamGeminiOnce(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
	extraTools []map[string]any,
) (resultCalls []toolCall, usedInput, usedRead int, sendErr error) {
	calls, _, inTok, readTok, err := e.streamGeminiOnceWithState(ctx, cfg, model, msgs, useTools, onDelta, extraTools)
	return calls, inTok, readTok, err
}

func (e *Engine) streamGeminiOnceWithState(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
	extraTools []map[string]any,
) (resultCalls []toolCall, contState stepContinuationState, usedInput, usedRead int, sendErr error) {
	if _, err := e.validateOutboundURL(cfg.BaseURL); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if !strings.Contains(base, "/v1beta") {
		base += "/v1beta"
	}
	url := fmt.Sprintf("%s/models/%s:streamGenerateContent?alt=sse", base, neturl.PathEscape(model))

	var sysText string
	contents := make([]map[string]any, 0, len(msgs))
	lastWasToolResponse := false
	for _, m := range msgs {
		switch m.Role {
		case "system":
			sysText = m.Content
			lastWasToolResponse = false
		case "user":
			lastWasToolResponse = false
			parts := make([]map[string]any, 0, 1+len(m.Images))
			txt := m.Content
			if strings.TrimSpace(txt) == "" && len(m.Images) > 0 {
				txt = "（请查看附带图片）"
			}
			if txt != "" {
				parts = append(parts, map[string]any{"text": txt})
			}
			for _, im := range m.Images {
				if strings.TrimSpace(im.Data) == "" {
					continue
				}
				mt := strings.TrimSpace(im.MimeType)
				if mt == "" {
					mt = "image/png"
				}
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": mt,
						"data":     im.Data,
					},
				})
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{
					"role":  "user",
					"parts": parts,
				})
			}
		case "assistant":
			lastWasToolResponse = false
			if len(m.geminiParts) > 0 {
				parts := serializeGeminiParts(m.geminiParts)
				if len(parts) > 0 {
					contents = append(contents, map[string]any{"role": "model", "parts": parts})
				}
				continue
			}
			parts := make([]map[string]any, 0, 1+len(m.ToolCalls))
			if m.Content != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				var argObj map[string]any
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &argObj)
				if argObj == nil {
					argObj = map[string]any{}
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"name": tc.Function.Name,
						"args": argObj,
					},
				})
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{"role": "model", "parts": parts})
			}
		case "tool":
			frObj := map[string]any{
				"name":     m.Name,
				"response": map[string]any{"result": m.Content},
			}
			if m.geminiCallID != "" {
				frObj["id"] = m.geminiCallID
			}
			frPart := map[string]any{"functionResponse": frObj}
			if lastWasToolResponse && len(contents) > 0 {
				if prevParts, ok := contents[len(contents)-1]["parts"].([]map[string]any); ok {
					contents[len(contents)-1]["parts"] = append(prevParts, frPart)
					continue
				}
			}
			contents = append(contents, map[string]any{
				"role":  "user",
				"parts": []map[string]any{frPart},
			})
			lastWasToolResponse = true
		}
	}

	genCfg := map[string]any{
		"temperature": cfg.Temperature,
	}
	applyPresetSamplingGemini(genCfg, cfg.Sampling)
	if config, err := thinking.Gemini(model, cfg.ThinkingLevel); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	} else if config != nil {
		genCfg["thinkingConfig"] = config
	}
	payload := map[string]any{
		"contents":         contents,
		"generationConfig": genCfg,
	}
	if sysText != "" {
		payload["systemInstruction"] = map[string]any{
			"parts": []map[string]any{{"text": sysText}},
		}
	}
	if useTools {
		allTools := activeOpenAIToolDefs(ctx, extraTools)
		decls := make([]map[string]any, 0, len(allTools))
		for _, td := range allTools {
			fn := td["function"].(map[string]any)
			decls = append(decls, fn)
		}
		payload["tools"] = []map[string]any{{"functionDeclarations": decls}}
	}

	rawBody, maxOut, marshalErr := finalizeDirectPayloadMaxOutput(ctx, cfg, payload, genCfg, "maxOutputTokens", useTools)
	if marshalErr != nil {
		return nil, stepContinuationState{}, 0, 0, marshalErr
	}
	if err := checkPayloadWithReply(ctx, cfg, rawBody, useTools, maxOut); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.APIKey != "" {
		req.Header.Set("x-goog-api-key", cfg.APIKey)
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	if err := e.reserveArchive(ctx); err != nil {
		return nil, stepContinuationState{}, 0, 0, err
	}
	w9Resv, w9Err := w9ReserveBeforeSend(ctx, "gemini", model, rawBody, maxOut)
	if w9Err != nil {
		return nil, stepContinuationState{}, 0, 0, w9Err
	}
	if resvID := w9Resv.ExternalReservationID(); resvID != "" {
		req.Header.Set("X-Pi-Tavern-W9-Reservation-Id", resvID)
	}
	ledger := account(ctx)
	defer ledger.direct(ctx, "gemini", &sendErr, &usedInput, &usedRead)()
	defer func() {
		w9Resv.Settle(W9SendOutcome{Err: sendErr, Usage: ledger.currentUsageSnapshot()})
	}()
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, stepContinuationState{}, 0, 0, sanitizeOutboundError(err, cfg.APIKey)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		ledger.observe(errBytes)
		if explicitOverflow(resp.StatusCode, errBytes) {
			return nil, stepContinuationState{}, 0, 0, contextbudget.ErrProvider
		}
		return nil, stepContinuationState{}, 0, 0, fmt.Errorf("Gemini HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	var (
		outCalls             []toolCall
		partAcc              geminiPartAccumulator
		promptTok, cachedTok int
		finishReason         string
		blockReason          string
	)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	eventName := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(line[6:])
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(line[5:])
		if dataStr == "" {
			continue
		}
		if dataStr == "[DONE]" {
			break
		}
		if strings.Contains(dataStr, `"usage`) {
			ledger.observe([]byte(dataStr))
		}
		if strings.EqualFold(eventName, "error") {
			return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("Gemini 流返回错误帧: %s", sseErrorText(dataStr))
		}
		var pkt struct {
			Error          json.RawMessage `json:"error"`
			PromptFeedback *struct {
				BlockReason string `json:"blockReason"`
			} `json:"promptFeedback"`
			Candidates []struct {
				FinishReason string `json:"finishReason"`
				Content      struct {
					Parts []struct {
						Text             string `json:"text"`
						Thought          bool   `json:"thought"`
						ThoughtSignature string `json:"thoughtSignature"`
						FunctionCall     *struct {
							ID   string          `json:"id"`
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"functionCall"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount        int `json:"promptTokenCount"`
				CachedContentTokenCount int `json:"cachedContentTokenCount"`
			} `json:"usageMetadata"`
		}
		if json.Unmarshal([]byte(dataStr), &pkt) != nil {
			continue
		}
		if errText := sseErrorValue(pkt.Error); errText != "" {
			return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("Gemini 流返回错误帧: %s", errText)
		}
		if pkt.PromptFeedback != nil && strings.TrimSpace(pkt.PromptFeedback.BlockReason) != "" {
			blockReason = strings.TrimSpace(pkt.PromptFeedback.BlockReason)
		}
		if pkt.UsageMetadata != nil && pkt.UsageMetadata.PromptTokenCount > 0 {
			promptTok = pkt.UsageMetadata.PromptTokenCount
			cachedTok = pkt.UsageMetadata.CachedContentTokenCount
		}
		if len(pkt.Candidates) == 0 {
			continue
		}
		if fr := strings.TrimSpace(pkt.Candidates[0].FinishReason); fr != "" {
			finishReason = fr
		}
		for partIdx, p := range pkt.Candidates[0].Content.Parts {
			var fcCopy *geminiFunctionCall
			if p.FunctionCall != nil && p.FunctionCall.Name != "" {
				fcCopy = &geminiFunctionCall{
					ID:   p.FunctionCall.ID,
					Name: p.FunctionCall.Name,
					Args: p.FunctionCall.Args,
				}
			}
			partAcc.Observe(p.Text, p.Thought, p.ThoughtSignature, fcCopy, partIdx == 0)
			if p.Thought {
				continue
			}
			if p.Text != "" {
				onDelta(p.Text)
			}
			if p.FunctionCall != nil && p.FunctionCall.Name != "" {
				resolved := resolveTurnCallID(ctx, p.FunctionCall.ID, "gem_call", len(outCalls)+1)
				outCalls = append(outCalls, toolCall{
					rawGeminiID:    p.FunctionCall.ID,
					idempotencyKey: resolved.idempotencyKey,
					explicitID:     resolved.explicit,
					omitHostCallID: !resolved.explicit,
					ID:             resolved.wireID,
					Type:           "function",
					Function: toolFunction{
						Name:      p.FunctionCall.Name,
						Arguments: string(p.FunctionCall.Args),
					},
				})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, stepContinuationState{}, promptTok, cachedTok, err
	}
	if blockReason != "" {
		return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("Gemini 流被上游拦截: blockReason=%s", blockReason)
	}
	if finishReason == "" {
		return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("Gemini 流意外结束：未收到 finishReason（连接提前关闭）")
	}
	if !strings.EqualFold(finishReason, "STOP") {
		return nil, stepContinuationState{}, promptTok, cachedTok, fmt.Errorf("Gemini 流未正常完成：finishReason=%s", finishReason)
	}
	return outCalls, stepContinuationState{geminiParts: partAcc.Snapshot()}, promptTok, cachedTok, nil
}

func (e *Engine) streamOpenAIResponsesOnceWithState(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
	extraTools []map[string]any,
) ([]toolCall, stepContinuationState, int, int, error) {
	calls, inTok, readTok, err := e.streamOpenAIResponsesOnce(ctx, cfg, model, msgs, useTools, onDelta, extraTools)
	return calls, stepContinuationState{}, inTok, readTok, err
}

func (e *Engine) streamOpenAIResponsesOnce(
	ctx context.Context,
	cfg store.AppSettings,
	model string,
	msgs []chatMsg,
	useTools bool,
	onDelta func(string),
	extraTools []map[string]any,
) (resultCalls []toolCall, usedInput, usedRead int, sendErr error) {
	if _, err := e.validateOutboundURL(cfg.BaseURL); err != nil {
		return nil, 0, 0, err
	}
	url := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/") + "/responses"
	var instructions string
	input := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "system":
			instructions = m.Content
		case "user":
			if len(m.Images) > 0 {
				parts := make([]map[string]any, 0, 1+len(m.Images))
				txt := m.Content
				if strings.TrimSpace(txt) == "" {
					txt = "（请查看附带图片）"
				}
				parts = append(parts, map[string]any{"type": "input_text", "text": txt})
				for _, im := range m.Images {
					if strings.TrimSpace(im.Data) != "" {
						parts = append(parts, map[string]any{"type": "input_image", "image_url": im.DataURL()})
					}
				}
				input = append(input, map[string]any{"role": "user", "content": parts})
			} else {
				input = append(input, map[string]any{"role": "user", "content": m.Content})
			}
		case "assistant":
			if m.Content != "" {
				input = append(input, map[string]any{"role": "assistant", "content": m.Content})
			}
			for _, tc := range m.ToolCalls {
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   tc.ID,
					"name":      tc.Function.Name,
					"arguments": tc.Function.Arguments,
				})
			}
		case "tool":
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": m.ToolCallID,
				"output":  m.Content,
			})
		}
	}

	payload := map[string]any{
		"model":  model,
		"input":  input,
		"stream": true,
	}
	if instructions != "" {
		payload["instructions"] = instructions
	}
	if useTools {
		allTools := activeOpenAIToolDefs(ctx, extraTools)
		rTools := make([]map[string]any, 0, len(allTools))
		for _, td := range allTools {
			fn := td["function"].(map[string]any)
			rTools = append(rTools, map[string]any{
				"type":        "function",
				"name":        fn["name"],
				"description": fn["description"],
				"parameters":  fn["parameters"],
			})
		}
		payload["tools"] = rTools
	}

	applyPresetSamplingOpenAI(payload, cfg.Sampling, true)
	if effort := thinking.Effort(model, cfg.ThinkingLevel); effort != "" {
		payload["reasoning"] = map[string]any{"effort": effort}
	}
	rawBody, maxOut, marshalErr := finalizeDirectPayloadMaxOutput(ctx, cfg, payload, payload, "max_output_tokens", useTools)
	if marshalErr != nil {
		return nil, 0, 0, marshalErr
	}
	if err := checkPayloadWithReply(ctx, cfg, rawBody, useTools, maxOut); err != nil {
		return nil, 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}

	w9Resv, w9Err := w9ReserveBeforeSend(ctx, "responses", model, rawBody, maxOut)
	if w9Err != nil {
		return nil, 0, 0, w9Err
	}
	if resvID := w9Resv.ExternalReservationID(); resvID != "" {
		req.Header.Set("X-Pi-Tavern-W9-Reservation-Id", resvID)
	}
	ledger := account(ctx)
	defer ledger.direct(ctx, "responses", &sendErr, &usedInput, &usedRead)()
	defer func() {
		w9Resv.Settle(W9SendOutcome{Err: sendErr, Usage: ledger.currentUsageSnapshot()})
	}()
	resp, err := e.httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, sanitizeOutboundError(err, cfg.APIKey)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		ledger.observe(errBytes)
		if explicitOverflow(resp.StatusCode, errBytes) {
			return nil, 0, 0, contextbudget.ErrProvider
		}
		return nil, 0, 0, fmt.Errorf("Responses HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBytes)))
	}

	var (
		outCalls             []toolCall
		promptTok, cachedTok int
		completed            bool
	)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	eventName := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(line[6:])
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(line[5:])
		if dataStr == "" || dataStr == "[DONE]" {
			continue
		}
		if strings.Contains(dataStr, `"usage`) {
			ledger.observe([]byte(dataStr))
		}
		if strings.EqualFold(eventName, "error") {
			return nil, promptTok, cachedTok, fmt.Errorf("Responses 流返回错误帧: %s", sseErrorText(dataStr))
		}
		var ev struct {
			Type  string          `json:"type"`
			Error json.RawMessage `json:"error"`
			Delta string          `json:"delta"`
			Item  *struct {
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"item"`
			Response *struct {
				Status            string          `json:"status"`
				Error             json.RawMessage `json:"error"`
				IncompleteDetails *struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
				Usage *struct {
					InputTokens        int `json:"input_tokens"`
					InputTokensDetails struct {
						CachedTokens int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
				} `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(dataStr), &ev) != nil {
			continue
		}
		if errText := sseErrorValue(ev.Error); errText != "" {
			return nil, promptTok, cachedTok, fmt.Errorf("Responses 流返回错误帧: %s", errText)
		}
		switch ev.Type {
		case "error", "response.failed":
			msg := sseErrorValue(ev.Error)
			if msg == "" && ev.Response != nil {
				msg = sseErrorValue(ev.Response.Error)
			}
			if msg == "" {
				msg = strings.TrimSpace(dataStr)
			}
			return nil, promptTok, cachedTok, fmt.Errorf("Responses 流返回错误帧: %s", msg)
		case "response.incomplete":
			reason := ""
			if ev.Response != nil {
				if ev.Response.IncompleteDetails != nil {
					reason = strings.TrimSpace(ev.Response.IncompleteDetails.Reason)
				}
				if reason == "" {
					reason = sseErrorValue(ev.Response.Error)
				}
			}
			if reason == "" {
				reason = "unknown"
			}
			return nil, promptTok, cachedTok, fmt.Errorf("Responses 流未完整结束（response.incomplete）: %s", reason)
		case "response.output_text.delta":
			if ev.Delta != "" {
				onDelta(ev.Delta)
			}
		case "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" && ev.Item.Name != "" {
				outCalls = append(outCalls, toolCall{
					ID:   ev.Item.CallID,
					Type: "function",
					Function: toolFunction{
						Name:      ev.Item.Name,
						Arguments: ev.Item.Arguments,
					},
				})
			}
		case "response.completed":
			if ev.Response != nil && ev.Response.Status != "" && !strings.EqualFold(ev.Response.Status, "completed") {
				return nil, promptTok, cachedTok, fmt.Errorf("Responses 流未正常完成：status=%s", ev.Response.Status)
			}
			completed = true
			if ev.Response != nil && ev.Response.Usage != nil {
				promptTok = ev.Response.Usage.InputTokens
				cachedTok = ev.Response.Usage.InputTokensDetails.CachedTokens
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, promptTok, cachedTok, err
	}
	if !completed {
		return nil, promptTok, cachedTok, fmt.Errorf("Responses 流意外结束：未收到 response.completed（连接提前关闭）")
	}
	for _, tc := range outCalls {
		if tc.ID != "" {
			reserveExplicitWireCallID(ctx, tc.ID)
		}
	}
	for i := range outCalls {
		resolved := resolveTurnCallID(ctx, outCalls[i].ID, "resp_call", i+1)
		outCalls[i].ID = resolved.wireID
		outCalls[i].idempotencyKey = resolved.idempotencyKey
		outCalls[i].explicitID = resolved.explicit
	}
	return outCalls, promptTok, cachedTok, nil
}

func sseErrorValue(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if msg := strings.TrimSpace(obj.Message); msg != "" {
			return msg
		}
		if obj.Type != "" {
			return obj.Type
		}
	}
	return trimmed
}

func sseErrorText(data string) string {
	var payload struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal([]byte(data), &payload) == nil {
		if msg := sseErrorValue(payload.Error); msg != "" {
			return msg
		}
		if strings.TrimSpace(payload.Message) != "" {
			return strings.TrimSpace(payload.Message)
		}
	}
	return strings.TrimSpace(data)
}

func isToolUnsupportedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "http 400") && (strings.Contains(msg, "tool") || strings.Contains(msg, "function"))
}

// applyPresetPostEntries places SillyTavern Post-History (`after chatHistory`) entries in exact order
// while preserving multi-turn Agent & Gemini `/v1beta` protocol safety (last message stays `user` so
// `assistant` prefill pairs sit immediately before the newest user message without triggering HTTP 400).
func applyPresetPostEntries(
	msgs []chatMsg,
	dynamicContextBlock *string,
	activePreset *store.SavedPreset,
	sessionID string,
	macroEnv *macros.Env,
	evalCtx *lorevm.EvalContext,
	enableZhuyin bool,
) []chatMsg {
	if activePreset == nil || len(activePreset.Entries) == 0 {
		return msgs
	}
	postEntries := card.EnabledPostEntries(activePreset.Entries)
	if len(postEntries) == 0 {
		return msgs
	}

	var prefillMsgs []chatMsg
	var systemTailBlocks []string

	for _, entry := range postEntries {
		entryEnv := *macroEnv
		entryEnv.RNG = macros.DeterministicRNG(sessionID, activePreset.Name, entry.Identifier)
		txt := entry.Content
		if lorevm.HasEJS(txt) && evalCtx != nil {
			txt = evalCtx.Eval(txt)
		}
		txt = strings.TrimSpace(macros.SubstituteParams(txt, &entryEnv))
		if txt == "" {
			continue
		}
		if entry.Role == "user" || entry.Role == "assistant" {
			enc := txt
			if enableZhuyin {
				enc = gateway.EncodeNaturalText(enc)
			}
			prefillMsgs = append(prefillMsgs, chatMsg{Role: entry.Role, Content: enc})
		} else {
			systemTailBlocks = append(systemTailBlocks, txt)
		}
	}

	if len(systemTailBlocks) > 0 {
		tailDirective := "<preset_post_history_directives>\n" +
			"[Agent 协同提示：若当前回合需调用检索或变量工具请先正常发起调用；输出最终正文时遵循以下后置指令]\n\n" +
			strings.Join(systemTailBlocks, "\n\n") +
			"\n</preset_post_history_directives>"
		if dynamicContextBlock != nil {
			if strings.TrimSpace(*dynamicContextBlock) != "" {
				*dynamicContextBlock = strings.TrimSpace(*dynamicContextBlock) + "\n\n" + tailDirective
			} else {
				*dynamicContextBlock = tailDirective
			}
		}
		encDirective := tailDirective
		if enableZhuyin {
			encDirective = gateway.EncodeNaturalText(encDirective)
		}
		prefillMsgs = append(prefillMsgs, chatMsg{Role: "system", Content: encDirective, budgetTail: true})
	}

	if len(prefillMsgs) == 0 {
		return msgs
	}

	// Insert immediately before the newest `user` message so `assistant` prefill pairs sit right next to generation
	// while keeping the final turn `role == "user"` (100% compatible with Gemini `/v1beta`, OpenAI, and Pi RPC).
	if len(msgs) >= 2 && msgs[len(msgs)-1].Role == "user" {
		lastUser := msgs[len(msgs)-1]
		out := make([]chatMsg, 0, len(msgs)+len(prefillMsgs))
		out = append(out, msgs[:len(msgs)-1]...)
		out = append(out, prefillMsgs...)
		out = append(out, lastUser)
		return out
	}
	return append(msgs, prefillMsgs...)
}
