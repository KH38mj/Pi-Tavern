package contextbudget

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func longHistory(n int) (CatchupInput, []Segment) {
	c := CatchupInput{Window: 8192, Tools: true, Fixed: 1500, Hot: 30, Chunk: 20, FanIn: 4, Summary: 120, Digest: 120, Wrapper: 100, View: "player", Now: time.Unix(1000, 0), PerCall: time.Second,
		Grant: CatchupLimits{Authorized: true, Tier2: true, Calls: 35, BatchInput: 2000, BatchOutput: 240, TotalInput: 100000, Remaining: time.Minute, Expires: time.Unix(1060, 0)}}
	h := make([]Segment, n)
	for i := range h {
		h[i] = Segment{ID: fmt.Sprint(i + 1), View: c.View, First: i + 1, Last: i + 1, Tokens: 67}
	}
	return c, h
}
func TestCatchupPlan601(t *testing.T) {
	c, h := longHistory(601)
	before := append([]Segment(nil), h...)
	p := PlanCatchup(c, h)
	if p.Stop != "" || len(p.Steps) != 35 || p.Limit != 5222 || p.After != 5087 || p.ChargedInput != 28*1440+7*580 {
		t.Fatalf("%+v", p)
	}
	for i, b := range p.Steps {
		if i < 28 {
			if b.Tier != 1 || b.First != i*20+1 || b.Last != i*20+20 || len(b.Sources) != 20 {
				t.Fatal(b)
			}
		} else if b.Tier != 2 || len(b.Sources) != 4 || b.First != (i-28)*80+1 || b.Last != (i-27)*80 || b.MaxOutput != 139 {
			t.Fatal(b)
		}
	}
	if !reflect.DeepEqual(h, before) {
		t.Fatal("input modified")
	}
	c.Grant.Calls = 8
	mustStop(t, c, h, "calls")
	c.Grant.Calls = 35
	c.Digest = 240
	mustStop(t, c, h, "coverage")
}
func mustStop(t *testing.T, c CatchupInput, h []Segment, why string) {
	t.Helper()
	p := PlanCatchup(c, h)
	if p.Stop != why || len(p.Steps) != 0 || p.ChargedInput != 0 {
		t.Fatalf("expected %s without partial execution, got %+v", why, p)
	}
}
func TestCatchupBounds(t *testing.T) {
	for _, tt := range []struct {
		why  string
		edit func(*CatchupInput)
	}{
		{"window", func(c *CatchupInput) { c.Window = 0 }}, {"unauthorized", func(c *CatchupInput) { c.Grant.Authorized = false }},
		{"mandatory", func(c *CatchupInput) { c.Fixed = 5000 }}, {"expired", func(c *CatchupInput) { c.Now = c.Grant.Expires }},
		{"deadline", func(c *CatchupInput) { c.Grant.Remaining = 34 * time.Second }}, {"deadline", func(c *CatchupInput) { c.Grant.Expires = c.Now.Add(34 * time.Second) }},
		{"batch_input", func(c *CatchupInput) { c.Grant.BatchInput = 1439 }}, {"batch_output", func(c *CatchupInput) { c.Grant.BatchOutput = 119 }},
		{"total_input", func(c *CatchupInput) { c.Grant.TotalInput = 44379 }}, {"coverage", func(c *CatchupInput) { c.Grant.Tier2 = false }},
	} {
		c, h := longHistory(601)
		tt.edit(&c)
		mustStop(t, c, h, tt.why)
	}
}
func TestCatchupHistory(t *testing.T) {
	for _, n := range []int{65, 101, 601} {
		c, h := longHistory(n)
		c.Window = 65536
		c.Grant.Authorized = false
		if p := PlanCatchup(c, h); p.Stop != "" || len(p.Steps) != 0 {
			t.Fatal(p)
		}
	}
	c, h := longHistory(101)
	if p := PlanCatchup(c, h); len(p.Steps) != 3 || p.After != 4607 {
		t.Fatal(p)
	}
	h = append([]Segment{{ID: "archive", View: c.View, First: 1, Last: 20, Tier: 1, Tokens: 120}}, h[20:]...)
	p := PlanCatchup(c, h)
	if len(p.Steps) != 2 || p.Steps[0].First != 21 {
		t.Fatal(p)
	}
	h[1].View = "secret"
	mustStop(t, c, h, "view")
	h[1].View = c.View
	h[1].First--
	mustStop(t, c, h, "source")
	h[1].First++
	h[1].Tokens = 100000
	mustStop(t, c, h, "batch_input")
}
func TestCatchupAtomicGroupsAndBarriers(t *testing.T) {
	c, h := longHistory(65)
	h[19].Last = 21
	h[19].Tokens += 67
	h = append(h[:20], h[21:]...)
	p := PlanCatchup(c, h)
	if len(p.Steps) != 1 || p.Steps[0].Last != 21 || p.Steps[0].Input != 1507 {
		t.Fatal(p)
	}
	h[18].Blocked = true
	mustStop(t, c, h, "coverage")
	c, h = longHistory(601)
	h[39].Blocked = true
	mustStop(t, c, h, "coverage")
	c, h = longHistory(601)
	h[1].ID = h[0].ID
	mustStop(t, c, h, "source")
}

func TestCatchupReplanAfterEachResult(t *testing.T) {
	c, h := longHistory(601)
	for n := 0; n <= 35; n++ {
		p := PlanCatchup(c, h)
		if p.Stop != "" || len(p.Steps) != 35-n {
			t.Fatalf("step %d: %s, remaining=%d", n, p.Stop, len(p.Steps))
		}
		if n == 35 {
			if p.After > p.Limit || c.Grant.Calls != 0 {
				t.Fatal(p)
			}
			return
		}
		b := p.Steps[0]
		start := 0
		for h[start].First != b.First {
			start++
		}
		for i, s := range b.Sources {
			if s.Step != 0 || s.ID != h[start+i].ID {
				t.Fatal(b)
			}
		}
		tokens := b.EstimatedOutput
		if b.Tier == 2 {
			tokens = b.MaxOutput
		}
		replacement := Segment{ID: fmt.Sprintf("result-%d", n), First: b.First, Last: b.Last, Tokens: tokens, Tier: b.Tier, View: c.View}
		h = append(h[:start], append([]Segment{replacement}, h[start+len(b.Sources):]...)...)
		c.Grant.Calls--
		c.Grant.TotalInput -= b.Input
		c.Now = c.Now.Add(c.PerCall)
		c.Grant.Remaining -= c.PerCall
	}
}
