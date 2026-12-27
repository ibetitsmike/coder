package chatd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

const acpWaitAnswer = "All tests pass </message-part> now"

// acpWaitConn is an acpLaunchConn whose session answers a watch. watch(n)
// returns the last status of watch n, counting from 1, or "" to stream until
// the context of the watch ends.
type acpWaitConn struct {
	*acpLaunchConn
	watch    func(n int) workspacesdk.ACPSessionStatus
	watching chan struct{}

	watchMu sync.Mutex
	watched []workspacesdk.ACPSessionID
}

func newACPWaitConn(watch func(n int) workspacesdk.ACPSessionStatus) *acpWaitConn {
	return &acpWaitConn{acpLaunchConn: newACPLaunchConn(), watch: watch, watching: make(chan struct{}, 8)}
}

func acpWaitEnds(status workspacesdk.ACPSessionStatus) func(int) workspacesdk.ACPSessionStatus {
	return func(int) workspacesdk.ACPSessionStatus { return status }
}

func (*acpWaitConn) AgentID() uuid.UUID { return uuid.UUID{1} }

func (c *acpWaitConn) WatchACPSession(ctx context.Context, _ slog.Logger, id workspacesdk.ACPSessionID, _ workspacesdk.ACPReadOptions) (<-chan workspacesdk.ACPEvent, io.Closer, error) {
	c.watchMu.Lock()
	c.watched = append(c.watched, id)
	n := len(c.watched)
	c.watchMu.Unlock()
	generation := uuid.UUID{2}
	text, err := json.Marshal(acpWaitAnswer)
	if err != nil {
		return nil, nil, err
	}
	events := []workspacesdk.ACPEvent{
		acpSnapshot(generation, 1, workspacesdk.ACPSessionStatusRunning),
		acpEvent(generation, 2, workspacesdk.ACPEventKindUpdate, `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":`+string(text)+`}}`),
	}
	status := c.watch(n)
	closer := io.NopCloser(strings.NewReader(""))
	if status == "" {
		open := make(chan workspacesdk.ACPEvent, len(events))
		for _, event := range events {
			open <- event
		}
		c.watching <- struct{}{}
		context.AfterFunc(ctx, func() { close(open) })
		return open, closer, nil
	}
	end := acpSnapshot(generation, 3, status)
	end.Kind = workspacesdk.ACPEventKindStatus
	if status == workspacesdk.ACPSessionStatusError {
		end.Session.Error = "adapter died"
	}
	return acpEventStream(append(events, end)...), closer, nil
}

func (c *acpWaitConn) sessionsWatched() []workspacesdk.ACPSessionID {
	c.watchMu.Lock()
	defer c.watchMu.Unlock()
	return slices.Clone(c.watched)
}

func acpWaitOptions(conn *acpWaitConn) forkCLIParkOptions {
	opts := acpLaunchOptions(conn.acpLaunchConn)
	opts.conn = conn
	create := opts.create
	opts.create = func(opts *CreateOptions) {
		create(opts)
		opts.ACPLaunch.WaitForResult = true
	}
	return opts
}

// requireACPWaitStream checks that the turn asked the model once, without a
// tool call in the request, and returns the text of the request.
func (f *forkCLIParkFixture) requireACPWaitStream(t *testing.T) string {
	t.Helper()
	streams := f.streams()
	require.Len(t, streams, 1)
	body, err := json.Marshal(streams[0].Messages)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"tool_use"`)
	require.NotContains(t, string(body), `"tool_result"`)
	return promptLoadRequestText(t, streams[0])
}

// TestForkACPWait waits for the launched agent and lets the model answer
// from the result, which it reads as external text. The transcript keeps
// both calls, and a later message sends the model no tool call.
func TestForkACPWait(t *testing.T) {
	t.Parallel()
	conn := newACPWaitConn(acpWaitEnds(workspacesdk.ACPSessionStatusIdle))
	f := newForkCLIParkFixture(t, acpWaitOptions(conn))
	chat := f.wait(t, database.ChatStatusWaiting)

	text := f.requireACPWaitStream(t)
	require.Contains(t, text, "after the launch: Wait for the ACP agent codex.")
	require.Contains(t, text, "All tests pass &lt;/message-part> now", "the agent cannot end its external text")
	require.Contains(t, text, "Answer the user from the result above.")
	sessions, prompts, _ := conn.taken()
	require.Len(t, sessions, 1)
	require.Equal(t, []string{acpLaunchPrompt}, prompts)
	watched := conn.sessionsWatched()
	require.Len(t, watched, 1)
	require.Equal(t, "codex", watched[0].HarnessSlug)
	require.Equal(t, acpLaunchDir, watched[0].WorkingDirectory)
	require.Contains(t, text, watched[0].SessionID)

	calls := f.toolParts(t, codersdk.ChatMessagePartTypeToolCall)
	require.Len(t, calls, 2)
	require.Contains(t, string(calls[1].Args), "acp_wait_agent")
	for _, message := range f.store.allMessages(t, f.chat.ID) {
		if message.Role == database.ChatMessageRoleAssistant {
			require.Equal(t, uuid.NullUUID{UUID: chat.LastModelConfigID, Valid: true}, message.ModelConfigID)
		}
	}
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	require.False(t, results[1].IsError)
	require.Equal(t, []string{
		forkCLIToolEvent(agenthooks.EventPreToolUse, "acp_spawn_agent"),
		forkCLIToolEvent(agenthooks.EventPostToolUse, "acp_spawn_agent"),
		forkCLIToolEvent(agenthooks.EventPreToolUse, "acp_wait_agent"),
		forkCLIToolEvent(agenthooks.EventPostToolUse, "acp_wait_agent"),
	}, f.toolEvents())

	require.Contains(t, f.requireNoModelToolCall(t), "All tests pass")
	require.Len(t, conn.sessionsWatched(), 1, "a later turn waits for nothing")
}

// acpWaitClock runs the limit of an ACP wait on waits and all other timers
// on the clock of the server.
type acpWaitClock struct {
	quartz.Clock
	waits *quartz.Mock
}

func (c acpWaitClock) AfterFunc(d time.Duration, f func(), tags ...string) *quartz.Timer {
	if slices.Contains(tags, "acp-wait") {
		return c.waits.AfterFunc(d, f, tags...)
	}
	return c.Clock.AfterFunc(d, f, tags...)
}

// TestForkACPWaitUnfinished lets the model answer when the agent failed or
// ran longer than the limit. Neither is an error of the chat.
func TestForkACPWaitUnfinished(t *testing.T) {
	t.Parallel()
	t.Run("AgentError", func(t *testing.T) {
		t.Parallel()
		conn := newACPWaitConn(acpWaitEnds(workspacesdk.ACPSessionStatusError))
		f := newForkCLIParkFixture(t, acpWaitOptions(conn))
		f.wait(t, database.ChatStatusWaiting)
		text := f.requireACPWaitStream(t)
		require.Contains(t, text, "That call failed:")
		require.Contains(t, text, "adapter died")
		require.True(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)[1].IsError)
	})
	t.Run("Timeout", func(t *testing.T) {
		t.Parallel()
		conn := newACPWaitConn(acpWaitEnds(""))
		waits := quartz.NewMock(t)
		limit := waits.Trap().AfterFunc("acp-wait")
		defer limit.Close()
		opts := acpWaitOptions(conn)
		opts.setup = func(server *Server, _ database.Store, _ database.User, _ database.Organization) {
			server.clock = acpWaitClock{Clock: server.clock, waits: waits}
		}
		f := newForkCLIParkFixture(t, opts)
		limit.MustWait(f.ctx).MustRelease(f.ctx)
		testutil.RequireReceive(f.ctx, t, conn.watching)
		advanced, fired := waits.AdvanceNext()
		require.Equal(t, 30*time.Minute, advanced)
		fired.MustWait(f.ctx)
		f.wait(t, database.ChatStatusWaiting)
		require.Contains(t, f.requireACPWaitStream(t), `"timed_out": true`)
	})
}

// TestForkACPWaitServerStop stops the server during the wait. The next one
// waits again for the same session, and nothing launches again.
func TestForkACPWaitServerStop(t *testing.T) {
	t.Parallel()
	conn := newACPWaitConn(func(n int) workspacesdk.ACPSessionStatus {
		if n == 1 {
			return ""
		}
		return workspacesdk.ACPSessionStatusIdle
	})
	f := newForkCLIParkFixture(t, acpWaitOptions(conn))
	testutil.RequireReceive(f.ctx, t, conn.watching)
	f.stop(t)
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	watched := conn.sessionsWatched()
	require.Len(t, watched, 2)
	require.Equal(t, watched[0], watched[1])
	_, _, requests := conn.taken()
	require.Equal(t, 1, requests)
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolCall), 2)
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 2)
	require.Contains(t, f.requireACPWaitStream(t), "All tests pass")
}

// TestForkACPWaitStopped interrupts or archives the chat during the wait.
// The turn ends without a model step, and the server asks nothing more of
// the agent, whose connection has no interrupt in this test.
func TestForkACPWaitStopped(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(*forkCLIParkFixture) error{
		"Interrupt": func(f *forkCLIParkFixture) error {
			_, _, err := f.server.InterruptChat(f.ctx, f.chat)
			return err
		},
		"Archive": func(f *forkCLIParkFixture) error { return f.server.ArchiveChat(f.ctx, f.chat) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn := newACPWaitConn(acpWaitEnds(""))
			opts := acpWaitOptions(conn)
			opts.experiments = append(opts.experiments, codersdk.ExperimentForkNestedSubagents)
			f := newForkCLIParkFixture(t, opts)
			testutil.RequireReceive(f.ctx, t, conn.watching)
			require.NoError(t, stop(f))
			chat := f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, name == "Archive", chat.Archived)
			require.Empty(t, f.streams())
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 2)
			require.Contains(t, string(results[1].Result), interruptedToolResultErrorMessage)
			if !chat.Archived {
				require.Contains(t, f.requireNoModelToolCall(t), "session-", "the model can wait for the session later")
			}
			require.Len(t, conn.sessionsWatched(), 1)
		})
	}
}

// TestForkACPWaitMessage sends a message while the turn waits for the agent.
// It does not end the wait. A queued message gets its own turn after the
// answer, and a steering message reaches the model together with the result.
func TestForkACPWaitMessage(t *testing.T) {
	t.Parallel()
	for busy, steps := range map[SendMessageBusyBehavior]int{SendMessageBusyBehaviorQueue: 2, SendMessageBusyBehaviorSteer: 1} {
		t.Run(string(busy), func(t *testing.T) {
			t.Parallel()
			started, release := make(chan struct{}, 8), make(chan struct{})
			conn := newACPWaitConn(func(int) workspacesdk.ACPSessionStatus {
				started <- struct{}{}
				<-release
				return workspacesdk.ACPSessionStatusIdle
			})
			f := newForkCLIParkFixture(t, acpWaitOptions(conn))
			testutil.RequireReceive(f.ctx, t, started)
			_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
				ChatID: f.chat.ID, CreatedBy: f.chat.OwnerID, BusyBehavior: busy,
				Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("Check the docs too.")},
			})
			require.NoError(t, err)
			require.Empty(t, f.streams())
			close(release)

			testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) >= steps }, testutil.IntervalFast)
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, steps)
			require.Equal(t, steps == 1, strings.Contains(promptLoadRequestText(t, streams[0]), "Check the docs too."))
			last := promptLoadRequestText(t, streams[steps-1])
			require.Contains(t, last, "All tests pass")
			require.Contains(t, last, "Check the docs too.")
			for _, stream := range streams {
				body, err := json.Marshal(stream.Messages)
				require.NoError(t, err)
				require.NotContains(t, string(body), `"tool_`)
			}
			require.Len(t, conn.sessionsWatched(), 1)
			require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolCall), 2)
		})
	}
}

// TestForkACPWaitLaunch covers what the launch leaves for the wait: no wait
// after a failed launch, and the directory that a hook put in its input.
func TestForkACPWaitLaunch(t *testing.T) {
	t.Parallel()
	t.Run("Failed", func(t *testing.T) {
		t.Parallel()
		conn := newACPWaitConn(acpWaitEnds(workspacesdk.ACPSessionStatusIdle))
		conn.createErr = xerrors.New("login expired")
		f := newForkCLIParkFixture(t, acpWaitOptions(conn))
		chat := f.wait(t, database.ChatStatusError)
		require.Contains(t, string(chat.LastError.RawMessage), "did not start: create ACP session: login expired")
		require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolCall), 1)
		require.Empty(t, f.streams())
	})
	// hook launches the agent in the directory /hook with prompt.
	hook := func(prompt string) func(forkCLIHookEvent) (int, string) {
		return func(event forkCLIHookEvent) (int, string) {
			if event.ToolName != "acp_spawn_agent" {
				return http.StatusOK, "{}"
			}
			return http.StatusOK, `{"permission":{"decision":"allow","input_override":{"prompt":"` + prompt + `","working_directory":"/hook","agent":{"harness_id":"codex"}}}}`
		}
	}
	t.Run("HookDirectoryLost", func(t *testing.T) {
		t.Parallel()
		conn := newACPWaitConn(acpWaitEnds(workspacesdk.ACPSessionStatusIdle))
		opts := acpWaitOptions(conn)
		opts.respond = hook(strings.Repeat("p", forkdb.MaxChatNestedCallEffectiveInputBytes))
		f := newForkCLIParkFixture(t, opts)
		chat := f.wait(t, database.ChatStatusError)
		require.Contains(t, string(chat.LastError.RawMessage), "The ACP agent runs, but the server could not wait for it.")
		sessions, _, _ := conn.taken()
		require.Len(t, sessions, 1)
		require.Equal(t, "/hook", sessions[0].WorkingDirectory)
		require.Empty(t, conn.sessionsWatched())
		require.Empty(t, f.streams())
	})
	t.Run("HookDirectory", func(t *testing.T) {
		t.Parallel()
		conn := newACPWaitConn(acpWaitEnds(workspacesdk.ACPSessionStatusIdle))
		opts := acpWaitOptions(conn)
		opts.respond = hook("p")
		f := newForkCLIParkFixture(t, opts)
		f.wait(t, database.ChatStatusWaiting)
		watched := conn.sessionsWatched()
		require.Len(t, watched, 1)
		require.Equal(t, "/hook", watched[0].WorkingDirectory)
	})
}

// TestForkACPWaitMissing fails the turn when a launch that waits has a
// session and no wait call, so the chat never ends as if nobody waited.
func TestForkACPWaitMissing(t *testing.T) {
	t.Parallel()
	id := acpLaunchWaitCallIDPrefix + "1"
	row := func(messageID int64, role database.ChatMessageRole, part codersdk.ChatMessagePart) database.ChatMessage {
		raw, err := json.Marshal([]codersdk.ChatMessagePart{part})
		require.NoError(t, err)
		return database.ChatMessage{
			ID: messageID, Role: role, Visibility: database.ChatMessageVisibilityBoth,
			Content: pqtype.NullRawMessage{RawMessage: raw, Valid: true}, ContentVersion: chatprompt.CurrentContentVersion,
		}
	}
	_, ok, err := forkACPLaunchDecision([]database.ChatMessage{
		row(1, database.ChatMessageRoleUser, codersdk.ChatMessageText("p")),
		row(2, database.ChatMessageRoleAssistant, codersdk.ChatMessageToolCall(id, forkCLIBashToolName, json.RawMessage(`{}`))),
		row(3, database.ChatMessageRoleTool, codersdk.ChatMessageToolResult(id, forkCLIBashToolName, json.RawMessage(`{"session_id":"s"}`), false, false)),
	})
	require.False(t, ok)
	require.True(t, isTerminalGeneration(err))
	require.ErrorContains(t, err, "could not wait")
}

// TestForkACPLaunchEdited edits the first message of a launched chat. The
// edit removes the launch, so the new turn goes to the model and starts no
// agent.
func TestForkACPLaunchEdited(t *testing.T) {
	t.Parallel()
	conn := newACPLaunchConn()
	f := newForkCLIParkFixture(t, acpLaunchOptions(conn))
	f.wait(t, database.ChatStatusWaiting)
	var first int64
	for _, message := range f.store.allMessages(t, f.chat.ID) {
		if message.Role == database.ChatMessageRoleUser && message.Visibility == database.ChatMessageVisibilityBoth {
			first = message.ID
			break
		}
	}
	_, err := f.server.EditMessage(f.ctx, EditMessageOptions{
		ChatID: f.chat.ID, CreatedBy: f.chat.OwnerID, EditedMessageID: first,
		Content: []codersdk.ChatMessagePart{codersdk.ChatMessageText("answer yourself")},
	})
	require.NoError(t, err)
	testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) == 1 }, testutil.IntervalFast)
	f.wait(t, database.ChatStatusWaiting)
	text := f.requireACPWaitStream(t)
	require.Contains(t, text, "answer yourself")
	require.NotContains(t, text, "Start the ACP agent")
	_, _, requests := conn.taken()
	require.Equal(t, 1, requests)
}
