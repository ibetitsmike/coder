package coderd_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/database/pubsub"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/serpent"
)

// forkClientPendingRowArg is in the args of the pending row and nowhere
// else, so a response that holds it leaks the row.
const forkClientPendingRowArg = "row-only-arg"

// forkClientPendingChat is a chat parked in requires_action on a client
// pending call: a bash call on its last assistant message, with the row
// and the marker that the runtime writes when it parks the call.
type forkClientPendingChat struct {
	client    *codersdk.ExperimentalClient
	db        database.Store
	ps        pubsub.Pubsub
	user      codersdk.CreateFirstUserResponse
	chat      database.Chat
	messageID int64
	callID    string
}

// forkParkClientPending parks a chat that declares the dynamic tool
// sdk_tool on a client pending call whose row names rowTool.
func forkParkClientPending(t *testing.T, rowTool string, overrides ...func(*coderdtest.Options)) forkClientPendingChat {
	t.Helper()
	ctx := dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitLong))
	c := forkNewClientPending(t, rowTool, overrides...)
	var err error
	c.chat, err = c.db.UpdateChatStatus(ctx, database.UpdateChatStatusParams{ID: c.chat.ID, Status: database.ChatStatusRequiresAction})
	require.NoError(t, err)
	return c
}

// forkNewClientPending is a chat that declares the dynamic tool sdk_tool,
// with a bash call on its last assistant message and the row and the
// marker of a client pending call whose row names rowTool. The chat is
// not parked yet.
func forkNewClientPending(t *testing.T, rowTool string, overrides ...func(*coderdtest.Options)) forkClientPendingChat {
	t.Helper()
	ctx := dbauthz.AsSystemRestricted(testutil.Context(t, testutil.WaitLong))
	client, db, api := newChatClientWithAPIAndDatabase(t, append([]func(*coderdtest.Options){withChatWorkerDisabled}, overrides...)...)
	user := coderdtest.CreateFirstUser(t, client.Client)
	modelConfig := createChatModel(t, client)
	tools, err := json.Marshal([]codersdk.DynamicTool{{Name: "sdk_tool", InputSchema: json.RawMessage(`{"type":"object"}`)}})
	require.NoError(t, err)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    user.OrganizationID,
		OwnerID:           user.UserID,
		LastModelConfigID: modelConfig.ID,
		DynamicTools:      pqtype.NullRawMessage{RawMessage: tools, Valid: true},
	})
	const callID = "call_pending"
	const input = `{"command":"coder tool sdk_tool --json '{\"name\":\"x\"}'"}`
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageToolCall(callID, "bash", json.RawMessage(input))})
	require.NoError(t, err)
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{
		ChatID:        chat.ID,
		ModelConfigID: uuid.NullUUID{UUID: modelConfig.ID, Valid: true},
		Role:          database.ChatMessageRoleAssistant,
		Content:       content,
	})
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	now, err := db.GetDatabaseNow(ctx)
	require.NoError(t, err)
	// The digest covers the input as the store returns it.
	parts, err := chatprompt.ParseContent(msg)
	require.NoError(t, err)
	require.Len(t, parts, 1)
	digest := sha256.Sum256(parts[0].Args)
	_, err = fdb.InsertChatClientPendingCall(ctx, forkdb.InsertChatClientPendingCallParams{
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
		ProviderCallID:      callID,
		ToolName:            rowTool,
		Args:                `{"name":"` + forkClientPendingRowArg + `"}`,
		OriginalInputDigest: digest[:],
		Now:                 now,
	})
	require.NoError(t, err)
	_, err = fdb.InsertChatClientPendingMarker(ctx, forkdb.InsertChatClientPendingMarkerParams{
		Now:                 now,
		ChatID:              chat.ID,
		AssistantMessageID:  msg.ID,
		ProviderCallID:      callID,
		OriginalInputDigest: digest[:],
	})
	require.NoError(t, err)
	return forkClientPendingChat{client: client, db: db, ps: api.Pubsub, user: user, chat: chat, messageID: msg.ID, callID: callID}
}

// park moves the chat into requires_action under the state machine, which
// publishes the change to the open streams of the chat. The transition
// itself refuses a bash call, since nothing at runtime parks one yet, so
// the status is written directly.
func (c forkClientPendingChat) park(ctx context.Context, t *testing.T) {
	t.Helper()
	ctx = dbauthz.AsSystemRestricted(ctx)
	_, err := chatstate.NewChatMachine(c.db, c.ps, c.chat.ID).Update(ctx, func(_ *chatstate.Tx, store database.Store, _ *chatstate.ChatSnapshot) error {
		_, err := store.UpdateChatStatus(ctx, database.UpdateChatStatusParams{ID: c.chat.ID, Status: database.ChatStatusRequiresAction})
		return err
	})
	require.NoError(t, err)
}

// stream opens the stream of the chat as client.
func (c forkClientPendingChat) stream(ctx context.Context, t *testing.T, client *codersdk.ExperimentalClient) <-chan codersdk.ChatStreamEvent {
	t.Helper()
	events, closer, err := client.StreamChat(ctx, c.chat.ID, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })
	return events
}

// forkNextActionRequired reads events up to the next action_required
// event. It returns its payload and every event read, marshaled. No event
// may be an error.
func forkNextActionRequired(ctx context.Context, t *testing.T, events <-chan codersdk.ChatStreamEvent) (*codersdk.ChatStreamActionRequired, string) {
	t.Helper()
	var read []codersdk.ChatStreamEvent
	for {
		select {
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for action_required")
		case event, ok := <-events:
			require.True(t, ok, "stream closed before action_required")
			require.NotEqual(t, codersdk.ChatStreamEventTypeError, event.Type)
			read = append(read, event)
			if event.Type != codersdk.ChatStreamEventTypeActionRequired {
				continue
			}
			require.NotNil(t, event.ActionRequired)
			raw, err := json.Marshal(read)
			require.NoError(t, err)
			return event.ActionRequired, string(raw)
		}
	}
}

func (c forkClientPendingChat) submit(ctx context.Context, client *codersdk.ExperimentalClient, messageID int64) error {
	return client.SubmitToolResults(ctx, c.chat.ID, codersdk.SubmitToolResultsRequest{
		Results:            []codersdk.ToolResult{{ToolCallID: c.callID, Output: json.RawMessage(`"done"`)}},
		AssistantMessageID: &messageID,
	})
}

func (c forkClientPendingChat) status(ctx context.Context, t *testing.T) codersdk.ChatStatus {
	t.Helper()
	chat, err := c.client.GetChat(ctx, c.chat.ID)
	require.NoError(t, err)
	return chat.Status
}

// requireNoRowArg fails if the messages API returns the args of the row.
func (c forkClientPendingChat) requireNoRowArg(ctx context.Context, t *testing.T) {
	t.Helper()
	messages, err := c.client.GetChatMessages(ctx, c.chat.ID, nil)
	require.NoError(t, err)
	raw, err := json.Marshal(messages)
	require.NoError(t, err)
	require.NotContains(t, string(raw), forkClientPendingRowArg)
}

// requireResult fails unless the history holds the result of the client
// as the one tool result, under the provider call ID and the name bash.
func (c forkClientPendingChat) requireResult(ctx context.Context, t *testing.T) {
	t.Helper()
	messages, err := c.client.GetChatMessages(ctx, c.chat.ID, nil)
	require.NoError(t, err)
	var results []codersdk.ChatMessagePart
	for _, msg := range messages.Messages {
		for _, part := range msg.Content {
			if part.Type == codersdk.ChatMessagePartTypeToolResult {
				results = append(results, part)
			}
		}
	}
	require.Len(t, results, 1)
	require.Equal(t, c.callID, results[0].ToolCallID)
	require.Equal(t, "bash", results[0].ToolName)
	require.JSONEq(t, `"done"`, string(results[0].Result))
}

// forkClientPendingHooks configures a hook consumer that hands every
// post_tool_use request to handle and answers every other request with an
// empty response.
func forkClientPendingHooks(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, request agenthooks.Request)) func(*coderdtest.Options) {
	t.Helper()
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request agenthooks.Request
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil || request.Type != agenthooks.EventPostToolUse {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		handle(w, r, request)
	}))
	t.Cleanup(consumer.Close)
	return func(opts *coderdtest.Options) {
		require.NoError(t, opts.DeploymentValues.AI.Chat.HookURL.Set(consumer.URL))
		opts.DeploymentValues.AI.Chat.HookSecret = serpent.String("test-hook-secret-32-bytes-minimum!!")
		opts.DeploymentValues.AI.Chat.HookTimeout = serpent.Duration(testutil.WaitMedium)
		opts.DeploymentValues.AI.Chat.HookEnabled = serpent.Bool(true)
		opts.DeploymentValues.AI.Chat.HookAllowInsecure = serpent.Bool(true)
	}
}

// TestForkSubmitToolResultsClientPending covers the HTTP responses of tool
// results for a chat parked on a client pending call: 204 when the result
// is recorded, also when a hook fails after the claim, 409 when the call
// was closed, cannot be answered or the submission names another assistant
// message, and the existing refusal for another user. No response holds
// the args of the row.
func TestForkSubmitToolResultsClientPending(t *testing.T) {
	t.Parallel()

	t.Run("Success", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := forkParkClientPending(t, "sdk_tool")

		require.NoError(t, c.submit(ctx, c.client, c.messageID))
		require.Equal(t, codersdk.ChatStatusRunning, c.status(ctx, t))
		c.requireResult(ctx, t)
		c.requireNoRowArg(ctx, t)
	})

	// HookError answers the call in error and returns 204. The hooks get
	// the result of the client twice, in order: first as the result of the
	// client tool sdk_tool, then as the result of execute, which runs even
	// though the first group failed. Both carry the chat, the provider call
	// ID and the response, and never the row args. The result of the
	// client is recorded once, and a second submission is refused without
	// running either group again.
	t.Run("HookError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		calls := make(chan agenthooks.Request, 4)
		c := forkParkClientPending(t, "sdk_tool", forkClientPendingHooks(t, func(w http.ResponseWriter, _ *http.Request, request agenthooks.Request) {
			calls <- request
			w.WriteHeader(http.StatusInternalServerError)
		}))

		require.NoError(t, c.submit(ctx, c.client, c.messageID))
		for _, toolName := range []string{"sdk_tool", "execute"} {
			request := testutil.RequireReceive(ctx, t, calls)
			require.Equal(t, c.chat.ID, request.Meta.ChatID, toolName)
			require.NotContains(t, string(request.Data), forkClientPendingRowArg, toolName)
			var data agenthooks.PostToolUseData
			require.NoError(t, json.Unmarshal(request.Data, &data))
			require.Equal(t, toolName, data.ToolName)
			require.Equal(t, c.callID, data.ToolUseID, toolName)
			require.Contains(t, string(data.ToolResponse), "done", toolName)
		}
		require.Empty(t, calls, "each group of hooks runs once")
		require.Equal(t, codersdk.ChatStatusError, c.status(ctx, t))
		c.requireResult(ctx, t)

		err := c.submit(ctx, c.client, c.messageID)
		sdkErr := requireSDKError(t, err, http.StatusConflict)
		require.NotContains(t, sdkErr.Error(), forkClientPendingRowArg)
		require.Empty(t, calls, "neither group of hooks may run again")
		c.requireResult(ctx, t)
	})

	// Closed interrupts the chat while the first group of hooks, those of
	// the client tool, runs. The execute hooks still run after it, and the
	// finish then loses, so the submission gets the closed conflict.
	t.Run("Closed", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		entered, release := make(chan string, 2), make(chan struct{})
		var releaseOnce sync.Once
		c := forkParkClientPending(t, "sdk_tool", forkClientPendingHooks(t, func(w http.ResponseWriter, r *http.Request, request agenthooks.Request) {
			var data agenthooks.PostToolUseData
			_ = json.Unmarshal(request.Data, &data)
			entered <- data.ToolName
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}))
		// Registered after the consumer, so it runs before the consumer
		// waits for the blocked request to end.
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

		errCh := make(chan error, 1)
		go func() { errCh <- c.submit(ctx, c.client, c.messageID) }()
		require.Equal(t, "sdk_tool", testutil.RequireReceive(ctx, t, entered))
		_, err := c.client.InterruptChat(ctx, c.chat.ID)
		require.NoError(t, err)
		releaseOnce.Do(func() { close(release) })

		require.Equal(t, "execute", testutil.RequireReceive(ctx, t, entered))
		err = testutil.RequireReceive(ctx, t, errCh)
		sdkErr := requireSDKError(t, err, http.StatusConflict)
		require.Equal(t, "The pending tool call was closed before its result was recorded.", sdkErr.Message)
		require.Empty(t, sdkErr.Detail)
		c.requireNoRowArg(ctx, t)
	})

	// Unavailable parks the chat on a row whose tool the chat does not
	// declare, so the call cannot be answered and the chat keeps waiting.
	t.Run("Unavailable", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := forkParkClientPending(t, "other_tool")

		err := c.submit(ctx, c.client, c.messageID)
		sdkErr := requireSDKError(t, err, http.StatusConflict)
		require.Equal(t, "The pending tool call cannot be answered.", sdkErr.Message)
		require.Empty(t, sdkErr.Detail)
		require.Equal(t, codersdk.ChatStatusRequiresAction, c.status(ctx, t))
		c.requireNoRowArg(ctx, t)
	})

	t.Run("StaleMessage", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := forkParkClientPending(t, "sdk_tool")

		err := c.submit(ctx, c.client, c.messageID+1)
		sdkErr := requireSDKError(t, err, http.StatusConflict)
		require.Equal(t, "Tool results answer another assistant message.", sdkErr.Message)
		require.Equal(t, codersdk.ChatStatusRequiresAction, c.status(ctx, t))

		require.NoError(t, c.submit(ctx, c.client, c.messageID))
		require.Equal(t, codersdk.ChatStatusRunning, c.status(ctx, t))
	})

	// OtherUser is refused by the existing checks before any claim: a
	// member who cannot see the chat gets 404, and an org admin who can
	// update it but does not own it gets 403. The owner then answers.
	t.Run("OtherUser", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			orgAdmin bool
			status   int
		}{
			"Member":   {status: http.StatusNotFound},
			"OrgAdmin": {orgAdmin: true, status: http.StatusForbidden},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := testutil.Context(t, testutil.WaitLong)
				c := forkParkClientPending(t, "sdk_tool")
				var roles []rbac.RoleIdentifier
				if tc.orgAdmin {
					roles = append(roles, rbac.ScopedRoleOrgAdmin(c.user.OrganizationID))
				}
				other, _ := coderdtest.CreateAnotherUser(t, c.client.Client, c.user.OrganizationID, roles...)

				err := c.submit(ctx, codersdk.NewExperimentalClient(other), c.messageID)
				requireSDKError(t, err, tc.status)
				require.Equal(t, codersdk.ChatStatusRequiresAction, c.status(ctx, t))

				require.NoError(t, c.submit(ctx, c.client, c.messageID))
				require.Equal(t, codersdk.ChatStatusRunning, c.status(ctx, t))
			})
		}
	})
}

// TestForkStreamChatClientPending covers the action_required event of the
// stream for a chat parked on a client pending call. The owner gets the
// call and the args of the row. A shared reader, an org admin and a token
// of the owner limited to reading chats get an empty payload, with no row
// arg in any event and no error, both when the chat parks while they
// watch and when they subscribe to a chat that is already parked.
func TestForkStreamChatClientPending(t *testing.T) {
	t.Parallel()

	t.Run("Owner", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		c := forkParkClientPending(t, "sdk_tool")

		action, _ := forkNextActionRequired(ctx, t, c.stream(ctx, t, c.client))
		require.Equal(t, c.messageID, action.AssistantMessageID)
		require.Len(t, action.ToolCalls, 1)
		require.Equal(t, c.callID, action.ToolCalls[0].ToolCallID)
		require.Equal(t, "sdk_tool", action.ToolCalls[0].ToolName)
		require.JSONEq(t, `{"name":"`+forkClientPendingRowArg+`"}`, action.ToolCalls[0].Args)
	})

	for name, viewer := range map[string]func(ctx context.Context, t *testing.T, c forkClientPendingChat) *codersdk.ExperimentalClient{
		"SharedReader": func(ctx context.Context, t *testing.T, c forkClientPendingChat) *codersdk.ExperimentalClient {
			other, user := coderdtest.CreateAnotherUser(t, c.client.Client, c.user.OrganizationID)
			require.NoError(t, c.client.UpdateChatACL(ctx, c.chat.ID, codersdk.UpdateChatACL{
				UserRoles: map[string]codersdk.ChatRole{user.ID.String(): codersdk.ChatRoleRead},
			}))
			return codersdk.NewExperimentalClient(other)
		},
		"OrgAdmin": func(_ context.Context, t *testing.T, c forkClientPendingChat) *codersdk.ExperimentalClient {
			other, _ := coderdtest.CreateAnotherUser(t, c.client.Client, c.user.OrganizationID, rbac.ScopedRoleOrgAdmin(c.user.OrganizationID))
			return codersdk.NewExperimentalClient(other)
		},
		"ReadOnlyOwnerToken": func(ctx context.Context, t *testing.T, c forkClientPendingChat) *codersdk.ExperimentalClient {
			token, err := c.client.CreateToken(ctx, codersdk.Me, codersdk.CreateTokenRequest{
				Scopes: []codersdk.APIKeyScope{codersdk.APIKeyScopeChatRead},
			})
			require.NoError(t, err)
			return codersdk.NewExperimentalClient(codersdk.New(c.client.URL, codersdk.WithSessionToken(token.Key)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			c := forkNewClientPending(t, "sdk_tool")
			client := viewer(ctx, t, c)

			// The chat parks while the viewer watches.
			events := c.stream(ctx, t, client)
			first := testutil.RequireReceive(ctx, t, events)
			require.NotEqual(t, codersdk.ChatStreamEventTypeError, first.Type)
			c.park(ctx, t)
			action, raw := forkNextActionRequired(ctx, t, events)
			require.Empty(t, action.ToolCalls)
			require.Zero(t, action.AssistantMessageID)
			require.NotContains(t, raw, forkClientPendingRowArg)

			// The viewer subscribes to the parked chat.
			action, raw = forkNextActionRequired(ctx, t, c.stream(ctx, t, client))
			require.Empty(t, action.ToolCalls)
			require.Zero(t, action.AssistantMessageID)
			require.NotContains(t, raw, forkClientPendingRowArg)

			// The owner still gets the call on the same chat.
			action, _ = forkNextActionRequired(ctx, t, c.stream(ctx, t, c.client))
			require.Len(t, action.ToolCalls, 1)
			require.Equal(t, c.callID, action.ToolCalls[0].ToolCallID)
		})
	}
}
