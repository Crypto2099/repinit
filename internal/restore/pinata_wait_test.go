package restore

import (
	"testing"
	"time"
)

// A call Pinata keeps answering 429 without Retry-After waits at least a
// minute in all before it gives up, so a limit counted over a minute has
// passed. Filebase keeps its own, shorter pauses.
func TestPinataWaitsOutAMinuteBeforeGivingUp(t *testing.T) {
	var total time.Duration
	for attempt := 1; attempt < pinataAttempts; attempt++ {
		total += pinataWait(attempt)
	}
	if total < time.Minute {
		t.Fatalf("the pauses add up to %s", total)
	}
	if retryAttempts != 4 {
		t.Fatalf("Filebase's attempts changed to %d", retryAttempts)
	}
}
