package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/audit"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	coderdpubsub "github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
)

const (
	testPauseReason = "Paused: the agent repeated the same tool call 3 times with the same result."
	// testPauseNotice is what another agent hears.
	testPauseNotice = testPauseReason + " Only the user can continue it, in its own chat. A message from you waits in its queue until then. " +
		"Do not wait for it or repeat its task: tell the user that it is paused, and do other work or end your turn."
)

func pauseChat(ctx context.Context, t *testing.T, db database.Store, chatID uuid.UUID) {
	t.Helper()
	setChatStatusWithError(ctx, t, db, chatID, database.ChatStatusError, codersdk.ChatError{
		Kind: codersdk.ChatErrorKindSafetyPause, Message: testPauseReason + " Send a message to say how to go on.",
	})
}

// useRunawayGuard turns the experiment on for a server that a fixture made.
func useRunawayGuard(server *Server) {
	server.runawayGuard = newForkRunawayGuard(server.logger, server.db, codersdk.Experiments{codersdk.ExperimentForkRunawayGuard}, prometheus.NewRegistry())
}

// TestForkSafetyPauseTools tests what the tools of a parent say about a paused
// child, and that a message of the parent waits.
func TestForkSafetyPauseTools(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("Experiment=%t", on), func(t *testing.T) {
			t.Parallel()
			ctx := chatdTestContext(t)
			f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents, codersdk.ExperimentForkFamilyMessages}, Limits{})
			if on {
				useRunawayGuard(f.server)
			}
			child, err := f.spawn(t, f.root, childSubagentChatOptions{})
			require.NoError(t, err)
			tools, err := f.server.subagentTools(ctx, func() database.Chat { return f.root }, f.root.LastModelConfigID)
			require.NoError(t, err)
			tools, err = f.server.appendForkTools(ctx, tools, f.root, f.root.LastModelConfigID)
			require.NoError(t, err)
			run := func(callID uuid.UUID, name string, args any) map[string]any {
				input, err := json.Marshal(args)
				require.NoError(t, err)
				resp, err := findToolByName(tools, name).Run(workspacesdk.WithToolCallID(ctx, callID), fantasy.ToolCall{Input: string(input)})
				require.NoError(t, err)
				return requireToolResponseMap(t, resp, false)
			}
			wait := func() (string, string) {
				result := run(uuid.New(), "wait_agent", waitAgentArgs{ChatID: child.ID.String()})
				return fmt.Sprint(result["last_error_kind"]), fmt.Sprint(result["last_error"])
			}

			setChatStatus(ctx, t, f.db, child.ID, database.ChatStatusError, "boom")
			kind, text := wait()
			require.Equal(t, []string{"generic", "boom"}, []string{kind, text})
			pauseChat(ctx, t, f.db, child.ID)
			kind, text = wait()
			require.Equal(t, "safety_pause", kind)
			if !on {
				require.Equal(t, testPauseReason+" Send a message to say how to go on.", text)
				require.NotContains(t, run(uuid.New(), messageAgentToolName, messageAgentArgs{ChatID: child.ID.String(), Message: "Go on."}), "notice")
				chat, err := f.db.GetChatByID(ctx, child.ID)
				require.NoError(t, err)
				require.Equal(t, database.ChatStatusRunning, chat.Status, "the message continues it as before")
				pauseChat(ctx, t, f.db, child.ID)
				require.NotContains(t, run(uuid.New(), messageFamilyChatToolName, messageFamilyChatArgs{ChatID: child.ID.String(), Message: "Go on."}), "notice")
				return
			}
			require.Equal(t, testPauseNotice, text)

			want := map[string]any{"chat_id": child.ID.String(), "notice": testPauseNotice, "status": "error", "title": child.Title, "type": "general"}
			callID := uuid.New()
			for _, try := range []string{"call", "replayed call"} {
				require.Equal(t, want, run(callID, messageAgentToolName, messageAgentArgs{ChatID: child.ID.String(), Message: "Go on."}), try)
			}
			require.Equal(t, testPauseNotice, run(uuid.New(), messageFamilyChatToolName, messageFamilyChatArgs{ChatID: child.ID.String(), Message: "Go on."})["notice"])
			queued, err := f.db.GetChatQueuedMessages(ctx, child.ID)
			require.NoError(t, err)
			require.Len(t, queued, 2, "both messages wait")
			chat, err := f.db.GetChatByID(ctx, child.ID)
			require.NoError(t, err)
			require.Equal(t, database.ChatStatusError, chat.Status)
		})
	}
}

// TestForkSafetyPauseChildDone tests a parent in wait_for_events on three
// children. It hears of the paused one at once, and of the others later.
func TestForkSafetyPauseChildDone(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("Experiment=%t", on), func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newWorkerTestFixture(t)
			parent := f.createWakeupChat(t)
			loop := f.createChildAgent(t, parent, "loop", database.ChatStatusRunning)
			one := f.createChildAgent(t, parent, "one", database.ChatStatusRunning)
			two := f.createChildAgent(t, parent, "two", database.ChatStatusRunning)
			wakeup := f.insertWakeup(t, parent, forkdb.InsertChatWakeupParams{
				Kind: forkdb.ChatWakeupKindEvents, ExpiresAt: sql.NullTime{Time: wakeupTestSlot.Add(24 * time.Hour), Valid: true},
			}, childDoneEvents(loop, one, two)...)
			worker := f.newArchiveWorker(t, nil, nil, nil)
			var want []string
			event := func(child database.Chat, text string) {
				want = append(want, fmt.Sprintf("%s\n\nChild agent %q (%s) %s", wakeup.Prompt, child.Title, child.ID, text))
			}
			if on {
				useRunawayGuard(worker.server)
				event(loop, "did not finish. "+testPauseNotice)
			} else {
				event(loop, "is done with status error.")
			}
			event(one, "is done with status waiting.")
			event(two, "is done with status waiting.")

			now := wakeupTestSlot
			for i, child := range []database.Chat{loop, one, two} {
				if child.ID == loop.ID {
					pauseChat(ctx, t, f.db, loop.ID)
				}
				status := map[bool]database.ChatStatus{true: database.ChatStatusError, false: database.ChatStatusWaiting}[child.ID == loop.ID]
				forceExecutionState(t, f, child.ID, status, false)
				now = now.Add(time.Second)
				worker.wakeupOnce(ctx, now)
				require.Equal(t, want[:i+1], f.wakeMessages(t, parent, wakeup.Prompt))
				forceExecutionState(t, f, parent.ID, database.ChatStatusWaiting, false)
			}
			require.Equal(t, forkdb.ChatWakeupStatusCompleted, f.wakeup(t, wakeup.ID).Status)
		})
	}
}

// TestForkSafetyPauseWakeup tests that a wake-up of a paused chat waits without
// a message or a hook call, and runs once after the user continued the chat.
func TestForkSafetyPauseWakeup(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newWorkerTestFixture(t)
	chat := f.createWakeupChat(t)
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindInterval, IntervalSeconds: sql.NullInt32{Int32: 60, Valid: true}})
	worker := f.newArchiveWorker(t, nil, nil, nil)
	useRunawayGuard(worker.server)
	var hooks atomic.Int32
	useUserPromptHook(t, worker, func(rw http.ResponseWriter) {
		hooks.Add(1)
		_, _ = rw.Write([]byte(`{}`))
	})

	pauseChat(ctx, t, f.db, chat.ID)
	for i := range 2 {
		worker.wakeupOnce(ctx, wakeupTestSlot.Add(time.Duration(i+1)*time.Second))
	}
	queued, err := f.db.GetChatQueuedMessages(ctx, chat.ID)
	require.NoError(t, err)
	require.Empty(t, queued)
	require.Zero(t, hooks.Load())
	require.Zero(t, f.countPromptMessages(t, chat, wakeup.Prompt))
	require.Empty(t, f.wakeupRunStatuses(t, wakeup.ID))
	require.True(t, wakeupTestSlot.Equal(f.wakeup(t, wakeup.ID).NextRunAt.Time), "still due")

	forceExecutionState(t, f, chat.ID, database.ChatStatusWaiting, false)
	worker.wakeupOnce(ctx, wakeupTestSlot.Add(20*time.Second))
	require.Equal(t, 1, f.countPromptMessages(t, chat, wakeup.Prompt))
	require.EqualValues(t, 1, hooks.Load())
}

// TestForkSafetyPauseAutomation tests that an automation finds a paused chat
// busy, also one that pauses while the hook runs, and that it runs later.
func TestForkSafetyPauseAutomation(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	user, org, model := seedInternalChatDeps(t, db)
	server, err := New(ps, Config{
		Logger: testutil.Logger(t), Database: db, ReplicaID: uuid.New(), Auditor: mockAuditorPtr(audit.NewMock()),
		Experiments:        codersdk.Experiments{codersdk.ExperimentAgentLifecycleHooks, codersdk.ExperimentForkRunawayGuard},
		AutomationsEnabled: func(context.Context, uuid.UUID) bool { return true },
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	chat := dbgen.Chat(t, db, database.Chat{OrganizationID: org.ID, OwnerID: user.ID, LastModelConfigID: model.ID})
	now := dbtime.Now()
	automation := dbgen.ChatAutomation(t, db, database.ChatAutomation{
		OrganizationID: org.ID, OwnerID: user.ID, Enabled: true, TargetChatID: uuid.NullUUID{UUID: chat.ID, Valid: true},
		ScheduleCron: sql.NullString{String: "*/5 * * * *", Valid: true}, ScheduleNextRunAt: sql.NullTime{Time: now.Add(-time.Second), Valid: true},
	})
	var hooks atomic.Int32
	pauseInHook := false
	useUserPromptHook(t, &chatWorker{server: server}, func(rw http.ResponseWriter) {
		hooks.Add(1)
		if pauseInHook {
			pauseChat(ctx, t, db, chat.ID)
		}
		_, _ = rw.Write([]byte(`{}`))
	})
	run := func(outcome database.ChatAutomationRunOutcome, reason string, hookCalls int32) {
		t.Helper()
		hooks.Store(0)
		server.tickSchedules(ctx, now)
		automation, err = db.GetChatAutomationByID(ctx, automation.ID)
		require.NoError(t, err)
		require.Equal(t, outcome, automation.LastRunOutcome.ChatAutomationRunOutcome)
		require.Equal(t, reason, automation.LastRunReason.String)
		require.Equal(t, hookCalls, hooks.Load())
		queued, err := db.GetChatQueuedMessages(ctx, chat.ID)
		require.NoError(t, err)
		require.Empty(t, queued)
		now = automation.ScheduleNextRunAt.Time.Add(time.Second)
	}

	pauseChat(ctx, t, db, chat.ID)
	run(database.ChatAutomationRunOutcomeSkipped, "chat_busy", 0)
	setChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting, "")
	pauseInHook = true
	run(database.ChatAutomationRunOutcomeSkipped, "chat_busy", 1)
	pauseInHook = false
	setChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting, "")
	run(database.ChatAutomationRunOutcomeAccepted, "", 1)
}

// TestForkSafetyPauseWorkflow tests that a paused step fails like a step with
// another error: the run goes on and starts no step again.
func TestForkSafetyPauseWorkflow(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("Experiment=%t", on), func(t *testing.T) {
			t.Parallel()
			ctx := chatdTestContext(t)
			f := newForkWorkflowFixture(t)
			loopError := "the child chat failed: Still looking."
			if on {
				useRunawayGuard(f.server)
				loopError = "the child chat failed: " + testPauseReason
			}
			run := f.start(ctx, t, f.parentStatus(ctx, t, database.ChatStatusRunning), runWorkflowArgs{Script: `
def main(args):
    return wait([spawn("Loop.", title = "loop")]) + wait([spawn("Boom.", title = "boom")]) + wait([spawn("Say hi.", title = "hi")])
`})
			fail := func(n int, fail func(chatID uuid.UUID)) {
				chatID := uuid.MustParse(f.steps(ctx, t, run, n)[n-1].ChatID)
				f.insert(t, chatID, database.ChatMessageRoleAssistant, codersdk.ChatMessageText("Still looking."))
				fail(chatID)
				require.NoError(t, f.ps.Publish(coderdpubsub.ChatStateUpdateChannel(chatID), []byte("{}")))
			}
			fail(1, func(chatID uuid.UUID) { pauseChat(ctx, t, f.db, chatID) })
			fail(2, func(chatID uuid.UUID) {
				setChatStatus(ctx, t, f.db, chatID, database.ChatStatusError, "boom")
			})
			f.report(ctx, t, f.steps(ctx, t, run, 3)[2].ChatID, `{"text":"hi"}`)

			res := run.await(ctx, testutil.WaitLong)
			require.Equal(t, workflowStatusCompleted, res.Status, res.Error)
			require.JSONEq(t, `[null, null, {"text":"hi"}]`, string(res.Result))
			var got []string
			for _, step := range res.Steps {
				got = append(got, fmt.Sprintf("%s %s %s", step.Title, step.Status, step.Error))
			}
			require.Equal(t, []string{"loop failed " + loopError, "boom failed the child chat failed: Still looking.", "hi reported "}, got)
		})
	}
}
