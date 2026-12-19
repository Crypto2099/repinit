package backup

import (
	"math"
	"testing"
)

// A limit near the largest size must not overflow the read budget.
func TestReadBudgetDoesNotOverflow(t *testing.T) {
	for _, l := range []int64{1 << 20, 1 << 61, 1 << 62, math.MaxInt64} {
		if b := readBudget(l); b < l {
			t.Errorf("readBudget(%d) = %d", l, b)
		}
	}
}

// A listed size near the largest must not wrap into a small limit.
func TestSizeLimitDoesNotOverflow(t *testing.T) {
	for _, l := range []int64{1 << 20, 1 << 61, 1 << 62, math.MaxInt64} {
		if b := sizeLimit(l); b < l {
			t.Errorf("sizeLimit(%d) = %d", l, b)
		}
	}
}
