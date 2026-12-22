package forktoolbridge

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// TestAwaitResponseWins checks that a response that arrived is returned
// even when the stream closed and the ctx ended as well. select picks
// among ready cases at random, so each case runs many times.
func TestAwaitResponseWins(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	close(done)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := json.Marshal(forkclitool.Whoami{Version: forkclitool.Version})
	require.NoError(t, err)

	for name, ctx := range map[string]context.Context{
		"Closed":         context.Background(),
		"ClosedAndEnded": ended,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 200 {
				ch := make(chan forkclitool.Frame, 1)
				ch <- forkclitool.Frame{Version: forkclitool.Version, ID: 1, Result: result}
				got, err := awaitResponse[forkclitool.Whoami](ctx, ch, done)
				require.NoError(t, err)
				require.Equal(t, forkclitool.Version, got.Version)
			}
		})
	}

	t.Run("NoResponse", func(t *testing.T) {
		t.Parallel()
		_, err := awaitResponse[forkclitool.Whoami](context.Background(), make(chan forkclitool.Frame, 1), done)
		require.ErrorContains(t, err, "disconnected")
		_, err = awaitResponse[forkclitool.Whoami](ended, make(chan forkclitool.Frame, 1), make(chan struct{}))
		require.ErrorIs(t, err, context.Canceled)
	})
}
