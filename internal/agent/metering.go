package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"math"
	"sync"
	"time"

	"github.com/pi-tavern/pi-tavern/internal/contextbudget"
	"github.com/pi-tavern/pi-tavern/internal/meter"
	"github.com/pi-tavern/pi-tavern/internal/store"
)

// A provider attempt can outlive its chat transaction. Never tie accounting
// to assistant persistence, or a cancelled (but billed) call would disappear.
type accountingKey struct{}
type rollupKey struct{}
type accounting struct {
	mu                    sync.Mutex
	db                    *store.Store
	session, run, purpose string
	attempt               int
	estimate              contextbudget.Estimate
	recalls               []store.RecallRef
	current               *store.UsageAttempt
	piBatch               []*store.UsageAttempt
	piIndex               int
}

func withAccounting(ctx context.Context, db *store.Store, session, run, purpose string) context.Context {
	if db == nil || session == "" || store.IsEphemeralSession(session) {
		return ctx
	}
	if run == "" {
		var b [12]byte
		if _, err := rand.Read(b[:]); err != nil {
			return ctx
		}
		run = "tx_" + hex.EncodeToString(b[:])
	}
	return context.WithValue(ctx, accountingKey{}, &accounting{db: db, session: session, run: run, purpose: purpose})
}
func account(ctx context.Context) *accounting {
	a, _ := ctx.Value(accountingKey{}).(*accounting)
	return a
}
func (a *accounting) setEstimate(est contextbudget.Estimate) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.estimate = est
	// Pi reports final payload sizes in order when the run settles.
	if a.piIndex < len(a.piBatch) {
		applyEstimate(a.piBatch[a.piIndex], est)
		a.piIndex++
	}
}
func applyEstimate(p *store.UsageAttempt, est contextbudget.Estimate) {
	p.Window = est.Window
	p.Estimate = est.Input
	p.Reserve = est.Reply + est.Tools + est.Margin
}
func (a *accounting) save(p *store.UsageAttempt) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.db.RecordUsage(ctx, a.session, *p); err != nil {
		log.Print("usage ledger: attempt write unavailable")
	}
}
func (a *accounting) start(protocol string) {
	a.attempt++
	p := &store.UsageAttempt{RunID: a.run, Attempt: a.attempt, Purpose: a.purpose, Protocol: protocol, Status: "pending", CreatedAt: time.Now().UnixMilli(), Recalls: append([]store.RecallRef{}, a.recalls...)}
	if protocol != "pi" {
		applyEstimate(p, a.estimate)
	} else {
		a.piBatch = append(a.piBatch, p)
	}
	a.current = p
	a.save(p)
	a.purpose = "retry"
}
func (a *accounting) piEvent(stage string, u meter.Usage) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if stage == "start" {
		if len(a.piBatch) > 0 {
			a.purpose = "tool"
		}
		a.start("pi")
	}
	if a.current != nil {
		a.current.Usage.Merge(u)
	}
}
func attemptStatus(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return "cancelled"
	}
	if err != nil {
		return "error"
	}
	return "success"
}
func (a *accounting) piFinish(ctx context.Context, err error) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, p := range a.piBatch {
		p.Status = "success"
		if i == len(a.piBatch)-1 {
			p.Status = attemptStatus(ctx, err)
		}
		// Pi normalizes missing counters to all-zero. An entirely zero usage
		// envelope is not evidence that a real prompt was free.
		if countOrZero(p.Input) == 0 && countOrZero(p.Read) == 0 && countOrZero(p.Write) == 0 && countOrZero(p.Output) == 0 && countOrZero(p.Thinking) == 0 {
			p.Usage = meter.Usage{}
		}
		a.save(p)
	}
	a.current = nil
	a.piBatch = nil
	a.piIndex = 0
}
func (a *accounting) observe(raw []byte) {
	if a == nil || a.current == nil {
		return
	}
	p := a.current
	if u, ok := meter.Decode(p.Protocol, raw); ok {
		p.Usage.Merge(u)
	}
	// Only an explicitly denominated provider total is a reported USD cost.
	// A model name or zero-priced local Pi catalog is not price evidence.
	var v struct {
		Usage struct {
			USD *float64 `json:"cost_usd"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &v) == nil && v.Usage.USD != nil && *v.Usage.USD >= 0 && !math.IsInf(*v.Usage.USD, 0) {
		p.CostUSD = v.Usage.USD
		p.PriceVersion = "provider-usd-v1"
	}
}
func (a *accounting) direct(ctx context.Context, proto string, err *error, prompt, cached *int) func() {
	if a == nil {
		return func() {}
	}
	a.start(proto)
	return func() {
		p := a.current
		p.Status = attemptStatus(ctx, *err)
		if p.Input != nil {
			*prompt = int(*p.Input)
		}
		if p.Read != nil {
			*cached = int(*p.Read)
		}
		a.save(p)
		a.current = nil
	}
}

func countOrZero(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}
