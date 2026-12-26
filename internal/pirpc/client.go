package pirpc

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/meter"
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
	DefaultReplyLimit int    `json:"defaultReplyLimit,omitempty"`
	BudgetTurn        uint64 `json:"budgetTurn,omitempty"`
	window            int
	Active            bool            `json:"active"`
	SystemPrompt      string          `json:"systemPrompt"`
	HistoryMessages   []HistoryMsg    `json:"historyMessages"`
	TailContext       string          `json:"tailContext"`
	HasCardLore       bool            `json:"hasCardLore"`
	HasMVU            bool            `json:"hasMVU"`
	HasRecall         bool            `json:"hasRecall"`
	HasPresetTools    bool            `json:"hasPresetTools"`
	ProviderParams    *ProviderParams `json:"providerParams,omitempty"`
	SingleBatchInput  int             `json:"singleBatchInput,omitempty"`
	StrictView        bool            `json:"strictView,omitempty"`
	ViewID            string          `json:"viewId,omitempty"`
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
	ID            string   `json:"id"`            // "<provider>/<modelId>"
	Provider      string   `json:"provider"`      // e.g. "ayori基米", "one"
	ModelID       string   `json:"modelId"`       // raw model ID
	Name          string   `json:"name"`          // display label
	ContextWindow int      `json:"contextWindow"` // declared context window
	Reasoning     bool     `json:"reasoning"`
	Input         []string `json:"input,omitempty"`
	Source        string   `json:"source,omitempty"` // "profile" (provider-profiles.json group) or "pi" (live Pi registry)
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

type StreamCallbacks struct {
	// ReserveBatch is required only for single-batch archives. It atomically
	// reserves quota after the final payload checks. Do not reenter Client:
	// the turn remains read-locked until the metering handoff is complete.
	ReserveBatch    func() error
	OnTextDelta     func(delta string)
	OnThinkingDelta func(delta string)
	OnToolStart     func(callID, name string, args map[string]any)
	OnToolEnd       func(callID, name, resultText string, isErr bool)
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
	ContextWindow    int
	OnEstimate       func(contextbudget.Estimate)
	Model            string
	ThinkingLevel    string
	UserMessage      string
	UserImages       []ImageContent
	SystemPrompt     string
	HistoryMessages  []HistoryMsg
	TailContext      string
	HasCardLore      bool
	HasMVU           bool
	HasRecall        bool
	HasPresetTools   bool
	ProviderParams   *ProviderParams
	SingleBatchInput int
	StrictView       bool   `json:"strictView,omitempty"`
	ViewID           string `json:"viewId,omitempty"`
	CardID           string
	CardVersion      string
	SessionID        string
	ResourceApproval *ResourceApproval
	Handlers         ToolHandlers
	Callbacks        StreamCallbacks
}

type TurnResult struct {
	FinalText        string
	ThinkingText     string
	PromptTokens     int
	CachedTokens     int
	CompletionTokens int
	ActiveModel      string
	// Handled is true when Pi accepted the prompt as a synchronous command
	// (response disposition "handled"). No agent run will settle afterwards.
	Handled bool
}

type Client struct {
	dataDir string
	extPath string

	bridgeSrv   *http.Server
	bridgeURL   string
	bridgeToken string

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

	procMu          sync.Mutex
	runMu           sync.Mutex // serializes full turns on the shared RPC process
	cmd             *exec.Cmd
	stdin           io.WriteCloser
	procDone        chan struct{}
	procFingerprint string
	procResources   RuntimeResources
	activeScope     ResourceScope
	pendingMu       sync.Mutex
	pendingResp     map[string]chan rpcResponse
	reqSeq          atomic.Int64
	lastErr         string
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
}

func NewClient(dataDir string) (*Client, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	extPath := filepath.Join(dataDir, "tavern-rpc-bridge.ts")
	if err := os.WriteFile(extPath, []byte(BridgeExtensionTS), 0o644); err != nil {
		return nil, fmt.Errorf("write tavern-rpc-bridge.ts: %w", err)
	}

	tokBytes := make([]byte, 16)
	_, _ = rand.Read(tokBytes)
	// The desktop constructs the bridge before opening its window. Resolve
	// and validate the selected runtime only on use, after policy is set.
	c := &Client{
		dataDir:      dataDir,
		extPath:      extPath,
		sourcePolicy: DefaultSourcePolicy(),
		bridgeToken:  hex.EncodeToString(tokBytes),
		pendingResp:  make(map[string]chan rpcResponse),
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

func (c *Client) startBridgeHTTP() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen bridge loopback: %w", err)
	}
	c.bridgeURL = "http://" + ln.Addr().String()

	mux := http.NewServeMux()
	authWrap := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+c.bridgeToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			next(w, r)
		}
	}

	mux.HandleFunc("/turn-context", authWrap(func(w http.ResponseWriter, _ *http.Request) {
		c.turnMu.RLock()
		tc := c.activeTurn
		c.turnMu.RUnlock()
		_ = json.NewEncoder(w).Encode(tc)
	}))

	// Only byte counts cross this gate, never the provider payload itself.
	mux.HandleFunc("/budget", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var v struct {
			Turn  uint64
			Bytes int
			Reply int
			Tools bool
		}
		if r.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 512)).Decode(&v) != nil || v.Bytes <= 0 || v.Bytes > 1<<31-1 || v.Reply < 0 {
			http.Error(w, "invalid", 400)
			return
		}
		c.turnMu.RLock()
		if v.Turn == 0 || v.Turn != c.activeTurn.BudgetTurn || !c.streamActive || c.streamState == nil {
			c.turnMu.RUnlock()
			http.Error(w, "stale", 409)
			return
		}
		active := c.activeTurn
		est := contextbudget.Measure(active.window, v.Bytes, v.Reply, v.Tools)
		st := c.streamState
		cb := c.streamCB
		singleBatch := active.SingleBatchInput > 0
		maxOut, maxOutSet := 0, active.ProviderParams != nil && active.ProviderParams.MaxTokens != nil
		if maxOutSet {
			maxOut = *active.ProviderParams.MaxTokens
		}
		st.mu.Lock()
		st.estimates = append(st.estimates, est)
		if singleBatch {
			badMeter := v.Reply <= 0 || v.Tools || !maxOutSet || maxOut <= 0 || v.Reply != maxOut
			if st.singleBatchConsumed || badMeter || est.Input > active.SingleBatchInput {
				st.overBudget = true
			}
			// Consume on every gate call so a rejected or failed first attempt
			// can never be followed by a retry or a second provider dispatch.
			st.singleBatchConsumed = true
		}
		st.overBudget = st.overBudget || est.Exceeded()
		allow := !st.overBudget
		st.mu.Unlock()
		if singleBatch {
			if allow && (cb.ReserveBatch == nil || cb.ReserveBatch() != nil) {
				allow = false
				st.mu.Lock()
				st.overBudget = true
				st.mu.Unlock()
			}
			if allow {
				st.meter.start(cb)
			}
		}
		c.turnMu.RUnlock()
		if allow && !singleBatch {
			// The approved budget gate is the authoritative request start when
			// budgeting is on, even if message_start arrived earlier.
			st.meter.start(cb)
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"allow": allow})
	}))
	// Pre-execution approval gate for every Pi tool call (native MCP, skills,
	// host tools and proxy tools). Revocation is sticky for the turn snapshot.
	mux.HandleFunc("/tool/approval", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ToolName   string          `json:"toolName"`
			ToolCallID string          `json:"toolCallId"`
			Input      json.RawMessage `json:"input"`
		}
		decodeErr := json.NewDecoder(r.Body).Decode(&body)
		c.turnMu.RLock()
		approval := c.activeApproval
		active := c.activeTurn.Active
		singleBatch := c.activeTurn.SingleBatchInput > 0
		strictView := c.activeTurn.StrictView
		beforeTool := c.streamCB.OnBeforeTool
		c.turnMu.RUnlock()
		allowed := true
		reason := ""
		if strictView {
			allowed = false
			reason = "严格视角模式禁用所有工具"
		} else if singleBatch {
			allowed = false
			reason = "单批请求不允许工具调用"
		} else if approval != nil {
			if err := approval.Revoked(); err != nil {
				allowed = false
				reason = err.Error()
			}
		} else if !active {
			allowed = false
			reason = "runtime resource approval unavailable"
		}
		if allowed && beforeTool != nil {
			args := map[string]any{}
			trimmed := strings.TrimSpace(string(body.Input))
			if decodeErr != nil || strings.TrimSpace(body.ToolCallID) == "" {
				allowed = false
				reason = "tool approval request missing call id"
			} else if trimmed == "" || trimmed == "null" || json.Unmarshal(body.Input, &args) != nil || args == nil {
				allowed = false
				reason = "tool approval request input invalid"
			} else if err := beforeTool(body.ToolCallID, body.ToolName, args); err != nil {
				allowed = false
				reason = "tool call rejected by host approval gate"
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allowed": allowed, "reason": reason})
	}))

	mux.HandleFunc("/tool/card_lore", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string `json:"callId"`
			Query  string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.turnMu.RLock()
		fn, fnCall := c.activeTools.OnCardLore, c.activeTools.OnCardLoreCall
		c.turnMu.RUnlock()
		if fn == nil && fnCall == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "(当前会话未绑定角色卡世界书)"})
			return
		}
		var out string
		var err error
		if fnCall != nil {
			out, err = fnCall(body.CallID, body.Query)
		} else {
			out, err = fn(body.Query)
		}
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/update_vars", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string         `json:"callId"`
			Patch  map[string]any `json:"patch"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.turnMu.RLock()
		fn, fnCall := c.activeTools.OnUpdateVars, c.activeTools.OnUpdateVarsCall
		c.turnMu.RUnlock()
		if fn == nil && fnCall == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "{}"})
			return
		}
		var out string
		var err error
		if fnCall != nil {
			out, err = fnCall(body.CallID, body.Patch)
		} else {
			out, err = fn(body.Patch)
		}
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/preset_tool", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID    string         `json:"callId"`
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.turnMu.RLock()
		fn, fnCall := c.activeTools.OnPresetTool, c.activeTools.OnPresetToolCall
		c.turnMu.RUnlock()
		if fn == nil && fnCall == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "预设自定义工具未绑定", "isError": true})
			return
		}
		var out string
		var err error
		if fnCall != nil {
			out, err = fnCall(body.CallID, body.Name, body.Arguments)
		} else {
			out, err = fn(body.Name, body.Arguments)
		}
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/recall_history", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID     string `json:"callId"`
			StartFloor int    `json:"start_floor"`
			EndFloor   int    `json:"end_floor"`
			Query      string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.turnMu.RLock()
		fn, fnCall := c.activeTools.OnRecallHistory, c.activeTools.OnRecallHistoryCall
		c.turnMu.RUnlock()
		if fn == nil && fnCall == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "(无已归档章节楼层)"})
			return
		}
		var out string
		var err error
		if fnCall != nil {
			out, err = fnCall(body.CallID, body.StartFloor, body.EndFloor, body.Query)
		} else {
			out, err = fn(body.StartFloor, body.EndFloor, body.Query)
		}
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/memory_store", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID     string  `json:"callId"`
			Action     string  `json:"action"`
			Query      string  `json:"query"`
			Category   string  `json:"category"`
			Content    string  `json:"content"`
			ID         int64   `json:"id"`
			Importance int     `json:"importance"`
			Confidence float64 `json:"confidence"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.turnMu.RLock()
		fn, fnCall := c.activeTools.OnMemoryStore, c.activeTools.OnMemoryStoreCall
		c.turnMu.RUnlock()
		if fn == nil && fnCall == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "长期记忆工具未绑定"})
			return
		}
		var out string
		var err error
		if fnCall != nil {
			out, err = fnCall(body.CallID, body.Action, body.Query, body.Category, body.Content, body.ID, body.Importance, body.Confidence)
		} else {
			out, err = fn(body.Action, body.Query, body.Category, body.Content, body.ID)
		}
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/skill_read", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string `json:"callId"`
			Name   string `json:"name"`
			ID     string `json:"id"`
			Path   string `json:"path"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid skill_read request", "isError": true})
			return
		}
		c.turnMu.RLock()
		approval := c.activeApproval
		strictView := c.activeTurn.StrictView
		singleBatch := c.activeTurn.SingleBatchInput > 0
		window := c.activeTurn.window
		c.turnMu.RUnlock()
		if strictView {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 严格视角模式禁用所有工具", "isError": true})
			return
		}
		if singleBatch {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 单批请求不允许工具调用", "isError": true})
			return
		}
		selector := strings.TrimSpace(body.Name)
		if selector == "" {
			selector = strings.TrimSpace(body.ID)
		}
		if selector == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: skill name is required", "isError": true})
			return
		}
		res, err := approval.ReadApprovedSkill(selector, body.Path, window)
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": res.Content})
	}))

	mux.HandleFunc("/tool/workspace_list", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string `json:"callId"`
			workspace.ListRequest
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid workspace_list request", "isError": true})
			return
		}
		c.turnMu.RLock()
		strictView := c.activeTurn.StrictView
		singleBatch := c.activeTurn.SingleBatchInput > 0
		approval := c.activeApproval
		fn := c.activeTools.OnWorkspaceListCall
		c.turnMu.RUnlock()
		if strictView {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 严格视角模式禁用所有工具", "isError": true})
			return
		}
		if singleBatch {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 单批请求不允许工具调用", "isError": true})
			return
		}
		if approval != nil {
			if err := approval.Revoked(); err != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
				return
			}
		}
		if fn == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: workspace_list tool is not bound", "isError": true})
			return
		}
		out, err := fn(body.CallID, body.ListRequest)
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/workspace_read", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string `json:"callId"`
			workspace.ReadRequest
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid workspace_read request", "isError": true})
			return
		}
		c.turnMu.RLock()
		strictView := c.activeTurn.StrictView
		singleBatch := c.activeTurn.SingleBatchInput > 0
		approval := c.activeApproval
		fn := c.activeTools.OnWorkspaceReadCall
		c.turnMu.RUnlock()
		if strictView {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 严格视角模式禁用所有工具", "isError": true})
			return
		}
		if singleBatch {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 单批请求不允许工具调用", "isError": true})
			return
		}
		if approval != nil {
			if err := approval.Revoked(); err != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
				return
			}
		}
		if fn == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: workspace_read tool is not bound", "isError": true})
			return
		}
		out, err := fn(body.CallID, body.ReadRequest)
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	mux.HandleFunc("/tool/workspace_search", authWrap(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string `json:"callId"`
			workspace.SearchRequest
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&body); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid workspace_search request", "isError": true})
			return
		}
		c.turnMu.RLock()
		strictView := c.activeTurn.StrictView
		singleBatch := c.activeTurn.SingleBatchInput > 0
		approval := c.activeApproval
		fn := c.activeTools.OnWorkspaceSearchCall
		c.turnMu.RUnlock()
		if strictView {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 严格视角模式禁用所有工具", "isError": true})
			return
		}
		if singleBatch {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: 单批请求不允许工具调用", "isError": true})
			return
		}
		if approval != nil {
			if err := approval.Revoked(); err != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
				return
			}
		}
		if fn == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: workspace_search tool is not bound", "isError": true})
			return
		}
		out, err := fn(body.CallID, body.SearchRequest)
		if err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
	}))

	c.bridgeSrv = &http.Server{Handler: mux}
	go func() { _ = c.bridgeSrv.Serve(ln) }()
	return nil
}

func (c *Client) Close() {
	c.procMu.Lock()
	stdin := c.stdin
	cmd := c.cmd
	done := c.procDone
	if stdin != nil {
		_ = stdin.Close()
	}
	c.procMu.Unlock()

	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			if cmd != nil {
				_ = terminateProcessTree(cmd)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	} else if cmd != nil {
		_ = terminateProcessTree(cmd)
	}
	c.procMu.Lock()
	if c.cmd == cmd {
		c.cmd = nil
		c.stdin = nil
		c.procDone = nil
		c.procResources = RuntimeResources{}
	}
	c.procMu.Unlock()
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
// while an instance is running, the old process tree is stopped first so the
// next request cannot keep using the previous source.
func (c *Client) SetSourcePolicy(policy SourcePolicy) {
	c.policyMu.Lock()
	prev := c.sourcePolicy
	c.sourcePolicy = policy
	c.policyMu.Unlock()
	if prev == policy {
		return
	}
	c.procMu.Lock()
	stdin := c.stdin
	cmd := c.cmd
	done := c.procDone
	c.cmd = nil
	c.stdin = nil
	c.procDone = nil
	c.procFingerprint = ""
	c.procResources = RuntimeResources{}
	c.procMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			if cmd != nil {
				_ = terminateProcessTree(cmd)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	} else if cmd != nil {
		_ = terminateProcessTree(cmd)
	}
	c.failPendingResponses("pi rpc process restarted: runtime source policy changed")
}

func (c *Client) failPendingResponses(message string) {
	c.pendingMu.Lock()
	for id, ch := range c.pendingResp {
		select {
		case ch <- rpcResponse{ID: id, Type: "response", Success: false, Error: message}:
		default:
		}
		delete(c.pendingResp, id)
	}
	c.pendingMu.Unlock()
}

// ensureFreshProcess stops a running Pi instance when the host-approved
// resource manifest, active card/version scope, or MCP/provider files changed
// since launch. Revocation and card switches therefore never keep talking to a
// stale process.
func (c *Client) ensureFreshProcess() {
	src, err := c.resolveSource()
	if err != nil {
		return
	}
	agentDir := resolvePiAgentDir(c.dataDir, src)
	c.procMu.Lock()
	scope := c.activeScope
	fp := runtimeFingerprintForScope(agentDir, src, c.extPath, scope, time.Now())
	if c.cmd == nil || c.stdin == nil || c.procFingerprint == fp {
		c.procMu.Unlock()
		return
	}
	cmd, stdin, done := c.cmd, c.stdin, c.procDone
	c.cmd = nil
	c.stdin = nil
	c.procDone = nil
	c.procFingerprint = ""
	c.procResources = RuntimeResources{}
	c.procMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			if cmd != nil {
				_ = terminateProcessTree(cmd)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
	} else if cmd != nil {
		_ = terminateProcessTree(cmd)
	}
	c.failPendingResponses("pi rpc process restarted: runtime resources changed")
}

func (c *Client) setActiveScope(scope ResourceScope) {
	c.procMu.Lock()
	c.activeScope = scope
	c.procMu.Unlock()
	c.ensureFreshProcess()
}

func (c *Client) GetStatus(ctx context.Context) Status {
	c.ensureFreshProcess()
	src, err := c.resolveSource()
	agentDir := resolvePiAgentDir(c.dataDir, src)
	st := Status{
		Available:   err == nil,
		AgentDir:    agentDir,
		Source:      src.Kind,
		Version:     src.PiVersion,
		NodeVersion: src.NodeVersion,
	}
	if err != nil {
		st.ErrorMessage = err.Error()
		return st
	}
	st.Launcher = src.Display
	c.procMu.Lock()
	running := c.cmd != nil && c.stdin != nil
	lastErr := c.lastErr
	c.procMu.Unlock()
	st.Running = running
	if lastErr != "" {
		st.ErrorMessage = lastErr
	}
	caps := &RuntimeCapabilities{BridgeTools: []string{"card_lore", "update_vars", "recall_history", "memory_store", "workspace_list", "workspace_read", "workspace_search", "preset_tool"}}
	if res, rErr := loadRuntimeResources(agentDir); rErr != nil {
		caps.Error = rErr.Error()
	} else {
		caps.Extensions = len(res.Extensions)
		caps.Skills = len(res.Skills)
		caps.PromptTemplates = len(res.PromptTemplates)
		caps.MCPConfigured = res.MCPConfig != ""
	}
	st.Capabilities = caps
	if running {
		statusCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if resp, rErr := c.sendCmd(statusCtx, map[string]any{"type": "get_state"}); rErr == nil && resp.Success {
			var stateData struct {
				Model *struct {
					Provider string `json:"provider"`
					ID       string `json:"id"`
				} `json:"model"`
			}
			if json.Unmarshal(resp.Data, &stateData) == nil && stateData.Model != nil && stateData.Model.ID != "" {
				st.ActiveModel = stateData.Model.Provider + "/" + stateData.Model.ID
			}
		}
	}
	return st
}

func (c *Client) ensureProcessLocked() error {
	if c.cmd != nil && c.stdin != nil {
		return nil
	}
	src, err := c.resolveSource()
	if err != nil {
		c.lastErr = err.Error()
		return err
	}
	if src.Kind == "bundled" {
		if vErr := verifyNodeVersion(context.Background(), src); vErr != nil {
			c.lastErr = vErr.Error()
			return vErr
		}
	}
	rpcWorkDir := filepath.Join(c.dataDir, "pi-rpc-cwd")
	if err := os.MkdirAll(rpcWorkDir, 0o755); err != nil {
		c.lastErr = err.Error()
		return err
	}
	agentDir := resolvePiAgentDir(c.dataDir, src)
	now := time.Now()
	resources, _, err := loadRuntimeResourcesForScope(agentDir, c.activeScope, now)
	if err != nil {
		c.lastErr = err.Error()
		return err
	}
	fingerprint := runtimeFingerprintForScope(agentDir, src, c.extPath, c.activeScope, now)
	args := buildRPCArgsWithResources(src, c.extPath, resources)
	cmdEnv, err := prepareChildEnv(c.dataDir, src, agentDir, c.bridgeURL, c.bridgeToken)
	if err != nil {
		c.lastErr = err.Error()
		return err
	}

	cmd := exec.Command(src.Bin, args...)
	cmd.Dir = rpcWorkDir
	cmd.Env = cmdEnv
	hideConsoleWindow(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderrBuf := &boundedBuffer{max: 8 * 1024}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		c.lastErr = err.Error()
		return fmt.Errorf("start pi --mode rpc: %w", err)
	}
	done := make(chan struct{})
	c.cmd = cmd
	c.stdin = stdin
	c.procDone = done
	c.procFingerprint = fingerprint
	c.procResources = resources
	c.lastErr = ""

	go c.readLoop(stdout, cmd, stderrBuf, done)
	return nil
}

func (c *Client) readLoop(stdout io.Reader, cmd *exec.Cmd, stderrBuf *boundedBuffer, done chan struct{}) {
	defer close(done)
	reader := bufio.NewReaderSize(stdout, 256*1024)
	protocolErr := ""
	for {
		line, err := readBoundedLine(reader, maxRPCFrameBytes)
		if len(line) > 0 {
			trimmed := trimFrameLine(line)
			if len(trimmed) > 0 {
				c.dispatchLine(trimmed)
			}
		}
		if err != nil {
			if errors.Is(err, errRPCFrameTooLarge) {
				protocolErr = err.Error()
				_ = terminateProcessTree(cmd)
			}
			break
		}
	}
	waitErr := cmd.Wait()
	errText := strings.TrimSpace(stderrBuf.String())
	if waitErr != nil && errText == "" {
		errText = "pi rpc process exited: " + waitErr.Error()
	}
	if protocolErr != "" {
		if errText != "" {
			errText = protocolErr + ": " + errText
		} else {
			errText = protocolErr
		}
	}
	if c.bridgeToken != "" {
		errText = strings.ReplaceAll(errText, c.bridgeToken, "[redacted]")
	}

	c.procMu.Lock()
	if c.cmd == cmd {
		c.cmd = nil
		c.stdin = nil
		c.procDone = nil
		c.procFingerprint = ""
		c.procResources = RuntimeResources{}
		if errText != "" {
			c.lastErr = errText
		}
		c.turnMu.Lock()
		for id := range c.uiPending {
			delete(c.uiPending, id)
		}
		c.turnMu.Unlock()
	}
	c.procMu.Unlock()

	c.pendingMu.Lock()
	for id, ch := range c.pendingResp {
		select {
		case ch <- rpcResponse{ID: id, Type: "response", Success: false, Error: "pi rpc process exited: " + errText}:
		default:
		}
		delete(c.pendingResp, id)
	}
	c.pendingMu.Unlock()

	var meterSt *runStreamState
	var meterCB StreamCallbacks
	var settledToClose chan struct{}
	c.turnMu.Lock()
	if c.settledCh != nil {
		settledToClose = c.settledCh
		if c.streamState != nil {
			c.streamState.mu.Lock()
			if c.streamState.errMsg == "" {
				if errText != "" {
					c.streamState.errMsg = "pi rpc exited: " + errText
				} else {
					c.streamState.errMsg = "pi rpc exited before agent_settled"
				}
			}
			c.streamState.mu.Unlock()
			meterSt = c.streamState
			meterCB = c.streamCB
		}
		c.settledCh = nil
		c.streamActive = false
	}
	c.turnMu.Unlock()
	if meterSt != nil {
		meterSt.meter.finish(meterCB, nil, false)
	}
	if settledToClose != nil {
		close(settledToClose)
	}
}

func (c *Client) Abort(ctx context.Context) error {
	c.procMu.Lock()
	running := c.cmd != nil && c.stdin != nil
	c.procMu.Unlock()
	if !running {
		return nil
	}
	resp, err := c.sendCmd(ctx, map[string]any{"type": "abort"})
	if err != nil {
		return err
	}
	if !resp.Success && resp.Error != "" {
		return fmt.Errorf("pi abort failed: %s", resp.Error)
	}
	return nil
}

func (c *Client) silenceStreamCallbacks(settledCh chan struct{}) {
	c.turnMu.Lock()
	if c.settledCh == settledCh {
		// Text/tool callbacks are muted after cancel, but metering must still be
		// able to close the in-flight request as unknown rather than drop it, and
		// the pre-execution gate must keep gating late tool calls.
		c.streamCB = StreamCallbacks{OnMeter: c.streamCB.OnMeter, OnBeforeTool: c.streamCB.OnBeforeTool}
	}
	c.turnMu.Unlock()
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

func (c *Client) terminateActiveProcess() {
	c.procMu.Lock()
	cmd := c.cmd
	done := c.procDone
	c.procMu.Unlock()
	if cmd == nil {
		return
	}
	_ = terminateProcessTree(cmd)
	if done != nil {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}
}

func (c *Client) forceSettleStream(settledCh chan struct{}) {
	var meterSt *runStreamState
	var meterCB StreamCallbacks
	matched := false
	c.turnMu.Lock()
	if settledCh != nil && c.settledCh == settledCh {
		matched = true
		meterSt = c.streamState
		meterCB = c.streamCB
		c.settledCh = nil
		c.streamActive = false
	}
	c.turnMu.Unlock()
	if meterSt != nil {
		meterSt.meter.finish(meterCB, nil, false)
	}
	if matched {
		close(settledCh)
	}
}

func (c *Client) handleExtensionUIRequest(req ExtensionUIRequest) {
	c.turnMu.RLock()
	cb := c.streamCB.OnExtensionUIRequest
	active := c.streamActive
	gen := c.turnGen
	c.turnMu.RUnlock()

	if !req.IsDialog() {
		// notify/setStatus/setWidget/setTitle/set_editor_text are fire-and-forget.
		if active && cb != nil {
			go func() { _, _ = cb(req) }()
		}
		return
	}
	if req.ID == "" {
		return
	}
	if !active || cb == nil {
		// Never let an unsupported dialog deadlock the RPC stream. Explicitly
		// reject it; never default to consent.
		c.cancelExtensionUIDialogs([]string{req.ID})
		return
	}

	c.turnMu.Lock()
	if !c.streamActive || c.turnGen != gen {
		c.turnMu.Unlock()
		c.cancelExtensionUIDialogs([]string{req.ID})
		return
	}
	c.uiPending[req.ID] = gen
	c.turnMu.Unlock()

	// Pi auto-resolves dialog requests that carry a timeout. Mirror that deadline
	// locally so a late UI answer cannot be sent as an orphan response.
	if req.Timeout > 0 {
		time.AfterFunc(time.Duration(req.Timeout)*time.Millisecond, func() {
			c.turnMu.Lock()
			if pendingGen, ok := c.uiPending[req.ID]; ok && pendingGen == gen {
				delete(c.uiPending, req.ID)
			}
			c.turnMu.Unlock()
		})
	}

	go func() {
		resp, ok := cb(req)
		if !ok {
			resp = ExtensionUIResponse{Cancelled: true}
		}
		c.completeExtensionUIResponse(req.ID, gen, resp)
	}()
}

// completeExtensionUIResponse settles a dialog if and only if the request still
// belongs to the active turn generation. Late answers after turn cleanup,
// cancellation, session switch or process death are rejected without writing.
func (c *Client) completeExtensionUIResponse(id string, gen uint64, resp ExtensionUIResponse) {
	c.turnMu.Lock()
	pendingGen, ok := c.uiPending[id]
	if ok && pendingGen == gen {
		delete(c.uiPending, id)
	} else {
		ok = false
	}
	c.turnMu.Unlock()
	if !ok {
		return
	}
	payload := map[string]any{"type": "extension_ui_response", "id": id}
	if resp.Cancelled || (resp.Confirmed == nil && resp.Value == nil) {
		payload["cancelled"] = true
	} else {
		if resp.Confirmed != nil {
			payload["confirmed"] = *resp.Confirmed
		}
		if resp.Value != nil {
			payload["value"] = *resp.Value
		}
	}
	c.writeUIPayload(payload)
}

func (c *Client) cancelExtensionUIDialogs(ids []string) {
	if len(ids) == 0 {
		return
	}
	c.procMu.Lock()
	defer c.procMu.Unlock()
	if c.stdin == nil {
		return
	}
	for _, id := range ids {
		b, _ := json.Marshal(map[string]any{"type": "extension_ui_response", "id": id, "cancelled": true})
		_, _ = c.stdin.Write(append(b, '\n'))
	}
}

func (c *Client) writeUIPayload(payload map[string]any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	c.procMu.Lock()
	if c.stdin != nil {
		_, _ = c.stdin.Write(append(b, '\n'))
	}
	c.procMu.Unlock()
}

func (c *Client) dispatchLine(raw []byte) {
	var head struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &head) != nil {
		return
	}

	if head.Type == "extension_ui_request" {
		var req ExtensionUIRequest
		if json.Unmarshal(raw, &req) != nil || (req.ID == "" && req.Method == "") {
			return
		}
		c.handleExtensionUIRequest(req)
		return
	}

	if head.Type == "response" && head.ID != "" {
		var resp rpcResponse
		if json.Unmarshal(raw, &resp) == nil {
			c.pendingMu.Lock()
			ch, ok := c.pendingResp[head.ID]
			if ok {
				delete(c.pendingResp, head.ID)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
		return
	}

	c.turnMu.RLock()
	active := c.streamActive
	cb := c.streamCB
	st := c.streamState
	settledCh := c.settledCh
	budgetExpected := c.activeTurn.BudgetTurn != 0
	c.turnMu.RUnlock()
	if !active || st == nil {
		return
	}

	switch head.Type {
	case "message_start":
		var ev struct {
			Message struct {
				Role string `json:"role"`
			} `json:"message"`
		}
		if json.Unmarshal(raw, &ev) == nil && ev.Message.Role == "assistant" {
			st.mu.Lock()
			st.currentMsgText.Reset()
			st.mu.Unlock()
			if !budgetExpected {
				// External/no-budget path has no before_provider_request gate.
				st.meter.start(cb)
			}
		}

	case "message_update":
		var ev struct {
			Usage                 json.RawMessage `json:"usage"`
			AssistantMessageEvent struct {
				Type  string `json:"type"`
				Delta string `json:"delta"`
			} `json:"assistantMessageEvent"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		if u, ok := decodePiUsage(ev.Usage); ok {
			st.mu.Lock()
			if u.Input != nil {
				st.promptTokens = int(*u.Input)
			}
			if u.Read != nil {
				st.cachedTokens = int(*u.Read)
			}
			if u.Output != nil {
				st.completionTokens = int(*u.Output)
			}
			st.mu.Unlock()
			st.meter.update(cb, u)
		}
		switch ev.AssistantMessageEvent.Type {
		case "text_delta":
			if ev.AssistantMessageEvent.Delta != "" {
				st.mu.Lock()
				st.started = true
				st.currentMsgText.WriteString(ev.AssistantMessageEvent.Delta)
				st.mu.Unlock()
				if cb.OnTextDelta != nil {
					cb.OnTextDelta(ev.AssistantMessageEvent.Delta)
				}
			}
		case "thinking_delta":
			if ev.AssistantMessageEvent.Delta != "" {
				st.mu.Lock()
				st.started = true
				st.thinkingBuf.WriteString(ev.AssistantMessageEvent.Delta)
				st.mu.Unlock()
				if cb.OnThinkingDelta != nil {
					cb.OnThinkingDelta(ev.AssistantMessageEvent.Delta)
				}
			}
		}

	case "message_end":
		var ev struct {
			Message struct {
				Role         string          `json:"role"`
				StopReason   string          `json:"stopReason"`
				ErrorMessage string          `json:"errorMessage"`
				Usage        json.RawMessage `json:"usage"`
				Content      []struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Thinking string `json:"thinking"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(raw, &ev) == nil {
			switch ev.Message.Role {
			case "toolResult":
				// Pi's native safety bridge emits a synthetic tool result when a
				// truncated completion contained tool calls it refused to execute.
				// Only that bridge (or a real retry) may supersede the failure.
				st.mu.Lock()
				if st.recoveryArmed && st.errMsg != "" {
					st.recoveryReady = true
					st.recoveryArmed = false
				}
				st.mu.Unlock()
			case "assistant":
				endUsage, hasEndUsage := decodePiUsage(ev.Message.Usage)
				var authoritative strings.Builder
				hasToolCalls := false
				for _, part := range ev.Message.Content {
					switch part.Type {
					case "text":
						authoritative.WriteString(part.Text)
					case "toolCall", "tool_call", "toolUse":
						hasToolCalls = true
					}
				}
				stopReason := strings.TrimSpace(ev.Message.StopReason)
				success := false
				switch strings.ToLower(stopReason) {
				case "", "stop", "tooluse", "tool_calls", "function_call":
					success = true
				}
				st.mu.Lock()
				if hasEndUsage {
					if endUsage.Input != nil {
						st.promptTokens = int(*endUsage.Input)
					}
					if endUsage.Read != nil {
						st.cachedTokens = int(*endUsage.Read)
					}
					if endUsage.Output != nil {
						st.completionTokens = int(*endUsage.Output)
					}
				}
				txt := authoritative.String()
				if txt == "" {
					txt = st.currentMsgText.String()
				}
				committed := false
				if success {
					canCommit := st.errMsg == "" || st.recoveryReady
					if canCommit {
						if txt != "" {
							if st.finalAssistant != "" && !strings.HasSuffix(st.finalAssistant, "\n") {
								st.finalAssistant += "\n"
							}
							st.finalAssistant += txt
						}
						st.errMsg = ""
						st.recoveryArmed = false
						st.recoveryReady = false
						committed = true
					}
				} else {
					msg := ""
					switch strings.ToLower(stopReason) {
					case "error":
						msg = strings.TrimSpace(ev.Message.ErrorMessage)
						if msg == "" {
							msg = "pi assistant message failed (stopReason=error)"
						}
					case "aborted":
						msg = strings.TrimSpace(ev.Message.ErrorMessage)
						if msg == "" {
							msg = "pi assistant message aborted (stopReason=aborted)"
						}
					case "length":
						msg = "pi assistant response truncated (stopReason=length)"
					default:
						msg = fmt.Sprintf("pi assistant stopped unexpectedly (stopReason=%s)", stopReason)
					}
					if hasToolCalls || txt != "" {
						st.started = true
					}
					st.errMsg = msg
					st.recoveryArmed = hasToolCalls
					st.recoveryReady = false
				}
				st.mu.Unlock()
				var endMeterUsage *meter.Usage
				if hasEndUsage {
					endMeterUsage = &endUsage
				}
				emitted, finalUsage := st.meter.finish(cb, endMeterUsage, !budgetExpected)
				if emitted && cb.OnUsage != nil {
					pTok := usageCountOrZero(finalUsage.Input)
					oTok := usageCountOrZero(finalUsage.Output)
					if pTok > 0 || oTok > 0 {
						cb.OnUsage(pTok, usageCountOrZero(finalUsage.Read), oTok)
					}
				}
				if committed {
					if cb.OnCommitted != nil {
						cb.OnCommitted()
					}
				} else if cb.OnRollback != nil {
					cb.OnRollback()
				}
			}
		}

	case "tool_execution_start":
		st.mu.Lock()
		st.started = true
		st.mu.Unlock()
		var ev struct {
			ToolCallID string         `json:"toolCallId"`
			ToolName   string         `json:"toolName"`
			Args       map[string]any `json:"args"`
		}
		if json.Unmarshal(raw, &ev) == nil && cb.OnToolStart != nil {
			cb.OnToolStart(ev.ToolCallID, ev.ToolName, ev.Args)
		}

	case "tool_execution_end":
		var ev struct {
			ToolCallID string `json:"toolCallId"`
			ToolName   string `json:"toolName"`
			IsError    bool   `json:"isError"`
			Result     struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal(raw, &ev) == nil && cb.OnToolEnd != nil {
			var sb strings.Builder
			for _, p := range ev.Result.Content {
				if p.Type == "text" && p.Text != "" {
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(p.Text)
				}
			}
			cb.OnToolEnd(ev.ToolCallID, ev.ToolName, sb.String(), ev.IsError)
		}

	case "auto_retry_start":
		// agent_end is not the commit point: Pi may retry after an upstream
		// failure. Clear the failed attempt's error/uncommitted state while
		// preserving already committed assistant steps from earlier tool loops.
		st.mu.Lock()
		st.errMsg = ""
		st.recoveryArmed = false
		st.recoveryReady = false
		st.currentMsgText.Reset()
		st.thinkingBuf.Reset()
		st.mu.Unlock()
		st.meter.finish(cb, nil, false)
		if cb.OnReset != nil {
			cb.OnReset()
		}

	case "agent_settled":
		var ev struct {
			Aborted bool `json:"aborted"`
		}
		if json.Unmarshal(raw, &ev) == nil && ev.Aborted {
			st.mu.Lock()
			if st.errMsg == "" {
				st.errMsg = "pi rpc run aborted"
			}
			st.mu.Unlock()
		}
		st.meter.finish(cb, nil, false)
		c.turnMu.Lock()
		if c.settledCh == settledCh && c.settledCh != nil {
			close(c.settledCh)
			c.settledCh = nil
			c.streamActive = false
		}
		c.turnMu.Unlock()
	}
}

func (c *Client) sendCmd(ctx context.Context, payload map[string]any) (rpcResponse, error) {
	return c.sendToProcess(ctx, payload, nil)
}

// Never replay a discovered command on a replacement process: unregistered
// slash commands become ordinary, potentially billable model prompts.
func (c *Client) sendToProcess(ctx context.Context, payload map[string]any, expected chan struct{}) (rpcResponse, error) {
	c.ensureFreshProcess()
	c.procMu.Lock()
	if err := c.ensureProcessLocked(); err != nil {
		c.procMu.Unlock()
		return rpcResponse{}, err
	}
	if expected != nil && expected != c.procDone {
		c.procMu.Unlock()
		return rpcResponse{}, fmt.Errorf("Pi runtime changed during model selection")
	}
	id := fmt.Sprintf("pt-%d", c.reqSeq.Add(1))
	payload["id"] = id
	raw, err := json.Marshal(payload)
	if err != nil {
		c.procMu.Unlock()
		return rpcResponse{}, err
	}
	ch := make(chan rpcResponse, 1)
	c.pendingMu.Lock()
	c.pendingResp[id] = ch
	c.pendingMu.Unlock()

	_, wErr := c.stdin.Write(append(raw, '\n'))
	c.procMu.Unlock()
	if wErr != nil {
		c.pendingMu.Lock()
		delete(c.pendingResp, id)
		c.pendingMu.Unlock()
		return rpcResponse{}, wErr
	}

	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pendingResp, id)
		c.pendingMu.Unlock()
		return rpcResponse{}, ctx.Err()
	}
}

// ListModels returns the union of all models registered in `pi --mode rpc` AND all profile
// groups stored in `~/.pi/agent/provider-profiles.json` (read-only), formatted as `<provider>/<modelId>`.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var out []ModelInfo
	seen := make(map[string]int)

	addModel := func(m ModelInfo) {
		if m.Provider == "" || m.ModelID == "" {
			return
		}
		m.ID = m.Provider + "/" + m.ModelID
		if m.Name == "" {
			m.Name = m.ModelID
		}
		if idx, ok := seen[m.ID]; ok {
			if len(m.Input) > len(out[idx].Input) {
				out[idx].Input = m.Input
			}
			return
		}
		seen[m.ID] = len(out)
		out = append(out, m)
	}

	// 1. Read the selected agent directory's provider-profiles.json.
	src, sourceErr := c.resolveSource()
	if sourceErr != nil {
		return nil, "", sourceErr
	}
	activeFromFile := ""
	if agentDir := resolvePiAgentDir(c.dataDir, src); agentDir != "" {
		profPath := filepath.Join(agentDir, "provider-profiles.json")
		if raw, err := os.ReadFile(profPath); err == nil {
			var store struct {
				Active   string `json:"active"`
				Profiles map[string]struct {
					ContextWindow int    `json:"contextWindow"`
					Reasoning     bool   `json:"reasoning"`
					DefaultModel  string `json:"defaultModel"`
					Models        []struct {
						ID            string   `json:"id"`
						Name          string   `json:"name"`
						ContextWindow int      `json:"contextWindow"`
						Reasoning     *bool    `json:"reasoning"`
						Input         []string `json:"input"`
					} `json:"models"`
				} `json:"profiles"`
			}
			if json.Unmarshal(raw, &store) == nil {
				names := make([]string, 0, len(store.Profiles))
				for k := range store.Profiles {
					names = append(names, k)
				}
				sort.Strings(names)
				for _, pName := range names {
					prof := store.Profiles[pName]
					for _, pm := range prof.Models {
						cw := pm.ContextWindow
						if cw <= 0 {
							cw = prof.ContextWindow
						}
						rsn := prof.Reasoning
						if pm.Reasoning != nil {
							rsn = *pm.Reasoning
						}
						addModel(ModelInfo{
							Provider:      pName,
							ModelID:       pm.ID,
							Name:          pm.Name,
							ContextWindow: cw,
							Reasoning:     rsn,
							Input:         pm.Input,
							Source:        "profile",
						})
					}
					if pName == store.Active && len(prof.Models) > 0 {
						defID := prof.DefaultModel
						if defID == "" {
							defID = prof.Models[0].ID
						}
						activeFromFile = pName + "/" + defID
					}
				}
			}
		}
	}

	// 2. Query live `pi --mode rpc` for built-in / models.json / active extension models + current active state
	activeModel := activeFromFile
	resp, err := c.sendCmd(cmdCtx, map[string]any{"type": "get_available_models"})
	if err != nil {
		if len(out) > 0 {
			return out, activeModel, nil
		}
		return nil, "", err
	}
	if resp.Success {
		var data struct {
			Models []struct {
				Provider      string   `json:"provider"`
				ID            string   `json:"id"`
				Name          string   `json:"name"`
				ContextWindow int      `json:"contextWindow"`
				Reasoning     bool     `json:"reasoning"`
				Input         []string `json:"input"`
			} `json:"models"`
		}
		if json.Unmarshal(resp.Data, &data) == nil {
			for _, rm := range data.Models {
				addModel(ModelInfo{
					Provider:      rm.Provider,
					ModelID:       rm.ID,
					Name:          rm.Name,
					ContextWindow: rm.ContextWindow,
					Reasoning:     rm.Reasoning,
					Input:         rm.Input,
					Source:        "pi",
				})
			}
		}
	}
	if stResp, sErr := c.sendCmd(cmdCtx, map[string]any{"type": "get_state"}); sErr == nil && stResp.Success {
		var stateData struct {
			Model *struct {
				Provider string `json:"provider"`
				ID       string `json:"id"`
			} `json:"model"`
		}
		if json.Unmarshal(stResp.Data, &stateData) == nil && stateData.Model != nil && stateData.Model.ID != "" {
			// The headless RPC process starts with Pi's global default model, which may
			// be a stale built-in provider unrelated to the user's active provider
			// profile group. The active group in provider-profiles.json is the user's
			// real selection, so only fall back to Pi's state when no profile is active.
			if activeFromFile == "" {
				activeModel = stateData.Model.Provider + "/" + stateData.Model.ID
			}
		}
	}
	return out, activeModel, nil
}

func splitProviderModel(spec string) (provider, modelID string) {
	spec = strings.TrimSpace(spec)
	if idx := strings.IndexByte(spec, '/'); idx > 0 && idx < len(spec)-1 {
		return spec[:idx], spec[idx+1:]
	}
	return "", spec
}

// Only a declared external profile with an actual extension command can be
// activated via /switch. A skill or prompt template with this name is not it.
func (c *Client) profileSwitchProcess(ctx context.Context, provider, modelID string) chan struct{} {
	src, err := c.resolveSource()
	if err != nil || src.Kind != "external" || len(strings.Fields(provider)) != 1 {
		return nil
	}
	models, _, err := c.ListModels(ctx)
	if err != nil {
		return nil
	}
	for _, m := range models {
		if m.Source != "profile" || m.Provider != provider || m.ModelID != modelID {
			continue
		}
		c.procMu.Lock()
		current := c.procDone
		c.procMu.Unlock()
		if current == nil {
			return nil
		}
		resp, err := c.sendToProcess(ctx, map[string]any{"type": "get_commands"}, current)
		if err == nil && resp.Success && hasSwitchCommand(resp.Data) {
			return current
		}
		break
	}
	return nil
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
	provider, modelID := splitProviderModel(spec)
	if modelID == "" {
		return "", nil
	}
	if provider == "" {
		models, _, err := c.ListModels(ctx)
		if err != nil {
			return "", err
		}
		for _, m := range models {
			if m.ModelID == modelID {
				if provider != "" && provider != m.Provider {
					return "", fmt.Errorf("ambiguous model: %s; specify provider/model", modelID)
				}
				provider = m.Provider
			}
		}
		if provider == "" {
			return "", fmt.Errorf("Model not found: %s", modelID)
		}
	}

	// First try direct `set_model`
	resp, err := c.sendCmd(ctx, map[string]any{
		"type":     "set_model",
		"provider": provider,
		"modelId":  modelID,
	})
	if err != nil {
		return "", err
	}
	if !resp.Success {
		current := c.profileSwitchProcess(ctx, provider, modelID)
		if current == nil {
			return "", fmt.Errorf("Pi 切换模型 %s/%s 失败: %s", provider, modelID, resp.Error)
		}
		swResp, swErr := c.sendToProcess(ctx, map[string]any{"type": "prompt", "message": "/switch " + provider}, current)
		if swErr != nil {
			return "", swErr
		}
		if !swResp.Success || !isHandledDisposition(swResp.Data) {
			return "", fmt.Errorf("Pi profile switch not handled: %s", provider)
		}
		resp, err = c.sendCmd(ctx, map[string]any{
			"type":     "set_model",
			"provider": provider,
			"modelId":  modelID,
		})
		if err != nil {
			return "", err
		}
		if !resp.Success {
			return "", fmt.Errorf("Pi 切换模型 %s/%s 失败: %s", provider, modelID, resp.Error)
		}
	}
	return provider + "/" + modelID, nil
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
	c.procMu.Lock()
	running := c.cmd != nil && c.stdin != nil
	loaded := c.procResources
	c.procMu.Unlock()
	if len(res.Extensions) > 0 || res.MCPConfig != "" || (running && (len(loaded.Extensions) > 0 || loaded.MCPConfig != "")) {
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
		ProviderParams:  providerParams,
	}
	if req.SingleBatchInput > 0 {
		tc.SingleBatchInput = req.SingleBatchInput
	}
	if isolated && req.ContextWindow > 0 && req.SingleBatchInput <= 0 && (providerParams == nil || providerParams.MaxTokens == nil) {
		// Pi may set a 16K output default even for an explicitly smaller window.
		tc.DefaultReplyLimit = req.ContextWindow
	}
	if isolated || req.ContextWindow > 0 || req.SingleBatchInput > 0 {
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
		approval = nil
		tools = ToolHandlers{}
	}
	return tc, approval, tools
}

// RunTurn executes a full RP turn inside the user's real `pi --mode rpc` runtime.
func (c *Client) RunTurn(ctx context.Context, req TurnRequest) (TurnResult, error) {
	c.runMu.Lock()
	defer c.runMu.Unlock()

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
	if req.SingleBatchInput > 0 && (!c.SupportsSingleBatch() || req.ProviderParams == nil || req.ProviderParams.MaxTokens == nil || *req.ProviderParams.MaxTokens <= 0) {
		return TurnResult{}, errors.New("单批归档需要随包 Pi 与明确的输出上限")
	}
	// 0. Rebind Pi RPC process whenever the active card, card version, or
	// resolved grant set changes so prior card grants never leak across turns.
	c.setActiveScope(scope)
	// 1. Reset Pi ephemeral transcript so history comes strictly from TurnContext
	if nsResp, err := c.sendCmd(ctx, map[string]any{"type": "new_session"}); err != nil {
		return TurnResult{}, err
	} else if !nsResp.Success && nsResp.Error != "" {
		return TurnResult{}, fmt.Errorf("pi new_session failed: %s", nsResp.Error)
	}

	// 2. Ensure requested model & thinking level are selected
	activeModel := strings.TrimSpace(req.Model)
	if activeModel != "" {
		if resolved, mErr := c.SelectModel(ctx, activeModel); mErr != nil {
			return TurnResult{}, mErr
		} else if resolved != "" {
			activeModel = resolved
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
			resp, err := c.sendCmd(ctx, map[string]any{"type": command, "enabled": false})
			if err != nil {
				return TurnResult{}, err
			}
			if !resp.Success {
				return TurnResult{}, fmt.Errorf("Pi rejected %s", command)
			}
		}
	}
	// 3. Bind controls to this turn only. Never inject parameters into external Pi.
	providerParams := req.ProviderParams
	if providerParams != nil || req.ThinkingLevel != "" {
		if !src.Isolated {
			providerParams = nil
		}
		providerParams, err = c.configureThinking(ctx, req.ThinkingLevel, src.Isolated, providerParams)
		if err != nil {
			return TurnResult{}, err
		}
	}
	settledCh := make(chan struct{})
	st := &runStreamState{}

	c.turnMu.Lock()
	c.turnGen++
	turnGen := c.turnGen
	if c.uiPending == nil {
		c.uiPending = map[string]uint64{}
	} else {
		for id := range c.uiPending {
			delete(c.uiPending, id)
		}
	}
	activeTurn, activeApproval, activeTools := buildActiveTurn(req, src.Isolated, providerParams, turnGen)
	c.activeTurn = activeTurn
	c.activeApproval = activeApproval
	c.activeTools = activeTools
	c.streamCB = req.Callbacks
	c.streamState = st
	c.settledCh = settledCh
	c.streamActive = true
	c.turnMu.Unlock()

	defer func() {
		c.turnMu.Lock()
		cancelIDs := make([]string, 0, len(c.uiPending))
		for id, gen := range c.uiPending {
			if gen == turnGen {
				cancelIDs = append(cancelIDs, id)
				delete(c.uiPending, id)
			}
		}
		c.activeTurn = TurnContext{}
		c.activeApproval = nil
		c.activeTools = ToolHandlers{}
		c.streamCB = StreamCallbacks{}
		c.streamActive = false
		c.settledCh = nil
		c.turnMu.Unlock()
		c.cancelExtensionUIDialogs(cancelIDs)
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
	pResp, err := c.sendCmd(ctx, promptPayload)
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
	// suppresses callbacks, then asks Pi to abort, then drains the old stream
	// before a subsequent turn can start. If drain times out, the old process
	// instance is destroyed so late events cannot pollute the next turn.
	select {
	case <-settledCh:
	case <-ctx.Done():
		c.silenceStreamCallbacks(settledCh)
		abortCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _ = c.sendCmd(abortCtx, map[string]any{"type": "abort"})
		cancel()
		if !c.waitForStreamSettle(settledCh, 2*time.Second) {
			c.terminateActiveProcess()
			if !c.waitForStreamSettle(settledCh, 2*time.Second) {
				c.forceSettleStream(settledCh)
			}
		}
		return TurnResult{}, ctx.Err()
	}

	result, failure := finalizeRunResult(st, activeModel)
	st.mu.Lock()
	estimates := append([]contextbudget.Estimate(nil), st.estimates...)
	blocked := st.overBudget
	safe := !st.started && st.currentMsgText.Len() == 0 && st.finalAssistant == "" && st.thinkingBuf.Len() == 0 && len(estimates) == 1 && src.Isolated
	st.mu.Unlock()
	if req.OnEstimate != nil {
		for _, est := range estimates {
			req.OnEstimate(est)
		}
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
