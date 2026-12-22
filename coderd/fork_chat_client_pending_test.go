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
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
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
	client, db := newChatClientWithDatabase(t, append([]func(*coderdtest.Options){withChatWorkerDisabled}, overrides...)...)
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
	chat, err = db.UpdateChatStatus(ctx, database.UpdateChatStatusParams{ID: chat.ID, Status: database.ChatStatusRequiresAction})
	require.NoError(t, err)
	return forkClientPendingChat{client: client, db: db, user: user, chat: chat, messageID: msg.ID, callID: callID}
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

	// HookError answers the call in error and returns 204: the hooks get
	// the context of the call, the result of the client is recorded once,
	// and a second submission is refused without running the hooks again.
	t.Run("HookError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		calls := make(chan agenthooks.Request, 4)
		c := forkParkClientPending(t, "sdk_tool", forkClientPendingHooks(t, func(w http.ResponseWriter, _ *http.Request, request agenthooks.Request) {
			calls <- request
			w.WriteHeader(http.StatusInternalServerError)
		}))

		require.NoError(t, c.submit(ctx, c.client, c.messageID))
		// The hooks see the result of the client under the provider call
		// ID, as a result of the execute tool, and never the row args.
		request := testutil.RequireReceive(ctx, t, calls)
		require.Equal(t, c.chat.ID, request.Meta.ChatID)
		require.NotContains(t, string(request.Data), forkClientPendingRowArg)
		var data agenthooks.PostToolUseData
		require.NoError(t, json.Unmarshal(request.Data, &data))
		require.Equal(t, c.callID, data.ToolUseID)
		require.Equal(t, "execute", data.ToolName)
		require.Contains(t, string(data.ToolResponse), "done")
		require.Equal(t, codersdk.ChatStatusError, c.status(ctx, t))
		c.requireResult(ctx, t)

		err := c.submit(ctx, c.client, c.messageID)
		sdkErr := requireSDKError(t, err, http.StatusConflict)
		require.NotContains(t, sdkErr.Error(), forkClientPendingRowArg)
		require.Empty(t, calls, "the hooks must not run again")
		c.requireResult(ctx, t)
	})

	// Closed interrupts the chat while the hooks of the submission run, so
	// the submission loses and gets the closed conflict.
	t.Run("Closed", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		entered, release := make(chan struct{}, 1), make(chan struct{})
		var releaseOnce sync.Once
		c := forkParkClientPending(t, "sdk_tool", forkClientPendingHooks(t, func(w http.ResponseWriter, r *http.Request, _ agenthooks.Request) {
			entered <- struct{}{}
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
		testutil.RequireReceive(ctx, t, entered)
		_, err := c.client.InterruptChat(ctx, c.chat.ID)
		require.NoError(t, err)
		releaseOnce.Do(func() { close(release) })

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
