package pirpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/meter"
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

// HistoryMsg matches Pi's AgentMessage wire format for user/assistant history injection.
type HistoryMsg struct {
	Role      string `json:"role"`
	Content   any    `json:"content"`
	Timestamp int64  `json:"timestamp"`
	// Required fields on AssistantMessage so Pi provider adapters accept replayed history cleanly
	API        string         `json:"api,omitempty"`
	Provider   string         `json:"provider,omitempty"`
	Model      string         `json:"model,omitempty"`
	StopReason string         `json:"stopReason,omitempty"`
	Usage      map[string]any `json:"usage,omitempty"`
	// Tool-result message fields (role="toolResult") for replayed preset/tool history.
	ToolCallID string `json:"toolCallId,omitempty"`
	ToolName   string `json:"toolName,omitempty"`
	IsError    bool   `json:"isError,omitempty"`
}

// ProviderParams carries the tavern preset/settings sampling controls that
// must reach the actual upstream request made by an isolated Pi runtime.
// Pointers preserve whether a field was explicitly configured.
type ProviderParams struct {
	ReasoningEffort  string         `json:"reasoningEffort,omitempty"`
	ThinkingConfig   map[string]any `json:"thinkingConfig,omitempty"`
	Temperature      *float64       `json:"temperature,omitempty"`
	TopP             *float64       `json:"top_p,omitempty"`
	TopK             *int           `json:"top_k,omitempty"`
	FrequencyPenalty *float64       `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64       `json:"presence_penalty,omitempty"`
	MaxTokens        *int           `json:"max_tokens,omitempty"`
	Stop             []string       `json:"stop,omitempty"`
	Seed             *int64         `json:"seed,omitempty"`
}

// ImageContent matches `@earendil-works/pi-ai` ImageContent wire format for multimodal prompts & history.
type ImageContent struct {
	Type     string `json:"type"`     // always "image"
	Data     string `json:"data"`     // raw base64 payload (no data:...;base64, prefix)
	MimeType string `json:"mimeType"` // e.g. "image/png", "image/jpeg", "image/webp"
}

func NewUserHistoryMsg(text string, tsMillis int64) HistoryMsg {
	return NewUserHistoryMsgWithImages(text, nil, tsMillis)
}

func NewUserHistoryMsgWithImages(text string, images []ImageContent, tsMillis int64) HistoryMsg {
	if tsMillis <= 0 {
		tsMillis = time.Now().UnixMilli()
	}
	if len(images) == 0 {
		return HistoryMsg{
			Role:      "user",
			Content:   text,
			Timestamp: tsMillis,
		}
	}
	parts := make([]map[string]any, 0, 1+len(images))
	if strings.TrimSpace(text) != "" {
		parts = append(parts, map[string]any{"type": "text", "text": text})
	} else {
		parts = append(parts, map[string]any{"type": "text", "text": "（请查看附带图片）"})
	}
	for _, im := range images {
		if strings.TrimSpace(im.Data) == "" {
			continue
		}
		mt := strings.TrimSpace(im.MimeType)
		if mt == "" {
			mt = "image/png"
		}
		parts = append(parts, map[string]any{
			"type":     "image",
			"data":     im.Data,
			"mimeType": mt,
		})
	}
	return HistoryMsg{
		Role:      "user",
		Content:   parts,
		Timestamp: tsMillis,
	}
}

func historyAssistantUsage() map[string]any {
	return map[string]any{
		"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "totalTokens": 0,
		"cost": map[string]any{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "total": 0},
	}
}

func NewAssistantHistoryMsg(text string, tsMillis int64) HistoryMsg {
	if tsMillis <= 0 {
		tsMillis = time.Now().UnixMilli()
	}
	return HistoryMsg{
		Role:       "assistant",
		Content:    []map[string]any{{"type": "text", "text": text}},
		API:        "openai-completions",
		Provider:   "tavern",
		Model:      "history",
		StopReason: "stop",
		Timestamp:  tsMillis,
		Usage:      historyAssistantUsage(),
	}
}

// HistoryToolCall is one assistant tool invocation replayed from preset message
// injections. Arguments stays a decoded JSON value so Pi serializes the same
// OpenAI tool call arguments as the direct kernel.
type HistoryToolCall struct {
	ID        string
	Name      string
	Arguments any
}

func NewAssistantHistoryToolCallsMsg(calls []HistoryToolCall, tsMillis int64) HistoryMsg {
	if tsMillis <= 0 {
		tsMillis = time.Now().UnixMilli()
	}
	blocks := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		args := call.Arguments
		if args == nil {
			args = map[string]any{}
		}
		blocks = append(blocks, map[string]any{
			"type":      "toolCall",
			"id":        call.ID,
			"name":      call.Name,
			"arguments": args,
		})
	}
	return HistoryMsg{
		Role:       "assistant",
		Content:    blocks,
		API:        "openai-completions",
		Provider:   "tavern",
		Model:      "history",
		StopReason: "toolUse",
		Timestamp:  tsMillis,
		Usage:      historyAssistantUsage(),
	}
}

func NewToolResultHistoryMsg(callID, toolName, text string, isError bool, tsMillis int64) HistoryMsg {
	if tsMillis <= 0 {
		tsMillis = time.Now().UnixMilli()
	}
	return HistoryMsg{
		Role:       "toolResult",
		Content:    []map[string]any{{"type": "text", "text": text}},
		Timestamp:  tsMillis,
		ToolCallID: callID,
		ToolName:   toolName,
		IsError:    isError,
	}
}

type TurnContext struct {
	DefaultReplyLimit  int    `json:"defaultReplyLimit,omitempty"`
	BudgetTurn         uint64 `json:"budgetTurn,omitempty"`
	window             int
	Active             bool            `json:"active"`
	SystemPrompt       string          `json:"systemPrompt"`
	HistoryMessages    []HistoryMsg    `json:"historyMessages"`
	TailContext        string          `json:"tailContext"`
	HasCardLore        bool            `json:"hasCardLore"`
	HasMVU             bool            `json:"hasMVU"`
	HasRecall          bool            `json:"hasRecall"`
	HasPresetTools     bool            `json:"hasPresetTools"`
	ProviderParams     *ProviderParams `json:"providerParams,omitempty"`
	SingleBatchInput   int             `json:"singleBatchInput,omitempty"`
	StrictView         bool            `json:"strictView,omitempty"`
	ViewID             string          `json:"viewId,omitempty"`
	StrictAllowedTools []string        `json:"strictAllowedTools,omitempty"`
	DisabledTools      []string        `json:"disabledTools,omitempty"`
	PromptCacheKey     string          `json:"promptCacheKey,omitempty"`
	TurnAPI            string          `json:"turnAPI,omitempty"`
	ModelMaxTokens     int             `json:"modelMaxTokens,omitempty"`
	ModelCompat        map[string]any  `json:"modelCompat,omitempty"`
}

type ToolHandlers struct {
	OnCardLore      func(query string) (string, error)
	OnUpdateVars    func(updates map[string]any) (string, error)
	OnRecallHistory func(startFloor, endFloor int, query string) (string, error)
	OnMemoryStore   func(action, query, category, content string, id int64) (string, error)
	OnPresetTool    func(name string, args map[string]any) (string, error)

	// Call-id aware variants used by the real RPC bridge. Legacy fields above
	// remain for older callers/tests.
	OnCardLoreCall        func(callID, query string) (string, error)
	OnUpdateVarsCall      func(callID string, updates map[string]any) (string, error)
	OnRecallHistoryCall   func(callID string, startFloor, endFloor int, query string) (string, error)
	OnMemoryStoreCall     func(callID, action, query, category, content string, id int64, importance int, confidence float64) (string, error)
	OnPresetToolCall      func(callID, name string, args map[string]any) (string, error)
	OnWorkspaceListCall   func(callID string, req workspace.ListRequest) (string, error)
	OnWorkspaceReadCall   func(callID string, req workspace.ReadRequest) (string, error)
	OnWorkspaceSearchCall func(callID string, req workspace.SearchRequest) (string, error)
}

type ModelInfo struct {
	ID                 string   `json:"id"`            // "pt-rt-<routeId>/<modelId>" or "<provider>/<modelId>"
	Provider           string   `json:"provider"`      // e.g. "pt-rt-<routeId>", "ayori基米", "one"
	ModelID            string   `json:"modelId"`       // raw opaque model ID
	Name               string   `json:"name"`          // display label
	ContextWindow      int      `json:"contextWindow"` // declared context window
	MaxOutput          int      `json:"maxOutput,omitempty"`
	Reasoning          bool     `json:"reasoning"`
	Input              []string `json:"input,omitempty"`
	Source             string   `json:"source,omitempty"`             // "route" | "pi" | "profile"
	RouteID            string   `json:"routeId,omitempty"`            // P1/P2 stable route identity when mapped from a route
	RouteName          string   `json:"routeName,omitempty"`          // P2 route displayName
	RouteKind          string   `json:"routeKind,omitempty"`          // "native" | "custom"
	API                string   `json:"api,omitempty"`                // P1/P2 canonical protocol identifier
	CredentialStatus   string   `json:"credentialStatus,omitempty"`   // "not_required"|"missing"|"configured"|"revoked"
	CatalogVisible     bool     `json:"catalogVisible"`               // P2: visible in catalog without probing/inference
	CredentialReady    bool     `json:"credentialReady"`              // P2: credential configured (or not_required when allowed)
	Selectable         bool     `json:"selectable"`                   // P2: selectable & invocable in current runtime mode
	UnselectableReason string   `json:"unselectableReason,omitempty"` // P2: machine-readable reason when !selectable
	Active             bool     `json:"active,omitempty"`             // P2: matches activeSelection (routeId, modelId)
}

type RuntimeCapabilities struct {
	Extensions      int      `json:"extensions"`
	Skills          int      `json:"skills"`
	PromptTemplates int      `json:"promptTemplates"`
	MCPConfigured   bool     `json:"mcpConfigured"`
	BridgeTools     []string `json:"bridgeTools"`
	Error           string   `json:"error,omitempty"`
}

type Status struct {
	Available    bool                 `json:"available"`
	Running      bool                 `json:"running"`
	AgentDir     string               `json:"agentDir"`
	Launcher     string               `json:"launcher"`
	Source       string               `json:"source,omitempty"`
	Version      string               `json:"version,omitempty"`
	NodeVersion  string               `json:"nodeVersion,omitempty"`
	ActiveModel  string               `json:"activeModel,omitempty"`
	Capabilities *RuntimeCapabilities `json:"capabilities,omitempty"`
	ErrorMessage string               `json:"error,omitempty"`
}

const (
	MeterStageStart  = "start"
	MeterStageUpdate = "update"
	MeterStageEnd    = "end"
)

type PreSendBudgetInfo struct {
	Turn        uint64
	Attempt     int
	Bytes       int
	Reply       int
	Tools       bool
	SingleBatch bool
	IsRetry     bool
	Estimate    contextbudget.Estimate
}

type StreamCallbacks struct {
	// ReserveBatch is required only for single-batch archives. It atomically
	// reserves quota after the final payload checks. Do not reenter Client:
	// the turn remains read-locked until the metering handoff is complete.
	ReserveBatch func() error
	// PreSendBudget is an optional test/w9eval-only pre-send reservation hook
	// invoked by handleBudget before approving each outbound provider request.
	PreSendBudget   func(PreSendBudgetInfo) error
	OnTextDelta     func(delta string)
	OnThinkingDelta func(delta string)
	OnToolStart     func(callID, name string, args map[string]any)
	OnToolEnd       func(callID, name, resultText string, isErr bool)
	// OnBeforeRequest runs before Pi dispatches a provider request in strict
	// view so the host can re-verify the world anchor mid-turn.
	OnBeforeRequest func() error
	// OnBeforeTool runs after the bridge's existing resource approval checks
	// pass and before Pi executes any tool. It is invoked without holding client
	// mutexes. Returning an error blocks execution with a sanitized reason;
	// nil keeps the legacy approval behavior.
	OnBeforeTool func(callID, name string, args map[string]any) error
	// OnUsage is the legacy per-request summary callback; it fires once when a
	// request's assistant message ends with a positive prompt or output count.
	OnUsage func(promptTokens, cachedTokens, completionTokens int)
	// OnMeter reports protocol usage for every real assistant provider request:
	// exactly one start, zero or more updates, and one end. The start is emitted
	// at the budget gate when the turn uses context budgeting, otherwise on
	// message_start. Counters left nil are unknown (failed or interrupted
	// requests), never fabricated zeros.
	OnMeter func(stage string, u meter.Usage)
	// OnExtensionUIRequest receives extension UI requests. For dialog methods
	// (select/confirm/input/editor) the returned response is sent exactly once;
	// ok=false or a nil callback cancels the dialog. Fire-and-forget notifications
	// ignore the response. It is invoked off the protocol read loop, so it may
	// block waiting for a user answer or context cancellation.
	OnExtensionUIRequest func(req ExtensionUIRequest) (resp ExtensionUIResponse, ok bool)
	// OnReset tells the host that Pi started an automatic retry and any
	// uncommitted preview should be discarded back to the last committed
	// assistant step before the retry's events arrive.
	OnReset func()
	// OnRollback tells the host that the latest assistant message ended as an
	// error/truncation (or was an unrelated success after an ordinary error)
	// and its streamed preview must be discarded back to the last committed step.
	OnRollback func()
	// OnCommitted tells the host that a successful assistant message was
	// accepted, so the current preview becomes the new committed checkpoint.
	OnCommitted func()
	// OnCompatNotes reports sanitized protocol parameter compatibility notes
	// (omitted, remapped, or clamped preset parameters for the actual turn API).
	OnCompatNotes func(notes []ParamCompatNote)
}

const (
	ExtensionUIMethodSelect  = "select"
	ExtensionUIMethodConfirm = "confirm"
	ExtensionUIMethodInput   = "input"
	ExtensionUIMethodEditor  = "editor"
)

type ExtensionUIRequest struct {
	ID              string   `json:"id"`
	Method          string   `json:"method"`
	Title           string   `json:"title,omitempty"`
	Message         string   `json:"message,omitempty"`
	Options         []string `json:"options,omitempty"`
	Placeholder     string   `json:"placeholder,omitempty"`
	Prefill         string   `json:"prefill,omitempty"`
	Timeout         int      `json:"timeout,omitempty"`
	NotifyType      string   `json:"notifyType,omitempty"`
	StatusKey       string   `json:"statusKey,omitempty"`
	StatusText      string   `json:"statusText,omitempty"`
	WidgetKey       string   `json:"widgetKey,omitempty"`
	WidgetLines     []string `json:"widgetLines,omitempty"`
	WidgetPlacement string   `json:"widgetPlacement,omitempty"`
}

func (r ExtensionUIRequest) IsDialog() bool {
	switch r.Method {
	case ExtensionUIMethodSelect, ExtensionUIMethodConfirm, ExtensionUIMethodInput, ExtensionUIMethodEditor:
		return true
	default:
		return false
	}
}

type ExtensionUIResponse struct {
	// Confirmed is used by confirm dialogs; Value by select/input/editor; Cancelled rejects any dialog.
	Confirmed *bool   `json:"confirmed,omitempty"`
	Value     *string `json:"value,omitempty"`
	Cancelled bool    `json:"cancelled,omitempty"`
}

type TurnRequest struct {
	ContextWindow      int
	OnEstimate         func(contextbudget.Estimate)
	Model              string
	ExpectedAPI        string
	ThinkingLevel      string
	UserMessage        string
	UserImages         []ImageContent
	SystemPrompt       string
	HistoryMessages    []HistoryMsg
	TailContext        string
	HasCardLore        bool
	HasMVU             bool
	HasRecall          bool
	HasPresetTools     bool
	ProviderParams     *ProviderParams
	SingleBatchInput   int
	StrictView         bool     `json:"strictView,omitempty"`
	ViewID             string   `json:"viewId,omitempty"`
	StrictAllowedTools []string `json:"strictAllowedTools,omitempty"`
	DisabledTools      []string `json:"disabledTools,omitempty"`
	PromptCacheKey     string   `json:"promptCacheKey,omitempty"`
	CardID             string
	CardVersion        string
	SessionID          string
	ResourceApproval   *ResourceApproval
	Handlers           ToolHandlers
	Callbacks          StreamCallbacks
}

type TurnResult struct {
	FinalText        string
	ThinkingText     string
	PromptTokens     int
	CachedTokens     int
	CompletionTokens int
	ActiveModel      string
	TurnAPI          string
	ThinkingLevel    string
	ModelMeta        TurnModelMeta
	CompatNotes      []ParamCompatNote
	// Handled is true when Pi accepted the prompt as a synchronous command
	// (response disposition "handled"). No agent run will settle afterwards.
	Handled bool
}

type cachedStatusMeta struct {
	valid        bool
	policy       SourcePolicy
	envKey       string
	source       PiSource
	agentDir     string
	capabilities *RuntimeCapabilities
	updatedAt    time.Time
}

type Client struct {
	dataDir string
	extPath string

	bridgeSrv   *http.Server
	bridgeURL   string
	bridgeToken string

	// Legacy single-slot fields retained for white-box unit tests that construct
	// &Client{...} directly and call dispatchLine/handleExtensionUIRequest or
	// hit the bridge with c.bridgeToken. Production turns run on pooled workers.
	turnMu         sync.RWMutex
	activeTurn     TurnContext
	activeApproval *ResourceApproval
	activeTools    ToolHandlers
	streamActive   bool
	streamCB       StreamCallbacks
	streamState    *runStreamState
	settledCh      chan struct{}
	turnGen        uint64
	uiPending      map[string]uint64

	policyMu     sync.RWMutex
	sourcePolicy SourcePolicy

	// Cached runtime metadata and non-blocking status snapshot.
	statusMu          sync.RWMutex
	statusMeta        cachedStatusMeta
	cachedActiveModel string
	lastErr           string

	// Per-worker loopback HTTP bridge routing table.
	bridgeMu       sync.RWMutex
	workersByToken map[string]*rpcWorker

	// Bounded worker pool state (short in-memory lock only; never held during I/O).
	poolMu         sync.Mutex
	maxWorkers     int
	idleTimeout    time.Duration
	workers        []*rpcWorker
	inFlightSpawns int
	waiters        []chan struct{}
	policyEpoch    uint64
	closed         bool
	workerSeq      atomic.Int64
	spawnWG        sync.WaitGroup
	procWG         sync.WaitGroup

	// Legacy process/pending fields for white-box tests.
	procMu      sync.Mutex
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	pendingMu   sync.Mutex
	pendingResp map[string]chan rpcResponse
}

func (c *Client) legacyRef() rpcBridgeRef {
	return rpcBridgeRef{
		turnMu:         &c.turnMu,
		activeTurn:     &c.activeTurn,
		activeApproval: &c.activeApproval,
		activeTools:    &c.activeTools,
		streamActive:   &c.streamActive,
		streamCB:       &c.streamCB,
		streamState:    &c.streamState,
		settledCh:      &c.settledCh,
		turnGen:        &c.turnGen,
		uiPending:      &c.uiPending,
		procMu:         &c.procMu,
		stdin:          &c.stdin,
		pendingMu:      &c.pendingMu,
		pendingResp:    &c.pendingResp,
	}
}

type rpcResponse struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type streamMeter struct {
	mu          sync.Mutex
	open        bool
	ended       bool
	accumulated meter.Usage
	lastUpdate  meter.Usage
}

func cloneUsage(u meter.Usage) meter.Usage {
	var out meter.Usage
	out.Merge(u)
	return out
}

func hasUsage(u meter.Usage) bool {
	return u.Input != nil || u.Read != nil || u.Write != nil || u.Output != nil
}

func usageCountEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameUsage(a, b meter.Usage) bool {
	return usageCountEqual(a.Input, b.Input) && usageCountEqual(a.Read, b.Read) &&
		usageCountEqual(a.Write, b.Write) && usageCountEqual(a.Output, b.Output)
}

func (m *streamMeter) start(cb StreamCallbacks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.open {
		return
	}
	m.open = true
	m.ended = false
	if cb.OnMeter != nil {
		cb.OnMeter(MeterStageStart, meter.Usage{})
		if hasUsage(m.accumulated) && !sameUsage(m.accumulated, m.lastUpdate) {
			m.lastUpdate = cloneUsage(m.accumulated)
			cb.OnMeter(MeterStageUpdate, cloneUsage(m.accumulated))
		}
	}
}

func (m *streamMeter) update(cb StreamCallbacks, u meter.Usage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.open {
		if m.ended {
			return
		}
		// message_update overtook the budget gate/message_start; hold it until
		// the authoritative start emits so ordering and totals stay intact.
		m.accumulated.Merge(u)
		return
	}
	m.accumulated.Merge(u)
	if sameUsage(m.accumulated, m.lastUpdate) {
		return
	}
	m.lastUpdate = cloneUsage(m.accumulated)
	if cb.OnMeter != nil {
		cb.OnMeter(MeterStageUpdate, cloneUsage(m.accumulated))
	}
}

func (m *streamMeter) finish(cb StreamCallbacks, u *meter.Usage, allowOrphanStart bool) (bool, meter.Usage) {
	return m.finishAuthoritative(cb, u, false, false, allowOrphanStart)
}

func (m *streamMeter) finishAuthoritative(cb StreamCallbacks, u *meter.Usage, clearZeroInput, clearZeroOutput, allowOrphanStart bool) (bool, meter.Usage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.open {
		if m.ended || !allowOrphanStart {
			return false, meter.Usage{}
		}
		m.open = true
		m.ended = false
		if cb.OnMeter != nil {
			cb.OnMeter(MeterStageStart, meter.Usage{})
		}
	}
	if clearZeroInput && m.accumulated.Input != nil && *m.accumulated.Input == 0 {
		m.accumulated.Input = nil
	}
	if clearZeroOutput && m.accumulated.Output != nil && *m.accumulated.Output == 0 {
		m.accumulated.Output = nil
	}
	if m.accumulated.Input == nil && m.accumulated.Output == nil &&
		(m.accumulated.Read == nil || *m.accumulated.Read == 0) &&
		(m.accumulated.Write == nil || *m.accumulated.Write == 0) {
		m.accumulated = meter.Usage{}
	}
	if u != nil {
		m.accumulated.Merge(*u)
	}
	final := cloneUsage(m.accumulated)
	m.open = false
	m.ended = true
	m.accumulated = meter.Usage{}
	m.lastUpdate = meter.Usage{}
	if cb.OnMeter != nil {
		cb.OnMeter(MeterStageEnd, cloneUsage(final))
	}
	return true, final
}

func usageCountOrZero(p *int64) int {
	if p == nil {
		return 0
	}
	return int(*p)
}

func decodePiUsage(raw json.RawMessage) (meter.Usage, bool) {
	if len(raw) == 0 {
		return meter.Usage{}, false
	}
	return meter.Decode("pi", raw)
}

// normalizePiEndUsage converts Pi's zero-defaulted missing fields back to unknown (nil)
// when the completed assistant message proves that a zero counter is a provider-adapter
// placeholder rather than a legitimate explicit zero:
//   - output == 0 despite non-empty assistant text, thinking, or tool calls -> Output = nil
//   - input == 0 despite a non-empty outbound prompt -> Input = nil
//   - all-zero default envelope with no known input/output -> completely unknown (ok=false)
//
// Note: Pi's AssistantMessage.usage wire format always emits numeric cacheRead=0 and
// cacheWrite=0 without upstream field-presence provenance; general metering keeps
// those decoded values for existing protocol compatibility, while conservative cost
// settlement (e.g. W9-5 ObservePiMeter) must treat Pi cacheRead==0 / cacheWrite==0
// as unknown because adapter zero-fill cannot be distinguished from explicit zero.
func normalizePiEndUsage(u meter.Usage, hasOutputContent, hasInputPayload bool) (meter.Usage, bool) {
	if hasOutputContent && u.Output != nil && *u.Output == 0 {
		u.Output = nil
	}
	if hasInputPayload && u.Input != nil && *u.Input == 0 {
		u.Input = nil
	}
	if u.Input == nil && u.Output == nil &&
		(u.Read == nil || *u.Read == 0) &&
		(u.Write == nil || *u.Write == 0) {
		return meter.Usage{}, false
	}
	return u, hasUsage(u)
}

type runStreamState struct {
	estimates           []contextbudget.Estimate
	started, overBudget bool
	mu                  sync.Mutex
	meter               streamMeter
	currentMsgText      strings.Builder
	finalAssistant      string
	thinkingBuf         strings.Builder
	promptTokens        int
	cachedTokens        int
	completionTokens    int
	errMsg              string
	recoveryArmed       bool
	recoveryReady       bool
	singleBatchConsumed bool
	budgetAttempts      int
	pendingRetry        bool
	preSendErr          error
	compatNotes         []ParamCompatNote
}

func NewClient(dataDir string) (*Client, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	extPath := filepath.Join(dataDir, "tavern-rpc-bridge.ts")
	if err := os.WriteFile(extPath, []byte(BridgeExtensionTS), 0o644); err != nil {
		return nil, fmt.Errorf("write tavern-rpc-bridge.ts: %w", err)
	}

	// The desktop constructs the bridge before opening its window. Resolve
	// and validate the selected runtime only on use, after policy is set.
	c := &Client{
		dataDir:        dataDir,
		extPath:        extPath,
		sourcePolicy:   DefaultSourcePolicy(),
		bridgeToken:    newRandomToken(),
		workersByToken: make(map[string]*rpcWorker),
		maxWorkers:     defaultMaxWorkers,
		idleTimeout:    defaultIdleTimeout,
		pendingResp:    make(map[string]chan rpcResponse),
	}
	if err := c.startBridgeHTTP(); err != nil {
		return nil, err
	}
	return c, nil
}

// DataDir returns the isolated Tavern data directory configured on this client.
func (c *Client) DataDir() string {
	if c == nil {
		return ""
	}
	return c.dataDir
}

func resolvePiAgentDir(dataDir string, source PiSource) string {
	// A bundled runtime is always isolated under the tavern data directory and
	// never inherits an ambient PI_CODING_AGENT_DIR from the user's personal Pi.
	if source.Kind == "bundled" || strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)) != "" {
		return filepath.Join(dataDir, "pi")
	}
	if env := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); env != "" {
		return env
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		return filepath.Join(home, ".pi", "agent")
	}
	return ""
}

// DiscoverPiCommand finds the selected Pi launcher without spawning an extra
// cmd.exe console window on Windows. Bundled runtime selection is explicit via
// PI_TAVERN_PI_RUNTIME and never falls back to personal Pi on validation error.
func DiscoverPiCommand() (bin string, baseArgs []string, display string, err error) {
	src, err := ResolvePiSource()
	if err != nil {
		return "", nil, "", err
	}
	return src.Bin, src.BaseArgs, src.Display, nil
}

func (c *Client) lookupBridgeTarget(authHeader string) (rpcBridgeRef, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return rpcBridgeRef{}, false
	}
	tok := authHeader[len(prefix):]
	if tok == "" {
		return rpcBridgeRef{}, false
	}
	c.bridgeMu.RLock()
	w := c.workersByToken[tok]
	c.bridgeMu.RUnlock()
	if w != nil {
		return w.ref(), true
	}
	if c.bridgeToken != "" && tok == c.bridgeToken {
		return c.legacyRef(), true
	}
	return rpcBridgeRef{}, false
}

func (c *Client) startBridgeHTTP() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen bridge loopback: %w", err)
	}
	c.bridgeURL = "http://" + ln.Addr().String()

	mux := http.NewServeMux()
	authWrap := func(next func(rpcBridgeRef, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			target, ok := c.lookupBridgeTarget(r.Header.Get("Authorization"))
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			next(target, w, r)
		}
	}

	mux.HandleFunc("/turn-context", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleTurnContext(w, r)
	}))
	// Only byte counts cross this gate, never the provider payload itself.
	mux.HandleFunc("/budget", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleBudget(w, r)
	}))
	// Strict-view anchor re-verification before every provider request.
	mux.HandleFunc("/strict-verify", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleStrictVerify(w, r)
	}))
	// Sanitized protocol parameter compatibility notes reported by the bridge.
	mux.HandleFunc("/compat-notes", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleCompatNotes(w, r)
	}))
	// Sanitized pre-send parameter conflict rejection reported by the bridge.
	mux.HandleFunc("/pre-send-reject", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handlePreSendReject(w, r)
	}))

	// Pre-execution approval gate for every Pi tool call (native MCP, skills,
	// host tools and proxy tools). Revocation is sticky for the turn snapshot.
	mux.HandleFunc("/tool/approval", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolApproval(w, r)
	}))
	mux.HandleFunc("/tool/card_lore", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolCardLore(w, r)
	}))
	mux.HandleFunc("/tool/update_vars", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolUpdateVars(w, r)
	}))
	mux.HandleFunc("/tool/preset_tool", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolPresetTool(w, r)
	}))
	mux.HandleFunc("/tool/recall_history", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolRecallHistory(w, r)
	}))
	mux.HandleFunc("/tool/memory_store", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolMemoryStore(w, r)
	}))

	mux.HandleFunc("/tool/skill_read", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolSkillRead(w, r)
	}))
	mux.HandleFunc("/tool/workspace_list", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolWorkspaceList(w, r)
	}))
	mux.HandleFunc("/tool/workspace_read", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolWorkspaceRead(w, r)
	}))
	mux.HandleFunc("/tool/workspace_search", authWrap(func(t rpcBridgeRef, w http.ResponseWriter, r *http.Request) {
		t.handleToolWorkspaceSearch(w, r)
	}))

	c.bridgeSrv = &http.Server{Handler: mux}
	go func() { _ = c.bridgeSrv.Serve(ln) }()
	return nil
}

func (c *Client) poolLimit() int {
	if c.maxWorkers > 0 {
		return c.maxWorkers
	}
	return defaultMaxWorkers
}

func (c *Client) getIdleTimeout() time.Duration {
	if c.idleTimeout > 0 {
		return c.idleTimeout
	}
	return defaultIdleTimeout
}

func (c *Client) registerWorkerToken(w *rpcWorker) {
	c.bridgeMu.Lock()
	if c.workersByToken == nil {
		c.workersByToken = make(map[string]*rpcWorker)
	}
	c.workersByToken[w.bridgeToken] = w
	c.bridgeMu.Unlock()
}

func (c *Client) unregisterWorkerToken(w *rpcWorker) {
	c.bridgeMu.Lock()
	delete(c.workersByToken, w.bridgeToken)
	c.bridgeMu.Unlock()
}

func (c *Client) removeWorkerFromSliceLocked(target *rpcWorker) bool {
	for i, w := range c.workers {
		if w == target {
			c.workers = append(c.workers[:i], c.workers[i+1:]...)
			return true
		}
	}
	return false
}

func (c *Client) mirrorPrimaryCmdLocked() {
	var primary *exec.Cmd
	var primaryStdin io.WriteCloser
	for i := len(c.workers) - 1; i >= 0; i-- {
		w := c.workers[i]
		if w.isAlive() {
			w.procMu.Lock()
			primary = w.cmd
			primaryStdin = w.stdin
			w.procMu.Unlock()
			if primary != nil {
				break
			}
		}
	}
	c.procMu.Lock()
	c.cmd = primary
	c.stdin = primaryStdin
	c.procMu.Unlock()
}

func (c *Client) notifyWaiterLocked() {
	if len(c.waiters) == 0 {
		return
	}
	ch := c.waiters[0]
	c.waiters = c.waiters[1:]
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (c *Client) notifyAllWaitersLocked() {
	for _, ch := range c.waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	c.waiters = nil
}

func (c *Client) removeWaiterLocked(target chan struct{}) bool {
	for i, ch := range c.waiters {
		if ch == target {
			c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
			return true
		}
	}
	return false
}

func stopWorkersConcurrently(workers []*rpcWorker, reason string) {
	if len(workers) == 0 {
		return
	}
	if len(workers) == 1 {
		workers[0].close(reason)
		return
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(worker *rpcWorker) {
			defer wg.Done()
			worker.close(reason)
		}(w)
	}
	wg.Wait()
}

func (c *Client) onWorkerExited(w *rpcWorker, errText string) {
	if errText != "" {
		c.setLastErr(errText)
	}
	c.poolMu.Lock()
	removed := c.removeWorkerFromSliceLocked(w)
	if removed {
		w.stopIdleTimerLocked()
		w.closed = true
		c.notifyWaiterLocked()
		c.mirrorPrimaryCmdLocked()
	}
	c.poolMu.Unlock()
	if removed {
		c.unregisterWorkerToken(w)
	}
}

func (c *Client) evictIdleWorker(w *rpcWorker, idleToken uint64) {
	c.poolMu.Lock()
	if w.busy || w.idleToken != idleToken || !c.removeWorkerFromSliceLocked(w) {
		c.poolMu.Unlock()
		return
	}
	w.stopIdleTimerLocked()
	w.closed = true
	c.notifyWaiterLocked()
	c.mirrorPrimaryCmdLocked()
	c.poolMu.Unlock()

	c.unregisterWorkerToken(w)
	w.close("")
}

func (c *Client) acquireWorker(ctx context.Context, scope ResourceScope, turn *TurnRequest) (*rpcWorker, error) {
	// Perform source resolution, resource loading, and fingerprinting OUTSIDE
	// poolMu so concurrent requests and GetStatus never block on startup I/O.
	// Repeat them on every wake-up: a caller that waited for a pool slot must
	// not reuse or spawn a worker from resources revoked while it was queued.
	for {
		src, err := c.resolveSource()
		if err != nil {
			c.setLastErr(err.Error())
			return nil, err
		}
		agentDir := resolvePiAgentDir(c.dataDir, src)
		now := time.Now()
		resources, _, err := loadRuntimeResourcesForScope(agentDir, scope, now)
		if err != nil {
			c.setLastErr(err.Error())
			return nil, err
		}
		// Check again on every wake-up, before starting any extensions. Never
		// substitute the newly loaded manifest for an approval from another turn.
		if turn != nil {
			if turn.StrictView && (!src.Isolated || len(resources.Extensions) > 0 || resources.MCPConfig != "") {
				return nil, errors.New("严格视角模式运行源或资源已变更")
			}
			if turn.SingleBatchInput > 0 && !src.Isolated {
				return nil, errors.New("单批归档运行源已变更")
			}
			if a := turn.ResourceApproval; a != nil && !turn.StrictView {
				if a.scope != scope || a.agentDir != agentDir {
					return nil, errors.New("runtime resource approval scope mismatch")
				}
				if err := a.Revoked(); err != nil {
					return nil, err
				}
			}
		}
		if scope == (ResourceScope{}) {
			c.updateStatusMeta(src, agentDir, resources, nil)
		}
		fp := runtimeFingerprintForScope(agentDir, src, c.extPath, scope, now)

		c.poolMu.Lock()
		if c.closed {
			c.poolMu.Unlock()
			return nil, errors.New("pi rpc client closed")
		}
		epoch := c.policyEpoch
		var staleToStop []*rpcWorker
		var reusable *rpcWorker

		kept := c.workers[:0]
		for _, w := range c.workers {
			scopeMismatch := w.procFingerprint != fp || w.policyEpoch != epoch || !sameCardScope(w.procScope, scope)
			if !w.busy {
				if !w.isAlive() || scopeMismatch {
					w.stopIdleTimerLocked()
					w.closed = true
					staleToStop = append(staleToStop, w)
					continue
				}
				if reusable == nil {
					reusable = w
				}
			} else if scopeMismatch {
				w.retireAfterTurn = true
			}
			kept = append(kept, w)
		}
		c.workers = kept
		if len(staleToStop) > 0 {
			c.mirrorPrimaryCmdLocked()
		}

		if reusable != nil {
			reusable.busy = true
			reusable.idleToken++
			reusable.stopIdleTimerLocked()
			c.poolMu.Unlock()
			for _, sw := range staleToStop {
				c.unregisterWorkerToken(sw)
			}
			stopWorkersConcurrently(staleToStop, "pi rpc process restarted: runtime resources changed")
			return reusable, nil
		}

		if len(c.workers)+c.inFlightSpawns < c.poolLimit() {
			c.inFlightSpawns++
			c.spawnWG.Add(1)
			c.poolMu.Unlock()
			return func() (*rpcWorker, error) {
				defer c.spawnWG.Done()
				for _, sw := range staleToStop {
					c.unregisterWorkerToken(sw)
				}
				stopWorkersConcurrently(staleToStop, "pi rpc process restarted: runtime resources changed")

				w, spawnErr := c.spawnWorker(ctx, src, agentDir, resources, fp, epoch, scope)
				c.poolMu.Lock()
				c.inFlightSpawns--
				if spawnErr != nil {
					c.notifyWaiterLocked()
					c.poolMu.Unlock()
					c.setLastErr(spawnErr.Error())
					return nil, spawnErr
				}
				if c.closed || c.policyEpoch != epoch {
					c.notifyWaiterLocked()
					c.poolMu.Unlock()
					c.unregisterWorkerToken(w)
					w.close("pi rpc process restarted: runtime source policy changed")
					return nil, errors.New("pi rpc process restarted: runtime source policy changed")
				}
				w.busy = true
				c.workers = append(c.workers, w)
				c.mirrorPrimaryCmdLocked()
				c.poolMu.Unlock()
				c.setLastErr("")
				return w, nil
			}()
		}

		waitCh := make(chan struct{}, 1)
		c.waiters = append(c.waiters, waitCh)
		c.poolMu.Unlock()
		for _, sw := range staleToStop {
			c.unregisterWorkerToken(sw)
		}
		stopWorkersConcurrently(staleToStop, "pi rpc process restarted: runtime resources changed")

		select {
		case <-waitCh:
			// Re-evaluate pool state with fresh fingerprint in case policy/resources changed.
		case <-ctx.Done():
			c.poolMu.Lock()
			removed := c.removeWaiterLocked(waitCh)
			if !removed {
				// Baton-pass if a release already popped and signaled waitCh.
				c.notifyWaiterLocked()
			}
			c.poolMu.Unlock()
			return nil, ctx.Err()
		}
	}
}

func (c *Client) spawnWorker(ctx context.Context, src PiSource, agentDir string, resources RuntimeResources, fingerprint string, epoch uint64, scope ResourceScope) (*rpcWorker, error) {
	if src.Kind == "bundled" {
		if vErr := verifyNodeVersion(ctx, src); vErr != nil {
			return nil, vErr
		}
	}
	w := &rpcWorker{
		id:          fmt.Sprintf("w-%d", c.workerSeq.Add(1)),
		bridgeToken: newRandomToken(),
		policyEpoch: epoch,
		procScope:   scope,
		pendingResp: make(map[string]chan rpcResponse),
		uiPending:   make(map[string]uint64),
		onExit:      c.onWorkerExited,
		procWG:      &c.procWG,
	}
	// Register token before cmd.Start() so the subprocess can call the bridge
	// immediately upon startup.
	c.registerWorkerToken(w)
	if err := w.start(c.dataDir, c.extPath, c.bridgeURL, src, agentDir, resources, fingerprint); err != nil {
		c.unregisterWorkerToken(w)
		return nil, err
	}
	return w, nil
}

func (c *Client) releaseWorker(w *rpcWorker, keep bool) {
	if w == nil {
		return
	}
	c.poolMu.Lock()
	shouldRetire := !keep || !w.isAlive() || w.retireAfterTurn || c.closed || w.policyEpoch != c.policyEpoch
	if shouldRetire {
		removed := c.removeWorkerFromSliceLocked(w)
		w.busy = false
		w.stopIdleTimerLocked()
		w.closed = true
		if removed {
			c.mirrorPrimaryCmdLocked()
		}
		c.notifyWaiterLocked()
		c.poolMu.Unlock()
		if removed {
			c.unregisterWorkerToken(w)
		}
		w.close("")
		return
	}
	// Verify worker is still in the pool (could have been evicted by SetSourcePolicy/Close).
	inPool := false
	for _, cur := range c.workers {
		if cur == w {
			inPool = true
			break
		}
	}
	if !inPool {
		w.busy = false
		w.stopIdleTimerLocked()
		c.poolMu.Unlock()
		w.close("")
		return
	}
	w.busy = false
	w.idleSince = time.Now()
	w.idleToken++
	tok := w.idleToken
	timeout := c.getIdleTimeout()
	w.stopIdleTimerLocked()
	w.idleTimer = time.AfterFunc(timeout, func() {
		c.evictIdleWorker(w, tok)
	})
	c.notifyWaiterLocked()
	c.poolMu.Unlock()
}

// PolicyEpoch returns the current worker retirement policy epoch.
func (c *Client) PolicyEpoch() uint64 {
	if c == nil {
		return 0
	}
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	return c.policyEpoch
}

// RetireAllWorkers immediately terminates all idle Pi workers and marks busy
// workers to retire at the end of their turn, ensuring revoked or rotated
// credentials and updated projections can never be reused by stale processes.
func (c *Client) RetireAllWorkers() {
	if c == nil {
		return
	}
	c.poolMu.Lock()
	c.policyEpoch++
	var idleToStop []*rpcWorker
	kept := c.workers[:0]
	for _, w := range c.workers {
		if w.busy {
			w.retireAfterTurn = true
			kept = append(kept, w)
			continue
		}
		w.stopIdleTimerLocked()
		w.closed = true
		idleToStop = append(idleToStop, w)
	}
	c.workers = kept
	c.notifyAllWaitersLocked()
	c.mirrorPrimaryCmdLocked()
	c.poolMu.Unlock()

	for _, w := range idleToStop {
		c.unregisterWorkerToken(w)
	}
	stopWorkersConcurrently(idleToStop, "route or credential updated")
	c.invalidateStatusMeta()
}

func (c *Client) Close() {
	c.poolMu.Lock()
	c.closed = true
	toStop := append([]*rpcWorker(nil), c.workers...)
	c.workers = nil
	for _, w := range toStop {
		w.stopIdleTimerLocked()
		w.closed = true
	}
	c.notifyAllWaitersLocked()
	c.mirrorPrimaryCmdLocked()
	c.poolMu.Unlock()

	for _, w := range toStop {
		c.unregisterWorkerToken(w)
	}
	stopWorkersConcurrently(toStop, "pi rpc client closed")
	c.spawnWG.Wait()
	c.procWG.Wait()

	c.invalidateStatusMeta()
	if c.bridgeSrv != nil {
		_ = c.bridgeSrv.Close()
	}
}

func (c *Client) resolveSource() (PiSource, error) {
	c.policyMu.RLock()
	policy := c.sourcePolicy
	c.policyMu.RUnlock()
	return ResolvePiSourceWithPolicy(policy)
}

func currentRuntimeEnvKey() string {
	return strings.TrimSpace(os.Getenv(EnvPiRuntimeDir)) + "\x00" +
		strings.TrimSpace(os.Getenv(EnvPiBin)) + "\x00" +
		strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR"))
}

// sameCardScope checks the fields that select card-scoped grants. A worker may
// only be reused for the same card id and version even if a fingerprint ever
// collided, so per-card approvals and bridge routes never cross.
func sameCardScope(a, b ResourceScope) bool {
	return strings.TrimSpace(a.CardID) == strings.TrimSpace(b.CardID) &&
		strings.TrimSpace(a.CardVersion) == strings.TrimSpace(b.CardVersion)
}

func buildCapabilities(res RuntimeResources, rErr error) *RuntimeCapabilities {
	caps := &RuntimeCapabilities{BridgeTools: []string{"card_lore", "update_vars", "recall_history", "memory_store", "workspace_list", "workspace_read", "workspace_search", "preset_tool"}}
	if rErr != nil {
		caps.Error = rErr.Error()
	} else {
		caps.Extensions = len(res.Extensions)
		caps.Skills = len(res.Skills)
		caps.PromptTemplates = len(res.PromptTemplates)
		caps.MCPConfigured = res.MCPConfig != ""
	}
	return caps
}

func (c *Client) updateStatusMeta(src PiSource, agentDir string, res RuntimeResources, rErr error) {
	c.policyMu.RLock()
	policy := c.sourcePolicy
	c.policyMu.RUnlock()
	caps := buildCapabilities(res, rErr)
	c.statusMu.Lock()
	c.statusMeta = cachedStatusMeta{
		valid:        true,
		policy:       policy,
		envKey:       currentRuntimeEnvKey(),
		source:       src,
		agentDir:     agentDir,
		capabilities: caps,
		updatedAt:    time.Now(),
	}
	c.statusMu.Unlock()
}

func (c *Client) invalidateStatusMeta() {
	c.statusMu.Lock()
	c.statusMeta = cachedStatusMeta{}
	c.cachedActiveModel = ""
	c.statusMu.Unlock()
}

func (c *Client) recordActiveModel(model string) {
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	c.statusMu.Lock()
	c.cachedActiveModel = model
	c.statusMu.Unlock()
}

func (c *Client) setLastErr(msg string) {
	c.statusMu.Lock()
	c.lastErr = msg
	c.statusMu.Unlock()
}

// SupportsSingleBatch checks the actual source, including environment overrides.
// Only the isolated runtime lets the host enforce output and retry caps.
func (c *Client) SupportsSingleBatch() bool {
	if c == nil {
		return false
	}
	src, err := c.resolveSource()
	return err == nil && src.Isolated
}

// SetSourcePolicy switches the explicit runtime source. If the policy changes
// while workers are running, all pooled process trees are stopped so the next
// request cannot keep using the previous source.
func (c *Client) SetSourcePolicy(policy SourcePolicy) {
	c.policyMu.Lock()
	prev := c.sourcePolicy
	c.sourcePolicy = policy
	c.policyMu.Unlock()
	if prev == policy {
		return
	}
	c.invalidateStatusMeta()

	c.poolMu.Lock()
	c.policyEpoch++
	toStop := append([]*rpcWorker(nil), c.workers...)
	c.workers = nil
	for _, w := range toStop {
		w.stopIdleTimerLocked()
		w.closed = true
	}
	c.notifyAllWaitersLocked()
	c.mirrorPrimaryCmdLocked()
	c.poolMu.Unlock()

	for _, w := range toStop {
		c.unregisterWorkerToken(w)
	}
	stopWorkersConcurrently(toStop, "pi rpc process restarted: runtime source policy changed")
}

// GetStatus serves runtime availability, capabilities, and running state from
// cached runtime metadata and a non-blocking snapshot of the worker pool. It
// never blocks on subprocess startup, node --version, fingerprinting, or active turns.
func (c *Client) GetStatus(_ context.Context) Status {
	c.policyMu.RLock()
	policy := c.sourcePolicy
	c.policyMu.RUnlock()
	envKey := currentRuntimeEnvKey()

	c.statusMu.RLock()
	meta := c.statusMeta
	activeModel := c.cachedActiveModel
	lastErr := c.lastErr
	c.statusMu.RUnlock()

	var src PiSource
	var agentDir string
	var caps *RuntimeCapabilities

	if meta.valid && meta.policy == policy && meta.envKey == envKey {
		src = meta.source
		agentDir = meta.agentDir
		caps = meta.capabilities
	} else {
		var err error
		src, err = c.resolveSource()
		agentDir = resolvePiAgentDir(c.dataDir, src)
		if err != nil {
			return Status{
				Available:    false,
				AgentDir:     agentDir,
				Source:       src.Kind,
				Version:      src.PiVersion,
				NodeVersion:  src.NodeVersion,
				ErrorMessage: err.Error(),
			}
		}
		res, rErr := loadRuntimeResources(agentDir)
		caps = buildCapabilities(res, rErr)
		c.updateStatusMeta(src, agentDir, res, rErr)
	}

	c.poolMu.Lock()
	running := false
	for _, w := range c.workers {
		if w.isAlive() {
			running = true
			break
		}
	}
	c.poolMu.Unlock()

	st := Status{
		Available:    true,
		Running:      running,
		AgentDir:     agentDir,
		Launcher:     src.Display,
		Source:       src.Kind,
		Version:      src.PiVersion,
		NodeVersion:  src.NodeVersion,
		Capabilities: caps,
	}
	if running && activeModel != "" {
		st.ActiveModel = activeModel
	}
	if lastErr != "" {
		st.ErrorMessage = lastErr
	}
	return st
}

func (c *Client) Abort(ctx context.Context) error {
	c.poolMu.Lock()
	var running []*rpcWorker
	for _, w := range c.workers {
		if w.isAlive() {
			running = append(running, w)
		}
	}
	c.poolMu.Unlock()
	if len(running) == 0 {
		return nil
	}
	var firstErr error
	for _, w := range running {
		resp, err := w.sendCmd(ctx, map[string]any{"type": "abort"})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !resp.Success && resp.Error != "" && firstErr == nil {
			firstErr = fmt.Errorf("pi abort failed: %s", resp.Error)
		}
	}
	return firstErr
}

// Legacy helper methods retained on *Client for white-box unit tests.
func (c *Client) silenceStreamCallbacks(settledCh chan struct{}) {
	c.legacyRef().silenceStreamCallbacks(settledCh)
}

func (c *Client) waitForStreamSettle(settledCh chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-settledCh:
		return true
	case <-timer.C:
		return false
	}
}

func (c *Client) forceSettleStream(settledCh chan struct{}) {
	c.legacyRef().forceSettleStream(settledCh)
}

func (c *Client) handleExtensionUIRequest(req ExtensionUIRequest) {
	c.legacyRef().handleExtensionUIRequest(req)
}

func (c *Client) cancelExtensionUIDialogs(ids []string) {
	c.legacyRef().cancelExtensionUIDialogs(ids)
}

func (c *Client) dispatchLine(raw []byte) {
	c.legacyRef().dispatchLine(raw)
}

func (c *Client) readLoop(stdout io.Reader, cmd *exec.Cmd, stderrBuf *boundedBuffer, done chan struct{}) {
	c.legacyRef().runReadLoop(stdout, cmd, stderrBuf, done, c.bridgeToken, func(errText string) {
		c.procMu.Lock()
		if c.cmd == cmd {
			c.cmd = nil
			c.stdin = nil
			c.turnMu.Lock()
			for id := range c.uiPending {
				delete(c.uiPending, id)
			}
			c.turnMu.Unlock()
		}
		c.procMu.Unlock()
		if errText != "" {
			c.setLastErr(errText)
		}
	})
}

// isUninitializedManagedPiDir reports whether agentDir is the tavern-managed
// <data-dir>/pi directory and neither models.json nor auth.json exists yet.
// In this "missing" cold-start state, spawning Pi with PI_CODING_AGENT_DIR set
// to <data-dir>/pi would cause Pi's AuthStorage to create a 2-byte `{}` auth.json,
// polluting the empty directory into "manual" state before routes are created.
func isUninitializedManagedPiDir(dataDir, agentDir string) bool {
	if strings.TrimSpace(dataDir) == "" || strings.TrimSpace(agentDir) == "" {
		return false
	}
	managedPiDir := filepath.Clean(filepath.Join(dataDir, "pi"))
	if filepath.Clean(agentDir) != managedPiDir {
		return false
	}
	_, mErr := os.Stat(filepath.Join(managedPiDir, "models.json"))
	_, aErr := os.Stat(filepath.Join(managedPiDir, "auth.json"))
	return os.IsNotExist(mErr) && os.IsNotExist(aErr)
}

func (c *Client) listModelsIsolated(ctx context.Context, src PiSource, agentDir string) ([]ModelInfo, string, error) {
	resources, _, err := loadRuntimeResourcesForScope(agentDir, ResourceScope{}, time.Now())
	if err != nil {
		c.setLastErr(err.Error())
		return nil, "", err
	}
	c.updateStatusMeta(src, agentDir, resources, nil)

	c.poolMu.Lock()
	if c.closed {
		c.poolMu.Unlock()
		return nil, "", errors.New("pi rpc client closed")
	}
	epoch := c.policyEpoch
	c.spawnWG.Add(1)
	c.poolMu.Unlock()
	defer c.spawnWG.Done()

	tmpAgentDir, err := os.MkdirTemp("", "pi-tavern-listmodels-*")
	if err != nil {
		c.setLastErr(err.Error())
		return nil, "", err
	}
	defer os.RemoveAll(tmpAgentDir)

	w, err := c.spawnWorker(ctx, src, tmpAgentDir, resources, "", epoch, ResourceScope{})
	if err != nil {
		c.setLastErr(err.Error())
		return nil, "", err
	}
	defer func() {
		c.unregisterWorkerToken(w)
		w.close("read-only catalog query completed")
	}()
	c.setLastErr("")

	models, active, err := w.listModels(ctx, c)
	if err == nil && active != "" {
		c.recordActiveModel(active)
	}
	return models, active, err
}

// ListModels returns the union of all models registered in `pi --mode rpc` AND all profile
// groups stored in `~/.pi/agent/provider-profiles.json` (read-only), formatted as `<provider>/<modelId>`.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, string, error) {
	if src, err := c.resolveSource(); err == nil {
		agentDir := resolvePiAgentDir(c.dataDir, src)
		if isUninitializedManagedPiDir(c.dataDir, agentDir) {
			return c.listModelsIsolated(ctx, src, agentDir)
		}
	}

	w, err := c.acquireWorker(ctx, ResourceScope{}, nil)
	if err != nil {
		return nil, "", err
	}
	defer func() { c.releaseWorker(w, w.isAlive()) }()

	models, active, err := w.listModels(ctx, c)
	if err == nil && active != "" {
		c.recordActiveModel(active)
	}
	return models, active, err
}

func splitProviderModel(spec string) (provider, modelID string) {
	spec = strings.TrimSpace(spec)
	if idx := strings.IndexByte(spec, '/'); idx > 0 && idx < len(spec)-1 {
		return spec[:idx], spec[idx+1:]
	}
	return "", spec
}

func hasSwitchCommand(data json.RawMessage) bool {
	var list struct {
		Commands []struct{ Name, Source string }
	}
	if json.Unmarshal(data, &list) != nil {
		return false
	}
	for _, cmd := range list.Commands {
		if cmd.Name == "switch" && cmd.Source == "extension" {
			return true
		}
	}
	return false
}

// SelectModel activates `<provider>/<modelId>` inside `pi --mode rpc` (running `/switch <provider>`
// first if the group lives in `provider-profiles.json` and isn't registered yet).
func (c *Client) SelectModel(ctx context.Context, spec string) (string, error) {
	w, err := c.acquireWorker(ctx, ResourceScope{}, nil)
	if err != nil {
		return "", err
	}
	defer func() { c.releaseWorker(w, w.isAlive()) }()

	resolved, err := w.selectModel(ctx, c, spec)
	if err == nil && resolved != "" {
		c.recordActiveModel(resolved)
	}
	return resolved, err
}

// validateStrictView fails closed before any session or prompt command. A
// strict (per-view) turn requires the isolated bundled runtime, an explicit
// view id, and a runtime resource manifest without extensions or MCP servers.
func (c *Client) validateStrictView(src PiSource, req TurnRequest, scope ResourceScope) error {
	if !src.Isolated {
		return errors.New("严格视角模式仅支持随包隔离运行时")
	}
	if strings.TrimSpace(req.ViewID) == "" {
		return errors.New("严格视角模式需要非空的视角标识")
	}
	if len(req.HistoryMessages) > 0 {
		return errors.New("严格视角模式拒绝携带未过滤的历史消息")
	}
	agentDir := resolvePiAgentDir(c.dataDir, src)
	res, _, err := loadRuntimeResourcesForScope(agentDir, scope, time.Now())
	if err != nil {
		return fmt.Errorf("严格视角模式无法核对运行时资源: %w", err)
	}
	if len(res.Extensions) > 0 || res.MCPConfig != "" {
		return errors.New("严格视角模式拒绝加载了扩展或 MCP 的运行时")
	}
	return nil
}

// buildActiveTurn binds one turn's context. Strict view turns never expose
// host ledger flags, tool handlers, or resource approvals to Pi.
func buildActiveTurn(req TurnRequest, isolated bool, providerParams *ProviderParams, turnGen uint64) (TurnContext, *ResourceApproval, ToolHandlers) {
	tc := TurnContext{
		Active:          true,
		SystemPrompt:    req.SystemPrompt,
		HistoryMessages: req.HistoryMessages,
		TailContext:     req.TailContext,
		HasCardLore:     req.HasCardLore,
		HasMVU:          req.HasMVU,
		HasRecall:       req.HasRecall,
		HasPresetTools:  req.HasPresetTools,
		DisabledTools:   append([]string(nil), req.DisabledTools...),
		PromptCacheKey:  strings.TrimSpace(req.PromptCacheKey),
		ProviderParams:  providerParams,
	}
	if req.SingleBatchInput > 0 {
		tc.SingleBatchInput = req.SingleBatchInput
	}
	if isolated && req.ContextWindow > 0 && req.SingleBatchInput <= 0 && (providerParams == nil || providerParams.MaxTokens == nil) {
		// Pi may set a 16K output default even for an explicitly smaller window.
		tc.DefaultReplyLimit = req.ContextWindow
	}
	if isolated || req.ContextWindow > 0 || req.SingleBatchInput > 0 || req.Callbacks.PreSendBudget != nil {
		tc.BudgetTurn = turnGen
		tc.window = req.ContextWindow
	}
	approval := req.ResourceApproval
	tools := req.Handlers
	if req.StrictView {
		tc.HasCardLore = false
		tc.HasMVU = false
		tc.HasRecall = false
		tc.HasPresetTools = false
		tc.StrictView = true
		tc.ViewID = req.ViewID
		allowed := toolcontract.FilterStrictViewAllowedTools(req.StrictAllowedTools)
		tc.StrictAllowedTools = allowed
		if len(allowed) == 0 {
			approval = nil
			tools = ToolHandlers{}
		} else {
			allowedSet := make(map[string]bool, len(allowed))
			for _, name := range allowed {
				allowedSet[name] = true
			}
			filtered := ToolHandlers{}
			if allowedSet[toolcontract.ToolCardLore] {
				filtered.OnCardLore = req.Handlers.OnCardLore
				filtered.OnCardLoreCall = req.Handlers.OnCardLoreCall
			}
			if allowedSet[toolcontract.ToolRecallHistory] {
				filtered.OnRecallHistory = req.Handlers.OnRecallHistory
				filtered.OnRecallHistoryCall = req.Handlers.OnRecallHistoryCall
			}
			if allowedSet[toolcontract.ToolMemoryStore] {
				filtered.OnMemoryStore = req.Handlers.OnMemoryStore
				filtered.OnMemoryStoreCall = req.Handlers.OnMemoryStoreCall
			}
			tools = filtered
		}
	}
	if len(tc.DisabledTools) > 0 {
		disabled := make(map[string]bool, len(tc.DisabledTools))
		for _, name := range tc.DisabledTools {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				disabled[trimmed] = true
			}
		}
		if disabled[toolcontract.ToolCardLore] {
			tc.HasCardLore = false
			tools.OnCardLore = nil
			tools.OnCardLoreCall = nil
		}
		if disabled[toolcontract.ToolRecallHistory] {
			tc.HasRecall = false
			tools.OnRecallHistory = nil
			tools.OnRecallHistoryCall = nil
		}
		if disabled[toolcontract.ToolMemoryStore] {
			tools.OnMemoryStore = nil
			tools.OnMemoryStoreCall = nil
		}
		if disabled[toolcontract.ToolWorkspaceList] {
			tools.OnWorkspaceListCall = nil
		}
		if disabled[toolcontract.ToolWorkspaceRead] {
			tools.OnWorkspaceReadCall = nil
		}
		if disabled[toolcontract.ToolWorkspaceSearch] {
			tools.OnWorkspaceSearchCall = nil
		}
	}
	return tc, approval, tools
}

// RunTurn executes a full RP turn inside an isolated pooled `pi --mode rpc` worker.
func (c *Client) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	src, err := c.resolveSource()
	if err != nil {
		return TurnResult{}, err
	}
	scope := ResourceScope{
		CardID:      req.CardID,
		CardVersion: req.CardVersion,
		SessionID:   req.SessionID,
	}
	if req.StrictView {
		if err := c.validateStrictView(src, req, scope); err != nil {
			return TurnResult{}, err
		}
	}
	if req.SingleBatchInput > 0 && (!src.Isolated || req.ProviderParams == nil || req.ProviderParams.MaxTokens == nil || *req.ProviderParams.MaxTokens <= 0) {
		return TurnResult{}, errors.New("单批归档需要随包 Pi 与明确的输出上限")
	}
	w, err := c.acquireWorker(ctx, scope, &req)
	if err != nil {
		return TurnResult{}, err
	}
	workerHealthy := true
	defer func() {
		c.releaseWorker(w, workerHealthy && w.isAlive())
	}()

	if req.StrictView && (len(w.procResources.Extensions) > 0 || w.procResources.MCPConfig != "") {
		return TurnResult{}, errors.New("严格视角模式拒绝加载了扩展或 MCP 的运行时")
	}

	// 1. Reset Pi ephemeral transcript so history comes strictly from TurnContext
	if nsResp, err := w.sendCmd(ctx, map[string]any{"type": "new_session"}); err != nil {
		return TurnResult{}, err
	} else if !nsResp.Success && nsResp.Error != "" {
		return TurnResult{}, fmt.Errorf("pi new_session failed: %s", nsResp.Error)
	}

	// 2. Ensure requested model & thinking level are selected on this worker
	activeModel := strings.TrimSpace(req.Model)
	if activeModel != "" {
		if resolved, mErr := w.selectModel(ctx, c, activeModel); mErr != nil {
			workerHealthy = false
			return TurnResult{}, mErr
		} else if resolved != "" {
			activeModel = resolved
			c.recordActiveModel(activeModel)
		}
	}
	// Tavern owns retry and history for its isolated runtime. Never change
	// persistent settings of an external Pi installation.
	src, err = c.resolveSource()
	if err != nil {
		return TurnResult{}, err
	}
	if req.SingleBatchInput > 0 && !src.Isolated {
		return TurnResult{}, errors.New("单批归档运行源已变更")
	}
	if src.Isolated {
		for _, command := range []string{"set_auto_compaction", "set_auto_retry"} {
			resp, err := w.sendCmd(ctx, map[string]any{"type": command, "enabled": false})
			if err != nil {
				return TurnResult{}, err
			}
			if !resp.Success {
				return TurnResult{}, fmt.Errorf("Pi rejected %s", command)
			}
		}
	}
	// 3. Bind controls to this turn only. Never inject parameters into unmanaged external Pi,
	// but always enforce preset sampling & model caps on Pi-Tavern managed routes (pt-rt-*).
	applyControls := src.Isolated || strings.HasPrefix(strings.TrimSpace(activeModel), "pt-rt-")
	providerParams := req.ProviderParams
	var modelMeta TurnModelMeta
	var actualThinkingLevel string
	var compatNotes []ParamCompatNote
	if providerParams != nil || req.ThinkingLevel != "" {
		if !applyControls {
			providerParams = nil
		}
		providerParams, modelMeta, err = w.configureThinking(ctx, req.ThinkingLevel, applyControls, providerParams)
		if err != nil {
			return TurnResult{}, err
		}
		if strings.TrimSpace(req.ThinkingLevel) != "" {
			actualThinkingLevel = strings.ToLower(strings.TrimSpace(req.ThinkingLevel))
		}
	}
	if modelMeta.ModelID == "" || (applyControls && modelMeta.API == "") {
		if inspected, tLevel, iErr := w.inspectActiveModel(ctx); iErr == nil {
			modelMeta = inspected
			if actualThinkingLevel == "" {
				actualThinkingLevel = strings.TrimSpace(tLevel)
			}
		}
	}
	if activeModel != "" && modelMeta.ModelID != "" {
		wantProv, wantModel := splitProviderModel(activeModel)
		if (wantProv != "" && modelMeta.Provider != "" && modelMeta.Provider != wantProv) ||
			(wantModel != "" && modelMeta.ModelID != wantModel) {
			workerHealthy = false
			return TurnResult{}, fmt.Errorf("model_selection_mismatch: requested %s, got %s/%s", activeModel, modelMeta.Provider, modelMeta.ModelID)
		}
	}
	if wantAPI := NormalizeAPI(req.ExpectedAPI); wantAPI != "" && modelMeta.API != "" && NormalizeAPI(modelMeta.API) != wantAPI {
		workerHealthy = false
		return TurnResult{}, fmt.Errorf("protocol_mismatch: expected %s, got %s", wantAPI, modelMeta.API)
	}
	if len(req.UserImages) > 0 && len(modelMeta.Input) > 0 && !modelSupportsInput(modelMeta.Input, "image") {
		return TurnResult{}, errors.New("capability_unsupported: 当前所选模型不支持图像输入")
	}
	if applyControls && providerParams != nil && modelMeta.API != "" {
		providerParams, compatNotes = ResolveProviderParamsForAPI(modelMeta.API, modelMeta, providerParams)
	}
	settledCh := make(chan struct{})
	st := &runStreamState{compatNotes: compatNotes}

	w.turnMu.Lock()
	w.turnGen++
	turnGen := w.turnGen
	if w.uiPending == nil {
		w.uiPending = map[string]uint64{}
	} else {
		for id := range w.uiPending {
			delete(w.uiPending, id)
		}
	}
	activeTurn, activeApproval, activeTools := buildActiveTurn(req, applyControls, providerParams, turnGen)
	activeTurn.TurnAPI = modelMeta.API
	if modelMeta.MaxTokens > 0 {
		activeTurn.ModelMaxTokens = modelMeta.MaxTokens
	}
	if applyControls && modelMeta.ContextWindow > 0 {
		if activeTurn.window <= 0 || modelMeta.ContextWindow < activeTurn.window {
			activeTurn.window = modelMeta.ContextWindow
		}
	}
	if activeTurn.window > 0 {
		if activeTurn.BudgetTurn == 0 {
			activeTurn.BudgetTurn = turnGen
		}
		if applyControls && req.SingleBatchInput <= 0 && (providerParams == nil || providerParams.MaxTokens == nil) {
			activeTurn.DefaultReplyLimit = activeTurn.window
		}
	}
	if len(modelMeta.Compat) > 0 {
		activeTurn.ModelCompat = cloneCompatMap(modelMeta.Compat)
	}
	w.activeTurn = activeTurn
	w.activeApproval = activeApproval
	w.activeTools = activeTools
	w.streamCB = req.Callbacks
	w.streamState = st
	w.settledCh = settledCh
	w.streamActive = true
	w.turnMu.Unlock()

	ref := w.ref()
	defer func() {
		w.turnMu.Lock()
		cancelIDs := make([]string, 0, len(w.uiPending))
		for id, gen := range w.uiPending {
			if gen == turnGen {
				cancelIDs = append(cancelIDs, id)
				delete(w.uiPending, id)
			}
		}
		w.activeTurn = TurnContext{}
		w.activeApproval = nil
		w.activeTools = ToolHandlers{}
		w.streamCB = StreamCallbacks{}
		w.streamActive = false
		w.settledCh = nil
		w.turnMu.Unlock()
		ref.cancelExtensionUIDialogs(cancelIDs)
	}()

	// 4. Kick off prompt inside `pi --mode rpc` (with optional multimodal ImageContent[])
	promptPayload := map[string]any{
		"type":    "prompt",
		"message": req.UserMessage,
	}
	if len(req.UserImages) > 0 {
		wireImgs := make([]ImageContent, 0, len(req.UserImages))
		for _, im := range req.UserImages {
			if strings.TrimSpace(im.Data) == "" {
				continue
			}
			mt := strings.TrimSpace(im.MimeType)
			if mt == "" {
				mt = "image/png"
			}
			wireImgs = append(wireImgs, ImageContent{
				Type:     "image",
				Data:     im.Data,
				MimeType: mt,
			})
		}
		if len(wireImgs) > 0 {
			promptPayload["images"] = wireImgs
		}
	}
	pResp, err := w.sendCmd(ctx, promptPayload)
	if err != nil {
		return TurnResult{}, err
	}
	if !pResp.Success {
		return TurnResult{}, fmt.Errorf("pi prompt rejected: %s", pResp.Error)
	}

	// Check if a slash command was handled synchronously without starting an agent turn
	if isHandledDisposition(pResp.Data) {
		return TurnResult{Handled: true, ActiveModel: activeModel}, nil
	}

	// 5. Wait for `agent_settled` or caller cancellation. Cancellation first
	// suppresses callbacks, then asks this worker to abort, then drains the old
	// stream. If drain times out, only this worker's process is destroyed so
	// other concurrent workers continue uninterrupted.
	select {
	case <-settledCh:
	case <-ctx.Done():
		ref.silenceStreamCallbacks(settledCh)
		abortCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = w.sendCmd(abortCtx, map[string]any{"type": "abort"})
		cancel()
		if !c.waitForStreamSettle(settledCh, 2*time.Second) {
			workerHealthy = false
			w.terminate()
			if !c.waitForStreamSettle(settledCh, 2*time.Second) {
				ref.forceSettleStream(settledCh)
			}
		}
		return TurnResult{}, ctx.Err()
	}

	result, failure := finalizeRunResult(st, activeModel)
	result.TurnAPI = modelMeta.API
	result.ModelMeta = modelMeta
	result.ThinkingLevel = actualThinkingLevel
	st.mu.Lock()
	estimates := append([]contextbudget.Estimate(nil), st.estimates...)
	blocked := st.overBudget
	preSendErr := st.preSendErr
	allCompatNotes := append([]ParamCompatNote(nil), st.compatNotes...)
	safe := !st.started && st.currentMsgText.Len() == 0 && st.finalAssistant == "" && st.thinkingBuf.Len() == 0 && len(estimates) == 1 && src.Isolated
	st.mu.Unlock()
	result.CompatNotes = allCompatNotes
	if len(allCompatNotes) > 0 && req.Callbacks.OnCompatNotes != nil {
		req.Callbacks.OnCompatNotes(allCompatNotes)
	}
	if req.OnEstimate != nil {
		for _, est := range estimates {
			req.OnEstimate(est)
		}
	}
	if preSendErr != nil {
		workerHealthy = false
		return result, preSendErr
	}
	if blocked {
		if safe {
			return result, contextbudget.ErrLocal
		}
		return result, errors.New(contextbudget.ErrLocal.Error())
	}
	if safe && failure != nil && piContextOverflow(failure.Error()) {
		return result, contextbudget.ErrProvider
	}
	return result, failure
}

func finalizeRunResult(st *runStreamState, activeModel string) (TurnResult, error) {
	st.mu.Lock()
	res := TurnResult{
		FinalText:        st.finalAssistant,
		ThinkingText:     st.thinkingBuf.String(),
		PromptTokens:     st.promptTokens,
		CachedTokens:     st.cachedTokens,
		CompletionTokens: st.completionTokens,
		ActiveModel:      activeModel,
	}
	errMsg := st.errMsg
	st.mu.Unlock()

	if errMsg != "" {
		// Never turn a partial stream or a crashed/aborted run into a
		// successful result merely because some deltas arrived earlier.
		return res, errors.New(errMsg)
	}
	return res, nil
}

// modelSupportsInput reports whether inputs declares the given capability (e.g. "image").
func modelSupportsInput(inputs []string, capability string) bool {
	for _, in := range inputs {
		if strings.EqualFold(strings.TrimSpace(in), capability) {
			return true
		}
	}
	return false
}

// Only the explicit provider diagnostic is eligible for a paid retry.
func piContextOverflow(message string) bool {
	s := strings.TrimSpace(message)
	status, raw, ok := strings.Cut(s, ": ")
	if !ok || (status != "400" && status != "413" && status != "422") {
		return false
	}
	var diag struct {
		Code string
		Type string
	}
	return json.Unmarshal([]byte(raw), &diag) == nil && (diag.Code == "context_length_exceeded" || diag.Type == "context_length_exceeded")
}
