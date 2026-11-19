package lorevm

import (
	"strings"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/card"
)

func TestInitVarsEJSAndMVUUpdate(t *testing.T) {
	entries := []card.LoreEntrySummary{
		{
			Comment: "[initvar]",
			Enabled: false,
			Content: "世界:\n  星历时间: 新纪元 1024年05月20日\n  当前位置: 避风港 · 千星驿站\n资产:\n  资金: 500\n",
		},
	}
	vars, ok := ExtractInitVars(entries)
	if !ok {
		t.Fatal("expected ExtractInitVars to succeed")
	}

	tpl := "@@private\n<%_ {\n  const d = getvar('stat_data', { defaults: {} });\n  const loc = _.get(d, '世界.当前位置', '未知');\n  const cash = _.get(d, '资产.资金', 0);\n_%>当前停靠：<%= loc %>（余额：<%= cash %>）<%_ } _%>"
	out, err := EvalEJS(tpl, EvalContext{
		Vars:            vars,
		LastUserMessage: "查看资产",
		UserName:        "舰长",
		CharName:        "奥德赛",
	})
	if err != nil {
		t.Fatalf("EvalEJS err: %v", err)
	}
	if !strings.Contains(out, "避风港 · 千星驿站") || !strings.Contains(out, "500") {
		t.Fatalf("unexpected EvalEJS output: %q", out)
	}

	reply := "航行完成！\n<UpdateVariable>\n_.set('世界.当前位置', '避风港 · 千星驿站', '自由星域 · 黑礁港');\n_.add('资产.资金', -120);\n</UpdateVariable>"
	nextVars, changed := ApplyUpdateVariableBlocks(reply, vars)
	if !changed {
		t.Fatal("expected ApplyUpdateVariableBlocks to mutate vars")
	}
	out2, err := EvalEJS(tpl, EvalContext{Vars: nextVars})
	if err != nil {
		t.Fatalf("EvalEJS 2 err: %v", err)
	}
	if !strings.Contains(out2, "自由星域 · 黑礁港") || !strings.Contains(out2, "380") {
		t.Fatalf("unexpected post-MVU output: %q", out2)
	}
}
