//go:build w9eval

package agent

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	HeaderW9MeterToken = "X-Pi-Tavern-W9-Meter-Token"
	minW9MeterTokenLen = 16
)

// ValidateW9MeterLoopbackURL verifies that rawURL points strictly to a local
// loopback HTTP endpoint (127.0.0.1, ::1, or localhost) with no userinfo.
func ValidateW9MeterLoopbackURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("w9_meter_invalid_url: empty url")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("w9_meter_invalid_url: %w", err)
	}
	if u.Scheme != "http" {
		return "", fmt.Errorf("w9_meter_invalid_url: unsupported scheme %q (loopback http only)", u.Scheme)
	}
	if u.User != nil {
		return "", errors.New("w9_meter_invalid_url: userinfo not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("w9_meter_invalid_url: missing host")
	}
	if strings.EqualFold(host, "localhost") {
		return strings.TrimRight(trimmed, "/"), nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return "", fmt.Errorf("w9_meter_invalid_url: non-loopback host %q rejected", host)
	}
	return strings.TrimRight(trimmed, "/"), nil
}

// W9HTTPBatchMeterClient is a fail-closed HTTP client for the trusted cross-process
// W9 batch metering point. It only connects to loopback, never follows redirects,
// and fails closed on any network, auth, or protocol error.
type W9HTTPBatchMeterClient struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewW9HTTPBatchMeterClient constructs a loopback-only batch meter client.
func NewW9HTTPBatchMeterClient(baseURL, token string) (*W9HTTPBatchMeterClient, error) {
	cleanURL, err := ValidateW9MeterLoopbackURL(baseURL)
	if err != nil {
		return nil, err
	}
	tok := strings.TrimSpace(token)
	if len(tok) < minW9MeterTokenLen {
		return nil, fmt.Errorf("w9_meter_invalid_token: token length must be >= %d", minW9MeterTokenLen)
	}
	return &W9HTTPBatchMeterClient{
		baseURL: cleanURL,
		token:   tok,
		client: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				Proxy: nil, // Never route loopback metering through any proxy.
				DialContext: (&net.Dialer{
					Timeout:   2 * time.Second,
					KeepAlive: 15 * time.Second,
				}).DialContext,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("w9_meter_redirect_blocked")
			},
		},
	}, nil
}

type w9MeterReserveResponse struct {
	OK            bool   `json:"ok"`
	ReservationID string `json:"reservation_id,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

func (c *W9HTTPBatchMeterClient) Reserve(ctx context.Context, req W9ExternalReserveRequest) (string, error) {
	if c == nil {
		return "", errors.New("w9_meter_uninitialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("w9_meter_marshal_reserve: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/w9-meter/reserve", bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("w9_meter_new_request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(HeaderW9MeterToken, c.token)

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("w9_meter_unreachable: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var out w9MeterReserveResponse
	_ = json.Unmarshal(body, &out)
	if resp.StatusCode != http.StatusOK || !out.OK || strings.TrimSpace(out.ReservationID) == "" {
		reason := strings.TrimSpace(out.Reason)
		if reason == "" {
			reason = fmt.Sprintf("http_status=%d", resp.StatusCode)
		}
		return "", fmt.Errorf("w9_meter_denied: %s", reason)
	}
	return out.ReservationID, nil
}

func (c *W9HTTPBatchMeterClient) Settle(req W9ExternalSettleRequest) error {
	if c == nil {
		return errors.New("w9_meter_uninitialized")
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("w9_meter_marshal_settle: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/w9-meter/settle", bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("w9_meter_new_settle_request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(HeaderW9MeterToken, c.token)

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("w9_meter_settle_unreachable: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("w9_meter_settle_failed: http_status=%d", resp.StatusCode)
	}
	return nil
}

// RecordToolReturn posts an independent host-side tool execution return to the
// trusted loopback batch meter in w9eval mode.
func (c *W9HTTPBatchMeterClient) RecordToolReturn(rec W9ExternalToolReturnRecord) error {
	if c == nil {
		return errors.New("w9_meter_uninitialized")
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("w9_meter_marshal_tool_return: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/w9-meter/tool-return", bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("w9_meter_new_tool_return_request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(HeaderW9MeterToken, c.token)

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("w9_meter_tool_return_unreachable: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("w9_meter_tool_return_failed: http_status=%d", resp.StatusCode)
	}
	return nil
}

// W9BatchMeterSpec defines an explicitly registered batch on W9BatchMeterServer.
// Unknown batch IDs are NEVER auto-opened.
type W9BatchMeterSpec struct {
	BatchID           string   `json:"batch_id"`
	PricingMode       string   `json:"pricing_mode"`
	PlanHash          string   `json:"plan_hash,omitempty"`
	MaxBatchHTTP      int      `json:"max_batch_http"`
	MaxBatchUSD       *float64 `json:"max_batch_usd,omitempty"`
	MaxBatchInTokens  int64    `json:"max_batch_in_tokens,omitempty"`
	MaxBatchOutTokens int64    `json:"max_batch_out_tokens,omitempty"`
}

// W9BatchMeterSnapshot is the sanitized status snapshot for a registered batch.
type W9BatchMeterSnapshot struct {
	BatchID              string  `json:"batch_id"`
	PricingMode          string  `json:"pricing_mode"`
	PlanHash             string  `json:"plan_hash,omitempty"`
	Revoked              bool    `json:"revoked"`
	MaxBatchHTTP         int     `json:"max_batch_http"`
	MaxBatchUSD          *float64 `json:"max_batch_usd,omitempty"`
	ReservedHTTP         int     `json:"reserved_http"`
	SettledCount         int     `json:"settled_count"`
	DuplicateSettleCalls int     `json:"duplicate_settle_calls"`
	FailedCount          int     `json:"failed_count"`
	DeniedCount          int     `json:"denied_count"`
	PendingReservedUSD   float64 `json:"pending_reserved_usd"`
	SettledUSD           float64 `json:"settled_usd"`
	HeldUnknownUSD       float64 `json:"held_unknown_usd"`
	InputTokens          int64   `json:"input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	HeldInputTokens      int64   `json:"held_input_tokens"`
	HeldOutputTokens     int64   `json:"held_output_tokens"`
	PendingInputTokens   int64   `json:"pending_input_tokens"`
	PendingOutputTokens  int64   `json:"pending_output_tokens"`
	CacheReadTokens      int64   `json:"cache_read_tokens"`
	CacheWriteTokens     int64   `json:"cache_write_tokens"`
}

type w9MeterReservationState struct {
	inUpper   int64
	outUpper  int64
	costUpper float64
	hasCost   bool
	settled   bool
}

type w9MeterBatchState struct {
	spec         W9BatchMeterSpec
	revoked      bool
	snap         W9BatchMeterSnapshot
	nextSeq      int64
	reservations map[string]*w9MeterReservationState
	toolReturns  []W9ExternalToolReturnRecord
}

// W9BatchMeterServer is an in-process HTTP server implementing the trusted
// cross-process batch metering protocol for w9eval tests and runners.
type W9BatchMeterServer struct {
	token   string
	mu      sync.Mutex
	batches map[string]*w9MeterBatchState
}

// NewW9BatchMeterServer creates a new authenticated batch meter HTTP handler.
func NewW9BatchMeterServer(token string) (*W9BatchMeterServer, error) {
	tok := strings.TrimSpace(token)
	if len(tok) < minW9MeterTokenLen {
		return nil, fmt.Errorf("w9_meter_invalid_token: token length must be >= %d", minW9MeterTokenLen)
	}
	return &W9BatchMeterServer{
		token:   tok,
		batches: make(map[string]*w9MeterBatchState),
	}, nil
}

// RegisterBatch explicitly registers a batch. Unknown batch IDs are never auto-opened.
func (s *W9BatchMeterServer) RegisterBatch(spec W9BatchMeterSpec) error {
	id := strings.TrimSpace(spec.BatchID)
	if id == "" {
		return errors.New("w9_meter_invalid_batch: empty batch_id")
	}
	if spec.PricingMode == "" {
		spec.PricingMode = W9PricingModeSyntheticRehearsal
	}
	if spec.PricingMode != W9PricingModeSyntheticRehearsal && spec.PricingMode != W9PricingModeLiveAuthorized {
		return fmt.Errorf("w9_meter_invalid_batch: invalid pricing_mode %q", spec.PricingMode)
	}
	if spec.MaxBatchHTTP <= 0 {
		return errors.New("w9_meter_invalid_batch: max_batch_http must be positive")
	}
	if spec.MaxBatchUSD != nil && (math.IsNaN(*spec.MaxBatchUSD) || math.IsInf(*spec.MaxBatchUSD, 0) || *spec.MaxBatchUSD < 0) {
		return errors.New("w9_meter_invalid_batch: invalid max_batch_usd")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.batches[id]; exists {
		return fmt.Errorf("w9_meter_invalid_batch: batch_id %q already registered", id)
	}
	var usdCopy *float64
	if spec.MaxBatchUSD != nil {
		v := *spec.MaxBatchUSD
		usdCopy = &v
	}
	spec.BatchID = id
	spec.MaxBatchUSD = usdCopy
	s.batches[id] = &w9MeterBatchState{
		spec: spec,
		snap: W9BatchMeterSnapshot{
			BatchID:      id,
			PricingMode:  spec.PricingMode,
			PlanHash:     spec.PlanHash,
			MaxBatchHTTP: spec.MaxBatchHTTP,
			MaxBatchUSD:  usdCopy,
		},
		reservations: make(map[string]*w9MeterReservationState),
	}
	return nil
}

// RevokeBatch immediately stops all further reservations for batchID.
func (s *W9BatchMeterServer) RevokeBatch(batchID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.batches[batchID]; ok {
		b.revoked = true
		b.snap.Revoked = true
	}
}

// Snapshot returns a race-safe snapshot for batchID.
func (s *W9BatchMeterServer) Snapshot(batchID string) (W9BatchMeterSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.batches[batchID]
	if !ok {
		return W9BatchMeterSnapshot{}, false
	}
	out := b.snap
	if b.snap.MaxBatchUSD != nil {
		v := *b.snap.MaxBatchUSD
		out.MaxBatchUSD = &v
	}
	return out, true
}

func (s *W9BatchMeterServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get(HeaderW9MeterToken)
	if subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) != 1 {
		writeMeterJSON(w, http.StatusForbidden, map[string]any{"ok": false, "reason": "unauthorized"})
		return
	}
	switch r.URL.Path {
	case "/w9-meter/reserve":
		if r.Method != http.MethodPost {
			writeMeterJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "reason": "method_not_allowed"})
			return
		}
		s.handleReserve(w, r)
	case "/w9-meter/settle":
		if r.Method != http.MethodPost {
			writeMeterJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "reason": "method_not_allowed"})
			return
		}
		s.handleSettle(w, r)
	case "/w9-meter/tool-return":
		if r.Method != http.MethodPost {
			writeMeterJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "reason": "method_not_allowed"})
			return
		}
		s.handleToolReturn(w, r)
	case "/w9-meter/revoke":
		if r.Method != http.MethodPost {
			writeMeterJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "reason": "method_not_allowed"})
			return
		}
		var req struct {
			BatchID string `json:"batch_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.BatchID) == "" {
			writeMeterJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "reason": "invalid_revoke_request"})
			return
		}
		s.RevokeBatch(req.BatchID)
		writeMeterJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "/w9-meter/status":
		batchID := strings.TrimSpace(r.URL.Query().Get("batch_id"))
		snap, ok := s.Snapshot(batchID)
		if !ok {
			writeMeterJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown_batch_id"})
			return
		}
		writeMeterJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snap})
	default:
		writeMeterJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "not_found"})
	}
}

func (s *W9BatchMeterServer) handleReserve(w http.ResponseWriter, r *http.Request) {
	var req W9ExternalReserveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeMeterJSON(w, http.StatusBadRequest, w9MeterReserveResponse{OK: false, Reason: "invalid_json"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	b, ok := s.batches[req.BatchID]
	if !ok {
		writeMeterJSON(w, http.StatusNotFound, w9MeterReserveResponse{OK: false, Reason: "unknown_batch_id"})
		return
	}
	if b.revoked {
		b.snap.DeniedCount++
		writeMeterJSON(w, http.StatusForbidden, w9MeterReserveResponse{OK: false, Reason: "batch_revoked"})
		return
	}
	reqMode := req.PricingMode
	if reqMode == "" {
		reqMode = W9PricingModeSyntheticRehearsal
	}
	if reqMode != b.spec.PricingMode {
		b.snap.DeniedCount++
		writeMeterJSON(w, http.StatusForbidden, w9MeterReserveResponse{
			OK:     false,
			Reason: fmt.Sprintf("pricing_mode_mismatch:got=%s,want=%s", reqMode, b.spec.PricingMode),
		})
		return
	}
	if b.snap.ReservedHTTP+1 > b.spec.MaxBatchHTTP {
		b.snap.DeniedCount++
		writeMeterJSON(w, http.StatusTooManyRequests, w9MeterReserveResponse{
			OK:     false,
			Reason: fmt.Sprintf("batch_http_exhausted:%d/%d", b.snap.ReservedHTTP, b.spec.MaxBatchHTTP),
		})
		return
	}
	if b.spec.MaxBatchInTokens > 0 {
		committedIn := b.snap.InputTokens + b.snap.HeldInputTokens + b.snap.PendingInputTokens
		if committedIn+req.InUpperTokens > b.spec.MaxBatchInTokens || committedIn >= b.spec.MaxBatchInTokens {
			b.snap.DeniedCount++
			writeMeterJSON(w, http.StatusTooManyRequests, w9MeterReserveResponse{
				OK:     false,
				Reason: fmt.Sprintf("batch_input_tokens_exhausted:%d+%d/%d", committedIn, req.InUpperTokens, b.spec.MaxBatchInTokens),
			})
			return
		}
	}
	if b.spec.MaxBatchOutTokens > 0 {
		committedOut := b.snap.OutputTokens + b.snap.HeldOutputTokens + b.snap.PendingOutputTokens
		if committedOut+req.OutUpperTokens > b.spec.MaxBatchOutTokens || committedOut >= b.spec.MaxBatchOutTokens {
			b.snap.DeniedCount++
			writeMeterJSON(w, http.StatusTooManyRequests, w9MeterReserveResponse{
				OK:     false,
				Reason: fmt.Sprintf("batch_output_tokens_exhausted:%d+%d/%d", committedOut, req.OutUpperTokens, b.spec.MaxBatchOutTokens),
			})
			return
		}
	}
	if b.spec.MaxBatchUSD != nil {
		if !req.HasCost || math.IsNaN(req.CostUpperUSD) || math.IsInf(req.CostUpperUSD, 0) || req.CostUpperUSD < 0 {
			b.snap.DeniedCount++
			writeMeterJSON(w, http.StatusBadRequest, w9MeterReserveResponse{OK: false, Reason: "missing_or_invalid_cost_upper"})
			return
		}
		const eps = 1e-12
		committedUSD := b.snap.SettledUSD + b.snap.HeldUnknownUSD + b.snap.PendingReservedUSD
		if committedUSD+req.CostUpperUSD > *b.spec.MaxBatchUSD+eps {
			b.snap.DeniedCount++
			writeMeterJSON(w, http.StatusTooManyRequests, w9MeterReserveResponse{
				OK:     false,
				Reason: fmt.Sprintf("batch_usd_exhausted:%.6f+%.6f/%.6f", committedUSD, req.CostUpperUSD, *b.spec.MaxBatchUSD),
			})
			return
		}
	}

	b.nextSeq++
	resvID := fmt.Sprintf("%s-r%04d", b.spec.BatchID, b.nextSeq)
	b.snap.ReservedHTTP++
	b.snap.PendingInputTokens += req.InUpperTokens
	b.snap.PendingOutputTokens += req.OutUpperTokens
	if req.HasCost {
		b.snap.PendingReservedUSD += req.CostUpperUSD
	}
	b.reservations[resvID] = &w9MeterReservationState{
		inUpper:   req.InUpperTokens,
		outUpper:  req.OutUpperTokens,
		costUpper: req.CostUpperUSD,
		hasCost:   req.HasCost,
	}
	writeMeterJSON(w, http.StatusOK, w9MeterReserveResponse{OK: true, ReservationID: resvID})
}

func (s *W9BatchMeterServer) handleSettle(w http.ResponseWriter, r *http.Request) {
	var req W9ExternalSettleRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeMeterJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "reason": "invalid_json"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	b, ok := s.batches[req.BatchID]
	if !ok {
		writeMeterJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown_batch_id"})
		return
	}
	resv, ok := b.reservations[req.ReservationID]
	if !ok {
		writeMeterJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown_reservation_id"})
		return
	}
	if resv.settled {
		b.snap.DuplicateSettleCalls++
		writeMeterJSON(w, http.StatusOK, map[string]any{"ok": true, "idempotent": true})
		return
	}
	resv.settled = true
	b.snap.SettledCount++
	if req.Failed {
		b.snap.FailedCount++
	}
	b.snap.PendingInputTokens -= resv.inUpper
	if b.snap.PendingInputTokens < 0 {
		b.snap.PendingInputTokens = 0
	}
	b.snap.PendingOutputTokens -= resv.outUpper
	if b.snap.PendingOutputTokens < 0 {
		b.snap.PendingOutputTokens = 0
	}
	if req.HasInput {
		b.snap.InputTokens += req.InputTokens
	} else {
		b.snap.HeldInputTokens += resv.inUpper
	}
	if req.HasOutput {
		b.snap.OutputTokens += req.OutputTokens
	} else {
		b.snap.HeldOutputTokens += resv.outUpper
	}
	if req.HasCacheRead && req.CacheReadTokens > 0 {
		b.snap.CacheReadTokens += req.CacheReadTokens
	}
	if req.HasCacheWrite && req.CacheWriteTokens > 0 {
		b.snap.CacheWriteTokens += req.CacheWriteTokens
	}
	if resv.hasCost {
		b.snap.PendingReservedUSD -= resv.costUpper
		if b.snap.PendingReservedUSD < 0 && b.snap.PendingReservedUSD > -1e-12 {
			b.snap.PendingReservedUSD = 0
		}
		if req.SettledUSD > 0 {
			b.snap.SettledUSD += req.SettledUSD
		}
		if req.HeldUSD > 0 {
			b.snap.HeldUnknownUSD += req.HeldUSD
		} else if (req.Failed || req.HasUnknown) && req.SettledUSD <= 0 {
			b.snap.HeldUnknownUSD += resv.costUpper
		}
	}
	writeMeterJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *W9BatchMeterServer) handleToolReturn(w http.ResponseWriter, r *http.Request) {
	var rec W9ExternalToolReturnRecord
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rec); err != nil {
		writeMeterJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "reason": "invalid_json"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.batches[rec.BatchID]
	if !ok {
		writeMeterJSON(w, http.StatusNotFound, map[string]any{"ok": false, "reason": "unknown_batch_id"})
		return
	}
	b.toolReturns = append(b.toolReturns, rec)
	writeMeterJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func writeMeterJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
