package collectors

import (
	"math"
	"testing"
)

func TestStatsCompilerEmptyReport(t *testing.T) {
	sc := newStatsCompiler(0)
	r := sc.Report()
	if math.IsNaN(r.avg) || r.avg != 0 || r.min != 0 || r.max != 0 || r.median != 0 {
		t.Fatalf("expected zero statsReport for empty compiler, got %+v", r)
	}
}

func TestStatsCompilerNonEmptyReport(t *testing.T) {
	sc := newStatsCompiler(3)
	sc.Observe(10)
	sc.Observe(30)
	sc.Observe(20)
	r := sc.Report()
	if r.min != 10 || r.max != 30 || r.avg != 20 || r.median != 20 {
		t.Fatalf("unexpected statsReport: %+v", r)
	}
}
