package chatd

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatfiles"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLIFileNamespace is the UUIDv5 namespace of the files that nested
// calls store. Every ID is derived from the call, so a call that runs
// again stores no second file.
var forkCLIFileNamespace = uuid.MustParse("249205a1-6d56-41e1-82fc-f3f73660f6e7")

// errForkCLIFileKeyMissing refuses a file of a call that has no stable
// tool call ID, because a retry of it could not find the file it stored.
var errForkCLIFileKeyMissing = xerrors.New("the file was not stored: this tool call has no stable ID, so a retry could store it twice")

// forkCLIMedia records the files that one nested call stores in the chat,
// for the attachments of its result. The tool stores them through the
// chat file store, so a nested call stores what the same model call would.
type forkCLIMedia struct {
	requestID uuid.UUID
	noAttach  bool
	// files bounds the files of all calls of one bash call. It is nil for
	// a call with no bound.
	files *forkCLIFileSlots
	// keyMissing is set when the call that runs the nested call has no
	// stable tool call ID, such as a repeated provider call ID.
	keyMissing bool

	mu    sync.Mutex
	next  int
	items []forkclitool.Attachment
}

type forkCLIMediaKey struct{}

func withForkCLIMedia(ctx context.Context, m *forkCLIMedia) context.Context {
	return context.WithValue(ctx, forkCLIMediaKey{}, m)
}

func forkCLIMediaFrom(ctx context.Context) *forkCLIMedia {
	m, _ := ctx.Value(forkCLIMediaKey{}).(*forkCLIMedia)
	return m
}

// forkCLIMediaWithhold marks the files the nested call of ctx stored as
// withheld, so its result names no file ID, and scrubs their names. The
// files stay linked to the chat, as they do for a model call.
func forkCLIMediaWithhold(ctx context.Context, scrub func(string) string) {
	m := forkCLIMediaFrom(ctx)
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.items {
		m.items[i].State = forkclitool.AttachmentWithheld
		m.items[i].FileID = nil
		m.items[i].Name = scrub(m.items[i].Name)
	}
}

// attachments returns a copy of what the call stored, in order.
func (m *forkCLIMedia) attachments() []forkclitool.Attachment {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.items) == 0 {
		return nil
	}
	out := make([]forkclitool.Attachment, len(m.items))
	for i, item := range m.items {
		out[i] = item
		if item.FileID != nil {
			id := *item.FileID
			out[i].FileID = &id
		}
	}
	return out
}

func (m *forkCLIMedia) take() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	index := m.next
	m.next++
	return index
}

func (m *forkCLIMedia) record(a forkclitool.Attachment) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append(m.items, a)
}

// forkCLIBashMaxFiles is the most files that the calls of one bash call
// store. A bash result names every one, so each gets a card.
const forkCLIBashMaxFiles = 8

// errForkCLIFileCap refuses a file over the bound of one bash call.
var errForkCLIFileCap = xerrors.Errorf("the file was not stored: one bash call stores at most %d files. Store the rest from another bash call", forkCLIBashMaxFiles)

// forkCLIFileSlots counts the files that the calls of one bash call store.
type forkCLIFileSlots struct {
	mu   sync.Mutex
	used int
}

// take reserves a slot for one file. It is false when none is left.
func (s *forkCLIFileSlots) take() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used >= forkCLIBashMaxFiles {
		return false
	}
	s.used++
	return true
}

// give returns a slot whose file was not stored.
func (s *forkCLIFileSlots) give() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used--
}

// forkCLIMaxUserResult bounds the user-only result a nested call keeps.
const forkCLIMaxUserResult = 64 << 10

// forkCLIUserResult returns the user-only result of the tool, such as a
// transcript for the UI, from the client metadata of its result. It is
// nil when the tool set none. One over the bound is dropped and logged,
// without its value, and the result says nothing of it.
func (d *forkCLIDispatcher) forkCLIUserResult(ctx context.Context, inv forkCLIInvocation, content []fantasy.Content) json.RawMessage {
	for _, block := range content {
		toolResult, ok := fantasy.AsContentType[fantasy.ToolResultContent](block)
		if !ok {
			continue
		}
		userResult, err := chattool.UserResultFromMetadata(toolResult.ClientMetadata)
		if err != nil {
			d.Logger.Debug(ctx, "script tool call has no readable user result", slog.F("request_id", inv.RequestID))
			return nil
		}
		if len(userResult) > forkCLIMaxUserResult {
			d.Logger.Warn(ctx, "script tool call user result dropped over the bound",
				slog.F("request_id", inv.RequestID), slog.F("bytes", len(userResult)), slog.F("bound", forkCLIMaxUserResult))
			return nil
		}
		return userResult
	}
	return nil
}

// forkCLIFileID is the ID of the index-th file that the nested call
// requestID of the tool call toolCallID stores in chatID.
func forkCLIFileID(chatID, toolCallID, requestID uuid.UUID, index int) uuid.UUID {
	return uuid.NewSHA1(forkCLIFileNamespace, fmt.Appendf(nil, "attach:%s/%s/%s/%d", chatID, toolCallID, requestID, index))
}

// forkCLIStoreAttachment stores a file of a nested call as
// storeChatAttachment does, under an ID derived from the call. A file that
// a previous run of the call stored is linked again and reused, after its
// owner and organization are checked against the ones a new row would get.
func (p *Server) forkCLIStoreAttachment(
	ctx context.Context,
	m *forkCLIMedia,
	chatSnapshot database.Chat,
	name string,
	detectName string,
	data []byte,
) (chattool.AttachmentMetadata, error) {
	toolCallID, ok := workspacesdk.ToolCallIDFromContext(ctx)
	if m.keyMissing || !ok || toolCallID == uuid.Nil || m.requestID == uuid.Nil {
		return chattool.AttachmentMetadata{}, errForkCLIFileKeyMissing
	}
	if !chatSnapshot.WorkspaceID.Valid {
		return chattool.AttachmentMetadata{}, xerrors.New("this tool requires a workspace and this chat does not have one. Use the create_workspace tool to create one")
	}
	storedName, mediaType, err := chatfiles.PrepareStoredFile(name, detectName, data)
	if err != nil {
		return chattool.AttachmentMetadata{}, err
	}
	if m.files != nil && !m.files.take() {
		return chattool.AttachmentMetadata{}, errForkCLIFileCap
	}
	id := forkCLIFileID(chatSnapshot.ID, toolCallID, m.requestID, m.take())

	var file database.ChatFile
	err = forkdb.InTx(p.db, func(tx database.Store, ftx forkdb.Store) error {
		ws, err := tx.GetWorkspaceByID(ctx, chatSnapshot.WorkspaceID.UUID)
		if err != nil {
			return xerrors.Errorf("resolve workspace: %w", err)
		}
		if _, err := ftx.InsertChatFileIfAbsent(ctx, forkdb.InsertChatFileIfAbsentParams{
			ID:             id,
			OwnerID:        chatSnapshot.OwnerID,
			OrganizationID: ws.OrganizationID,
			Name:           storedName,
			Mimetype:       mediaType,
			Data:           data,
		}); err != nil {
			return xerrors.Errorf("insert chat file: %w", err)
		}
		file, err = tx.GetChatFileByID(ctx, id)
		if err != nil {
			return xerrors.Errorf("read chat file: %w", err)
		}
		if file.OwnerID != chatSnapshot.OwnerID || file.OrganizationID != ws.OrganizationID {
			return chatstate.ErrChatFileUnavailable
		}
		// A file linked to another chat fails here, so it is never reused.
		return chatstate.LinkFiles(ctx, tx, chatSnapshot.ID, []uuid.UUID{id}, p.chatLimits.MaxAttachmentsPerChat)
	}, database.DefaultTXOptions().WithID("fork_cli_store_attachment"))
	if err != nil {
		if m.files != nil {
			m.files.give()
		}
		return chattool.AttachmentMetadata{}, err
	}

	state := forkclitool.AttachmentAttached
	if m.noAttach {
		state = forkclitool.AttachmentSaved
	}
	m.record(forkclitool.Attachment{
		FileID:    &id,
		Name:      file.Name,
		MediaType: file.Mimetype,
		SizeBytes: int64(len(file.Data)),
		Kind:      forkclitool.AttachmentKindFile,
		State:     state,
	})
	return chattool.AttachmentMetadata{FileID: id, MediaType: file.Mimetype, Name: file.Name}, nil
}
