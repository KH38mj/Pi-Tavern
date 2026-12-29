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
	"github.com/pi-tavern/pi-tavern/internal/toolcontract"
	"github.com/pi-tavern/pi-tavern/internal/workspace"
)

const (
	defaultMaxWorkers  = 4
	defaultIdleTimeout = 2 * time.Minute
)

// rpcWorker owns a single isolated `pi --mode rpc` subprocess and all of its
// per-turn state (turn context, tool handlers, stream callbacks, pending UI
// dialogs, and pending RPC command responses).
type rpcWorker struct {
	id          string
	bridgeToken string
	policyEpoch uint64

	// Immutable after start().
	procFingerprint string
	procResources   RuntimeResources
	procScope       ResourceScope

	// Pool lifecycle fields guarded by Client.poolMu.
	busy            bool
	idleSince       time.Time
	idleTimer       *time.Timer
	idleToken       uint64
	retireAfterTurn bool
	closed          bool

	// alive is set true before readLoop starts and false when readLoop exits
	// or close() terminates the worker. Reading it requires no mutex.
	alive atomic.Bool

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

	procMu   sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	procDone chan struct{}
	lastErr  string

	pendingMu   sync.Mutex
	pendingResp map[string]chan rpcResponse
	reqSeq      atomic.Int64

	onExit func(w *rpcWorker, errText string)
	procWG *sync.WaitGroup
}

// rpcBridgeRef points to the per-worker turn, UI, and process fields so that
// pooled *rpcWorker instances and legacy white-box *Client unit tests share
// identical bridge HTTP and JSONL dispatch logic without code duplication.
type rpcBridgeRef struct {
	turnMu         *sync.RWMutex
	activeTurn     *TurnContext
	activeApproval **ResourceApproval
	activeTools    *ToolHandlers
	streamActive   *bool
	streamCB       *StreamCallbacks
	streamState    **runStreamState
	settledCh      *chan struct{}
	turnGen        *uint64
	uiPending      *map[string]uint64
	procMu         *sync.Mutex
	stdin          *io.WriteCloser
	pendingMu      *sync.Mutex
	pendingResp    *map[string]chan rpcResponse
}

func (w *rpcWorker) ref() rpcBridgeRef {
	return rpcBridgeRef{
		turnMu:         &w.turnMu,
		activeTurn:     &w.activeTurn,
		activeApproval: &w.activeApproval,
		activeTools:    &w.activeTools,
		streamActive:   &w.streamActive,
		streamCB:       &w.streamCB,
		streamState:    &w.streamState,
		settledCh:      &w.settledCh,
		turnGen:        &w.turnGen,
		uiPending:      &w.uiPending,
		procMu:         &w.procMu,
		stdin:          &w.stdin,
		pendingMu:      &w.pendingMu,
		pendingResp:    &w.pendingResp,
	}
}

func newRandomToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (w *rpcWorker) isAlive() bool {
	return w != nil && w.alive.Load()
}

func (w *rpcWorker) stopIdleTimerLocked() {
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
}

// start launches the worker's Pi RPC subprocess. Callers invoke this outside
// Client.poolMu so heavy startup I/O never blocks concurrent requests or GetStatus.
func (w *rpcWorker) start(dataDir, extPath, bridgeURL string, src PiSource, agentDir string, resources RuntimeResources, fingerprint string) error {
	rpcWorkDir := filepath.Join(dataDir, "pi-rpc-cwd")
	if err := os.MkdirAll(rpcWorkDir, 0o755); err != nil {
		return err
	}
	args := buildRPCArgsWithResources(src, extPath, resources)
	cmdEnv, err := prepareChildEnv(dataDir, src, agentDir, bridgeURL, w.bridgeToken)
	if err != nil {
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
		_ = stdin.Close()
		return err
	}
	stderrBuf := &boundedBuffer{max: 8 * 1024}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start pi --mode rpc: %w", err)
	}
	done := make(chan struct{})
	w.procFingerprint = fingerprint
	w.procResources = resources
	w.procMu.Lock()
	w.cmd = cmd
	w.stdin = stdin
	w.procDone = done
	w.lastErr = ""
	w.procMu.Unlock()
	w.alive.Store(true)
	if w.procWG != nil {
		w.procWG.Add(1)
	}

	go w.readLoop(stdout, cmd, stderrBuf, done)
	return nil
}

func (w *rpcWorker) readLoop(stdout io.Reader, cmd *exec.Cmd, stderrBuf *boundedBuffer, done chan struct{}) {
	if w.procWG != nil {
		defer w.procWG.Done()
	}
	errText := w.ref().runReadLoop(stdout, cmd, stderrBuf, done, w.bridgeToken, func(errText string) {
		w.alive.Store(false)
		w.procMu.Lock()
		if w.cmd == cmd {
			w.cmd = nil
			w.stdin = nil
			w.procDone = nil
			if errText != "" {
				w.lastErr = errText
			}
			w.turnMu.Lock()
			for id := range w.uiPending {
				delete(w.uiPending, id)
			}
			w.turnMu.Unlock()
		}
		w.procMu.Unlock()
	})
	if w.onExit != nil {
		w.onExit(w, errText)
	}
}

func (r rpcBridgeRef) runReadLoop(stdout io.Reader, cmd *exec.Cmd, stderrBuf *boundedBuffer, done chan struct{}, redactToken string, onCmdExited func(errText string)) string {
	defer close(done)
	reader := bufio.NewReaderSize(stdout, 256*1024)
	protocolErr := ""
	for {
		line, err := readBoundedLine(reader, maxRPCFrameBytes)
		if len(line) > 0 {
			trimmed := trimFrameLine(line)
			if len(trimmed) > 0 {
				r.dispatchLine(trimmed)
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
	if redactToken != "" {
		errText = strings.ReplaceAll(errText, redactToken, "[redacted]")
	}

	if onCmdExited != nil {
		onCmdExited(errText)
	}

	r.pendingMu.Lock()
	for id, ch := range *r.pendingResp {
		select {
		case ch <- rpcResponse{ID: id, Type: "response", Success: false, Error: "pi rpc process exited: " + errText}:
		default:
		}
		delete(*r.pendingResp, id)
	}
	r.pendingMu.Unlock()

	var meterSt *runStreamState
	var meterCB StreamCallbacks
	var settledToClose chan struct{}
	r.turnMu.Lock()
	if *r.settledCh != nil {
		settledToClose = *r.settledCh
		if *r.streamState != nil {
			(*r.streamState).mu.Lock()
			if (*r.streamState).errMsg == "" {
				if errText != "" {
					(*r.streamState).errMsg = "pi rpc exited: " + errText
				} else {
					(*r.streamState).errMsg = "pi rpc exited before agent_settled"
				}
			}
			(*r.streamState).mu.Unlock()
			meterSt = *r.streamState
			meterCB = *r.streamCB
		}
		*r.settledCh = nil
		*r.streamActive = false
	}
	r.turnMu.Unlock()
	if meterSt != nil {
		meterSt.meter.finish(meterCB, nil, false)
	}
	if settledToClose != nil {
		close(settledToClose)
	}
	return errText
}

func (w *rpcWorker) failPendingResponses(message string) {
	w.pendingMu.Lock()
	for id, ch := range w.pendingResp {
		select {
		case ch <- rpcResponse{ID: id, Type: "response", Success: false, Error: message}:
		default:
		}
		delete(w.pendingResp, id)
	}
	w.pendingMu.Unlock()
}

// close gracefully closes stdin and waits for exit, escalating to process-tree
// termination if the worker does not exit promptly.
func (w *rpcWorker) close(reason string) {
	w.alive.Store(false)
	w.procMu.Lock()
	stdin := w.stdin
	cmd := w.cmd
	done := w.procDone
	w.stdin = nil
	w.procMu.Unlock()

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
	if reason != "" {
		w.failPendingResponses(reason)
	}
}

// terminate kills the worker's process tree immediately and waits up to 2s for
// readLoop to finish.
func (w *rpcWorker) terminate() {
	w.alive.Store(false)
	w.procMu.Lock()
	cmd := w.cmd
	done := w.procDone
	w.procMu.Unlock()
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

func (w *rpcWorker) sendCmd(ctx context.Context, payload map[string]any) (rpcResponse, error) {
	return w.sendToProcess(ctx, payload, nil)
}

// Never replay a discovered command on a replacement process: unregistered
// slash commands become ordinary, potentially billable model prompts.
func (w *rpcWorker) sendToProcess(ctx context.Context, payload map[string]any, expected chan struct{}) (rpcResponse, error) {
	w.procMu.Lock()
	if w.cmd == nil || w.stdin == nil {
		w.procMu.Unlock()
		return rpcResponse{}, errors.New("pi rpc process not running")
	}
	if expected != nil && expected != w.procDone {
		w.procMu.Unlock()
		return rpcResponse{}, fmt.Errorf("Pi runtime changed during model selection")
	}
	id := fmt.Sprintf("pt-%d", w.reqSeq.Add(1))
	payload["id"] = id
	raw, err := json.Marshal(payload)
	if err != nil {
		w.procMu.Unlock()
		return rpcResponse{}, err
	}
	ch := make(chan rpcResponse, 1)
	w.pendingMu.Lock()
	if w.pendingResp == nil {
		w.pendingResp = make(map[string]chan rpcResponse)
	}
	w.pendingResp[id] = ch
	w.pendingMu.Unlock()

	_, wErr := w.stdin.Write(append(raw, '\n'))
	w.procMu.Unlock()
	if wErr != nil {
		w.pendingMu.Lock()
		delete(w.pendingResp, id)
		w.pendingMu.Unlock()
		return rpcResponse{}, wErr
	}

	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		w.pendingMu.Lock()
		delete(w.pendingResp, id)
		w.pendingMu.Unlock()
		return rpcResponse{}, ctx.Err()
	}
}

func (w *rpcWorker) listModels(ctx context.Context, c *Client) ([]ModelInfo, string, error) {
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
	resp, err := w.sendCmd(cmdCtx, map[string]any{"type": "get_available_models"})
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
				API           string   `json:"api"`
				ContextWindow int      `json:"contextWindow"`
				MaxTokens     int      `json:"maxTokens"`
				Reasoning     bool     `json:"reasoning"`
				Input         []string `json:"input"`
			} `json:"models"`
		}
		if json.Unmarshal(resp.Data, &data) == nil {
			for _, rm := range data.Models {
				addModel(ModelInfo{
					Provider:       rm.Provider,
					ModelID:        rm.ID,
					Name:           rm.Name,
					API:            NormalizeAPI(rm.API),
					ContextWindow:  rm.ContextWindow,
					MaxOutput:      rm.MaxTokens,
					Reasoning:      rm.Reasoning,
					Input:          rm.Input,
					Source:         "pi",
					CatalogVisible: true,
				})
			}
		}
	}
	if stResp, sErr := w.sendCmd(cmdCtx, map[string]any{"type": "get_state"}); sErr == nil && stResp.Success {
		var stateData struct {
			Model *struct {
				Provider string `json:"provider"`
				ID       string `json:"id"`
			} `json:"model"`
		}
		if json.Unmarshal(stResp.Data, &stateData) == nil && stateData.Model != nil && stateData.Model.ID != "" {
			if activeFromFile == "" {
				activeModel = stateData.Model.Provider + "/" + stateData.Model.ID
			}
		}
	}
	return out, activeModel, nil
}

// Only a declared external profile with an actual extension command can be
// activated via /switch. A skill or prompt template with this name is not it.
func (w *rpcWorker) profileSwitchProcess(ctx context.Context, c *Client, provider, modelID string) chan struct{} {
	src, err := c.resolveSource()
	if err != nil || src.Kind != "external" || len(strings.Fields(provider)) != 1 {
		return nil
	}
	models, _, err := w.listModels(ctx, c)
	if err != nil {
		return nil
	}
	for _, m := range models {
		if m.Source != "profile" || m.Provider != provider || m.ModelID != modelID {
			continue
		}
		w.procMu.Lock()
		current := w.procDone
		w.procMu.Unlock()
		if current == nil {
			return nil
		}
		resp, err := w.sendToProcess(ctx, map[string]any{"type": "get_commands"}, current)
		if err == nil && resp.Success && hasSwitchCommand(resp.Data) {
			return current
		}
		break
	}
	return nil
}

func (w *rpcWorker) selectModel(ctx context.Context, c *Client, spec string) (string, error) {
	provider, modelID := splitProviderModel(spec)
	if modelID == "" {
		return "", nil
	}
	if provider == "" {
		models, _, err := w.listModels(ctx, c)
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
	resp, err := w.sendCmd(ctx, map[string]any{
		"type":     "set_model",
		"provider": provider,
		"modelId":  modelID,
	})
	if err != nil {
		return "", err
	}
	if !resp.Success {
		current := w.profileSwitchProcess(ctx, c, provider, modelID)
		if current == nil {
			return "", fmt.Errorf("Pi 切换模型 %s/%s 失败: %s", provider, modelID, resp.Error)
		}
		swResp, swErr := w.sendToProcess(ctx, map[string]any{"type": "prompt", "message": "/switch " + provider}, current)
		if swErr != nil {
			return "", swErr
		}
		if !swResp.Success || !isHandledDisposition(swResp.Data) {
			return "", fmt.Errorf("Pi profile switch not handled: %s", provider)
		}
		resp, err = w.sendCmd(ctx, map[string]any{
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

// --- Shared bridge HTTP handlers on rpcBridgeRef ---

func (r rpcBridgeRef) handleTurnContext(w http.ResponseWriter, _ *http.Request) {
	r.turnMu.RLock()
	tc := *r.activeTurn
	r.turnMu.RUnlock()
	_ = json.NewEncoder(w).Encode(tc)
}

func (r rpcBridgeRef) handleCompatNotes(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Notes []ParamCompatNote `json:"notes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16*1024)).Decode(&body); err != nil {
		http.Error(w, "invalid", http.StatusBadRequest)
		return
	}
	if len(body.Notes) > 32 {
		body.Notes = body.Notes[:32]
	}
	clean := make([]ParamCompatNote, 0, len(body.Notes))
	for _, n := range body.Notes {
		param := strings.TrimSpace(n.Param)
		action := strings.TrimSpace(n.Action)
		if param == "" || (action != "mapped" && action != "omitted" && action != "clamped") {
			continue
		}
		clean = append(clean, ParamCompatNote{
			API:    NormalizeAPI(n.API),
			Param:  param,
			Action: action,
			Target: strings.TrimSpace(n.Target),
			Reason: strings.TrimSpace(n.Reason),
		})
	}
	r.turnMu.RLock()
	st := *r.streamState
	r.turnMu.RUnlock()
	if st != nil && len(clean) > 0 {
		st.mu.Lock()
		st.compatNotes = mergeCompatNotes(st.compatNotes, clean)
		st.mu.Unlock()
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (r rpcBridgeRef) handlePreSendReject(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body PreSendConflict
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4*1024)).Decode(&body); err != nil {
		http.Error(w, "invalid", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(body.Code) != "thinking_budget_conflict" || body.MaxTokens < 0 || body.ThinkingBudget <= 0 {
		http.Error(w, "invalid", http.StatusBadRequest)
		return
	}
	switch strings.TrimSpace(body.Source) {
	case "preset", "model_cap", "window_default", "provider_default":
	default:
		body.Source = "provider_default"
	}

	r.turnMu.RLock()
	active := *r.activeTurn
	streamActive := *r.streamActive
	st := *r.streamState
	r.turnMu.RUnlock()

	if !streamActive || st == nil {
		http.Error(w, "stale", http.StatusConflict)
		return
	}
	if body.Turn != 0 && active.BudgetTurn != 0 && body.Turn != active.BudgetTurn {
		http.Error(w, "stale", http.StatusConflict)
		return
	}
	if active.window > 0 {
		body.Window = active.window
	} else if active.DefaultReplyLimit > 0 && body.Window <= 0 {
		body.Window = active.DefaultReplyLimit
	}
	if active.ModelMaxTokens > 0 {
		body.ModelMaxTokens = active.ModelMaxTokens
	}
	if active.TurnAPI != "" {
		body.API = active.TurnAPI
	}

	conflictErr := FormatPreSendConflictError(body)
	st.mu.Lock()
	if st.preSendErr == nil {
		st.preSendErr = conflictErr
	}
	st.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (r rpcBridgeRef) handleBudget(w http.ResponseWriter, req *http.Request) {
	var v struct {
		Turn  uint64
		Bytes int
		Reply int
		Tools bool
	}
	if req.Method != "POST" || json.NewDecoder(http.MaxBytesReader(w, req.Body, 512)).Decode(&v) != nil || v.Bytes <= 0 || v.Bytes > 1<<31-1 || v.Reply < 0 {
		http.Error(w, "invalid", 400)
		return
	}
	r.turnMu.RLock()
	if v.Turn == 0 || v.Turn != r.activeTurn.BudgetTurn || !*r.streamActive || *r.streamState == nil {
		r.turnMu.RUnlock()
		http.Error(w, "stale", 409)
		return
	}
	active := *r.activeTurn
	est := contextbudget.Measure(active.window, v.Bytes, v.Reply, v.Tools)
	st := *r.streamState
	cb := *r.streamCB
	singleBatch := active.SingleBatchInput > 0
	maxOut, maxOutSet := 0, active.ProviderParams != nil && active.ProviderParams.MaxTokens != nil
	if maxOutSet {
		maxOut = *active.ProviderParams.MaxTokens
	}
	st.mu.Lock()
	st.estimates = append(st.estimates, est)
	st.budgetAttempts++
	attemptNum := st.budgetAttempts
	isRetry := st.pendingRetry
	st.pendingRetry = false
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
	if allow && cb.PreSendBudget != nil {
		if err := cb.PreSendBudget(PreSendBudgetInfo{
			Turn:        v.Turn,
			Attempt:     attemptNum,
			Bytes:       v.Bytes,
			Reply:       v.Reply,
			Tools:       v.Tools,
			SingleBatch: singleBatch,
			IsRetry:     isRetry,
			Estimate:    est,
		}); err != nil {
			allow = false
			st.mu.Lock()
			st.overBudget = true
			st.preSendErr = err
			st.mu.Unlock()
		}
	}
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
	r.turnMu.RUnlock()
	if allow && !singleBatch {
		// The approved budget gate is the authoritative request start when
		// budgeting is on, even if message_start arrived earlier.
		st.meter.start(cb)
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"allow": allow})
}

func (r rpcBridgeRef) handleStrictVerify(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ViewID string `json:"viewId"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	active := r.activeTurn.Active
	strictView := r.activeTurn.StrictView
	activeViewID := strings.TrimSpace(r.activeTurn.ViewID)
	beforeReq := r.streamCB.OnBeforeRequest
	r.turnMu.RUnlock()
	if !active || !strictView || activeViewID == "" || strings.TrimSpace(body.ViewID) != activeViewID {
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "reason": "严格视角标识无效或已过期"})
		return
	}
	if beforeReq != nil {
		if err := beforeReq(); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "reason": err.Error()})
			return
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
}

func (r rpcBridgeRef) handleToolApproval(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ToolName   string          `json:"toolName"`
		ToolCallID string          `json:"toolCallId"`
		ViewID     string          `json:"viewId"`
		Input      json.RawMessage `json:"input"`
	}
	decodeErr := json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	approval := *r.activeApproval
	active := r.activeTurn.Active
	singleBatch := r.activeTurn.SingleBatchInput > 0
	strictView := r.activeTurn.StrictView
	activeViewID := strings.TrimSpace(r.activeTurn.ViewID)
	strictAllowed := append([]string(nil), r.activeTurn.StrictAllowedTools...)
	disabledTools := append([]string(nil), r.activeTurn.DisabledTools...)
	beforeTool := r.streamCB.OnBeforeTool
	r.turnMu.RUnlock()
	allowed := true
	reason := ""
	for _, dt := range disabledTools {
		if dt == body.ToolName {
			allowed = false
			reason = "实验控制已禁用工具: " + body.ToolName
			break
		}
	}
	if !allowed {
		// Already denied by per-turn disabledTools control.
	} else if strictView {
		if !active || activeViewID == "" || strings.TrimSpace(body.ViewID) != activeViewID {
			allowed = false
			reason = "严格视角标识无效或已过期"
		} else if err := toolcontract.ValidateStrictViewToolCall(body.ToolName, body.Input, strictAllowed); err != nil {
			allowed = false
			reason = err.Error()
		} else if approval != nil {
			if err := approval.Revoked(); err != nil {
				allowed = false
				reason = err.Error()
			}
		}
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
}

func (r rpcBridgeRef) handleToolCardLore(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID string `json:"callId"`
		Query  string `json:"query"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	strictView := r.activeTurn.StrictView
	strictAllowed := append([]string(nil), r.activeTurn.StrictAllowedTools...)
	fn, fnCall := r.activeTools.OnCardLore, r.activeTools.OnCardLoreCall
	r.turnMu.RUnlock()
	if strictView {
		if err := toolcontract.ValidateStrictViewToolCall(toolcontract.ToolCardLore, nil, strictAllowed); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
	}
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
}

func (r rpcBridgeRef) handleToolUpdateVars(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID string         `json:"callId"`
		Patch  map[string]any `json:"patch"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	fn, fnCall := r.activeTools.OnUpdateVars, r.activeTools.OnUpdateVarsCall
	r.turnMu.RUnlock()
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
}

func (r rpcBridgeRef) handleToolPresetTool(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID    string         `json:"callId"`
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	fn, fnCall := r.activeTools.OnPresetTool, r.activeTools.OnPresetToolCall
	r.turnMu.RUnlock()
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
}

func (r rpcBridgeRef) handleToolRecallHistory(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID     string `json:"callId"`
		StartFloor int    `json:"start_floor"`
		EndFloor   int    `json:"end_floor"`
		Query      string `json:"query"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	strictView := r.activeTurn.StrictView
	strictAllowed := append([]string(nil), r.activeTurn.StrictAllowedTools...)
	fn, fnCall := r.activeTools.OnRecallHistory, r.activeTools.OnRecallHistoryCall
	r.turnMu.RUnlock()
	if strictView {
		if err := toolcontract.ValidateStrictViewToolCall(toolcontract.ToolRecallHistory, nil, strictAllowed); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
	}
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
}

func (r rpcBridgeRef) handleToolMemoryStore(w http.ResponseWriter, req *http.Request) {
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
	_ = json.NewDecoder(req.Body).Decode(&body)
	r.turnMu.RLock()
	strictView := r.activeTurn.StrictView
	strictAllowed := append([]string(nil), r.activeTurn.StrictAllowedTools...)
	fn, fnCall := r.activeTools.OnMemoryStore, r.activeTools.OnMemoryStoreCall
	r.turnMu.RUnlock()
	if strictView {
		rawAction, _ := json.Marshal(map[string]string{"action": body.Action})
		if err := toolcontract.ValidateStrictViewToolCall(toolcontract.ToolMemoryStore, rawAction, strictAllowed); err != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: " + err.Error(), "isError": true})
			return
		}
	}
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
}

func (r rpcBridgeRef) handleToolSkillRead(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID string `json:"callId"`
		Name   string `json:"name"`
		ID     string `json:"id"`
		Path   string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16*1024)).Decode(&body); err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid skill_read request", "isError": true})
		return
	}
	r.turnMu.RLock()
	approval := *r.activeApproval
	strictView := r.activeTurn.StrictView
	singleBatch := r.activeTurn.SingleBatchInput > 0
	window := r.activeTurn.window
	r.turnMu.RUnlock()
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
}

func (r rpcBridgeRef) handleToolWorkspaceList(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID string `json:"callId"`
		workspace.ListRequest
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16*1024)).Decode(&body); err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid workspace_list request", "isError": true})
		return
	}
	r.turnMu.RLock()
	strictView := r.activeTurn.StrictView
	singleBatch := r.activeTurn.SingleBatchInput > 0
	approval := *r.activeApproval
	fn := r.activeTools.OnWorkspaceListCall
	r.turnMu.RUnlock()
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
}

func (r rpcBridgeRef) handleToolWorkspaceRead(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID string `json:"callId"`
		workspace.ReadRequest
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16*1024)).Decode(&body); err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid workspace_read request", "isError": true})
		return
	}
	r.turnMu.RLock()
	strictView := r.activeTurn.StrictView
	singleBatch := r.activeTurn.SingleBatchInput > 0
	approval := *r.activeApproval
	fn := r.activeTools.OnWorkspaceReadCall
	r.turnMu.RUnlock()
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
}

func (r rpcBridgeRef) handleToolWorkspaceSearch(w http.ResponseWriter, req *http.Request) {
	var body struct {
		CallID string `json:"callId"`
		workspace.SearchRequest
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16*1024)).Decode(&body); err != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": "Error: invalid workspace_search request", "isError": true})
		return
	}
	r.turnMu.RLock()
	strictView := r.activeTurn.StrictView
	singleBatch := r.activeTurn.SingleBatchInput > 0
	approval := *r.activeApproval
	fn := r.activeTools.OnWorkspaceSearchCall
	r.turnMu.RUnlock()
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
}

// --- Shared protocol & UI helpers on rpcBridgeRef ---

func (r rpcBridgeRef) silenceStreamCallbacks(settledCh chan struct{}) {
	r.turnMu.Lock()
	if *r.settledCh == settledCh {
		// Text/tool callbacks are muted after cancel, but metering must still be
		// able to close the in-flight request as unknown rather than drop it, and
		// pre-send/pre-execution gates must keep gating late requests and tool calls.
		*r.streamCB = StreamCallbacks{
			OnMeter:       r.streamCB.OnMeter,
			OnBeforeTool:  r.streamCB.OnBeforeTool,
			PreSendBudget: r.streamCB.PreSendBudget,
		}
	}
	r.turnMu.Unlock()
}

func (r rpcBridgeRef) forceSettleStream(settledCh chan struct{}) {
	var meterSt *runStreamState
	var meterCB StreamCallbacks
	matched := false
	r.turnMu.Lock()
	if settledCh != nil && *r.settledCh == settledCh {
		matched = true
		meterSt = *r.streamState
		meterCB = *r.streamCB
		*r.settledCh = nil
		*r.streamActive = false
	}
	r.turnMu.Unlock()
	if meterSt != nil {
		meterSt.meter.finish(meterCB, nil, false)
	}
	if matched {
		close(settledCh)
	}
}

func (r rpcBridgeRef) handleExtensionUIRequest(req ExtensionUIRequest) {
	r.turnMu.RLock()
	cb := r.streamCB.OnExtensionUIRequest
	active := *r.streamActive
	gen := *r.turnGen
	r.turnMu.RUnlock()

	if !req.IsDialog() {
		if active && cb != nil {
			go func() { _, _ = cb(req) }()
		}
		return
	}
	if req.ID == "" {
		return
	}
	if !active || cb == nil {
		r.cancelExtensionUIDialogs([]string{req.ID})
		return
	}

	r.turnMu.Lock()
	if !*r.streamActive || *r.turnGen != gen {
		r.turnMu.Unlock()
		r.cancelExtensionUIDialogs([]string{req.ID})
		return
	}
	if *r.uiPending == nil {
		*r.uiPending = map[string]uint64{}
	}
	(*r.uiPending)[req.ID] = gen
	r.turnMu.Unlock()

	if req.Timeout > 0 {
		time.AfterFunc(time.Duration(req.Timeout)*time.Millisecond, func() {
			r.turnMu.Lock()
			if pendingGen, ok := (*r.uiPending)[req.ID]; ok && pendingGen == gen {
				delete(*r.uiPending, req.ID)
			}
			r.turnMu.Unlock()
		})
	}

	go func() {
		resp, ok := cb(req)
		if !ok {
			resp = ExtensionUIResponse{Cancelled: true}
		}
		r.completeExtensionUIResponse(req.ID, gen, resp)
	}()
}

func (r rpcBridgeRef) completeExtensionUIResponse(id string, gen uint64, resp ExtensionUIResponse) {
	r.turnMu.Lock()
	pendingGen, ok := (*r.uiPending)[id]
	if ok && pendingGen == gen {
		delete(*r.uiPending, id)
	} else {
		ok = false
	}
	r.turnMu.Unlock()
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
	r.writeUIPayload(payload)
}

func (r rpcBridgeRef) cancelExtensionUIDialogs(ids []string) {
	if len(ids) == 0 {
		return
	}
	r.procMu.Lock()
	defer r.procMu.Unlock()
	if *r.stdin == nil {
		return
	}
	for _, id := range ids {
		b, _ := json.Marshal(map[string]any{"type": "extension_ui_response", "id": id, "cancelled": true})
		_, _ = (*r.stdin).Write(append(b, '\n'))
	}
}

func (r rpcBridgeRef) writeUIPayload(payload map[string]any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	r.procMu.Lock()
	if *r.stdin != nil {
		_, _ = (*r.stdin).Write(append(b, '\n'))
	}
	r.procMu.Unlock()
}

func (r rpcBridgeRef) dispatchLine(raw []byte) {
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
		r.handleExtensionUIRequest(req)
		return
	}

	if head.Type == "response" && head.ID != "" {
		var resp rpcResponse
		if json.Unmarshal(raw, &resp) == nil {
			r.pendingMu.Lock()
			ch, ok := (*r.pendingResp)[head.ID]
			if ok {
				delete(*r.pendingResp, head.ID)
			}
			r.pendingMu.Unlock()
			if ok {
				ch <- resp
			}
		}
		return
	}

	r.turnMu.RLock()
	active := *r.streamActive
	cb := *r.streamCB
	st := *r.streamState
	settledCh := *r.settledCh
	budgetExpected := r.activeTurn.BudgetTurn != 0
	r.turnMu.RUnlock()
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
				hasThinking := false
				for _, part := range ev.Message.Content {
					switch part.Type {
					case "text":
						authoritative.WriteString(part.Text)
					case "thinking":
						if part.Thinking != "" {
							hasThinking = true
						}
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
				txt := authoritative.String()
				if txt == "" {
					txt = st.currentMsgText.String()
				}
				hasOutputContent := hasToolCalls || txt != "" || hasThinking || st.thinkingBuf.Len() > 0
				hasInputPayload := budgetExpected || st.budgetAttempts > 0 || len(st.estimates) > 0 || active
				if hasEndUsage {
					endUsage, hasEndUsage = normalizePiEndUsage(endUsage, hasOutputContent, hasInputPayload)
				}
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
				emitted, finalUsage := st.meter.finishAuthoritative(cb, endMeterUsage, hasInputPayload, hasOutputContent, !budgetExpected)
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
		st.mu.Lock()
		st.errMsg = ""
		st.recoveryArmed = false
		st.recoveryReady = false
		st.pendingRetry = true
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
		r.turnMu.Lock()
		if *r.settledCh == settledCh && *r.settledCh != nil {
			close(*r.settledCh)
			*r.settledCh = nil
			*r.streamActive = false
		}
		r.turnMu.Unlock()
	}
}
