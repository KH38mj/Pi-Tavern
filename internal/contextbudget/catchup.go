package contextbudget

import "time"

// Segment is one indivisible span of a pinned, view-filtered path. Tier zero
// includes raw turns (a tool exchange is one segment); tiers 1 and 2 are
// existing summaries. Tokens include the segment's serialized envelope.
// A disabled chapter is supplied as blocked original text, never as a summary.
type Segment struct {
	ID, View                  string
	First, Last, Tokens, Tier int
	Blocked                   bool
}

// CatchupLimits is a snapshot after identity, path, model and policy checks.
// A plan neither grants permission nor reserves quota. Recheck the actual
// serialized request and acquire a durable reservation before each dispatch.
type CatchupLimits struct {
	Authorized, Tier2                          bool
	Calls, BatchInput, BatchOutput, TotalInput int
	Remaining                                  time.Duration
	Expires                                    time.Time
}

type CatchupInput struct {
	Window, Reply, Fixed     int // Fixed includes the pending input; history does not.
	Tools                    bool
	Hot, Chunk, FanIn        int
	Summary, Digest, Wrapper int // output estimates by tier, extra input per call
	View                     string
	Now                      time.Time
	PerCall                  time.Duration
	Grant                    CatchupLimits
}

// Source references either an existing pinned segment or an earlier step
// (1-based). The caller must re-plan after every actual result, not execute
// future steps by substituting estimated data for a committed chapter.
type Source struct {
	ID   string
	Step int
}
type Batch struct {
	Tier, First, Last, Input, EstimatedOutput, MaxOutput int
	Sources                                              []Source
}
type CatchupPlan struct {
	Stop                               string
	Limit, Before, After, ChargedInput int
	Steps                              []Batch
}

type span struct {
	Segment
	ref Source
}

// PlanCatchup searches oldest-first, with a strict ceiling of two tiers.
// Never return a dispatchable prefix when the complete plan does not fit.
func PlanCatchup(c CatchupInput, history []Segment) CatchupPlan {
	if c.Window == 0 {
		return CatchupPlan{Stop: "window"}
	}
	if c.Window < 1024 || c.Window > 10000000 || c.View == "" || c.Fixed < 0 || c.Reply < 0 || c.Reply > c.Window || c.Hot < 0 || c.Chunk < 1 || c.FanIn < 2 || c.Summary < 1 || c.Digest < 1 || c.Wrapper < 0 || c.Wrapper > c.Window {
		return CatchupPlan{Stop: "invalid"}
	}
	est := Measure(c.Window, 0, c.Reply, c.Tools)
	limit := c.Window - est.Reply - est.Tools - est.Margin
	total := c.Fixed
	stop := func(reason string) CatchupPlan {
		return CatchupPlan{Stop: reason, Limit: limit, Before: total, After: total}
	}
	last := 0
	seen := make(map[string]bool, len(history))
	for _, s := range history {
		if s.View != c.View {
			return stop("view")
		}
		if s.First != last+1 || s.Last < s.First || s.Last > 1<<31-1 || s.ID == "" || seen[s.ID] || s.Tier < 0 || s.Tier > 2 || s.Tokens <= 0 || s.Tokens > int(^uint(0)>>1)-total || s.Blocked && s.Tier > 0 {
			return stop("source")
		}
		last = s.Last
		seen[s.ID] = true
		total += s.Tokens
	}
	if total <= limit {
		return stop("")
	}
	g := c.Grant
	if !g.Authorized {
		return stop("unauthorized")
	}
	if c.Now.IsZero() || !g.Expires.After(c.Now) {
		return stop("expired")
	}
	if c.PerCall <= 0 || g.Remaining <= 0 {
		return stop("deadline")
	}
	cold := last - max(2, c.Hot)
	mandatory := c.Fixed
	spans := make([]span, 0, len(history))
	for _, s := range history {
		if s.Last > cold && s.Tier > 0 {
			return stop("hot_summary")
		}
		if s.Blocked || s.Last > cold || s.Tier == 2 {
			mandatory += s.Tokens
			s.Blocked = true
		}
		spans = append(spans, span{s, Source{ID: s.ID}})
	}
	if mandatory > limit {
		return stop("mandatory")
	}
	plan := CatchupPlan{Limit: limit, Before: total, After: total}
	// Charge estimated inputs separately from the estimated final prompt.
	remainingTime := min(g.Remaining, g.Expires.Sub(c.Now))
	for tier := 1; tier <= 2 && plan.After > limit; tier++ {
		if tier == 2 && !g.Tier2 {
			break
		}
		output := c.Summary
		if tier == 2 {
			output = c.Digest
		}
		next := make([]span, 0, len(spans))
		for i := 0; i < len(spans); {
			first := spans[i]
			if plan.After <= limit || first.Blocked || first.Tier != tier-1 {
				next = append(next, first)
				i++
				continue
			}
			j, size := i, 0
			for j < len(spans) && !spans[j].Blocked && spans[j].Tier == tier-1 {
				size += spans[j].Tokens
				j++
				if tier == 1 && spans[j-1].Last-first.First+1 >= c.Chunk || tier == 2 && j-i >= c.FanIn {
					break
				}
			}
			end := spans[j-1].Last
			if tier == 1 && end-first.First+1 < c.Chunk || tier == 2 && j-i < c.FanIn || size <= output {
				next = append(next, spans[i:j]...)
				i = j
				continue
			}
			if len(plan.Steps) >= g.Calls {
				return stop("calls")
			}
			if remainingTime < c.PerCall {
				return stop("deadline")
			}
			remainingTime -= c.PerCall
			if size > c.Window-c.Wrapper || size+c.Wrapper > g.BatchInput {
				return stop("batch_input")
			}
			input := size + c.Wrapper
			if g.TotalInput < plan.ChargedInput || input > g.TotalInput-plan.ChargedInput {
				return stop("total_input")
			}
			maxOut := min(size-1, g.BatchOutput, c.Window-input-est.Margin)
			if output > maxOut {
				return stop("batch_output")
			}
			b := Batch{Tier: tier, First: first.First, Last: end, Input: input, EstimatedOutput: output, MaxOutput: maxOut}
			for _, s := range spans[i:j] {
				b.Sources = append(b.Sources, s.ref)
			}
			plan.Steps = append(plan.Steps, b)
			plan.ChargedInput += input
			plan.After -= size - output
			next = append(next, span{Segment{View: c.View, First: first.First, Last: end, Tokens: output, Tier: tier}, Source{Step: len(plan.Steps)}})
			i = j
		}
		spans = next
	}
	if plan.After > limit {
		return stop("coverage")
	}
	// Divide residual prompt space across only the summaries that survive in
	// the final layout. A chapter that will itself be merged stays at estimate.
	survivors := 0
	for _, s := range spans {
		if s.ref.Step > 0 {
			survivors++
		}
	}
	extra := (limit - plan.After) / survivors
	for i := range plan.Steps {
		b := &plan.Steps[i]
		if b.Tier == 2 {
			for _, src := range b.Sources {
				if src.Step > 0 {
					plan.Steps[src.Step-1].MaxOutput = c.Summary
				}
			}
		}
	}
	for _, s := range spans {
		if s.ref.Step > 0 {
			b := &plan.Steps[s.ref.Step-1]
			b.MaxOutput = min(b.MaxOutput, b.EstimatedOutput+extra)
		}
	}
	return plan
}
