package contextbudget

import "testing"

func TestBudget(t *testing.T) {
	if Measure(0, 2000000, 0, true).Exceeded() {
		t.Fatal("unknown capacity")
	}
	r := Measure(8192, 1200, 512, true)
	if r.Exceeded() || r.Tools == 0 || r.Margin == 0 || r.Reply != 512 || r.Input != 400 {
		t.Fatal(r)
	}
	if !Measure(8192, 300000, 0, false).Exceeded() || !Measure(8192, 1, 8192, false).Exceeded() {
		t.Fatal("overflow")
	}
	if Measure(8192, 3, 0, false).Tools != 0 {
		t.Fatal("unexpected tools")
	}
}

func TestSmallWindow(t *testing.T) {
	for _, tools := range []bool{true, false} {
		if Measure(1024, 300, 0, tools).Exceeded() {
			t.Fatal("small prompt blocked by defaults")
		}
		if !Measure(1024, 300, 970, tools).Exceeded() {
			t.Fatal("explicit reply cap reduced")
		}
	}
}
