package outbox

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestRelay_DueHoldIsForgotten: a hold of a key that is never claimed again
// is dropped once its failed entry is due, so keyHolds does not grow with
// every key that once failed.
func TestRelay_DueHoldIsForgotten(t *testing.T) {
	now := time.Now()
	r := &Relay{
		maxConcurrentPublish: 1,
		publishKey:           func(e Entry) string { return e.RoutingKey },
		keyHolds: map[string]keyHold{
			"gone":    {failedID: "x", until: now.Add(-time.Second)},
			"waiting": {failedID: "y", until: now.Add(time.Hour)},
		},
	}
	r.dropDueHolds(time.Now()) // as every claim does
	assert.Equal(t, []string{"waiting"}, keys(r.keyHolds))
}

func keys(m map[string]keyHold) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
