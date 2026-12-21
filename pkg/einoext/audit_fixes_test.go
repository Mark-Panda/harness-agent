package einoext

import (
	"testing"
)

func TestStreamMarkupHoldFilterBlocksDSMLAndFlushesNormalText(t *testing.T) {
	f := newStreamMarkupHoldFilter()
	out := f.Push("hello ") + f.Push("a < b") + f.Flush()
	if out != "hello a < b" {
		t.Fatalf("normal text altered: %q", out)
	}

	f2 := newStreamMarkupHoldFilter()
	emitted := f2.Push("<｜") + f2.Push("｜DSML｜") + f2.Push("｜function_calls>") + f2.Push("trailing") + f2.Flush()
	if emitted != "" {
		t.Fatalf("expected raw DSML tool markup to be held back, got %q", emitted)
	}
}
