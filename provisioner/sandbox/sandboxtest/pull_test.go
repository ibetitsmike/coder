package sandboxtest_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/provisioner/sandbox/sandboxtest"
	"github.com/coder/coder/v2/testutil"
)

// TestPullImage pulls through a fake daemon that fails the first request,
// fails the second inside the stream, and answers the third. It also ends the
// context during a pull that hangs.
func TestPullImage(t *testing.T) {
	t.Parallel()
	for _, hang := range []bool{false, true} {
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitLong))
		t.Cleanup(cancel)
		var pulls atomic.Int64
		docker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/images/create") {
				w.Header().Set("Api-Version", "1.47")
				return
			}
			n := pulls.Add(1)
			switch {
			case hang:
				cancel()
				<-r.Context().Done()
			case n == 1:
				http.Error(w, "502 Bad Gateway", http.StatusInternalServerError)
			case n == 2:
				_, _ = w.Write([]byte(`{"status":"Pulling"}{"errorDetail":{"message":"502 Bad Gateway"}}`))
			}
		}))
		t.Cleanup(docker.Close)

		start := time.Now()
		err := sandboxtest.PullImage(ctx, t, "tcp://"+docker.Listener.Addr().String(), "alpine:3.21")
		if !hang {
			require.NoError(t, err)
			require.EqualValues(t, 3, pulls.Load())
			continue
		}
		require.ErrorIs(t, err, context.Canceled)
		// The pauses between five attempts would take about 15s.
		require.Less(t, time.Since(start), testutil.WaitShort, "the pull went on after its context ended")
	}
}
