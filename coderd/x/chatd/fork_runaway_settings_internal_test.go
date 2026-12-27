package chatd

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

func storedInt32(value int32) sql.NullInt32 { return sql.NullInt32{Int32: value, Valid: true} }

// TestForkEffectiveRunawaySettings sets one part of the row at a time. A stored
// threshold wins, and the default of the other one moves.
func TestForkEffectiveRunawaySettings(t *testing.T) {
	t.Parallel()
	type row = forkdb.ChatOrganizationRunawaySetting
	for name, tc := range map[string]struct {
		row  row
		want func(*codersdk.ForkRunawaySettingValues)
	}{
		"Defaults":           {row{}, func(*codersdk.ForkRunawaySettingValues) {}},
		"Off":                {row{Mode: sql.NullString{String: "off", Valid: true}}, func(v *codersdk.ForkRunawaySettingValues) { v.Mode = "off" }},
		"HintBelowDefault":   {row{SameResultHint: storedInt32(5)}, func(v *codersdk.ForkRunawaySettingValues) { v.SameResultHint = 5 }},
		"HintAtDefaultPause": {row{SameFailureHint: storedInt32(20)}, func(v *codersdk.ForkRunawaySettingValues) { v.SameFailureHint, v.SameFailurePause = 20, 21 }},
		"HighestHint":        {row{SameFailureSlowHint: storedInt32(199)}, func(v *codersdk.ForkRunawaySettingValues) { v.SameFailureSlowHint, v.SameFailureSlowPause = 199, 200 }},
		"PauseAboveDefault":  {row{NoNewCommandPause: storedInt32(150)}, func(v *codersdk.ForkRunawaySettingValues) { v.NoNewCommandPause = 150 }},
		"PauseAtDefaultHint": {row{SameResultPause: storedInt32(15)}, func(v *codersdk.ForkRunawaySettingValues) { v.SameResultHint, v.SameResultPause = 14, 15 }},
		"LowestPause":        {row{SameFailurePause: storedInt32(3)}, func(v *codersdk.ForkRunawaySettingValues) { v.SameFailureHint, v.SameFailurePause = 2, 3 }},
		"Both":               {row{NoNewCommandHint: storedInt32(2), NoNewCommandPause: storedInt32(9)}, func(v *codersdk.ForkRunawaySettingValues) { v.NoNewCommandHint, v.NoNewCommandPause = 2, 9 }},
		"ChatsPerRoot":       {row{MaxChatsPerRootChat: storedInt32(1)}, func(v *codersdk.ForkRunawaySettingValues) { v.MaxChatsPerRootChat = 1 }},
		"ChatsPerUserRaised": {row{MaxChatsPerUser: storedInt32(9000)}, func(v *codersdk.ForkRunawaySettingValues) { v.MaxChatsPerUser = 9000 }},
		"WorkspacesPerRoot":  {row{MaxWorkspacesPerRootChat: storedInt32(3)}, func(v *codersdk.ForkRunawaySettingValues) { v.MaxWorkspacesPerRootChat = 3 }},
		"WorkspacesPerUser":  {row{MaxWorkspacesPerUser: storedInt32(4)}, func(v *codersdk.ForkRunawaySettingValues) { v.MaxWorkspacesPerUser = 4 }},
	} {
		want := codersdk.ForkRunawaySettingValues{
			Mode: "observe", SameResultHint: 15, SameResultPause: 30, SameFailureHint: 10, SameFailurePause: 20,
			SameFailureSlowHint: 30, SameFailureSlowPause: 60, NoNewCommandHint: 50, NoNewCommandPause: 100,
			MaxChatsPerRootChat: 100, MaxChatsPerUser: 200, MaxWorkspacesPerRootChat: 10, MaxWorkspacesPerUser: 20,
		}
		tc.want(&want)
		require.Equal(t, want, EffectiveRunawaySettings(tc.row), name)
	}
}

// TestForkRunawayOrganizationThresholds gives each rule its own thresholds.
func TestForkRunawayOrganizationThresholds(t *testing.T) {
	t.Parallel()
	row := forkdb.ChatOrganizationRunawaySetting{
		SameResultHint: storedInt32(2), SameResultPause: storedInt32(5),
		SameFailureHint: storedInt32(3), SameFailurePause: storedInt32(6),
		SameFailureSlowHint: storedInt32(4), SameFailureSlowPause: storedInt32(8),
		NoNewCommandHint: storedInt32(7), NoNewCommandPause: storedInt32(9),
	}
	for name, tc := range map[string]struct {
		rule        string
		hint, pause int // The number of the call that reaches it.
		add         func(h *runawayHistory, i int)
	}{
		"SameResult":  {"same_result", 2, 5, func(h *runawayHistory, _ int) { h.bash("ls", "a", 0, time.Second) }},
		"SameFailure": {"same_failure", 3, 6, func(h *runawayHistory, _ int) { h.bash("ls", "a", 1, time.Second) }},
		"SlowFailure": {"same_failure_slow", 4, 8, func(h *runawayHistory, _ int) { h.bash("ls", "a", 1, time.Minute) }},
		// The first call is new.
		"NoNewCommand": {"no_new_command", 8, 10, func(h *runawayHistory, i int) { h.bash("ls", fmt.Sprint(i), 0, time.Second) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRunawayFixture(t)
			f.store.row = row
			var h runawayHistory
			h.user(codersdk.ChatPartOriginUser, "start")
			for call := 1; call <= tc.pause; call++ {
				tc.add(&h, call)
				f.step(t, h)
				want := map[string]int{}
				if call >= tc.hint {
					want[tc.rule+"/would_hint"] = 1
				}
				if call >= tc.pause {
					want[tc.rule+"/would_pause"] = 1
				}
				got := f.crossings("true")
				for key := range got {
					if key[:len(tc.rule)+1] != tc.rule+"/" {
						delete(got, key)
					}
				}
				require.Equal(t, want, got, "call %d", call)
			}
		})
	}
}

// TestForkRunawaySettingsPerTurn changes the settings between the turns of one
// loop. A message of another agent keeps the counts.
func TestForkRunawaySettingsPerTurn(t *testing.T) {
	t.Parallel()
	f := newRunawayFixture(t)
	var h runawayHistory
	var token turnToken
	same := func(calls int) {
		for range calls {
			h.bash("git status", "clean", 0, time.Second)
			token = f.step(t, h)
		}
	}
	nextTurn := func(row forkdb.ChatOrganizationRunawaySetting) {
		f.turns.Complete(token)
		f.turns.Settle(token)
		f.store.row = row
		h.user(codersdk.ChatPartOriginDelegation, "go on")
	}
	hint := map[string]int{"same_result/would_hint": 1}

	h.user(codersdk.ChatPartOriginUser, "start")
	same(15)
	require.Equal(t, hint, f.crossings("true"))
	f.store.row = forkdb.ChatOrganizationRunawaySetting{SameResultPause: storedInt32(16)}
	same(1)
	require.Equal(t, hint, f.crossings("true"), "a change waits for the next turn")
	require.Equal(t, 1, f.store.reads, "one read per turn")

	nextTurn(forkdb.ChatOrganizationRunawaySetting{SameResultHint: storedInt32(18), SameResultPause: storedInt32(25)})
	same(3)
	require.Equal(t, hint, f.crossings("true"), "a higher hint is not reported again")
	require.Equal(t, 2, f.store.reads)

	nextTurn(forkdb.ChatOrganizationRunawaySetting{Mode: sql.NullString{String: "off", Valid: true}})
	turns := histogramTurns(t, f)
	same(10)
	require.Equal(t, hint, f.crossings("true"), "nothing is recorded while the mode is off")
	require.Empty(t, f.turns.runaway.window)

	nextTurn(forkdb.ChatOrganizationRunawaySetting{})
	require.Equal(t, turns, histogramTurns(t, f), "the turn with the mode off is not in the histogram")
	same(1)
	require.Equal(t, 30, f.turns.runaway.turn.highest[runawaySameResult], "the calls of the turn with the mode off count")
	require.Equal(t, hint, f.crossings("true"), "the history records nothing again")
}

func histogramTurns(t *testing.T, f runawayFixture) (turns uint64) {
	t.Helper()
	families, err := f.reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "coderd_chatd_runaway_turn_max_repeats" {
			turns += family.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	return turns
}

// TestForkRunawaySettingsFailedRead requires that a turn goes on with the
// defaults when the settings cannot be read.
func TestForkRunawaySettingsFailedRead(t *testing.T) {
	t.Parallel()
	f := newRunawayFixture(t)
	f.store.err = xerrors.New("no settings")
	var h runawayHistory
	h.user(codersdk.ChatPartOriginUser, "start")
	for range 15 {
		h.bash("git status", "clean", 0, time.Second)
		f.step(t, h)
	}
	require.Equal(t, map[string]int{"same_result/would_hint": 1}, f.crossings("true"))
	entries := f.sink.Entries()
	require.Len(t, entries, 2, "one warning and one hint")
	require.Equal(t, slog.LevelWarn, entries[0].Level)
}

// TestForkRunawayStepWithoutTurn runs steps whose context is done, before and
// after steps of a turn. They have no turn, so they read no settings.
func TestForkRunawayStepWithoutTurn(t *testing.T) {
	t.Parallel()
	done, cancel := context.WithCancel(t.Context())
	cancel()
	f := newRunawayFixture(t)
	var h runawayHistory
	h.user(codersdk.ChatPartOriginUser, "start")
	h.bash("git status", "clean", 0, time.Second)
	require.Zero(t, f.stepContext(done, h))
	require.Zero(t, f.store.reads)
	for range 14 {
		h.bash("git status", "clean", 0, time.Second)
		f.step(t, h)
	}
	require.Equal(t, map[string]int{"same_result/would_hint": 1}, f.crossings("true"), "the first step hides no hint")

	f.store.err = xerrors.New("context canceled")
	require.Zero(t, f.stepContext(done, h))
	require.Equal(t, 1, f.store.reads)
	require.Len(t, f.sink.Entries(), 1, "the hint and no warning")
}
