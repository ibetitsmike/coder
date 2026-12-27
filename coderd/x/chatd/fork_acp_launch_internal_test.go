package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
	"google.golang.org/protobuf/encoding/protojson"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
)

const (
	acpLaunchDir = "/home/coder/it's here"
	// acpLaunchPrompt holds what a shell or JSON would change.
	acpLaunchPrompt = "Review '$HOME' & \"auth\"\n\\n `id` <b> 雪"
)

// seedACPHarness makes agent report the ACP harness slug, with the option
// model and its value fast.
func seedACPHarness(t *testing.T, db database.Store, agent database.WorkspaceAgent, slug string) {
	t.Helper()
	ctx := chatdTestContext(t)
	body, err := protojson.Marshal(&agentproto.ACPHarnessBody{Slug: slug, DisplayName: "Test Agent", ConfigOptions: []*agentproto.ACPConfigOption{
		{Id: "model", Name: "Model", Values: []*agentproto.ACPConfigValue{{Id: "fast", Name: "Fast"}}},
	}})
	require.NoError(t, err)
	now := dbtime.Now()
	_, err = db.UpsertWorkspaceAgentContextSnapshot(ctx, database.UpsertWorkspaceAgentContextSnapshotParams{
		WorkspaceAgentID: agent.ID, Version: 1, AggregateHash: []byte(slug), ReceivedAt: now,
	})
	require.NoError(t, err)
	_, err = db.UpsertWorkspaceAgentContextResource(ctx, database.UpsertWorkspaceAgentContextResourceParams{
		WorkspaceAgentID: agent.ID,
		Source:           slug,
		BodyKind:         database.WorkspaceAgentContextBodyKindAcpHarness,
		Body:             body,
		ContentHash:      []byte(slug),
		SizeBytes:        int64(len(body)),
		Status:           database.WorkspaceAgentContextResourceStatusOk,
		Now:              now,
	})
	require.NoError(t, err)
}

// acpLaunchConn is a workspace agent that starts one session per tool call
// ID and takes one prompt per tool call ID, as the agent's record of tool
// calls does.
type acpLaunchConn struct {
	*forkCLIParityConn
	createErr error
	// hold keeps the first prompt request open until its context ends,
	// after the agent took the prompt.
	hold chan struct{}

	mu       sync.Mutex
	requests int
	sessions map[uuid.UUID]workspacesdk.ACPCreateSessionRequest
	prompts  map[uuid.UUID]string
}

func newACPLaunchConn() *acpLaunchConn {
	return &acpLaunchConn{
		forkCLIParityConn: &forkCLIParityConn{},
		sessions:          make(map[uuid.UUID]workspacesdk.ACPCreateSessionRequest),
		prompts:           make(map[uuid.UUID]string),
	}
}

func (c *acpLaunchConn) CreateACPSession(ctx context.Context, req workspacesdk.ACPCreateSessionRequest) (workspacesdk.ACPSession, error) {
	id, _ := workspacesdk.ToolCallIDFromContext(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	if c.createErr != nil {
		return workspacesdk.ACPSession{}, c.createErr
	}
	c.sessions[id] = req
	return workspacesdk.ACPSession{
		ID:                 workspacesdk.ACPSessionID{HarnessSlug: req.HarnessSlug, WorkingDirectory: req.WorkingDirectory, SessionID: "session-" + id.String()},
		HarnessDisplayName: "Test Agent",
	}, nil
}

func (c *acpLaunchConn) SendACPMessage(ctx context.Context, _ workspacesdk.ACPSessionID, req workspacesdk.ACPMessageRequest) (workspacesdk.ACPMessageResponse, error) {
	id, _ := workspacesdk.ToolCallIDFromContext(ctx)
	c.mu.Lock()
	_, repeated := c.prompts[id]
	c.prompts[id] = req.Text
	c.mu.Unlock()
	if c.hold != nil && !repeated {
		c.hold <- struct{}{}
		<-ctx.Done()
		return workspacesdk.ACPMessageResponse{}, ctx.Err()
	}
	return workspacesdk.ACPMessageResponse{Outcome: workspacesdk.ACPMessageOutcomePrompt}, nil
}

// taken returns the sessions that started, the prompts that the agent took
// and the number of session requests.
func (c *acpLaunchConn) taken() (sessions []workspacesdk.ACPCreateSessionRequest, prompts []string, requests int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, session := range c.sessions {
		sessions = append(sessions, session)
	}
	for _, prompt := range c.prompts {
		prompts = append(prompts, prompt)
	}
	return sessions, prompts, c.requests
}

func acpLaunchOptions(conn *acpLaunchConn) forkCLIParkOptions {
	return forkCLIParkOptions{
		authz:       true,
		conn:        conn,
		ready:       true,
		control:     forkCLIControlScope(),
		harness:     "codex",
		experiments: codersdk.Experiments{codersdk.ExperimentChatACPSubagents},
		create: func(opts *CreateOptions) {
			opts.InitialUserContent = []codersdk.ChatMessagePart{codersdk.ChatMessageText(acpLaunchPrompt)}
			opts.ACPLaunch = &ACPLaunch{HarnessID: "codex", WorkingDirectory: acpLaunchDir, Config: map[string]string{"model": "fast"}}
		},
	}
}

// requireNoModelToolCall sends a message to the chat and returns the text of
// the model request it leads to. No request may hold a tool call or a tool
// result, matched or not.
func (f *forkCLIParkFixture) requireNoModelToolCall(t *testing.T) string {
	t.Helper()
	before := len(f.streams())
	_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
		ChatID:    f.chat.ID,
		CreatedBy: f.chat.OwnerID,
		Content:   []codersdk.ChatMessagePart{codersdk.ChatMessageText("what happened?")},
	})
	require.NoError(t, err)
	testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) > before }, testutil.IntervalFast)
	f.wait(t, database.ChatStatusWaiting)
	streams := f.streams()
	require.Len(t, streams, before+1)
	body, err := json.Marshal(streams[before].Messages)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"tool_use"`)
	require.NotContains(t, string(body), `"tool_result"`)
	require.NotContains(t, string(body), chatprompt.ForkACPLaunchCallIDPrefix)
	return promptLoadRequestText(t, streams[before])
}

// TestForkACPLaunch starts the agent with the user's prompt, unchanged, and
// ends the turn without a model step. The transcript keeps the tool call and
// its result. The model reads them as external text in every later turn.
func TestForkACPLaunch(t *testing.T) {
	t.Parallel()
	conn := newACPLaunchConn()
	f := newForkCLIParkFixture(t, acpLaunchOptions(conn))
	chat := f.wait(t, database.ChatStatusWaiting)
	require.False(t, chat.LastError.Valid)
	require.Empty(t, f.streams(), "no model step")

	sessions, prompts, requests := conn.taken()
	require.Equal(t, []workspacesdk.ACPCreateSessionRequest{{HarnessSlug: "codex", WorkingDirectory: acpLaunchDir, Config: map[string]string{"model": "fast"}}}, sessions)
	require.Equal(t, []string{acpLaunchPrompt}, prompts)
	require.Equal(t, 1, requests)

	messages := f.store.allMessages(t, f.chat.ID)
	stored := slices.IndexFunc(messages, func(message database.ChatMessage) bool { return message.Role == database.ChatMessageRoleAssistant })
	require.GreaterOrEqual(t, stored, 0)
	require.Equal(t, uuid.NullUUID{UUID: chat.LastModelConfigID, Valid: true}, messages[stored].ModelConfigID)
	calls := f.toolParts(t, codersdk.ChatMessagePartTypeToolCall)
	require.Len(t, calls, 1)
	require.Equal(t, forkCLIBashToolName, calls[0].ToolName)
	require.Contains(t, string(calls[0].Args), "Start the ACP agent codex in "+acpLaunchDir)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.False(t, results[0].IsError)
	require.Contains(t, string(results[0].Result), "session-")
	require.Equal(t, []string{
		forkCLIToolEvent(agenthooks.EventPreToolUse, "acp_spawn_agent"),
		forkCLIToolEvent(agenthooks.EventPostToolUse, "acp_spawn_agent"),
	}, f.toolEvents(), "no hook sees a bash call that no model made")

	for range 2 {
		text := f.requireNoModelToolCall(t)
		require.Contains(t, text, `<message-part origin="external"`)
		require.Contains(t, text, "Start the ACP agent codex in "+acpLaunchDir)
		require.Contains(t, text, "Result of that call:")
		require.Contains(t, text, "session-")
	}
	_, _, requests = conn.taken()
	require.Equal(t, 1, requests, "a later turn launches nothing")
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolCall), 1, "the transcript keeps the call")
}

// TestForkACPLaunchFailure ends the chat in error with the reason, without a
// model step, and the next message goes to the model as usual.
func TestForkACPLaunchFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, harness, reason string
		requests              int
	}{
		{name: "Session", harness: "codex", reason: "The ACP agent did not start: create ACP session: login expired", requests: 1},
		{name: "HarnessGone", reason: "The ACP agent did not start: the tool is not available in this chat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newACPLaunchConn()
			conn.createErr = xerrors.New("login expired")
			opts := acpLaunchOptions(conn)
			opts.harness = tc.harness
			f := newForkCLIParkFixture(t, opts)
			chat := f.wait(t, database.ChatStatusError)
			require.Contains(t, string(chat.LastError.RawMessage), tc.reason)
			require.Empty(t, f.streams())
			_, prompts, requests := conn.taken()
			require.Empty(t, prompts)
			require.Equal(t, tc.requests, requests)

			_, err := f.server.SendMessage(f.ctx, SendMessageOptions{
				ChatID:    f.chat.ID,
				CreatedBy: f.chat.OwnerID,
				Content:   []codersdk.ChatMessagePart{codersdk.ChatMessageText("go on")},
			})
			require.NoError(t, err)
			testutil.Eventually(f.ctx, t, func(context.Context) bool { return len(f.streams()) == 1 }, testutil.IntervalFast)
			body, err := json.Marshal(f.streams()[0].Messages)
			require.NoError(t, err)
			require.NotContains(t, string(body), `"tool_use"`)
			require.NotContains(t, string(body), `"tool_result"`)
		})
	}
}

// TestForkACPLaunchServerStop stops the server after the agent took the
// prompt and before the result is stored. The next server repeats the call
// with the same IDs, so there is one session with one prompt.
func TestForkACPLaunchServerStop(t *testing.T) {
	t.Parallel()
	conn := newACPLaunchConn()
	conn.hold = make(chan struct{}, 1)
	f := newForkCLIParkFixture(t, acpLaunchOptions(conn))
	testutil.RequireReceive(f.ctx, t, conn.hold)
	f.stop(t)
	require.Empty(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult))

	f.server = f.serve()
	f.wait(t, database.ChatStatusWaiting)
	sessions, prompts, requests := conn.taken()
	require.Equal(t, 2, requests)
	require.Len(t, sessions, 1)
	require.Equal(t, []string{acpLaunchPrompt}, prompts)
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolCall), 1)
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 1)
	require.Empty(t, f.streams())
}

// TestForkACPLaunchStopped interrupts or archives the chat during the
// launch. The turn ends as every other turn, and nothing launches again.
func TestForkACPLaunchStopped(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(*forkCLIParkFixture) error{
		"Interrupt": func(f *forkCLIParkFixture) error {
			_, _, err := f.server.InterruptChat(f.ctx, f.chat)
			return err
		},
		"Archive": func(f *forkCLIParkFixture) error {
			return f.server.ArchiveChat(f.ctx, f.chat)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn := newACPLaunchConn()
			conn.hold = make(chan struct{}, 1)
			opts := acpLaunchOptions(conn)
			// Without it, no running chat can be archived.
			opts.experiments = append(opts.experiments, codersdk.ExperimentForkNestedSubagents)
			f := newForkCLIParkFixture(t, opts)
			testutil.RequireReceive(f.ctx, t, conn.hold)
			require.NoError(t, stop(f))
			chat := f.wait(t, database.ChatStatusWaiting)
			require.Equal(t, name == "Archive", chat.Archived)
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 1)
			require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
			require.Empty(t, f.streams())
			if !chat.Archived {
				require.Contains(t, f.requireNoModelToolCall(t), "That call failed:")
			}
			_, _, requests := conn.taken()
			require.Equal(t, 1, requests)
		})
	}
}

// TestForkACPLaunchPrompt sends the agent the text that the user prompt hook
// left, with an empty line between its parts and without the context that
// the hook adds for the model, and does not read a /loop command in it.
func TestForkACPLaunchPrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		prompt     []string
		hook, want string
	}{
		{name: "Parts", prompt: []string{"first", "second"}, want: "first\n\nsecond", hook: "{}"},
		{name: "Rewrite", prompt: []string{"hunter2"}, want: "redacted", hook: `{"permission":{"decision":"allow","input_override":{"prompt":"redacted"}},"model_context":"for the model"}`},
		{name: "Loop", prompt: []string{"/loop 5m check the build"}, want: "/loop 5m check the build", hook: "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newACPLaunchConn()
			opts := acpLaunchOptions(conn)
			opts.experiments = append(opts.experiments, codersdk.ExperimentForkChatWakeups)
			opts.respondAll = func(event forkCLIHookEvent) (int, string) {
				if event.Type == agenthooks.EventUserPromptSubmit {
					return http.StatusOK, tc.hook
				}
				return http.StatusOK, "{}"
			}
			create := opts.create
			opts.create = func(opts *CreateOptions) {
				create(opts)
				opts.InitialUserContent = nil
				for _, text := range tc.prompt {
					opts.InitialUserContent = append(opts.InitialUserContent, codersdk.ChatMessageText(text))
				}
			}
			f := newForkCLIParkFixture(t, opts)
			f.wait(t, database.ChatStatusWaiting)
			_, prompts, _ := conn.taken()
			require.Equal(t, []string{tc.want}, prompts)
			for _, message := range f.store.allMessages(t, f.chat.ID) {
				if tc.name == "Rewrite" {
					require.NotContains(t, string(message.Content.RawMessage), "hunter2")
				}
			}
		})
	}
}

// TestForkACPLaunchRefused refuses a launch that can never run, or that a
// hook made too long, before the chat exists.
func TestForkACPLaunchRefused(t *testing.T) {
	t.Parallel()
	conn := newACPLaunchConn()
	var valid CreateOptions
	var grow atomic.Bool
	opts := acpLaunchOptions(conn)
	create := opts.create
	opts.create = func(opts *CreateOptions) {
		create(opts)
		valid = *opts
	}
	opts.respondAll = func(event forkCLIHookEvent) (int, string) {
		if event.Type == agenthooks.EventUserPromptSubmit && grow.Load() {
			body, _ := json.Marshal(map[string]any{"permission": map[string]any{
				"decision": "allow", "input_override": map[string]string{"prompt": strings.Repeat("a", MaxACPLaunchPromptBytes+1)},
			}})
			return http.StatusOK, string(body)
		}
		return http.StatusOK, "{}"
	}
	f := newForkCLIParkFixture(t, opts)
	f.wait(t, database.ChatStatusWaiting)
	text := func(text string) []codersdk.ChatMessagePart {
		return []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
	}

	for name, change := range map[string]func(*CreateOptions){
		"NoAgent":     func(o *CreateOptions) { o.ACPLaunch.HarnessID = " " },
		"NoDirectory": func(o *CreateOptions) { o.ACPLaunch.WorkingDirectory = "" },
		"NoWorkspace": func(o *CreateOptions) { o.WorkspaceID = uuid.NullUUID{} },
		"NoPrompt":    func(o *CreateOptions) { o.InitialUserContent = nil },
		"LongPrompt":  func(o *CreateOptions) { o.InitialUserContent = text(strings.Repeat("a", MaxACPLaunchPromptBytes+1)) },
		"HookGrows":   func(*CreateOptions) { grow.Store(true) },
		"PlanMode": func(o *CreateOptions) {
			o.PlanMode = database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
		},
		"Subagent": func(o *CreateOptions) {
			o.ParentChatID = uuid.NullUUID{UUID: f.chat.ID, Valid: true}
			o.RootChatID = o.ParentChatID
		},
	} {
		opts, launch := valid, *valid.ACPLaunch
		opts.ACPLaunch = &launch
		grow.Store(false)
		change(&opts)
		_, err := f.server.CreateChat(f.ctx, opts)
		var refused *ACPLaunchError
		require.ErrorAs(t, err, &refused, name)
		require.NotEmpty(t, refused.Reason, name)
	}
	chats, err := f.store.db.GetChatsByWorkspaceIDs(f.ctx, []uuid.UUID{valid.WorkspaceID.UUID})
	require.NoError(t, err)
	require.Len(t, chats, 1, "only the first chat exists")
	_, _, requests := conn.taken()
	require.Equal(t, 1, requests)
}

// TestForkACPLaunchNotFromModel keeps a turn going when a model's own call
// of acp_spawn_agent succeeds.
func TestForkACPLaunchNotFromModel(t *testing.T) {
	t.Parallel()
	conn := newACPLaunchConn()
	opts := acpLaunchOptions(conn)
	opts.create = nil
	opts.steps = [][]chattest.AnthropicChunk{forkCLIBashStep(t, `coder tool acp_spawn_agent --json '{"prompt":"p","working_directory":"/w","agent":{"harness_id":"codex"}}'`)}
	f := newForkCLIParkFixture(t, opts)
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 2)
	require.True(t, slices.ContainsFunc(f.streams()[1].Messages, func(message chattest.AnthropicRequestMessage) bool {
		return strings.Contains(string(message.Content), `"tool_result"`)
	}))
}
