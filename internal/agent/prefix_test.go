package agent

import (
	"github.com/pi-tavern/pi-tavern/internal/store"
	"strings"
	"testing"
)

func TestHostPrefixReasons(t *testing.T) {
	var p prefixMonitor
	m := []chatMsg{{Role: "system", Content: "calm"}, {Role: "assistant", Content: "A"}, {Role: "system", budgetTail: true, Content: "today"}, {Role: "user", Content: "cat"}}
	if p.compare("a", "one", nil, m) != "" {
		t.Fatal("first")
	}
	m[2].Content = "tomorrow"
	m[3].Content = "dog"
	if p.compare("a", "one", nil, m) != "" {
		t.Fatal("tail should not count")
	}
	m[0].Content = "angry"
	m[1].Images = []store.MediaAttachment{{Data: "AAAA"}}
	if p.compare("b", "two", 1, m) != "" {
		t.Fatal("cross-session")
	}
	s := p.compare("a", "two", 1, m)
	for _, k := range []string{"模型", "工具", "系统段", "历史"} {
		if !strings.Contains(s, k) {
			t.Fatal(s)
		}
	}
	if strings.Contains(s, "angry") {
		t.Fatal("raw input leaked")
	}
}
