// Package contextbudget estimates serialized provider requests. It never
// substitutes an assumed model capacity or charges its estimate as usage.
package contextbudget

import (
	"errors"
	"fmt"
)

var ErrLocal = errors.New("context_length_exceeded: 预估请求超过已设置的窗口，已在本地停止。请归档历史、缩短输入或核对窗口设置")
var ErrProvider = errors.New("context_length_exceeded: 模型服务明确拒绝了过长的上下文，请归档历史或缩短输入")

type Estimate struct{ Window, Input, Reply, Tools, Margin int }

// TokensForBytes rounds each nonempty serialized value up, including the
// final partial unit. It is an estimate, not a provider token count.
func TokensForBytes(n int) int {
	if n <= 0 {
		return 0
	}
	return 1 + (n-1)/3
}

// Include JSON structure and inline media in the size estimate. Three UTF-8
// bytes per token is a heuristic, not a bound or a vision tokenizer.
func Measure(window, bytes, reply int, tools bool) Estimate {
	r := Estimate{Window: window, Input: TokensForBytes(bytes), Reply: reply}
	if reply <= 0 {
		r.Reply = 2048
		if window > 0 {
			r.Reply = min(r.Reply, window/4)
		}
	}
	if tools {
		r.Tools = 512
		if window > 0 {
			r.Tools = min(r.Tools, window/8)
		}
	}
	r.Margin = max(128, (window+19)/20)
	return r
}
func (r Estimate) Exceeded() bool { return r.Window > 0 && r.Input > r.Window-r.Reply-r.Tools-r.Margin }
func (r Estimate) String() string {
	capacity := "未知"
	if r.Window > 0 {
		capacity = fmt.Sprint(r.Window)
	}
	return fmt.Sprintf("窗口 %s · 预估输入 %d · 回复预留 %d · 工具续轮 %d · 余量 %d（非实际用量）", capacity, r.Input, r.Reply, r.Tools, r.Margin)
}
