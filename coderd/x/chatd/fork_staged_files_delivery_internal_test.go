package chatd

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

type stagedDeliveryHarness struct {
	*stagedFileHarness
	// target answers the target lookups of the deliverer. By default it
	// returns the agent of the chat it is given.
	target  ForkStagedFileTargetFunc
	targets int
}

// newStagedDeliveryHarness returns a harness whose chat is bound to a
// workspace.
func newStagedDeliveryHarness(t *testing.T, opts ...internalTestServerOpt) *stagedDeliveryHarness {
	t.Helper()
	return withStagedDelivery(newStagedFileHarness(t, opts...))
}

func newUnboundStagedDeliveryHarness(t *testing.T, opts ...internalTestServerOpt) *stagedDeliveryHarness {
	t.Helper()
	return withStagedDelivery(newUnboundStagedFileHarness(t, opts...))
}

func withStagedDelivery(files *stagedFileHarness) *stagedDeliveryHarness {
	h := &stagedDeliveryHarness{stagedFileHarness: files}
	h.server.experiments = codersdk.Experiments{codersdk.ExperimentForkStagedAttachments}
	h.target = func(_ context.Context, chat database.Chat) (uuid.UUID, error) {
		if !chat.AgentID.Valid {
			return uuid.Nil, xerrors.New("the chat has no agent")
		}
		return chat.AgentID.UUID, nil
	}
	h.server.forkStagedFileTarget = func(ctx context.Context, chat database.Chat) (uuid.UUID, error) {
		h.targets++
		return h.target(ctx, chat)
	}
	return h
}

func (h *stagedDeliveryHarness) deliver(t *testing.T) {
	t.Helper()
	h.server.deliverStagedFiles(testutil.Context(t, testutil.WaitLong), h.fdb)
}

// deliveryMessages returns the delivery messages of the chat.
func (h *stagedDeliveryHarness) deliveryMessages(t *testing.T) []database.ChatMessage {
	t.Helper()
	messages, err := h.f.db.GetChatMessagesByChatID(testutil.Context(t, testutil.WaitShort), database.GetChatMessagesByChatIDParams{ChatID: h.chat.ID})
	require.NoError(t, err)
	var found []database.ChatMessage
	for _, msg := range messages {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		if len(parts) > 0 && parts[0].Text == chatprompt.ForkStagedFileDeliveryNote {
			found = append(found, msg)
		}
	}
	return found
}

// requireDelivered checks that file was delivered once with its exact
// bytes, and that the chat holds one delivery message whose only reference
// is the delivered path.
func (h *stagedDeliveryHarness) requireDelivered(t *testing.T, file forkdb.ChatStagedFile, data []byte, workspaceID uuid.UUID) {
	t.Helper()
	h.requireFileDelivered(t, file, data, workspaceID, h.agentID)
	messages := h.deliveryMessages(t)
	require.Len(t, messages, 1)
	h.requireReference(t, messages[0], file, workspaceID)
}

// requireFileDelivered checks that file was delivered to agentID of
// workspaceID with its exact bytes.
func (h *stagedDeliveryHarness) requireFileDelivered(t *testing.T, file forkdb.ChatStagedFile, data []byte, workspaceID, agentID uuid.UUID) {
	t.Helper()
	path := stagedTestPath(h.chat.ID, file)
	files, _ := h.conn.snapshot()
	require.True(t, bytes.Equal(data, files[path]), "the workspace holds the exact bytes at %s", path)

	current := h.get(t, file)
	require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivered), current.State)
	require.Equal(t, path, current.DeliveredPath)
	require.Equal(t, workspaceID, current.DeliveredWorkspaceID.UUID)
	require.Equal(t, agentID, current.DeliveredAgentID.UUID)
	require.Zero(t, h.chunkCount(t, file), "a delivered file releases its bytes")
}

// requireReference checks that msg is a message from Coder whose only
// reference is the delivered path of file.
func (h *stagedDeliveryHarness) requireReference(t *testing.T, msg database.ChatMessage, file forkdb.ChatStagedFile, workspaceID uuid.UUID) {
	t.Helper()
	path := stagedTestPath(h.chat.ID, file)
	require.Equal(t, database.ChatMessageRoleUser, msg.Role)
	require.False(t, msg.CreatedBy.Valid, "no user wrote the reference")
	require.Equal(t, database.ChatMessageVisibilityBoth, msg.Visibility)
	parts, err := chatprompt.ParseContent(msg)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	ref := parts[1]
	require.Equal(t, codersdk.ChatMessagePartTypeWorkspaceFileReference, ref.Type)
	require.Equal(t, path, ref.WorkspaceFilePath)
	require.Equal(t, file.Name, ref.WorkspaceFileName)
	require.Equal(t, file.SizeBytes, ref.WorkspaceFileSize)
	require.Equal(t, file.MediaType, ref.WorkspaceFileMediaType)
	require.Equal(t, workspaceID, ref.WorkspaceFileWorkspaceID)
	require.Empty(t, ref.Data, "the model never sees the bytes")
	require.False(t, ref.FileID.Valid)
}

// requirePendingUntouched checks that no attempt claimed file.
func (h *stagedDeliveryHarness) requirePendingUntouched(t *testing.T, file forkdb.ChatStagedFile) {
	t.Helper()
	current := h.get(t, file)
	require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
	require.Zero(t, current.Attempts)
	require.Zero(t, h.dials)
	require.Empty(t, h.deliveryMessages(t))
}

// stagedChatExecution is the part of a chat that a delivery leaves as it
// is.
type stagedChatExecution struct {
	status    database.ChatStatus
	lastError string
	worker    uuid.NullUUID
	queue     []database.ChatQueuedMessage
}

func (h *stagedDeliveryHarness) execution(t *testing.T) stagedChatExecution {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	chat, err := h.f.db.GetChatByID(ctx, h.chat.ID)
	require.NoError(t, err)
	queue, err := h.f.db.GetChatQueuedMessages(ctx, h.chat.ID)
	require.NoError(t, err)
	return stagedChatExecution{
		status:    chat.Status,
		lastError: string(chat.LastError.RawMessage),
		worker:    chat.WorkerID,
		queue:     queue,
	}
}

// queueMessage queues a message of the owner.
func (h *stagedDeliveryHarness) queueMessage(t *testing.T) {
	t.Helper()
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("queued")})
	require.NoError(t, err)
	_, err = h.f.db.InsertChatQueuedMessageWithCreator(testutil.Context(t, testutil.WaitShort), database.InsertChatQueuedMessageWithCreatorParams{
		ChatID:        h.chat.ID,
		Content:       content.RawMessage,
		ModelConfigID: uuid.NullUUID{UUID: h.f.model.ID, Valid: true},
		CreatedBy:     h.chat.OwnerID,
		BusyBehavior:  database.ChatBusyBehaviorQueue,
	})
	require.NoError(t, err)
}

func (h *stagedDeliveryHarness) setStatus(t *testing.T, status database.ChatStatus) {
	t.Helper()
	h.exec(t, "UPDATE chats SET status = $1 WHERE id = $2", status, h.chat.ID)
}

func (h *stagedDeliveryHarness) requireFailed(t *testing.T, file forkdb.ChatStagedFile, text string) {
	t.Helper()
	current := h.get(t, file)
	require.Equal(t, string(codersdk.ForkChatStagedFileStateFailed), current.State)
	require.Equal(t, text, current.Error)
	require.Empty(t, h.deliveryMessages(t))
}

func TestDeliverStagedFiles(t *testing.T) {
	t.Parallel()

	// Two full chunks and a partial one.
	const size = 2*StagedFileChunkBytes + StagedFileChunkBytes/2 + 7

	t.Run("ExactBytesAndPath", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		require.True(t, file.TargetWorkspaceID.Valid)

		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)

		// A later pass finds nothing to deliver.
		h.deliver(t)
		_, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.Len(t, h.deliveryMessages(t), 1)
	})

	t.Run("InOrder", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		first := h.stage(t, "first.bin", stagedTestBytes(10))
		second := h.stage(t, "second.bin", stagedTestBytes(20))

		workspaceID := first.TargetWorkspaceID.UUID
		before := h.execution(t)

		// No reference starts a turn, so both land in the history in
		// order and the chat keeps waiting.
		h.deliver(t)
		h.requireFileDelivered(t, first, stagedTestBytes(10), workspaceID, h.agentID)
		h.requireFileDelivered(t, second, stagedTestBytes(20), workspaceID, h.agentID)
		messages := h.deliveryMessages(t)
		require.Len(t, messages, 2)
		h.requireReference(t, messages[0], first, workspaceID)
		h.requireReference(t, messages[1], second, workspaceID)
		require.Equal(t, before, h.execution(t))
		require.Equal(t, database.ChatStatusWaiting, before.status)
		require.Empty(t, before.queue)
	})

	// A delivery appends its reference and changes neither the status, the
	// error nor the queue of an idle chat, so it starts or resumes nothing.
	t.Run("IdleChatUnchanged", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, h *stagedDeliveryHarness)
		}{
			{name: "Waiting"},
			{name: "Error", setup: func(t *testing.T, h *stagedDeliveryHarness) {
				h.exec(t, `UPDATE chats SET status = 'error', last_error = '{"message":"boom"}'::jsonb WHERE id = $1`, h.chat.ID)
			}},
			{name: "ErrorWithQueue", setup: func(t *testing.T, h *stagedDeliveryHarness) {
				h.queueMessage(t)
				h.exec(t, `UPDATE chats SET status = 'error', last_error = '{"message":"boom"}'::jsonb WHERE id = $1`, h.chat.ID)
			}},
			{name: "Paused", setup: func(t *testing.T, h *stagedDeliveryHarness) {
				h.queueMessage(t)
				h.exec(t, "UPDATE chat_queued_messages SET editing_since = now() WHERE chat_id = $1", h.chat.ID)
				h.setStatus(t, database.ChatStatusPaused)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				h := newStagedDeliveryHarness(t)
				data := stagedTestBytes(10)
				file := h.stage(t, "report.bin", data)
				if tc.setup != nil {
					tc.setup(t, h)
				}
				before := h.execution(t)

				h.deliver(t)
				h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
				require.Equal(t, before, h.execution(t))
			})
		}
	})

	// A file waits while the chat runs a turn, so the turn never sees its
	// history change and its queue stays as it is.
	t.Run("BusyChatWaits", func(t *testing.T) {
		t.Parallel()
		for _, status := range []database.ChatStatus{
			database.ChatStatusRunning,
			database.ChatStatusInterrupting,
			database.ChatStatusRequiresAction,
		} {
			t.Run(string(status), func(t *testing.T) {
				t.Parallel()
				h := newStagedDeliveryHarness(t)
				data := stagedTestBytes(10)
				file := h.stage(t, "report.bin", data)
				h.queueMessage(t)
				h.setStatus(t, status)
				before := h.execution(t)

				h.deliver(t)
				h.requirePendingUntouched(t, file)
				require.Zero(t, h.targets)
				require.Equal(t, before, h.execution(t))

				h.exec(t, "DELETE FROM chat_queued_messages WHERE chat_id = $1", h.chat.ID)
				h.setStatus(t, database.ChatStatusWaiting)
				h.deliver(t)
				h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
			})
		}
	})

	// A turn starts while the bytes are copied. The reference waits for
	// the turn to end, and the next attempt adopts the copy.
	t.Run("BusyDuringCopy", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		h.conn.onWrite = func(context.Context, string) error {
			h.setStatus(t, database.ChatStatusRunning)
			return nil
		}

		h.deliver(t)
		h.requireWaitingForTurn(t, file)

		h.conn.onWrite = nil
		h.setStatus(t, database.ChatStatusWaiting)
		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
		_, writes := h.conn.snapshot()
		require.Equal(t, 1, writes, "the next attempt adopts the copy")
	})

	// A turn starts after the last check before the publish. The check
	// under the chat row lock rolls the publish back.
	t.Run("BusyAtPublish", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		agentID := h.agentID
		h.target = func(context.Context, database.Chat) (uuid.UUID, error) {
			if h.targets == 2 {
				h.setStatus(t, database.ChatStatusRunning)
			}
			return agentID, nil
		}

		h.deliver(t)
		h.requireWaitingForTurn(t, file)

		h.setStatus(t, database.ChatStatusWaiting)
		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
		_, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
	})

	// The model sees the reference as text with the delivered path, and
	// never the bytes.
	t.Run("ModelContext", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		data := []byte("staged-attachment-secret-payload")
		file := h.stage(t, "report.bin", data)
		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)

		ctx := testutil.Context(t, testutil.WaitShort)
		chat, err := h.f.db.GetChatByID(ctx, h.chat.ID)
		require.NoError(t, err)
		rows, err := h.f.db.GetChatMessagesForPromptByChatID(ctx, h.chat.ID)
		require.NoError(t, err)
		prompt, err := chatprompt.ConvertMessagesWithFiles(ctx, rows, nil, h.server.logger, nil, chat.WorkspaceID)
		require.NoError(t, err)
		var text strings.Builder
		for _, msg := range prompt {
			for _, part := range msg.Content {
				_, isFile := fantasy.AsMessagePart[fantasy.FilePart](part)
				require.False(t, isFile, "the model gets no file part")
				if textPart, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
					_, _ = text.WriteString(textPart.Text)
				}
			}
		}
		require.Contains(t, text.String(), "[workspace file: report.bin (32 B) at "+stagedTestPath(h.chat.ID, file)+"]")
		require.NotContains(t, text.String(), string(data))
	})

	// The owner loses access after the first file. The second file is not
	// copied, and it fails against the current answer.
	t.Run("AccessChangeBetweenFiles", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		first := h.stage(t, "first.bin", stagedTestBytes(10))
		second := h.stage(t, "second.bin", stagedTestBytes(20))
		agentID := h.agentID
		h.target = func(context.Context, database.Chat) (uuid.UUID, error) {
			if h.get(t, first).State == string(codersdk.ForkChatStagedFileStateDelivered) {
				return uuid.Nil, ErrStagedFileAccessDenied
			}
			return agentID, nil
		}

		h.deliver(t)
		h.requireFileDelivered(t, first, stagedTestBytes(10), first.TargetWorkspaceID.UUID, agentID)
		require.Len(t, h.deliveryMessages(t), 1)
		current := h.get(t, second)
		require.Equal(t, string(codersdk.ForkChatStagedFileStateFailed), current.State)
		require.Equal(t, "The chat owner can no longer use the workspace of the chat.", current.Error)
		files, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.NotContains(t, files, stagedTestPath(h.chat.ID, second))
	})

	// The chat binds another workspace after the first file. The pass reads
	// the chat again, delivers the file of the new workspace there, and
	// never copies the file of the old one.
	t.Run("BindingChangeBetweenFiles", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		first := h.stage(t, "first.bin", stagedTestBytes(10))
		second := h.stage(t, "second.bin", stagedTestBytes(20))
		workspaceA, agentA := first.TargetWorkspaceID.UUID, h.agentID
		var (
			workspaceB uuid.UUID
			third      forkdb.ChatStagedFile
		)
		h.server.db = &chatReadHookStore{Store: h.server.db, before: func() {
			if workspaceB != uuid.Nil || h.get(t, first).State != string(codersdk.ForkChatStagedFileStateDelivered) {
				return
			}
			workspaceB = h.bind(t)
			third = h.stage(t, "third.bin", stagedTestBytes(30))
		}}

		h.deliver(t)
		require.NotEqual(t, uuid.Nil, workspaceB)
		require.Equal(t, workspaceB, third.TargetWorkspaceID.UUID)
		h.requireFileDelivered(t, first, stagedTestBytes(10), workspaceA, agentA)
		h.requireFileDelivered(t, third, stagedTestBytes(30), workspaceB, h.agentID)
		messages := h.deliveryMessages(t)
		require.Len(t, messages, 2)
		h.requireReference(t, messages[0], first, workspaceA)
		h.requireReference(t, messages[1], third, workspaceB)
		current := h.get(t, second)
		require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
		require.Zero(t, current.Attempts)

		h.deliver(t)
		h.requireFailedKeepingOthers(t, second, "The chat changed workspaces before the file was delivered.")
		files, writes := h.conn.snapshot()
		require.Equal(t, 2, writes)
		require.NotContains(t, files, stagedTestPath(h.chat.ID, second))
	})

	// The chat binds another workspace after the deliverer read it and
	// before it claimed the next file. The claim takes a file of the new
	// workspace, which waits for a fresh read instead of a stale target
	// failing it.
	t.Run("BindingChangeAfterRead", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		first := h.stage(t, "first.bin", stagedTestBytes(10))
		second := h.stage(t, "second.bin", stagedTestBytes(20))
		workspaceA, agentA := first.TargetWorkspaceID.UUID, h.agentID
		var (
			workspaceB uuid.UUID
			third      forkdb.ChatStagedFile
		)
		h.target = func(_ context.Context, chat database.Chat) (uuid.UUID, error) {
			if h.targets == 3 {
				workspaceB = h.bind(t)
				third = h.stage(t, "third.bin", stagedTestBytes(30))
			}
			return chat.AgentID.UUID, nil
		}

		h.deliver(t)
		h.requireFileDelivered(t, first, stagedTestBytes(10), workspaceA, agentA)
		current := h.get(t, third)
		require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
		require.Equal(t, "Coder could not copy the file to the workspace yet and will try again.", current.Error)
		require.Zero(t, h.get(t, second).Attempts)

		h.deliver(t)
		h.requireFileDelivered(t, third, stagedTestBytes(30), workspaceB, h.agentID)
		h.requireFailedKeepingOthers(t, second, "The chat changed workspaces before the file was delivered.")
		files, writes := h.conn.snapshot()
		require.Equal(t, 2, writes)
		require.NotContains(t, files, stagedTestPath(h.chat.ID, second))
	})

	// The deliverer does nothing while the experiment is off, even for a
	// file that was submitted while it was on.
	t.Run("ExperimentOff", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.server.experiments = codersdk.Experiments{}

		h.deliver(t)
		h.requirePendingUntouched(t, file)
		require.Zero(t, h.targets)
	})

	t.Run("DelayedBinding", func(t *testing.T) {
		t.Parallel()
		h := newUnboundStagedDeliveryHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		require.False(t, file.TargetWorkspaceID.Valid)

		h.deliver(t)
		h.requirePendingUntouched(t, file)

		workspaceID := h.bind(t)
		h.deliver(t)
		h.requireDelivered(t, file, data, workspaceID)
	})

	t.Run("NotReady", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.target = func(context.Context, database.Chat) (uuid.UUID, error) {
			return uuid.Nil, xerrors.New("the workspace is stopped")
		}

		h.deliver(t)
		h.requirePendingUntouched(t, file)
	})

	t.Run("Archived", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.exec(t, "UPDATE chats SET archived = true WHERE id = $1", h.chat.ID)

		h.deliver(t)
		h.requirePendingUntouched(t, file)
		require.Zero(t, h.targets)
	})

	t.Run("AccessDenied", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.target = func(context.Context, database.Chat) (uuid.UUID, error) {
			return uuid.Nil, ErrStagedFileAccessDenied
		}

		h.deliver(t)
		h.requireFailed(t, file, "The chat owner can no longer use the workspace of the chat.")
		require.Zero(t, h.dials)
	})

	// The owner loses access while the bytes are copied. The copy is not
	// published.
	t.Run("AccessDeniedBeforePublish", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		agentID := h.agentID
		h.target = func(context.Context, database.Chat) (uuid.UUID, error) {
			if h.targets > 1 {
				return uuid.Nil, ErrStagedFileAccessDenied
			}
			return agentID, nil
		}

		h.deliver(t)
		h.requireFailed(t, file, "The chat owner can no longer use the workspace of the chat.")
		require.NotZero(t, h.chunkCount(t, file))
	})

	// The workspace answers with another agent after the copy. The file
	// is not published to the agent that did not receive it, and it
	// waits for another attempt.
	t.Run("AgentChangedBeforePublish", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		agentID := h.agentID
		h.target = func(context.Context, database.Chat) (uuid.UUID, error) {
			if h.targets > 1 {
				return uuid.New(), nil
			}
			return agentID, nil
		}

		h.deliver(t)
		current := h.get(t, file)
		require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
		require.EqualValues(t, 1, current.Attempts)
		require.NotZero(t, h.chunkCount(t, file))
		require.Empty(t, h.deliveryMessages(t))
	})

	// The chat binds another workspace while the bytes are copied. The
	// file is not published, and a later pass does not deliver it to the
	// new workspace.
	t.Run("ReboundDuringCopy", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.conn.onWrite = func(context.Context, string) error {
			h.bind(t)
			return nil
		}

		h.deliver(t)
		h.requireFailed(t, file, "The chat changed workspaces before the file was delivered.")

		h.conn.onWrite = nil
		h.deliver(t)
		h.requireFailed(t, file, "The chat changed workspaces before the file was delivered.")
		require.Equal(t, 1, h.dials)
	})

	// The chat binds another workspace before the deliverer claims the
	// file.
	t.Run("ReboundBeforeClaim", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.bind(t)

		h.deliver(t)
		h.requireFailed(t, file, "The chat changed workspaces before the file was delivered.")
		require.Zero(t, h.dials)
	})

	// The chat changes owners before the deliverer claims the file, or
	// while it copies the bytes. The file never reaches the history.
	t.Run("OwnerChanged", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		other := dbgen.User(t, h.f.db, database.User{})
		h.exec(t, "UPDATE chats SET owner_id = $1 WHERE id = $2", other.ID, h.chat.ID)

		h.deliver(t)
		h.requireFailed(t, file, "The chat owner can no longer use the workspace of the chat.")
		require.Zero(t, h.dials)
	})

	t.Run("OwnerChangedDuringCopy", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		other := dbgen.User(t, h.f.db, database.User{})
		h.conn.onWrite = func(context.Context, string) error {
			h.exec(t, "UPDATE chats SET owner_id = $1 WHERE id = $2", other.ID, h.chat.ID)
			return nil
		}

		h.deliver(t)
		h.requireFailed(t, file, "The chat owner can no longer use the workspace of the chat.")
	})

	// An edit discards the message with the file before the deliverer
	// claims it. The file never reaches the workspace.
	t.Run("MessageRemoved", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.exec(t, "UPDATE chat_messages SET deleted = true WHERE id = $1", h.messageID)

		h.deliver(t)
		h.requireFailed(t, file, "The message with the file was edited or removed.")
		require.Zero(t, h.dials)
		_, writes := h.conn.snapshot()
		require.Zero(t, writes)
	})

	// An edit discards the message while the bytes are copied. The check
	// under the chat row lock publishes no reference.
	t.Run("MessageRemovedDuringCopy", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.conn.onWrite = func(context.Context, string) error {
			h.exec(t, "UPDATE chat_messages SET deleted = true WHERE id = $1", h.messageID)
			return nil
		}

		h.deliver(t)
		h.requireFailed(t, file, "The message with the file was edited or removed.")
		require.Empty(t, h.get(t, file).DeliveredPath)
	})

	// An edit that keeps the file after the last check before the publish
	// moves it to the replacement message. The check under the chat row
	// lock follows the move, the reference waits for the turn of the edit
	// and then follows the replacement with the copied bytes.
	t.Run("MessageEditedKeepingFileAtPublish", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		part := h.holdStagedFile(t, file)
		agentID := h.agentID
		var replacement int64
		h.target = func(ctx context.Context, _ database.Chat) (uuid.UUID, error) {
			if h.targets == 2 {
				result, err := h.server.EditMessage(ctx, EditMessageOptions{
					ChatID:            h.chat.ID,
					CreatedBy:         h.chat.OwnerID,
					EditedMessageID:   h.messageID,
					Content:           []codersdk.ChatMessagePart{codersdk.ChatMessageText("edited"), part},
					ForkStagedFileIDs: []uuid.UUID{file.ID},
				})
				require.NoError(t, err)
				replacement = result.Message.ID
			}
			return agentID, nil
		}

		h.deliver(t)
		h.requireWaitingForTurn(t, file)
		require.Equal(t, replacement, h.get(t, file).MessageID.Int64)

		h.setStatus(t, database.ChatStatusWaiting)
		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
		_, writes := h.conn.snapshot()
		require.Equal(t, 1, writes, "the next attempt adopts the copy")
		messages, err := h.f.db.GetChatMessagesByChatID(testutil.Context(t, testutil.WaitShort), database.GetChatMessagesByChatIDParams{ChatID: h.chat.ID})
		require.NoError(t, err)
		require.Equal(t, replacement, messages[len(messages)-2].ID)
		require.Equal(t, h.deliveryMessages(t)[0].ID, messages[len(messages)-1].ID)
	})

	// An edit that keeps the file commits after the claim and before the
	// first check of its message. The check follows the move instead of
	// failing the file with the message that the claim read.
	t.Run("MessageEditedKeepingFileAfterClaim", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		part := h.holdStagedFile(t, file)
		ctx := testutil.Context(t, testutil.WaitShort)
		claimed, err := h.fdb.ClaimChatStagedFile(ctx, forkdb.ClaimChatStagedFileParams{
			ChatID:       h.chat.ID,
			AttemptID:    uuid.New(),
			LeaseSeconds: stagedFileLeaseSeconds,
		})
		require.NoError(t, err)
		result, err := h.server.EditMessage(ctx, EditMessageOptions{
			ChatID:            h.chat.ID,
			CreatedBy:         h.chat.OwnerID,
			EditedMessageID:   h.messageID,
			Content:           []codersdk.ChatMessagePart{codersdk.ChatMessageText("edited"), part},
			ForkStagedFileIDs: []uuid.UUID{file.ID},
		})
		require.NoError(t, err)

		live, err := stagedFileClaimLive(ctx, h.server.db, h.fdb, claimed)
		require.NoError(t, err)
		require.Equal(t, result.Message.ID, live.MessageID.Int64)
		require.Equal(t, claimed.AttemptID, live.AttemptID)
	})

	// An edit that removes the file while the bytes are copied leaves it
	// with the discarded message, so it fails and is never referenced.
	t.Run("MessageEditedRemovingFileDuringCopy", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.holdStagedFile(t, file)
		h.conn.onWrite = func(ctx context.Context, _ string) error {
			_, err := h.server.EditMessage(ctx, EditMessageOptions{
				ChatID:          h.chat.ID,
				CreatedBy:       h.chat.OwnerID,
				EditedMessageID: h.messageID,
				Content:         []codersdk.ChatMessagePart{codersdk.ChatMessageText("edited")},
			})
			require.NoError(t, err)
			return nil
		}

		h.deliver(t)
		h.setStatus(t, database.ChatStatusWaiting)
		h.deliver(t)
		h.requireFailed(t, file, "The message with the file was edited or removed.")
		require.Empty(t, h.get(t, file).DeliveredPath)
	})

	// The agent kept the bytes but the reply was lost. The next pass finds
	// them under the name of the file, adopts them without a second copy
	// and publishes once.
	t.Run("RetryAfterLostReply", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		var paths []string
		h.conn.onWrite = func(_ context.Context, path string) error {
			paths = append(paths, path)
			h.conn.put(path, data)
			return xerrors.New("connection reset")
		}

		h.deliver(t)
		current := h.get(t, file)
		require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
		require.Equal(t, "Coder could not copy the file to the workspace yet and will try again.", current.Error)
		require.EqualValues(t, 1, current.Attempts)
		require.Empty(t, h.deliveryMessages(t))

		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
		require.Equal(t, []string{stagedTestPath(h.chat.ID, file)}, paths, "the retry does not copy again")
		files, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.Len(t, files, 1)
		require.EqualValues(t, 2, h.get(t, file).Attempts)
	})

	t.Run("AttemptCap", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		h.exec(t, "UPDATE chat_staged_files SET attempts = $1 WHERE id = $2", maxStagedFileAttempts-1, file.ID)
		h.conn.onWrite = func(context.Context, string) error {
			return xerrors.New("connection reset")
		}

		h.deliver(t)
		h.requireFailed(t, file, fmt.Sprintf("Coder could not copy the file to the workspace after %d attempts.", maxStagedFileAttempts))
	})

	t.Run("CorruptBytes", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.exec(t, "UPDATE chat_staged_file_chunks SET data = $1 WHERE staged_file_id = $2 AND seq = 1",
			make([]byte, StagedFileChunkBytes), file.ID)

		h.deliver(t)
		h.requireFailed(t, file, "The stored copy of the file is damaged. Upload the file again.")
		files, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.Empty(t, files, "the agent keeps no damaged file")
	})

	t.Run("MissingChunk", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(size))
		h.exec(t, "DELETE FROM chat_staged_file_chunks WHERE staged_file_id = $1 AND seq = 2", file.ID)

		h.deliver(t)
		h.requireFailed(t, file, "The stored copy of the file is damaged. Upload the file again.")
		files, _ := h.conn.snapshot()
		require.Empty(t, files)
	})

	// The lease ends while the bytes are copied. The renewal stops the
	// copy, the attempt leaves the file as it is, and a later claim uploads
	// it under the name of the file and publishes once.
	t.Run("LeaseLost", func(t *testing.T) {
		t.Parallel()
		clock := quartz.NewMock(t)
		h := newStagedDeliveryHarness(t, withInternalTestServerClock(clock))
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		ctx := testutil.Context(t, testutil.WaitLong)

		trap := clock.Trap().NewTicker("chatd", "staged-files", "renew")
		writing := make(chan struct{})
		var stopped error
		h.conn.onWrite = func(ctx context.Context, _ string) error {
			h.exec(t, "UPDATE chat_staged_files SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1", file.ID)
			close(writing)
			<-ctx.Done()
			stopped = context.Cause(ctx)
			return ctx.Err()
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.server.deliverStagedFiles(ctx, h.fdb)
		}()
		trap.MustWait(ctx).MustRelease(ctx)
		testutil.TryReceive(ctx, t, writing)
		// Other server tickers fire first, so advance one event at a
		// time until the renewal runs.
		for advanced := time.Duration(0); advanced < stagedFileLeaseRenewInterval; {
			d, w := clock.AdvanceNext()
			w.MustWait(ctx)
			advanced += d
		}
		testutil.TryReceive(ctx, t, done)
		require.ErrorIs(t, stopped, errStagedFileLeaseLost)

		current := h.get(t, file)
		require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivering), current.State)
		require.EqualValues(t, 1, current.Attempts)
		require.NotZero(t, h.chunkCount(t, file))
		require.Empty(t, h.deliveryMessages(t))
		trap.Close()

		var paths []string
		h.conn.onWrite = func(_ context.Context, path string) error {
			paths = append(paths, path)
			return nil
		}
		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
		require.Equal(t, []string{stagedTestPath(h.chat.ID, file)}, paths)
		require.EqualValues(t, 2, h.get(t, file).Attempts)
	})

	// The agent stops answering while it receives the bytes. The attempt
	// ends after its timeout and leaves the file to a later claim.
	t.Run("AttemptTimeout", func(t *testing.T) {
		t.Parallel()
		clock := quartz.NewMock(t)
		h := newStagedDeliveryHarness(t, withInternalTestServerClock(clock))
		data := stagedTestBytes(size)
		file := h.stage(t, "report.bin", data)
		ctx := testutil.Context(t, testutil.WaitLong)

		trap := clock.Trap().AfterFunc("chatd", "staged-files", "attempt")
		writing := make(chan struct{})
		var stopped error
		h.conn.onWrite = func(ctx context.Context, _ string) error {
			close(writing)
			<-ctx.Done()
			stopped = context.Cause(ctx)
			return ctx.Err()
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.server.deliverStagedFiles(ctx, h.fdb)
		}()
		trap.MustWait(ctx).MustRelease(ctx)
		trap.Close()
		testutil.TryReceive(ctx, t, writing)
		for advanced := time.Duration(0); advanced < stagedFileAttemptTimeout; {
			d, w := clock.AdvanceNext()
			w.MustWait(ctx)
			advanced += d
		}
		testutil.TryReceive(ctx, t, done)
		require.ErrorIs(t, stopped, errStagedFileAttemptTimeout)

		current := h.get(t, file)
		require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
		require.Equal(t, "Coder could not copy the file to the workspace yet and will try again.", current.Error)
		require.EqualValues(t, 1, current.Attempts)
		require.Empty(t, h.deliveryMessages(t))

		h.conn.onWrite = nil
		h.deliver(t)
		h.requireDelivered(t, file, data, file.TargetWorkspaceID.UUID)
	})

	// Another replica holds a live lease. This one leaves the file alone.
	t.Run("LiveLease", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		file := h.stage(t, "report.bin", stagedTestBytes(10))
		claimed, err := h.fdb.ClaimChatStagedFile(testutil.Context(t, testutil.WaitShort), forkdb.ClaimChatStagedFileParams{
			ChatID:       h.chat.ID,
			AttemptID:    uuid.New(),
			LeaseSeconds: stagedFileLeaseSeconds,
		})
		require.NoError(t, err)
		require.Equal(t, file.ID, claimed.ID)

		h.deliver(t)
		require.Zero(t, h.dials)
		current := h.get(t, file)
		require.Equal(t, claimed.AttemptID, current.AttemptID)
		require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivering), current.State)
	})

	// Two replicas deliver the files of one chat. While one copies the
	// oldest file, the other claims nothing, so a later file never reaches
	// the workspace or the history first.
	t.Run("TwoServers", func(t *testing.T) {
		t.Parallel()
		h := newStagedDeliveryHarness(t)
		first := h.stage(t, "first.bin", stagedTestBytes(10))
		second := h.stage(t, "second.bin", stagedTestBytes(20))
		workspaceID := first.TargetWorkspaceID.UUID
		ctx := testutil.Context(t, testutil.WaitLong)

		writing := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		h.conn.onWrite = func(context.Context, string) error {
			if calls.Add(1) == 1 {
				close(writing)
				<-release
			}
			return nil
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.server.deliverStagedFiles(ctx, h.fdb)
		}()
		testutil.TryReceive(ctx, t, writing)

		agentID := h.agentID
		other := newUnstartedServer(t, h.f.pubsub, h.f.db)
		other.experiments = codersdk.Experiments{codersdk.ExperimentForkStagedAttachments}
		other.forkStagedFileTarget = func(context.Context, database.Chat) (uuid.UUID, error) {
			return agentID, nil
		}
		var otherDials atomic.Int32
		other.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
			otherDials.Add(1)
			return h.conn, func() {}, nil
		}
		other.deliverStagedFiles(ctx, h.fdb)
		require.Zero(t, otherDials.Load())
		current := h.get(t, second)
		require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
		require.Zero(t, current.Attempts)
		_, writes := h.conn.snapshot()
		require.Equal(t, 1, writes)
		require.Empty(t, h.deliveryMessages(t))

		close(release)
		testutil.TryReceive(ctx, t, done)
		h.requireFileDelivered(t, first, stagedTestBytes(10), workspaceID, agentID)
		h.requireFileDelivered(t, second, stagedTestBytes(20), workspaceID, agentID)
		messages := h.deliveryMessages(t)
		require.Len(t, messages, 2)
		h.requireReference(t, messages[0], first, workspaceID)
		h.requireReference(t, messages[1], second, workspaceID)
	})
}

// holdStagedFile gives the first message of the chat the part of file, as
// a send with the file stores it, and returns the part.
func (h *stagedDeliveryHarness) holdStagedFile(t *testing.T, file forkdb.ChatStagedFile) codersdk.ChatMessagePart {
	t.Helper()
	part := codersdk.ChatMessageForkStagedFile(file.ID, file.Name)
	content, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{codersdk.ChatMessageText("report"), part})
	require.NoError(t, err)
	h.exec(t, "UPDATE chat_messages SET content = $1 WHERE id = $2", content.RawMessage, h.messageID)
	return part
}

// requireWaitingForTurn checks that the copy of file waits for the turn of
// the chat to end, with its bytes kept and no reference.
func (h *stagedDeliveryHarness) requireWaitingForTurn(t *testing.T, file forkdb.ChatStagedFile) {
	t.Helper()
	current := h.get(t, file)
	require.Equal(t, string(codersdk.ForkChatStagedFileStatePending), current.State)
	require.Equal(t, "Coder copied the file to the workspace and will add it to the chat when the current turn ends.", current.Error)
	require.NotZero(t, h.chunkCount(t, file))
	require.Empty(t, h.deliveryMessages(t))
	require.Equal(t, database.ChatStatusRunning, h.execution(t).status)
}

// requireFailedKeepingOthers checks that file failed with text, whatever
// other files the chat delivered.
func (h *stagedDeliveryHarness) requireFailedKeepingOthers(t *testing.T, file forkdb.ChatStagedFile, text string) {
	t.Helper()
	current := h.get(t, file)
	require.Equal(t, string(codersdk.ForkChatStagedFileStateFailed), current.State)
	require.Equal(t, text, current.Error)
}

// chatReadHookStore calls before ahead of each chat read of the server.
type chatReadHookStore struct {
	database.Store
	before func()
}

func (s *chatReadHookStore) GetChatByID(ctx context.Context, id uuid.UUID) (database.Chat, error) {
	s.before()
	return s.Store.GetChatByID(ctx, id)
}

func (s *chatReadHookStore) ForkUnwrap() database.Store {
	return s.Store
}

func (*chatReadHookStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return inner
}

// TestDeliverStagedFilesPassesPages checks that one pass reaches the chats
// after the first page.
func TestDeliverStagedFilesPassesPages(t *testing.T) {
	t.Parallel()
	h := newStagedDeliveryHarness(t)
	file := h.stage(t, "report.bin", stagedTestBytes(10))
	ctx := testutil.Context(t, testutil.WaitLong)

	// The list sees the chat after a nil cursor and not after its own ID.
	ids, err := h.fdb.ListChatsWithDeliverableStagedFiles(ctx, forkdb.ListChatsWithDeliverableStagedFilesParams{AfterID: uuid.Nil, LimitCount: 10})
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{h.chat.ID}, ids)
	ids, err = h.fdb.ListChatsWithDeliverableStagedFiles(ctx, forkdb.ListChatsWithDeliverableStagedFilesParams{AfterID: h.chat.ID, LimitCount: 10})
	require.NoError(t, err)
	require.Empty(t, ids)

	h.deliver(t)
	require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivered), h.get(t, file).State)
	ids, err = h.fdb.ListChatsWithDeliverableStagedFiles(ctx, forkdb.ListChatsWithDeliverableStagedFilesParams{AfterID: uuid.Nil, LimitCount: 10})
	require.NoError(t, err)
	require.Empty(t, ids)
}
