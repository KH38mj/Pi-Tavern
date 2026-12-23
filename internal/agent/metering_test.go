package agent

import (
	"context"
	"github.com/pi-tavern/pi-tavern/internal/store"
	"testing"
)

func TestMeterCancellationAndCost(t *testing.T) {
	db, e := store.Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	ctx := context.Background()
	if _, e = db.CreateSession(ctx, "m", "c", "test", "", "{}"); e != nil {
		t.Fatal(e)
	}
	c, cancel := context.WithCancel(withAccounting(ctx, db, "m", "run", "main"))
	a := account(c)
	var input, read int
	var err error
	done := a.direct(c, "chat", &err, &input, &read)
	for range 4 {
		a.observe([]byte(`{"usage":{"prompt_tokens":88,"prompt_cache_hit_tokens":40,"cost_usd":0.00025}}`))
	}
	cancel()
	done()
	rows, e := db.ListUsage(ctx, "m", 10)
	if e != nil || len(rows) != 1 || rows[0].Status != "cancelled" || input != 88 || read != 40 || rows[0].CostUSD == nil || *rows[0].CostUSD != .00025 {
		t.Fatalf("%v %v", e, rows)
	}
	if e = db.DeleteSession(ctx, "m"); e != nil {
		t.Fatal(e)
	}
	if db.RecordUsage(ctx, "m", rows[0]) == nil {
		t.Fatal("late write after session deletion")
	}
}
