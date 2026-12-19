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
