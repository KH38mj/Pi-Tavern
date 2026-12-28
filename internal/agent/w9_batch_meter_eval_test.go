//go:build w9eval

package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/meter"
)

func w9f(v float64) *float64 { return &v }
func w9i(v int64) *int64     { return &v }

func makeTestPriceTable(mode string) W9SyntheticPriceTable {
	return W9SyntheticPriceTable{
		Version:                 "w9-6-test-price-v1",
		PricingMode:             mode,
		InputPerMillionUSD:      w9f(1.0),
		OutputPerMillionUSD:     w9f(2.0),
		CacheReadPerMillionUSD:  w9f(0.5),
		CacheWritePerMillionUSD: w9f(1.25),
		SurchargeMaxUSD:         w9f(0.0),
		RequireCostBound:        true,
	}
}

func makeTestUpperBound() *W9RequestUpperBound {
	return &W9RequestUpperBound{
		MaxInputTokens:  10000,
		MaxOutputTokens: 1000,
		MaxPrefixTokens: 2000,
	}
}

func TestW9ExternalBatchMeterFailClosedAndBoundaries(t *testing.T) {
	const meterTok = "w9-meter-test-token-0123456789abcdef"

	// 1. Non-loopback meter URL rejected.
	if _, err := NewW9HTTPBatchMeterClient("http://example.com:8080", meterTok); err == nil {
		t.Fatal("expected non-loopback meter URL to be rejected")
	}
	if _, err := NewW9HTTPBatchMeterClient("https://127.0.0.1:8080", meterTok); err == nil {
		t.Fatal("expected non-http scheme to be rejected")
	}

	// 2. Redirect on meter endpoint rejected (never follow redirects).
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/nowhere", http.StatusFound)
	}))
	defer redirectSrv.Close()
	redirClient, err := NewW9HTTPBatchMeterClient(redirectSrv.URL, meterTok)
	if err != nil {
		t.Fatalf("NewW9HTTPBatchMeterClient: %v", err)
	}
	qRedir := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 60}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	qRedir.SetExternalBatchMeter(redirClient, "batch-redir")
	if _, err := qRedir.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 120}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected redirect to fail closed with ErrW9BudgetExceeded, got %v", err)
	}

	// 3. Real meter server tests.
	srvHandler, err := NewW9BatchMeterServer(meterTok)
	if err != nil {
		t.Fatalf("NewW9BatchMeterServer: %v", err)
	}
	meterSrv := httptest.NewServer(srvHandler)
	defer meterSrv.Close()

	client, err := NewW9HTTPBatchMeterClient(meterSrv.URL, meterTok)
	if err != nil {
		t.Fatalf("NewW9HTTPBatchMeterClient: %v", err)
	}

	// 3a. Unknown batch_id never auto-opens (fail closed).
	qUnknown := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 60}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	qUnknown.SetExternalBatchMeter(client, "unregistered-batch")
	if _, err := qUnknown.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 120}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected unknown batch_id to fail closed, got %v", err)
	}

	// 3b. Pricing mode mismatch (synthetic cannot masquerade as live_authorized).
	if err := srvHandler.RegisterBatch(W9BatchMeterSpec{
		BatchID:      "batch-live-only",
		PricingMode:  W9PricingModeLiveAuthorized,
		MaxBatchHTTP: 10,
		MaxBatchUSD:  w9f(5.0),
	}); err != nil {
		t.Fatalf("RegisterBatch: %v", err)
	}
	qSynthetic := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 10, MaxBatchSyntheticUSD: w9f(5.0)}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	qSynthetic.SetExternalBatchMeter(client, "batch-live-only")
	if _, err := qSynthetic.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 120}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected synthetic pricing_mode against live batch to fail closed, got %v", err)
	}

	// 3c. Packet #5 blocked by per-question cap 4, and packet #61 blocked by batch cap 60.
	if err := srvHandler.RegisterBatch(W9BatchMeterSpec{
		BatchID:      "batch-60",
		PricingMode:  W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 60,
		MaxBatchUSD:  w9f(10.0),
	}); err != nil {
		t.Fatalf("RegisterBatch(batch-60): %v", err)
	}
	for qIdx := 0; qIdx < 15; qIdx++ {
		q := NewW9QuestionBudget(nil, W9BudgetCaps{
			MaxLogicalSteps:         4,
			MaxQuestionHTTPAttempts: 4,
			MaxBatchHTTPAttempts:    60,
			MaxBatchSyntheticUSD:    w9f(10.0),
		}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
		q.SetExternalBatchMeter(client, "batch-60")
		for step := 0; step < 4; step++ {
			resv, err := q.Reserve(context.Background(), W9SendRequest{
				Protocol:         "chat",
				Kind:             w9AttemptMain,
				Step:             step,
				IsNewLogicalStep: true,
				RawPayloadBytes:  300,
			})
			if err != nil {
				t.Fatalf("q=%d step=%d unexpected reserve error: %v", qIdx, step, err)
			}
			// Settle twice to verify single-settlement idempotency (no double-settlement).
			outcome := W9SendOutcome{
				Usage: meter.Usage{Input: w9i(500), Output: w9i(100), Read: w9i(0), Write: w9i(0)},
			}
			resv.Settle(outcome)
			resv.Settle(outcome)
		}
		// Packet #5 on this question MUST be blocked pre-send.
		if _, err := q.Reserve(context.Background(), W9SendRequest{
			Protocol:         "chat",
			Kind:             w9AttemptMain,
			Step:             4,
			IsNewLogicalStep: true,
			RawPayloadBytes:  300,
		}); !errors.Is(err, ErrW9BudgetExceeded) {
			t.Fatalf("q=%d expected packet #5 to be blocked pre-send, got %v", qIdx, err)
		}
	}
	// Packet #61 on a brand-new question MUST be blocked pre-send by batch cap 60.
	q61 := NewW9QuestionBudget(nil, W9BudgetCaps{
		MaxLogicalSteps:         4,
		MaxQuestionHTTPAttempts: 4,
		MaxBatchHTTPAttempts:    60,
		MaxBatchSyntheticUSD:    w9f(10.0),
	}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	q61.SetExternalBatchMeter(client, "batch-60")
	if _, err := q61.Reserve(context.Background(), W9SendRequest{
		Protocol:         "chat",
		Kind:             w9AttemptMain,
		Step:             0,
		IsNewLogicalStep: true,
		RawPayloadBytes:  300,
	}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected packet #61 to be blocked pre-send, got %v", err)
	}
	snap60, ok := srvHandler.Snapshot("batch-60")
	if !ok {
		t.Fatal("missing batch-60 snapshot")
	}
	if snap60.ReservedHTTP != 60 || snap60.SettledCount != 60 || snap60.DuplicateSettleCalls != 0 {
		t.Fatalf("unexpected batch-60 snapshot: reserved=%d settled=%d dup=%d", snap60.ReservedHTTP, snap60.SettledCount, snap60.DuplicateSettleCalls)
	}

	// 3d. USD-exhausted with HTTP attempts still remaining blocked pre-send,
	// and unknown usage holds reserved upper bound (never refunded).
	costUpper, err := makeTestUpperBound().CostUpperUSD(makeTestPriceTable(W9PricingModeSyntheticRehearsal))
	if err != nil {
		t.Fatalf("CostUpperUSD: %v", err)
	}
	// Allow enough USD for exactly 1 request, while HTTP cap is 10.
	usdCap := costUpper * 1.5
	if err := srvHandler.RegisterBatch(W9BatchMeterSpec{
		BatchID:      "batch-usd-tight",
		PricingMode:  W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 10,
		MaxBatchUSD:  w9f(usdCap),
	}); err != nil {
		t.Fatalf("RegisterBatch(batch-usd-tight): %v", err)
	}
	qUSD := NewW9QuestionBudget(nil, W9BudgetCaps{
		MaxQuestionHTTPAttempts: 4,
		MaxBatchHTTPAttempts:    10,
		MaxBatchSyntheticUSD:    w9f(usdCap),
	}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	qUSD.SetExternalBatchMeter(client, "batch-usd-tight")
	resv1, err := qUSD.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 200})
	if err != nil {
		t.Fatalf("first USD reserve failed: %v", err)
	}
	// Missing usage -> full reserved upper bound MUST be held, NOT refunded!
	resv1.Settle(W9SendOutcome{Err: errors.New("stream_disconnect")})
	if _, err := qUSD.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 200}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected 2nd request to be blocked by exhausted USD despite HTTP remaining, got %v", err)
	}
	snapUSD, _ := srvHandler.Snapshot("batch-usd-tight")
	if snapUSD.ReservedHTTP != 1 || snapUSD.HeldUnknownUSD < costUpper-1e-9 || snapUSD.PendingReservedUSD > 1e-9 {
		t.Fatalf("expected unknown usage to hold full reserved upper bound %.6f, got snap=%+v", costUpper, snapUSD)
	}

	// 3e. Revocation stops subsequent sends immediately.
	if err := srvHandler.RegisterBatch(W9BatchMeterSpec{
		BatchID:      "batch-revoke",
		PricingMode:  W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 10,
	}); err != nil {
		t.Fatalf("RegisterBatch(batch-revoke): %v", err)
	}
	srvHandler.RevokeBatch("batch-revoke")
	qRev := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 10}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	qRev.SetExternalBatchMeter(client, "batch-revoke")
	if _, err := qRev.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 100}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected revoked batch to fail closed, got %v", err)
	}

	// 3f. Concurrency race for last slot allows strictly 1 winner.
	if err := srvHandler.RegisterBatch(W9BatchMeterSpec{
		BatchID:      "batch-race",
		PricingMode:  W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 1,
	}); err != nil {
		t.Fatalf("RegisterBatch(batch-race): %v", err)
	}
	const workers = 16
	var winners atomic.Int32
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 1}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
			q.SetExternalBatchMeter(client, "batch-race")
			<-startCh
			if resv, err := q.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 100}); err == nil {
				winners.Add(1)
				resv.Settle(W9SendOutcome{Usage: meter.Usage{Input: w9i(100), Output: w9i(20)}})
			}
		}()
	}
	close(startCh)
	wg.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("expected strictly 1 winner in last-slot race, got %d", got)
	}

	// 3g. Lost metering point (server closed) fails closed with 0 outbound.
	meterSrv.Close()
	qLost := NewW9QuestionBudget(nil, W9BudgetCaps{MaxQuestionHTTPAttempts: 4, MaxBatchHTTPAttempts: 60}, makeTestPriceTable(W9PricingModeSyntheticRehearsal), makeTestUpperBound())
	qLost.SetExternalBatchMeter(client, "batch-60")
	if _, err := qLost.Reserve(context.Background(), W9SendRequest{Protocol: "chat", Kind: w9AttemptMain, IsNewLogicalStep: true, RawPayloadBytes: 100}); !errors.Is(err, ErrW9BudgetExceeded) {
		t.Fatalf("expected unreachable meter to fail closed, got %v", err)
	}
}

func TestW9BatchMeterDefensiveUnknownCostHold(t *testing.T) {
	const meterTok = "w9-meter-defensive-token-0123456789"
	srvHandler, err := NewW9BatchMeterServer(meterTok)
	if err != nil {
		t.Fatalf("NewW9BatchMeterServer: %v", err)
	}
	meterSrv := httptest.NewServer(srvHandler)
	defer meterSrv.Close()

	client, err := NewW9HTTPBatchMeterClient(meterSrv.URL, meterTok)
	if err != nil {
		t.Fatalf("NewW9HTTPBatchMeterClient: %v", err)
	}
	if err := srvHandler.RegisterBatch(W9BatchMeterSpec{
		BatchID:      "batch-defensive-hold",
		PricingMode:  W9PricingModeSyntheticRehearsal,
		MaxBatchHTTP: 10,
		MaxBatchUSD:  w9f(1.0),
	}); err != nil {
		t.Fatalf("RegisterBatch: %v", err)
	}

	// Case 1: Failed settlement with SettledUSD=0 and HeldUSD=0 must defensively hold costUpper.
	resv1, err := client.Reserve(context.Background(), W9ExternalReserveRequest{
		BatchID:       "batch-defensive-hold",
		PricingMode:   W9PricingModeSyntheticRehearsal,
		InUpperTokens: 1000, OutUpperTokens: 200,
		CostUpperUSD: 0.05, HasCost: true,
	})
	if err != nil {
		t.Fatalf("Reserve 1: %v", err)
	}
	if err := client.Settle(W9ExternalSettleRequest{
		BatchID: "batch-defensive-hold", ReservationID: resv1,
		Failed: true, SettledUSD: 0, HeldUSD: 0, HasCost: true,
	}); err != nil {
		t.Fatalf("Settle 1: %v", err)
	}

	// Case 2: HasUnknown settlement with SettledUSD=0 and HeldUSD=0 must defensively hold costUpper.
	resv2, err := client.Reserve(context.Background(), W9ExternalReserveRequest{
		BatchID:       "batch-defensive-hold",
		PricingMode:   W9PricingModeSyntheticRehearsal,
		InUpperTokens: 1000, OutUpperTokens: 200,
		CostUpperUSD: 0.07, HasCost: true,
	})
	if err != nil {
		t.Fatalf("Reserve 2: %v", err)
	}
	if err := client.Settle(W9ExternalSettleRequest{
		BatchID: "batch-defensive-hold", ReservationID: resv2,
		HasUnknown: true, SettledUSD: 0, HeldUSD: 0, HasCost: true,
	}); err != nil {
		t.Fatalf("Settle 2: %v", err)
	}

	snap, ok := srvHandler.Snapshot("batch-defensive-hold")
	if !ok {
		t.Fatal("missing snapshot")
	}
	if snap.PendingReservedUSD > 1e-9 {
		t.Fatalf("expected PendingReservedUSD=0, got %.6f", snap.PendingReservedUSD)
	}
	if snap.HeldUnknownUSD < 0.12-1e-9 || snap.HeldUnknownUSD > 0.12+1e-9 {
		t.Fatalf("expected defensive HeldUnknownUSD=0.12, got %.6f", snap.HeldUnknownUSD)
	}
}
