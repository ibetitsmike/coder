package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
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
		if len(parts) > 0 && parts[0].Text == stagedFileDeliveryText {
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
	path := stagedTestPath(h.chat.ID, file)
	files, _ := h.conn.snapshot()
	require.True(t, bytes.Equal(data, files[path]), "the workspace holds the exact bytes at %s", path)

	current := h.get(t, file)
	require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivered), current.State)
	require.Equal(t, path, current.DeliveredPath)
	require.Equal(t, workspaceID, current.DeliveredWorkspaceID.UUID)
	require.Equal(t, h.agentID, current.DeliveredAgentID.UUID)
	require.Zero(t, h.chunkCount(t, file), "a delivered file releases its bytes")

	messages := h.deliveryMessages(t)
	require.Len(t, messages, 1)
	msg := messages[0]
	require.Equal(t, database.ChatMessageRoleUser, msg.Role)
	require.Equal(t, h.chat.OwnerID, msg.CreatedBy.UUID)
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

		h.deliver(t)
		require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivered), h.get(t, first).State)
		require.Equal(t, string(codersdk.ForkChatStagedFileStateDelivered), h.get(t, second).State)

		// The first reference starts a turn, so the second one waits in
		// the queue behind it.
		messages := h.deliveryMessages(t)
		require.Len(t, messages, 1)
		parts, err := chatprompt.ParseContent(messages[0])
		require.NoError(t, err)
		require.Equal(t, stagedTestPath(h.chat.ID, first), parts[1].WorkspaceFilePath)

		queued, err := h.f.db.GetChatQueuedMessages(testutil.Context(t, testutil.WaitShort), h.chat.ID)
		require.NoError(t, err)
		require.Len(t, queued, 1)
		require.Equal(t, h.chat.OwnerID, queued[0].CreatedBy)
		var queuedParts []codersdk.ChatMessagePart
		require.NoError(t, json.Unmarshal(queued[0].Content, &queuedParts))
		require.Len(t, queuedParts, 2)
		require.Equal(t, stagedFileDeliveryText, queuedParts[0].Text)
		require.Equal(t, stagedTestPath(h.chat.ID, second), queuedParts[1].WorkspaceFilePath)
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
