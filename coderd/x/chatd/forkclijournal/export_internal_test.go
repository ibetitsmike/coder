package forkclijournal

import (
	"context"
	"time"

	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// SweepOne lets a test lock a call that the sweep listed before a renewal.
func SweepOne(ctx context.Context, j *Journal, r forkdb.ChatNestedCall, cutoff, now time.Time) (bool, error) {
	return j.sweepOne(ctx, r, cutoff, now)
}
