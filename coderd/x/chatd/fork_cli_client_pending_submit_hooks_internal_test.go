package chatd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
)

const forkCLIClosedLog = "pending client call closed before its result was recorded"

// forkCLISubmitServer is a server for submitClientPending on the database
// of store, with hooks as its trigger. Its pubsub records only the events
// the server publishes, and its logs go to the sink.
type forkCLISubmitServer struct {
	*Server
	ps   *recordingPubsub
	sink *testutil.FakeSink
}

func newForkCLISubmitServer(t *testing.T, store forkCLICleanupDB, hooks *chathooks.Trigger) forkCLISubmitServer {
	t.Helper()
	ps := newRecordingPubsub(store.ps)
	sink := testutil.NewFakeSink(t)
	return forkCLISubmitServer{
		Server: &Server{db: store.db, pubsub: ps, logger: sink.Logger(), hooks: hooks},
		ps:     ps,
		sink:   sink,
	}
}

// submission answers the call of pending on the chat of the fixture with
// results, running post as the post_tool_use hooks.
func (c forkCLICancelFixture) submission(pending forkCLIClientPendingCall, post forkCLIClientPendingPost, results ...chatstate.ToolResultInput) forkCLIClientPendingSubmission {
	return forkCLIClientPendingSubmission{
		ChatID: c.chat.ID, Pending: pending, CreatedBy: c.store.user.ID,
		Results: results, Post: post,
	}
}

func (s forkCLISubmitServer) submit(t *testing.T, in forkCLIClientPendingSubmission) (database.Chat, error) {
	t.Helper()
	return s.submitClientPending(testutil.Context(t, testutil.WaitLong), in)
}

// statusEvents counts the status change watch events the server published
// for the chat.
func (s forkCLISubmitServer) statusEvents(t *testing.T, chatID uuid.UUID) int {
	t.Helper()
	n := 0
	for _, event := range s.ps.watchEvents(t) {
		if event.Kind == codersdk.ChatWatchEventKindStatusChange && event.Chat.ID == chatID {
			n++
		}
	}
	return n
}

// requireNoLeak fails if a log entry or err holds a secret.
func (s forkCLISubmitServer) requireNoLeak(t *testing.T, err error, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if err != nil {
			require.NotContains(t, err.Error(), secret)
		}
		for _, e := range s.sink.Entries() {
			require.NotContains(t, fmt.Sprint(e.Message, e.Fields), secret)
		}
	}
}

// forkCLIHookNotices is the text of every hook notice of the chat.
func forkCLIHookNotices(t *testing.T, store forkCLICleanupDB, chatID uuid.UUID) []string {
	t.Helper()
	var notices []string
	for _, msg := range store.allMessages(t, chatID) {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if part.Type == codersdk.ChatMessagePartTypeHookNotice {
				notices = append(notices, part.Text)
			}
		}
	}
	return notices
}

// forkCLIPostToolUseEvents is every post_tool_use event of consumer.
func forkCLIPostToolUseEvents(consumer *forkCLIHookConsumer) []forkCLIHookEvent {
	var out []forkCLIHookEvent
	for _, event := range consumer.recorded() {
		if event.Type == agenthooks.EventPostToolUse {
			out = append(out, event)
		}
	}
	return out
}

// noticePost is a post_tool_use runner that returns a hook notice and err.
func noticePost(err error) forkCLIClientPendingPost {
	return func(context.Context, database.Chat, forkCLIClientPendingCall, chatstate.ToolResultInput) ([]*chathooks.Result, error) {
		return []*chathooks.Result{{UserMessage: "notice"}}, err
	}
}

// requireParkedError fails unless the chat is parked in error with a last
// error, holds the one result of the client, and has no row and no marker.
func requireParkedError(t *testing.T, store forkCLICleanupDB, c forkCLICancelFixture) database.Chat {
	t.Helper()
	chat := store.reload(t, c.chat.ID)
	require.Equal(t, database.ChatStatusError, chat.Status)
	require.False(t, chat.RequiresActionDeadlineAt.Valid)
	require.True(t, chat.LastError.Valid)
	results := store.results(t, c.chat.ID)
	require.Len(t, results, 1)
	require.Equal(t, c.call.ToolCallID, results[0].ToolCallID)
	require.Equal(t, forkCLIBashToolName, results[0].ToolName)
	require.JSONEq(t, `"done"`, string(results[0].Result))
	require.Zero(t, store.rows(t, c.chat.ID))
	require.Zero(t, store.markers(t, c.chat.ID))
	return chat
}

// TestForkCLIClientPendingSubmitHooks answers the parked call through the
// server's trigger. The hooks see the result of the client under the
// client tool's name and then as an execute result, both under the
// provider ID. Their notices land after the result, the chat runs again,
// and one status change is published.
func TestForkCLIClientPendingSubmitHooks(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, fixture := range map[string]func(*testing.T) forkCLICancelFixture{
		"Client":      store.cancelFixture,
		"BashDynamic": store.collisionCancelFixture,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := fixture(t)
			hooks, consumer := forkCLINoticeHooks(t)
			s := newForkCLISubmitServer(t, store, hooks)
			before := store.reload(t, c.chat.ID)
			post := s.forkCLIClientPendingPost()
			require.NotNil(t, post)

			chat, err := s.submit(t, c.submission(c.pending(t), post, c.result(`"done"`, false)))

			require.NoError(t, err)
			require.Equal(t, database.ChatStatusRunning, chat.Status)
			for _, event := range requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID) {
				require.Contains(t, event.Response, "done")
				require.Empty(t, event.Error)
			}
			store.requireHookNotice(t, c.chat.ID, "notice", "notice")
			c.requireCompleted(t, store, before, `"done"`, false)
			require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
			s.requireNoLeak(t, nil, forkCLIPrivateArg)
		})
	}
	t.Run("ErrorResult", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer := forkCLINoticeHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		before := store.reload(t, c.chat.ID)

		_, err := s.submit(t, c.submission(c.pending(t), s.forkCLIClientPendingPost(), c.result(`"boom"`, true)))

		require.NoError(t, err)
		for _, event := range requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID) {
			require.Equal(t, "boom", event.Error)
		}
		store.requireHookNotice(t, c.chat.ID, "notice", "notice")
		c.requireCompleted(t, store, before, `"boom"`, true)
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
}

// TestForkCLIClientPendingSubmitHooksDisabled completes the call in one
// transaction when the server has no trigger.
func TestForkCLIClientPendingSubmitHooksDisabled(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c := store.cancelFixture(t)
	s := newForkCLISubmitServer(t, store, nil)
	require.Nil(t, s.forkCLIClientPendingPost())
	before := store.reload(t, c.chat.ID)

	_, err := s.submit(t, c.submission(c.pending(t), nil, c.result(`"done"`, false)))

	require.NoError(t, err)
	c.requireCompleted(t, store, before, `"done"`, false)
	require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
	require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
}

// TestForkCLIClientPendingSubmitHooksFailure records the result of the
// client when the hooks fail, and parks the chat in error with the effects
// of the hooks that ran before the failure.
func TestForkCLIClientPendingSubmitHooksFailure(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("Dispatch", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		})
		s := newForkCLISubmitServer(t, store, hooks)

		_, err := s.submit(t, c.submission(c.pending(t), s.forkCLIClientPendingPost(), c.result(`"done"`, false)))

		require.NoError(t, err)
		requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
		chat := requireParkedError(t, store, c)
		var lastError codersdk.ChatError
		require.NoError(t, json.Unmarshal(chat.LastError.RawMessage, &lastError))
		require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, lastError.Kind)
		require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
	// ClientDispatch fails only the client tool's hook: the bash call's
	// hook still runs, and its effects are kept.
	t.Run("ClientDispatch", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse && event.ToolName == "sdk_tool" {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, `{"user_message":"notice"}`
		})
		s := newForkCLISubmitServer(t, store, hooks)

		_, err := s.submit(t, c.submission(c.pending(t), s.forkCLIClientPendingPost(), c.result(`"done"`, false)))

		require.NoError(t, err)
		requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
		chat := requireParkedError(t, store, c)
		var lastError codersdk.ChatError
		require.NoError(t, json.Unmarshal(chat.LastError.RawMessage, &lastError))
		require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, lastError.Kind)
		store.requireHookNotice(t, c.chat.ID, "notice")
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
	t.Run("EffectsBeforeError", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		s := newForkCLISubmitServer(t, store, nil)

		_, err := s.submit(t, c.submission(c.pending(t), noticePost(xerrors.New("hook failed")), c.result(`"done"`, false)))

		require.NoError(t, err)
		requireParkedError(t, store, c)
		store.requireHookNotice(t, c.chat.ID, "notice")
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
	// Timeout blocks the client tool's hook until its bound ends. The
	// execute hook then runs within a bound of its own, and its effect is
	// kept with the result of the client.
	t.Run("Timeout", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		release := make(chan struct{})
		hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse && event.ToolName == "sdk_tool" {
				<-release
				return http.StatusOK, `{"user_message":"client notice"}`
			}
			return http.StatusOK, `{"user_message":"execute notice"}`
		})
		t.Cleanup(func() { close(release) })
		s := newForkCLISubmitServer(t, store, hooks)
		const bound = 500 * time.Millisecond
		start := time.Now()

		_, err := s.submit(t, c.submission(c.pending(t), forkCLIClientPendingPostWithin(hooks, bound), c.result(`"done"`, false)))

		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Since(start), bound)
		requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
		chat := requireParkedError(t, store, c)
		var lastError codersdk.ChatError
		require.NoError(t, json.Unmarshal(chat.LastError.RawMessage, &lastError))
		require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, lastError.Kind)
		store.requireHookNotice(t, c.chat.ID, "execute notice")
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
}

// TestForkCLIClientPendingSubmitHooksDetached runs the hooks and the
// finish on a context the request does not cancel, so a client that goes
// away still gets its result recorded.
func TestForkCLIClientPendingSubmitHooksDetached(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c := store.cancelFixture(t)
	s := newForkCLISubmitServer(t, store, nil)
	before := store.reload(t, c.chat.ID)
	ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitLong))
	defer cancel()
	var hookErr error
	in := c.submission(c.pending(t), func(hookCtx context.Context, _ database.Chat, _ forkCLIClientPendingCall, _ chatstate.ToolResultInput) ([]*chathooks.Result, error) {
		cancel()
		hookErr = hookCtx.Err()
		return nil, nil
	}, c.result(`"done"`, false))

	_, err := s.submitClientPending(ctx, in)

	require.NoError(t, err)
	require.Error(t, ctx.Err())
	require.NoError(t, hookErr)
	c.requireCompleted(t, store, before, `"done"`, false)
	require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
}

// TestForkCLIClientPendingSubmitHooksArchived forces the archived flag on
// the chat while its hooks run. This is a defensive check: no archive path
// leaves the claim and the row in place, and
// TestForkCLIClientPendingRecoveryArchive covers the archive that
// ArchiveChat runs. The finish refuses with ErrChatArchived, writes nothing
// and publishes nothing, and neither the error nor the log holds the output
// or the effects.
func TestForkCLIClientPendingSubmitHooksArchived(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c := store.cancelFixture(t)
	s := newForkCLISubmitServer(t, store, nil)
	const output = `"client-output-secret"`
	in := c.submission(c.pending(t), func(context.Context, database.Chat, forkCLIClientPendingCall, chatstate.ToolResultInput) ([]*chathooks.Result, error) {
		store.force(t, c.chat.ID, func(params *database.UpdateChatExecutionStateParams) { params.Archived = true })
		return []*chathooks.Result{{UserMessage: "notice"}}, nil
	}, c.result(output, false))

	_, err := s.submit(t, in)

	require.ErrorIs(t, err, ErrChatArchived)
	require.NotErrorIs(t, err, ErrForkCLIClientPendingClosed)
	chat := store.reload(t, c.chat.ID)
	require.True(t, chat.Archived)
	require.Equal(t, database.ChatStatusRequiresAction, chat.Status)
	require.Empty(t, store.results(t, c.chat.ID))
	require.True(t, store.pendingState(t, c.msg).marker.PostClaimID.Valid)
	require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
	require.Zero(t, s.statusEvents(t, c.chat.ID))
	s.requireNoLeak(t, err, forkCLIPrivateArg, strings.Trim(output, `"`), "notice")
}

// TestForkCLIClientPendingSubmitHooksNoLock takes the lock of the chat row
// from the hooks. The claim committed before them, so they hold no lock.
func TestForkCLIClientPendingSubmitHooksNoLock(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c := store.cancelFixture(t)
	s := newForkCLISubmitServer(t, store, nil)
	before := store.reload(t, c.chat.ID)
	var lockErr error
	in := c.submission(c.pending(t), func(ctx context.Context, chat database.Chat, _ forkCLIClientPendingCall, _ chatstate.ToolResultInput) ([]*chathooks.Result, error) {
		lockErr = func() error {
			tx, err := store.sqlDB.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
				return err
			}
			var id uuid.UUID
			if err := tx.QueryRowContext(ctx, "SELECT id FROM chats WHERE id = $1 FOR UPDATE", chat.ID).Scan(&id); err != nil {
				return err
			}
			return tx.Commit()
		}()
		return nil, nil
	}, c.result(`"done"`, false))

	_, err := s.submit(t, in)

	require.NoError(t, err)
	require.NoError(t, lockErr)
	c.requireCompleted(t, store, before, `"done"`, false)
}

// TestForkCLIClientPendingSubmitHooksRejects fails before any write and any
// hook when the results do not answer the one bash call, or the claim
// fails.
func TestForkCLIClientPendingSubmitHooksRejects(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, results := range map[string]func(forkCLICancelFixture) []chatstate.ToolResultInput{
		"MalformedJSON": func(c forkCLICancelFixture) []chatstate.ToolResultInput {
			return []chatstate.ToolResultInput{c.result(`{`, false)}
		},
		"Missing": func(forkCLICancelFixture) []chatstate.ToolResultInput { return nil },
		"Duplicate": func(c forkCLICancelFixture) []chatstate.ToolResultInput {
			return []chatstate.ToolResultInput{c.result(`"done"`, false), c.result(`"done"`, false)}
		},
		"Unexpected": func(c forkCLICancelFixture) []chatstate.ToolResultInput {
			return []chatstate.ToolResultInput{c.result(`"done"`, false), {ToolCallID: "call_other", Output: json.RawMessage(`"x"`)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			hooks, consumer := forkCLINoticeHooks(t)
			s := newForkCLISubmitServer(t, store, hooks)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)

			_, err := s.submit(t, c.submission(c.pending(t), s.forkCLIClientPendingPost(), results(c)...))

			var verr *ToolResultValidationError
			require.ErrorAs(t, err, &verr)
			requireForkCLIPostToolUse(t, consumer)
			c.requireUnchanged(t, want, wantPending)
			require.False(t, store.pendingState(t, c.msg).marker.PostClaimID.Valid)
			require.Zero(t, s.statusEvents(t, c.chat.ID))
		})
	}
	for name, closeCall := range map[string]func(*testing.T, forkCLICancelFixture){
		"Claimed": func(t *testing.T, c forkCLICancelFixture) { c.claimed(t) },
		"Canceled": func(t *testing.T, c forkCLICancelFixture) {
			_, err := forkCLICancel(t, c.store, c.chat.ID)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			pending := c.pending(t)
			closeCall(t, c)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)
			hooks, consumer := forkCLINoticeHooks(t)
			s := newForkCLISubmitServer(t, store, hooks)

			_, err := s.submit(t, c.submission(pending, s.forkCLIClientPendingPost(), c.result(`"done"`, false)))

			require.Error(t, err)
			require.NotErrorIs(t, err, ErrForkCLIClientPendingClosed)
			requireForkCLIPostToolUse(t, consumer)
			requireForkCLISameState(t, want, store.reload(t, c.chat.ID))
			require.Equal(t, wantPending, store.pendingState(t, c.msg))
			require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
			require.Zero(t, s.statusEvents(t, c.chat.ID))
		})
	}
}

// TestForkCLIClientPendingSubmitHooksRace races two submissions of the
// same call. One claims it and runs the hooks once, the other fails at
// the claim and dispatches nothing.
func TestForkCLIClientPendingSubmitHooksRace(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	c := store.cancelFixture(t)
	hooks, consumer := forkCLINoticeHooks(t)
	s := newForkCLISubmitServer(t, store, hooks)
	before := store.reload(t, c.chat.ID)
	in := c.submission(c.pending(t), s.forkCLIClientPendingPost(), c.result(`"done"`, false))
	ctx := testutil.Context(t, testutil.WaitLong)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.submitClientPending(ctx, in)
		}()
	}
	wg.Wait()

	require.True(t, (errs[0] == nil) != (errs[1] == nil), "exactly one submission must win: %v", errs)
	requireForkCLIClientPostToolUse(t, consumer, c.call.ToolCallID)
	store.requireHookNotice(t, c.chat.ID, "notice", "notice")
	c.requireCompleted(t, store, before, `"done"`, false)
	require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
}

// TestForkCLIClientPendingSubmitHooksClosed closes the claimed call while
// its hooks run. The finish is refused, the submission returns
// ErrForkCLIClientPendingClosed, the effects of the hooks are dropped and
// the close stands. Neither the error nor the log holds the input, the
// output or the effects.
func TestForkCLIClientPendingSubmitHooksClosed(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	const output = `"client-output-secret"`
	for name, tc := range map[string]struct {
		fixture func(*testing.T) (forkCLICancelFixture, database.ChatMessage)
		close   func(*testing.T, forkCLICancelFixture, database.ChatMessage) error
		check   func(*testing.T, forkCLICancelFixture)
	}{
		"Cancel": {
			close: func(t *testing.T, c forkCLICancelFixture, _ database.ChatMessage) error {
				_, err := forkCLICancel(t, c.store, c.chat.ID)
				return err
			},
			check: func(t *testing.T, c forkCLICancelFixture) { c.requireCanceled(t, "Tool execution timed out") },
		},
		"Interrupt": {
			close: func(t *testing.T, c forkCLICancelFixture, _ database.ChatMessage) error {
				_, err := c.interrupt(t)
				return err
			},
			check: func(t *testing.T, c forkCLICancelFixture) {
				c.requireCanceled(t, "Tool execution interrupted by user")
			},
		},
		"Timeout": {
			close: func(t *testing.T, c forkCLICancelFixture, _ database.ChatMessage) error {
				c.expire(t)
				return c.timeout(t)
			},
			check: func(t *testing.T, c forkCLICancelFixture) { c.requireCanceled(t, "Tool execution timed out") },
		},
		"Edit": {
			fixture: func(t *testing.T) (forkCLICancelFixture, database.ChatMessage) {
				return store.userFixture(t, store.dynamicChat)
			},
			close: func(t *testing.T, _ forkCLICancelFixture, user database.ChatMessage) error {
				return store.edit(t, user)
			},
			check: func(t *testing.T, c forkCLICancelFixture) {
				require.Equal(t, database.ChatStatusRunning, store.reload(t, c.chat.ID).Status)
				c.requireDropped(t, store, 0)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var c forkCLICancelFixture
			var user database.ChatMessage
			if tc.fixture != nil {
				c, user = tc.fixture(t)
			} else {
				c = store.cancelFixture(t)
			}
			s := newForkCLISubmitServer(t, store, nil)
			entered := make(chan struct{})
			release := make(chan struct{})
			in := c.submission(c.pending(t), func(ctx context.Context, _ database.Chat, _ forkCLIClientPendingCall, _ chatstate.ToolResultInput) ([]*chathooks.Result, error) {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return []*chathooks.Result{{UserMessage: "notice"}}, nil
			}, c.result(output, false))
			done := make(chan error, 1)
			go func() {
				_, err := s.submit(t, in)
				done <- err
			}()
			testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, entered)

			require.NoError(t, tc.close(t, c, user))
			close(release)
			err := testutil.TryReceive(testutil.Context(t, testutil.WaitLong), t, done)

			require.ErrorIs(t, err, ErrForkCLIClientPendingClosed)
			tc.check(t, c)
			require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
			require.Zero(t, s.statusEvents(t, c.chat.ID))
			logged := s.sink.Entries(func(e slog.SinkEntry) bool { return e.Message == forkCLIClosedLog })
			require.Len(t, logged, 1)
			require.Equal(t, slog.LevelInfo, logged[0].Level)
			s.requireNoLeak(t, err, forkCLIPrivateArg, strings.Trim(output, `"`), "notice")
		})
	}
}
