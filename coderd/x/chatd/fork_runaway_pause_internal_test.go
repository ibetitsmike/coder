package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// runawayLoop runs the detection in mode pause with a hint at 3 and a pause at
// 5 calls.
type runawayLoop struct {
	*testing.T
	runawayFixture
	h     runawayHistory
	token turnToken
}

func runawayMode(mode codersdk.ForkRunawayMode) forkdb.ChatOrganizationRunawaySetting {
	return forkdb.ChatOrganizationRunawaySetting{
		Mode: sql.NullString{String: string(mode), Valid: true}, SameResultHint: storedInt32(3), SameResultPause: storedInt32(5),
	}
}

func newRunawayLoop(t *testing.T) *runawayLoop {
	l := &runawayLoop{T: t}
	l.newRunner()
	l.h.user(codersdk.ChatPartOriginUser, "start")
	return l
}

func (l *runawayLoop) newRunner() {
	l.runawayFixture = newRunawayFixture(l.T)
	l.store.row = runawayMode(codersdk.ForkRunawayModePause)
}

// due loads the history like the generation loop and returns what comes next.
func (l *runawayLoop) due() string {
	l.token = l.step(l.T, l.h)
	hint, pause := l.turns.forkRunawayDue()
	switch {
	case hint != nil:
		return fmt.Sprint("hint ", hint.count)
	case pause != nil:
		return fmt.Sprint("pause ", pause.count)
	}
	return ""
}

// run repeats command and does what is due after each call.
func (l *runawayLoop) run(command string, calls int) (did []string) {
	for range calls {
		l.h.bash(command, "clean", 0, time.Second)
		if due := l.due(); due != "" {
			did = append(did, due)
			l.turns.forkRunawayDone()
		}
	}
	return did
}

func (l *runawayLoop) nextTurn(mode codersdk.ForkRunawayMode) {
	l.turns.Complete(l.token)
	l.turns.Settle(l.token)
	l.store.row = runawayMode(mode)
	l.h.user(codersdk.ChatPartOriginDelegation, "go on")
}

// SendDelegated sends a message as message_agent does.
func SendDelegated(ctx context.Context, server *Server, opts SendMessageOptions) (SendMessageResult, error) {
	opts.forkOrigin = codersdk.ChatPartOriginDelegation
	return server.SendMessage(ctx, opts)
}

// TestForkRunawayPauseDue names the hints and pauses of a loop. A new runner
// only counts the history, and the next call that repeats pauses.
func TestForkRunawayPauseDue(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before int // calls that a runner before this one saw
		loop   func(l *runawayLoop) []string
		want   []string
	}{
		"HintThenPause":         {0, func(l *runawayLoop) []string { return l.run("ls", 5) }, []string{"hint 3", "pause 5"}},
		"PauseAfterEachCall":    {0, func(l *runawayLoop) []string { return l.run("ls", 7) }, []string{"hint 3", "pause 5", "pause 6", "pause 7"}},
		"RebuildAbovePause":     {9, func(l *runawayLoop) []string { return l.run("ls", 1) }, []string{"pause 10"}},
		"RebuildBelowPause":     {4, func(l *runawayLoop) []string { return l.run("ls", 1) }, []string{"pause 5"}},
		"RebuildThenNewCommand": {9, func(l *runawayLoop) []string { return append(l.run("pwd", 1), l.run("ls", 1)...) }, nil},
		"NewCommandHintsAgain": {0, func(l *runawayLoop) []string {
			return append(append(l.run("ls", 3), l.run("pwd", 1)...), l.run("ls", 3)...)
		}, []string{"hint 3", "hint 3"}},
		"TwoRulesOneHint": {0, func(l *runawayLoop) []string {
			l.nextTurn(codersdk.ForkRunawayModePause)
			l.store.row.NoNewCommandHint = storedInt32(2) // The first call is new.
			return l.run("ls", 4)
		}, []string{"hint 3"}},
		"HintRowCountsNothing": {0, func(l *runawayLoop) []string {
			did := l.run("ls", 3)
			row, err := forkContextTextMessage(database.Chat{}, "hint")
			l.h.rows([]chatstate.Message{row}, err)
			require.Empty(l, l.due())
			return append(did, l.run("ls", 2)...)
		}, []string{"hint 3", "pause 5"}},
		"AfterModeOff": {0, func(l *runawayLoop) []string {
			l.nextTurn(codersdk.ForkRunawayModeOff)
			require.Empty(l, l.run("ls", 9))
			l.nextTurn(codersdk.ForkRunawayModePause)
			require.Empty(l, l.due())
			return l.run("ls", 1)
		}, []string{"pause 10"}},
		"AfterModeObserve": {0, func(l *runawayLoop) []string {
			l.nextTurn(codersdk.ForkRunawayModeObserve)
			require.Empty(l, l.run("ls", 9))
			require.Equal(l, map[string]int{"same_result/would_hint": 1, "same_result/would_pause": 1}, l.crossings("true"))
			l.nextTurn(codersdk.ForkRunawayModePause)
			return l.run("ls", 1)
		}, []string{"pause 10"}},
		"ModeObserveDropsThePause": {4, func(l *runawayLoop) []string {
			l.h.bash("ls", "clean", 0, time.Second)
			require.Equal(l, "pause 5", l.due())
			l.nextTurn(codersdk.ForkRunawayModeObserve)
			return l.run("ls", 1)
		}, nil},
		"ContinuedThenNewRunner": {5, func(l *runawayLoop) []string {
			l.h.user(codersdk.ChatPartOriginUser, "Continue.")
			did := l.run("ls", 2)
			l.newRunner()
			require.Empty(l, l.due())
			return append(did, l.run("ls", 3)...)
		}, []string{"hint 3", "pause 5"}},
		// The steer messages go first. One of a person starts the counts again.
		"AgentMessageKeepsThePause": {4, func(l *runawayLoop) []string {
			l.h.bash("ls", "clean", 0, time.Second)
			require.Equal(l, "pause 5", l.due())
			l.h.user(codersdk.ChatPartOriginDelegation, "hurry")
			return []string{l.due()}
		}, []string{"pause 5"}},
		"PersonDropsThePause": {4, func(l *runawayLoop) []string {
			l.h.bash("ls", "clean", 0, time.Second)
			require.Equal(l, "pause 5", l.due())
			l.h.user(codersdk.ChatPartOriginUser, "stop that")
			return []string{l.due()}
		}, []string{""}},
		// Two calls of one step. The second one is progress.
		"NewCommandInTheSameStep": {4, func(l *runawayLoop) []string {
			l.h.bash("ls", "clean", 0, time.Second)
			l.h.bash("pwd", "clean", 0, time.Second)
			return []string{l.due()}
		}, []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newRunawayLoop(t)
			for range tc.before {
				l.h.bash("ls", "clean", 0, time.Second)
			}
			require.Empty(t, l.due(), "the history alone does nothing")
			require.Equal(t, tc.want, tc.loop(l))
		})
	}
}

// TestForkRunawayPauseTask requires that a task that lost the chat, or whose
// history is old, does not pause it. A message that came first goes on. The
// task that has the chat pauses it once, tells the clients and ends the turn.
func TestForkRunawayPauseTask(t *testing.T) {
	t.Parallel()
	f := newCreationLimitFixture(t, creationLimits{})
	worker, runner := uuid.New(), uuid.New()
	f.exec(t, `UPDATE chats SET worker_id = $2, runner_id = $3 WHERE id = $1`, f.root.ID, worker, runner)
	l := newRunawayLoop(t)
	for range 5 {
		l.h.bash("ls", "clean", 0, time.Second)
		l.due()
	}
	events := newRecordingPubsub(f.server.pubsub)
	s := &taskStarter{server: f.server, opts: chatWorkerOptions{Pubsub: events}, routeStateHint: func(context.Context, runnerStateUpdate) {}}
	machine := chatstate.NewChatMachine(f.db, f.server.pubsub, f.root.ID)
	current := chatWorkerTaskStartInput{ChatID: f.root.ID, WorkerID: worker, RunnerID: runner, HistoryVersion: f.root.HistoryVersion, TurnSpan: l.turns, TurnToken: l.token}
	oldHistory, otherRunner := current, current
	oldHistory.HistoryVersion--
	otherRunner.RunnerID = uuid.New()
	for _, input := range []chatWorkerTaskStartInput{oldHistory, otherRunner} {
		paused, err := s.pauseRunaway(chatdTestContext(t), machine, input)
		require.ErrorIs(t, err, errTaskExpectedExit)
		require.False(t, paused)
		chat, err := f.db.GetChatByID(chatdTestContext(t), f.root.ID)
		require.NoError(t, err)
		require.Equal(t, database.ChatStatusRunning, chat.Status)
	}
	require.Equal(t, "pause 5", l.due(), "the pause is still due")

	paused, err := s.pauseRunaway(chatdTestContext(t), machine, current)
	require.NoError(t, err)
	require.True(t, paused, "no model call follows")
	require.Empty(t, l.due(), "only another call pauses again")
	watched := events.watchEvents(t)
	require.Len(t, watched, 1)
	require.Equal(t, codersdk.ChatErrorKindSafetyPause, watched[0].Chat.LastError.Kind)
	l.turns.Settle(l.token)
	require.EqualValues(t, 1, histogramTurns(t, l.runawayFixture))
}

// TestForkRunawayPauseStep requires that the last error of a workflow step does
// not ask for a message, because the user cannot send one.
func TestForkRunawayPauseStep(t *testing.T) {
	t.Parallel()
	f := newCreationLimitFixture(t, creationLimits{})
	step := f.otherRoot(t, f.root.OwnerID)
	worker, runner := uuid.New(), uuid.New()
	f.exec(t, `UPDATE chats SET status = 'running', worker_id = $2, runner_id = $3, parent_chat_id = $4, root_chat_id = $4, labels = '{"`+workflowRunLabel+`": "run"}' WHERE id = $1`, step.ID, worker, runner, f.root.ID)
	l := newRunawayLoop(t)
	for range 5 {
		l.h.bash("ls", "clean", 0, time.Second)
		l.due()
	}
	s := &taskStarter{server: f.server, opts: chatWorkerOptions{Pubsub: f.server.pubsub}, routeStateHint: func(context.Context, runnerStateUpdate) {}}
	paused, err := s.pauseRunaway(chatdTestContext(t), chatstate.NewChatMachine(f.db, f.server.pubsub, step.ID),
		chatWorkerTaskStartInput{ChatID: step.ID, WorkerID: worker, RunnerID: runner, HistoryVersion: step.HistoryVersion, TurnSpan: l.turns, TurnToken: l.token})
	require.NoError(t, err)
	require.True(t, paused)
	step, err = f.db.GetChatByID(chatdTestContext(t), step.ID)
	require.NoError(t, err)
	_, text := subagentLastError(step.LastError)
	require.Equal(t, "Paused: the agent repeated the same tool call 5 times with the same result. (Tool: bash)", text)
}

// TestForkRunawayHintWaits requires that the hint does not come between a call
// and its result. The starter has no server, so saving the hint would panic.
func TestForkRunawayHintWaits(t *testing.T) {
	t.Parallel()
	l := newRunawayLoop(t)
	for range 2 {
		l.h.bash("ls", "clean", 0, time.Second)
		l.due()
	}
	l.h.bash("ls", "clean", 0, time.Second)
	require.Equal(t, "hint 3", l.due())
	call := l.h[len(l.h)-2]
	parts, err := chatprompt.ParseContent(call)
	require.NoError(t, err)
	call.Content.RawMessage, err = json.Marshal(append(parts, codersdk.ChatMessageToolCall("open", "bash", nil)))
	require.NoError(t, err)
	l.h[len(l.h)-2] = call
	synced, err := (&taskStarter{}).syncRunawayHint(t.Context(), nil, chatWorkerTaskStartInput{TurnSpan: l.turns}, database.Chat{}, l.h)
	require.NoError(t, err)
	require.Zero(t, synced)
}

func TestForkRunawayPauseTexts(t *testing.T) {
	t.Parallel()
	const advice = " One more will not change that. Try another approach, or tell the user what blocks you. At 30 this chat pauses until the user continues it."
	for rule, did := range map[runawayRule]string{
		runawaySameResult:      "repeated the same tool call 15 times with the same result.",
		runawaySameFailure:     "repeated the same tool call 15 times and it failed in the same way.",
		runawaySameFailureSlow: "repeated the same tool call 15 times and it failed in the same way.",
		runawayNoNewCommand:    "made 15 tool calls without a new one.",
	} {
		action := &runawayAction{rule: int(rule), count: 15, pauseAt: 30, tool: "a tool name"}
		require.Equal(t, "You "+did+advice, action.hintText())
		require.Equal(t, "Paused: the agent "+did+" Send a message to say how to go on.", action.pauseText())
	}
}
