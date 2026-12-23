package agent

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
)

// Compare host inputs, not provider cache hits. Keep only one bounded, in-memory
// fingerprint per session. The latest user turn and optional tail are not frozen.
type prefixStamp struct {
	route, system, tools, history [32]byte
	n                             int
}
type prefixMonitor struct {
	mu   sync.Mutex
	last map[string]prefixStamp
}

func stamp(v any) [32]byte { b, _ := json.Marshal(v); return sha256.Sum256(b) }
func historyStamp(msgs []chatMsg) (sum [32]byte) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, m := range msgs {
		_ = enc.Encode(m)
		_ = enc.Encode(m.Images)
	}
	copy(sum[:], h.Sum(nil))
	return
}
func (p *prefixMonitor) compare(id string, route any, tools any, msgs []chatMsg) string {
	if len(msgs) == 0 {
		return ""
	}
	history := msgs[1:]
	for i, m := range history {
		if m.budgetTail {
			history = history[:i]
			break
		}
	}
	if len(history) > 0 && history[len(history)-1].Role == "user" {
		history = history[:len(history)-1]
	}
	next := prefixStamp{stamp(route), stamp(msgs[0]), stamp(tools), historyStamp(history), len(history)}
	p.mu.Lock()
	prev, ok := p.last[id]
	if p.last == nil || (!ok && len(p.last) >= 128) {
		p.last = make(map[string]prefixStamp)
	}
	p.last[id] = next
	p.mu.Unlock()
	if !ok {
		return ""
	}
	var reasons []string
	if prev.route != next.route {
		reasons = append(reasons, "模型或路径")
	}
	if prev.tools != next.tools {
		reasons = append(reasons, "工具声明")
	}
	if prev.system != next.system {
		reasons = append(reasons, "系统段（含宏、设定与章节）")
	}
	if prev.n > next.n || historyStamp(history[:prev.n]) != prev.history {
		reasons = append(reasons, "既有历史或附件")
	}
	return strings.Join(reasons, "、")
}
