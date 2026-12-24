package chatloop

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/coder/quartz"
)

func TestForkBilledCall(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		run             func(ctx context.Context, clock *quartz.Mock)
		wantRuntime     time.Duration
		wantBilledCalls int
	}{
		{
			name: "Unbill",
			run: func(ctx context.Context, clock *quartz.Mock) {
				clock.Advance(5 * time.Second)
				ForkUnbillCall(ctx)
			},
			wantRuntime:     0,
			wantBilledCalls: 0,
		},
		{
			name: "BillSpanSkipsWait",
			run: func(ctx context.Context, clock *quartz.Mock) {
				clock.Advance(5 * time.Second)
				start := clock.Now()
				clock.Advance(2 * time.Second)
				ForkBillCallSpan(ctx, BilledInterval{Start: start, End: clock.Now()})
			},
			wantRuntime:     2 * time.Second,
			wantBilledCalls: 1,
		},
		{
			name: "BillSpanSkipsAfter",
			run: func(ctx context.Context, clock *quartz.Mock) {
				clock.Advance(time.Second)
				start := clock.Now()
				clock.Advance(2 * time.Second)
				end := clock.Now()
				clock.Advance(3 * time.Second)
				ForkBillCallSpan(ctx, BilledInterval{Start: start, End: end})
			},
			wantRuntime:     2 * time.Second,
			wantBilledCalls: 1,
		},
		{
			name: "BillSpanEarlierStartIgnored",
			run: func(ctx context.Context, clock *quartz.Mock) {
				start := clock.Now().Add(-time.Minute)
				clock.Advance(3 * time.Second)
				ForkBillCallSpan(ctx, BilledInterval{Start: start, End: clock.Now()})
			},
			wantRuntime:     3 * time.Second,
			wantBilledCalls: 1,
		},
		{
			name: "BillSpanAfterUnbillStaysUnbilled",
			run: func(ctx context.Context, clock *quartz.Mock) {
				ForkUnbillCall(ctx)
				clock.Advance(time.Second)
				start := clock.Now()
				clock.Advance(time.Second)
				ForkBillCallSpan(ctx, BilledInterval{Start: start, End: clock.Now()})
			},
			wantRuntime:     0,
			wantBilledCalls: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			clock := quartz.NewMock(t)
			tool := fantasy.NewAgentTool(
				"wrap_tool",
				"test tool",
				func(ctx context.Context, _ struct{}, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
					tc.run(ctx, clock)
					return fantasy.NewTextResponse("done"), nil
				},
			)
			outcome, err := ExecuteLocalTools(context.Background(), ExecuteLocalToolsOptions{
				Clock:       clock,
				Tools:       []fantasy.AgentTool{tool},
				ActiveTools: []string{"wrap_tool"},
				// The billing context must survive a ToolCallContext hook.
				ToolCallContext: func(ctx context.Context, _ fantasy.ToolCallContent) context.Context {
					return context.WithValue(ctx, forkTestKey{}, true)
				},
				ToolCalls: []fantasy.ToolCallContent{
					{ToolCallID: "call-1", ToolName: "wrap_tool", Input: "{}"},
				},
			})
			require.NoError(t, err)
			require.Equal(t, tc.wantRuntime, outcome.BatchRuntime)
			require.Equal(t, tc.wantBilledCalls, outcome.BatchBilledCalls)
		})
	}
}

type forkTestKey struct{}
