package chatd

import (
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/rbac/rolestore"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
)

// submitFor runs SubmitToolResults on the server with one result for the
// call of the fixture, naming messageID as the assistant message.
func (s forkCLISubmitServer) submitFor(t *testing.T, c forkCLICancelFixture, messageID *int64) error {
	t.Helper()
	return s.SubmitToolResults(testutil.Context(t, testutil.WaitLong), SubmitToolResultsOptions{
		ChatID:             c.chat.ID,
		UserID:             c.store.user.ID,
		ModelConfigID:      c.store.model.ID,
		Results:            []codersdk.ToolResult{{ToolCallID: c.call.ToolCallID, Output: json.RawMessage(`"done"`)}},
		AssistantMessageID: messageID,
	})
}

// forkCLIBlockingHooks is a trigger whose post_tool_use consumer closes
// entered and then waits for release before it answers with a notice.
func forkCLIBlockingHooks(t *testing.T) (hooks *chathooks.Trigger, consumer *forkCLIHookConsumer, entered <-chan struct{}, release func()) {
	t.Helper()
	enteredCh, releaseCh := make(chan struct{}), make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
	hooks, consumer = newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
		if event.Type != agenthooks.EventPostToolUse {
			return http.StatusOK, "{}"
		}
		enterOnce.Do(func() { close(enteredCh) })
		<-releaseCh
		return http.StatusOK, `{"user_message":"notice"}`
	})
	t.Cleanup(release)
	return hooks, consumer, enteredCh, release
}

// TestForkCLIClientPendingRoute answers a parked call through
// SubmitToolResults with the assistant message of the call. The hooks see
// the result of the client once, as an execute result under the provider
// ID, and the call completes as bash. A hook error records the result and
// parks the chat in error without an error to the client, and the hooks
// never run again.
func TestForkCLIClientPendingRoute(t *testing.T) {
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

			require.NoError(t, s.submitFor(t, c, &c.msg.ID))

			events := forkCLIPostToolUseEvents(consumer)
			require.Len(t, events, 1)
			require.Equal(t, c.call.ToolCallID, events[0].ToolUseID)
			require.Equal(t, "execute", events[0].ToolName)
			require.Contains(t, events[0].Response, "done")
			store.requireHookNotice(t, c.chat.ID, "notice")
			c.requireCompleted(t, store, before, `"done"`, false)
			require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
			s.requireNoLeak(t, nil, forkCLIPrivateArg)
		})
	}
	t.Run("HooksDisabled", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		s := newForkCLISubmitServer(t, store, nil)
		before := store.reload(t, c.chat.ID)

		require.NoError(t, s.submitFor(t, c, &c.msg.ID))

		c.requireCompleted(t, store, before, `"done"`, false)
		require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
	t.Run("HookError", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		})
		s := newForkCLISubmitServer(t, store, hooks)

		require.NoError(t, s.submitFor(t, c, &c.msg.ID))

		requireForkCLIPostToolUse(t, consumer, c.call.ToolCallID)
		chat := requireParkedError(t, store, c)
		var lastError codersdk.ChatError
		require.NoError(t, json.Unmarshal(chat.LastError.RawMessage, &lastError))
		require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, lastError.Kind)
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))

		// A resubmission finds no parked call and is refused by the
		// generic path before any hook.
		var conflict *ToolResultStatusConflictError
		require.ErrorAs(t, s.submitFor(t, c, &c.msg.ID), &conflict)
		requireForkCLIPostToolUse(t, consumer, c.call.ToolCallID)
		requireParkedError(t, store, c)
	})
}

// TestForkCLIClientPendingRouteMismatch names another assistant message.
// The submission fails with ErrToolResultsMessageMismatch before any claim,
// hook or write, also when the call no longer rebuilds, and the right name
// still completes.
func TestForkCLIClientPendingRouteMismatch(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("Stale", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer := forkCLINoticeHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		for _, id := range []int64{c.msg.ID - 1, c.msg.ID + 1, 0, -1} {
			require.ErrorIs(t, s.submitFor(t, c, &id), chatstate.ErrToolResultsMessageMismatch)
		}

		requireForkCLIPostToolUse(t, consumer)
		c.requireUnchanged(t, want, wantPending)
		require.False(t, store.pendingState(t, c.msg).marker.PostClaimID.Valid)
		require.Zero(t, s.statusEvents(t, c.chat.ID))

		before := store.reload(t, c.chat.ID)
		require.NoError(t, s.submitFor(t, c, &c.msg.ID))
		c.requireCompleted(t, store, before, `"done"`, false)
	})
	t.Run("BeforeUnavailable", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		store.deleteRow(t, c.pendingParams())
		s := newForkCLISubmitServer(t, store, nil)
		stale := c.msg.ID - 1

		err := s.submitFor(t, c, &stale)

		require.ErrorIs(t, err, chatstate.ErrToolResultsMessageMismatch)
		require.NotErrorIs(t, err, ErrForkClientPendingUnavailable)
	})
}

// TestForkCLIClientPendingRouteUnavailable is a parked chat whose call does
// not rebuild. The submission fails with ErrForkClientPendingUnavailable
// before any hook and any write, and neither the error nor the log holds
// the args. An archived chat is not routed and keeps ErrChatArchived, even
// when its call does not rebuild.
func TestForkCLIClientPendingRouteUnavailable(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	setTools := func(t *testing.T, c forkCLICancelFixture, tools ...codersdk.DynamicTool) {
		t.Helper()
		raw, err := json.Marshal(tools)
		require.NoError(t, err)
		_, err = store.sqlDB.ExecContext(testutil.Context(t, testutil.WaitShort),
			"UPDATE chats SET dynamic_tools = $1 WHERE id = $2", raw, c.chat.ID)
		require.NoError(t, err)
	}
	for name, tc := range map[string]struct {
		fixture func(*testing.T) forkCLICancelFixture
		mutate  func(*testing.T, forkCLICancelFixture)
	}{
		"PayloadDeleted": {
			fixture: store.cancelFixture,
			mutate:  func(t *testing.T, c forkCLICancelFixture) { store.deleteRow(t, c.pendingParams()) },
		},
		"Claimed": {
			fixture: store.cancelFixture,
			mutate:  func(t *testing.T, c forkCLICancelFixture) { c.claimed(t) },
		},
		"NoLongerDeclared": {
			fixture: store.cancelFixture,
			mutate: func(t *testing.T, c forkCLICancelFixture) {
				setTools(t, c, codersdk.DynamicTool{Name: forkToolResultsTool, InputSchema: json.RawMessage(`{"type":"object"}`)})
			},
		},
		"ShellName": {
			fixture: store.collisionCancelFixture,
			mutate: func(t *testing.T, c forkCLICancelFixture) {
				store.replaceRow(t, store.exactRow(t, c.forkCLIEnterFixture), func(p *forkdb.InsertChatClientPendingCallParams) {
					p.ToolName = forkCLIBashToolName
				})
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := tc.fixture(t)
			tc.mutate(t, c)
			hooks, consumer := forkCLINoticeHooks(t)
			s := newForkCLISubmitServer(t, store, hooks)
			want := store.reload(t, c.chat.ID)
			wantPending := store.pendingState(t, c.msg)
			wantMessages := store.allMessages(t, c.chat.ID)

			err := s.submitFor(t, c, &c.msg.ID)

			require.ErrorIs(t, err, ErrForkClientPendingUnavailable)
			requireForkCLIPostToolUse(t, consumer)
			c.requireUnchanged(t, want, wantPending)
			require.Equal(t, wantMessages, store.allMessages(t, c.chat.ID))
			require.Zero(t, s.statusEvents(t, c.chat.ID))
			s.requireNoLeak(t, err, forkCLIPrivateArg)
		})
	}
	t.Run("Archived", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		store.force(t, c.chat.ID, func(p *database.UpdateChatExecutionStateParams) { p.Archived = true })
		store.deleteRow(t, c.pendingParams())
		hooks, consumer := forkCLINoticeHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		want := store.reload(t, c.chat.ID)
		wantPending := store.pendingState(t, c.msg)

		err := s.submitFor(t, c, &c.msg.ID)

		require.ErrorIs(t, err, ErrChatArchived)
		require.NotErrorIs(t, err, ErrForkClientPendingUnavailable)
		requireForkCLIPostToolUse(t, consumer)
		c.requireUnchanged(t, want, wantPending)
	})
}

// TestForkCLIClientPendingRouteRace sends the same result twice. The first
// submission claims the call and runs the hooks once. A duplicate during
// those hooks fails with ErrForkClientPendingUnavailable, and a duplicate
// at any time fails without running a hook.
func TestForkCLIClientPendingRouteRace(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	t.Run("DuringHooks", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer, entered, release := forkCLIBlockingHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		before := store.reload(t, c.chat.ID)
		done := make(chan error, 1)
		go func() { done <- s.submitFor(t, c, &c.msg.ID) }()
		testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, entered)

		err := s.submitFor(t, c, &c.msg.ID)

		require.ErrorIs(t, err, ErrForkClientPendingUnavailable)
		release()
		require.NoError(t, testutil.TryReceive(testutil.Context(t, testutil.WaitLong), t, done))
		requireForkCLIPostToolUse(t, consumer, c.call.ToolCallID)
		store.requireHookNotice(t, c.chat.ID, "notice")
		c.requireCompleted(t, store, before, `"done"`, false)
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
	t.Run("Concurrent", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		hooks, consumer := forkCLINoticeHooks(t)
		s := newForkCLISubmitServer(t, store, hooks)
		before := store.reload(t, c.chat.ID)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = s.submitFor(t, c, &c.msg.ID)
			}()
		}
		wg.Wait()

		require.True(t, (errs[0] == nil) != (errs[1] == nil), "exactly one submission must win: %v", errs)
		lost := errs[0]
		if lost == nil {
			lost = errs[1]
		}
		var conflict *ToolResultStatusConflictError
		require.True(t, errors.Is(lost, ErrForkClientPendingUnavailable) || errors.As(lost, &conflict), "the loser must conflict: %v", lost)
		requireForkCLIPostToolUse(t, consumer, c.call.ToolCallID)
		store.requireHookNotice(t, c.chat.ID, "notice")
		c.requireCompleted(t, store, before, `"done"`, false)
		require.Equal(t, 1, s.statusEvents(t, c.chat.ID))
	})
}

// TestForkCLIClientPendingRouteClosed cancels or interrupts the chat while
// the hooks of a routed submission run. The submission fails with
// ErrForkCLIClientPendingClosed, the close stands, and the hook effects
// are dropped.
func TestForkCLIClientPendingRouteClosed(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		close  func(*testing.T, forkCLICancelFixture) error
		reason string
	}{
		"Cancel": {
			close: func(t *testing.T, c forkCLICancelFixture) error {
				_, err := forkCLICancel(t, c.store, c.chat.ID)
				return err
			},
			reason: "Tool execution timed out",
		},
		"Interrupt": {
			close: func(t *testing.T, c forkCLICancelFixture) error {
				_, err := c.interrupt(t)
				return err
			},
			reason: "Tool execution interrupted by user",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			hooks, consumer, entered, release := forkCLIBlockingHooks(t)
			s := newForkCLISubmitServer(t, store, hooks)
			done := make(chan error, 1)
			go func() { done <- s.submitFor(t, c, &c.msg.ID) }()
			testutil.TryReceive(testutil.Context(t, testutil.WaitShort), t, entered)

			require.NoError(t, tc.close(t, c))
			release()
			err := testutil.TryReceive(testutil.Context(t, testutil.WaitLong), t, done)

			require.ErrorIs(t, err, ErrForkCLIClientPendingClosed)
			requireForkCLIPostToolUse(t, consumer, c.call.ToolCallID)
			c.requireCanceled(t, tc.reason)
			require.Empty(t, forkCLIHookNotices(t, store, c.chat.ID))
			logged := s.sink.Entries(func(e slog.SinkEntry) bool { return e.Message == forkCLIClosedLog })
			require.Len(t, logged, 1)
			s.requireNoLeak(t, err, forkCLIPrivateArg, "notice")
		})
	}
}

// forkCLIStreamActionRequired is the action_required payload that a new
// stream of the chat builds for viewer, with its logs in sink. The loop
// reads through dbauthz as chatd, as a stream does.
func (p forkCLICleanupDB) forkCLIStreamActionRequired(t *testing.T, chatID uuid.UUID, sink *testutil.FakeSink, viewer forkStreamViewer) *codersdk.ChatStreamActionRequired {
	t.Helper()
	authzDB := dbauthz.New(p.db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	loop := newStreamLoop(p.reload(t, chatID), authzDB, sink.Logger(), 0, 0)
	loop.forkViewer = viewer
	//nolint:gocritic // The stream loop reads as chatd.
	snapshot, err := loop.loadDBSnapshot(dbauthz.AsChatd(testutil.Context(t, testutil.WaitShort)))
	require.NoError(t, err)
	require.NotNil(t, snapshot.actionRequired)
	return snapshot.actionRequired
}

// forkCLIViewer is a member of the organization of the store with agents
// access that subscribes as userID with scope.
func (p forkCLICleanupDB) forkCLIViewer(t *testing.T, userID uuid.UUID, scope rbac.ExpandableScope) forkStreamViewer {
	t.Helper()
	roles, err := rolestore.Expand(testutil.Context(t, testutil.WaitShort), p.db,
		[]rbac.RoleIdentifier{rbac.RoleMember(), rbac.ScopedRoleOrgMember(p.org.ID), rbac.ScopedRoleAgentsAccess(p.org.ID)})
	require.NoError(t, err)
	require.Len(t, roles, 3)
	return forkStreamViewer{ok: true, actor: rbac.Subject{
		ID:    userID.String(),
		Type:  rbac.SubjectTypeUser,
		Roles: roles,
		Scope: scope,
	}}
}

// TestForkCLIClientPendingActionRequired projects a parked call for its
// owner: the event lists the dynamic tool of the row under the provider
// call ID, with the args of the row and the assistant message, and the SDK
// runs it with those args. The history keeps the bash call. A parked call
// that does not rebuild lists nothing and logs no args. A dynamic call
// named bash is listed as before, to every viewer.
func TestForkCLIClientPendingActionRequired(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	owner := store.forkCLIViewer(t, store.user.ID, rbac.ScopeAll)
	for name, newChat := range map[string]func(*testing.T, *forkCLISDKTool) database.Chat{
		"Client": store.dynamicChat,
		"BashDynamic": func(t *testing.T, sdk *forkCLISDKTool) database.Chat {
			return store.bashDynamicChat(t, sdk.tool)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			sdk := newForkCLISDKTool()
			c := store.cancelFixtureFrom(t, store.enterFixtureOn(t, sdk, newChat(t, sdk)))
			sink := testutil.NewFakeSink(t)

			event := store.forkCLIStreamActionRequired(t, c.chat.ID, sink, owner)

			require.Equal(t, c.msg.ID, event.AssistantMessageID)
			require.Len(t, event.ToolCalls, 1)
			require.Equal(t, c.call.ToolCallID, event.ToolCalls[0].ToolCallID)
			require.Equal(t, "sdk_tool", event.ToolCalls[0].ToolName)
			require.JSONEq(t, `{"name":"`+forkCLIPrivateArg+`","count":2}`, event.ToolCalls[0].Args)
			require.Equal(t, []forkCLISDKArgs{{Name: forkCLIPrivateArg, Count: 2}}, sdk.run(t, event.ToolCalls))
			stored, err := store.db.GetChatMessageByID(ctx, c.msg.ID)
			require.NoError(t, err)
			require.Equal(t, c.msg.Content, stored.Content)
			parts, err := chatprompt.ParseContent(stored)
			require.NoError(t, err)
			require.Len(t, parts, 1)
			require.Equal(t, forkCLIBashToolName, parts[0].ToolName)
			for _, e := range sink.Entries() {
				require.NotContains(t, e.Message, forkCLIPrivateArg)
			}
		})
	}
	t.Run("Unavailable", func(t *testing.T) {
		t.Parallel()
		c := store.cancelFixture(t)
		store.deleteRow(t, c.pendingParams())
		sink := testutil.NewFakeSink(t)

		event := store.forkCLIStreamActionRequired(t, c.chat.ID, sink, owner)

		require.Empty(t, event.ToolCalls)
		require.Zero(t, event.AssistantMessageID)
		logged := sink.Entries(func(e slog.SinkEntry) bool { return e.Message == "pending client call cannot be shown" })
		require.Len(t, logged, 1)
		require.Equal(t, slog.LevelInfo, logged[0].Level)
		s := forkCLISubmitServer{sink: sink}
		s.requireNoLeak(t, nil, forkCLIPrivateArg)
	})
	t.Run("HistoricalBashDynamic", func(t *testing.T) {
		t.Parallel()
		chat := store.bashDynamicChat(t)
		call := forkCLIBashCall(`{"command":"echo hi"}`)
		step := store.assistant(t, chat.ID, call)
		store.forkParkDynamic(t, chat.ID)

		for name, viewer := range map[string]forkStreamViewer{
			"Owner":   owner,
			"Reader":  store.forkCLIViewer(t, uuid.New(), rbac.ScopeAll),
			"NoActor": {},
		} {
			event := store.forkCLIStreamActionRequired(t, chat.ID, testutil.NewFakeSink(t), viewer)

			require.Equal(t, step.ID, event.AssistantMessageID, name)
			require.Len(t, event.ToolCalls, 1, name)
			require.Equal(t, call.ToolCallID, event.ToolCalls[0].ToolCallID, name)
			require.Equal(t, forkCLIBashToolName, event.ToolCalls[0].ToolName, name)
			require.JSONEq(t, `{"command":"echo hi"}`, event.ToolCalls[0].Args, name)
		}
	})
}

// TestForkCLIClientPendingActionRequiredViewers shows a parked call to no
// one but its owner with update access. Another user, a subscriber with no
// actor and the owner through a read-only scope get a payload that lists
// no call and no assistant message, and nothing logged holds the args. The
// owner through the read-only scope logs that the call cannot be shown,
// since dbauthz refuses it the row.
func TestForkCLIClientPendingActionRequiredViewers(t *testing.T) {
	t.Parallel()
	store := newForkCLICleanupDB(t)
	for name, tc := range map[string]struct {
		viewer forkStreamViewer
		logged int
	}{
		"Reader":        {viewer: store.forkCLIViewer(t, uuid.New(), rbac.ScopeAll)},
		"NoActor":       {},
		"ReadOnlyOwner": {viewer: store.forkCLIViewer(t, store.user.ID, rbac.ScopeChatRead), logged: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := store.cancelFixture(t)
			sink := testutil.NewFakeSink(t)

			event := store.forkCLIStreamActionRequired(t, c.chat.ID, sink, tc.viewer)

			require.Empty(t, event.ToolCalls)
			require.Zero(t, event.AssistantMessageID)
			logged := sink.Entries(func(e slog.SinkEntry) bool { return e.Message == "pending client call cannot be shown" })
			require.Len(t, logged, tc.logged)
			s := forkCLISubmitServer{sink: sink}
			s.requireNoLeak(t, nil, forkCLIPrivateArg)
		})
	}
}
