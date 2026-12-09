package chatprovider

// This file is fork code: tests pinning the fork-compaction-recovery budget
// helpers to the real producer of the pinned thinking budget,
// googleCompatExtraBodyFromThinkingConfig, so the int64 assertion in
// ForkLowerGoogleCompatBudgetLowerable cannot silently detach from the shape
// that function writes.

import (
	"testing"

	"charm.land/fantasy"
	fantasyopenaicompat "charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
)

// forkGoogleCompatOptionsOf builds the compat options block of a summary call
// for gemini-2.5-pro with a pinned thinking budget through the production
// path providerOptionsFromChatModelConfig, the same shape chatd gives the
// compaction summary request.
func forkGoogleCompatOptionsOf(t *testing.T, budget int64) *fantasyopenaicompat.ProviderOptions {
	t.Helper()
	b := budget
	model := NewModel(&chattest.FakeModel{
		ProviderName: fantasyopenaicompat.Name,
		ModelName:    "gemini-2.5-pro",
	}, nil)
	options := applyGoogleCompatThinkingConfig(model, fantasy.ProviderOptions{}, codersdk.ChatModelCallConfig{
		ProviderOptions: &codersdk.ChatModelProviderOptions{
			Google: &codersdk.ChatModelGoogleProviderOptions{
				ThinkingConfig: &codersdk.ChatModelGoogleThinkingConfig{
					ThinkingBudget: &b,
				},
			},
		},
	}, nil)
	compat, ok := options[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
	require.NotNil(t, compat, "the production path must carry the compat block")
	require.True(t, ok)
	return compat
}

func TestForkGoogleCompatBudgetFromProductionOptions(t *testing.T) {
	t.Parallel()

	t.Run("high and dynamic budgets are lowerable", func(t *testing.T) {
		t.Parallel()

		for _, budget := range []int64{24576, -1} {
			opts := forkGoogleCompatOptionsOf(t, budget)
			require.True(t, ForkGoogleCompatPinnedBudget(opts), "budget %d", budget)
			require.True(t, ForkLowerGoogleCompatBudgetLowerable(opts), "budget %d", budget)
		}
	})

	t.Run("low and zero budgets are terminal", func(t *testing.T) {
		t.Parallel()

		for _, budget := range []int64{1024, 0} {
			opts := forkGoogleCompatOptionsOf(t, budget)
			require.True(t, ForkGoogleCompatPinnedBudget(opts), "budget %d", budget)
			require.False(t, ForkLowerGoogleCompatBudgetLowerable(opts), "budget %d", budget)
		}
	})

	t.Run("lowering yields the low budget and keeps the input", func(t *testing.T) {
		t.Parallel()

		for _, budget := range []int64{24576, -1} {
			opts := forkGoogleCompatOptionsOf(t, budget)
			lowered, ok := ForkLowerGoogleCompatThinkingBudget(opts)
			require.True(t, ok, "budget %d", budget)
			require.Equal(t, int64(1024), googleCompatThinkingConfigOf(lowered)["thinking_budget"])
			// The input options must stay untouched.
			require.Equal(t, budget, googleCompatThinkingConfigOf(opts)["thinking_budget"])
			require.False(t, ForkLowerGoogleCompatBudgetLowerable(opts) &&
				googleCompatThinkingConfigOf(opts)["thinking_budget"] == int64(1024),
				"the input budget must not have been lowered in place")
		}
	})
}
