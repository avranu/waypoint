package precedent

import (
	"math"
	"testing"
)

func TestPercentileAndMedian(t *testing.T) {
	if got := MedianFloat64(nil); got != 0 {
		t.Fatalf("MedianFloat64(nil) = %v, want 0", got)
	}
	vals := []float64{300, 60, 120, 600, 180}
	if got := MedianFloat64(vals); got != 180 {
		t.Fatalf("MedianFloat64 = %v, want 180", got)
	}
	// Verify input slice was not mutated.
	if vals[0] != 300 {
		t.Fatalf("MedianFloat64 mutated input: %v", vals)
	}
	even := []float64{10, 20, 30, 40}
	if got := MedianFloat64(even); got != 25 {
		t.Fatalf("MedianFloat64(even) = %v, want 25", got)
	}
	p90 := PercentileFloat64([]float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}, 0.9)
	if math.Abs(p90-91) > 0.01 {
		t.Fatalf("PercentileFloat64(0.9) = %v, want 91", p90)
	}
}

func TestRatePercentAndFormatAge(t *testing.T) {
	if got := RatePercent(0, 0); got != 0 {
		t.Fatalf("RatePercent(0,0) = %v, want 0", got)
	}
	if got := RatePercent(2, 3); got != 66.7 {
		t.Fatalf("RatePercent(2,3) = %v, want 66.7", got)
	}
	if got := RatePercent(3, 4); got != 75.0 {
		t.Fatalf("RatePercent(3,4) = %v, want 75.0", got)
	}

	ages := map[float64]string{
		0:      "0s",
		45:     "45s",
		125:    "2m",
		5400:   "1.5h",
		172800: "2.0d",
	}
	for sec, want := range ages {
		if got := FormatAge(sec); got != want {
			t.Errorf("FormatAge(%v) = %q, want %q", sec, got, want)
		}
	}
}
