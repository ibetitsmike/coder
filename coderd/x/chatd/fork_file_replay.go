package chatd

// This file is fork code: it makes a replayed attach_file or propose_plan call
// return the file its first run stored, behind the fork-tool-ordering
// experiment. When chatd stops in the middle of a tool batch, the next worker
// runs the batch again with the same tool call IDs. Without this wrapper each
// replay stores another copy of the file and takes another attachment slot,
// and at the cap that evicts an older attachment of the chat.
//
// The tool call ID is UUIDv5 of the chat, the assistant message of the step
// and the provider call ID, so a record answers only the same call of the
// same step. A step whose provider call IDs are missing or repeated has no
// IDs, and its calls run at least once, as before.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	attachFileToolName  = "attach_file"
	proposePlanToolName = "propose_plan"
)

// forkToolCallFileKey carries a forkToolCallFileClaim into the store of a
// file, so that the store records the call in its transaction.
type forkToolCallFileKey struct{}

// forkToolCallFileClaim is the chat and tool call ID of an attach_file or
// propose_plan call.
type forkToolCallFileClaim struct {
	chatID uuid.UUID
	callID uuid.UUID
}

// errForkToolCallFileRecorded rolls back the store of a call whose record
// another run of the same call committed first.
var errForkToolCallFileRecorded = xerrors.New("this tool call already stored a file")

// forkReplaySafeFileTool wraps attach_file or propose_plan so that a call with
// a tool call ID records the file it stores, and a replay of the call returns
// that file without reading the workspace or storing again.
type forkReplaySafeFileTool struct {
	fantasy.AgentTool
	server          *Server
	chat            database.Chat
	isPlanTurn      bool
	resolvePlanPath func(context.Context) (string, string, error)
}

// withForkReplaySafeFiles wraps the attach_file and propose_plan tools of
// tools with forkReplaySafeFileTool when fork-tool-ordering is on. A
// caller-supplied tool of the same name stays as it is.
func (p *Server) withForkReplaySafeFiles(tools []fantasy.AgentTool, chat database.Chat, isPlanTurn bool, resolvePlanPath func(context.Context) (string, string, error)) []fantasy.AgentTool {
	if !p.experiments.Enabled(codersdk.ExperimentForkToolOrdering) {
		return tools
	}
	for i, tool := range tools {
		switch tool.Info().Name {
		case attachFileToolName, proposePlanToolName:
			if _, dynamic := tool.(*dynamicTool); dynamic {
				continue
			}
			tools[i] = forkReplaySafeFileTool{
				AgentTool:       tool,
				server:          p,
				chat:            chat,
				isPlanTurn:      isPlanTurn,
				resolvePlanPath: resolvePlanPath,
			}
		}
	}
	return tools
}

func (t forkReplaySafeFileTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	callID, ok := workspacesdk.ToolCallIDFromContext(ctx)
	if !ok {
		return t.AgentTool.Run(ctx, call)
	}
	if resp, found := t.recorded(ctx, callID, call); found {
		return resp, nil
	}
	resp, err := t.AgentTool.Run(context.WithValue(ctx, forkToolCallFileKey{}, forkToolCallFileClaim{
		chatID: t.chat.ID,
		callID: callID,
	}), call)
	if err != nil || !resp.IsError {
		return resp, err
	}
	// A run of the same call that a takeover left running can record the
	// call after the lookup above. This run then finds the record when it
	// claims the call, rolls back its file and link, and returns the first
	// run's file. The lookup runs outside the rolled-back transaction.
	if recordedResp, found := t.recorded(ctx, callID, call); found {
		return recordedResp, nil
	}
	return resp, nil
}

// recorded looks up the record of the call. found is true when the record
// exists or the lookup failed, and resp is then the tool response.
func (t forkReplaySafeFileTool) recorded(ctx context.Context, callID uuid.UUID, call fantasy.ToolCall) (resp fantasy.ToolResponse, found bool) {
	fdb, err := forkdb.From(t.server.db)
	if err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("fork queries: %w", err).Error()), true
	}
	//nolint:gocritic // chatd reads its own bookkeeping rows.
	row, err := fdb.GetChatToolCallFile(dbauthz.AsChatd(ctx), forkdb.GetChatToolCallFileParams{
		ChatID:     t.chat.ID,
		ToolCallID: callID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return fantasy.ToolResponse{}, false
	}
	if err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("get tool call file: %w", err).Error()), true
	}
	// The attachment cap or a delete removed the file. Storing it again
	// would bring back a file the chat dropped, possibly with other content.
	if !row.FileExists {
		return fantasy.NewTextErrorResponse("this tool call already stored file " + row.FileID.String() +
			", which was removed from the chat since; it was not stored again. Make a new call to store the file again."), true
	}
	if !row.Linked || row.OwnerID != t.chat.OwnerID {
		return fantasy.NewTextErrorResponse("this tool call already stored file " + row.FileID.String() +
			", which no longer belongs to this chat; it was not attached again."), true
	}
	attachment := chattool.AttachmentMetadata{FileID: row.FileID, MediaType: row.Mimetype, Name: row.Name}
	var args struct {
		Path string `json:"path"`
	}
	// The first run parsed the same input before it stored the file, so a
	// parse error here means the input changed.
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(xerrors.Errorf("parse input of a replayed call: %w", err).Error()), true
	}
	if t.Info().Name == attachFileToolName {
		return chattool.AttachFileResult(args.Path, attachment, int(row.Size)), true
	}
	var planTurnPath func(context.Context) (string, string, error)
	if t.isPlanTurn {
		planTurnPath = t.resolvePlanPath
	}
	path, err := chattool.ProposePlanPath(ctx, args.Path, planTurnPath)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), true
	}
	return chattool.ProposePlanResult(path, attachment), true
}

// forkClaimToolCallFile is the hook of storeLinkedChatFileTx. For a store from
// forkReplaySafeFileTool it records the call in the store's transaction,
// after the link took the chat row lock. That lock orders the runs: a second
// run of the call waits for the first one to commit, finds its record here
// and rolls back, which undoes its file, its link and any eviction its link
// made. Recording before the lock would deadlock two calls of one chat, since
// the record's foreign key holds a share lock on the chat row. Any other
// store records nothing.
func forkClaimToolCallFile(ctx context.Context, tx database.Store, chatID, fileID uuid.UUID) error {
	claim, ok := ctx.Value(forkToolCallFileKey{}).(forkToolCallFileClaim)
	if !ok {
		return nil
	}
	if claim.chatID != chatID {
		return xerrors.Errorf("tool call of chat %s cannot store a file for chat %s", claim.chatID, chatID)
	}
	txdb, err := forkdb.From(tx)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	//nolint:gocritic // chatd records its own bookkeeping rows.
	n, err := txdb.InsertChatToolCallFile(dbauthz.AsChatd(ctx), forkdb.InsertChatToolCallFileParams{
		ChatID:     chatID,
		ToolCallID: claim.callID,
		FileID:     fileID,
	})
	if err != nil {
		return xerrors.Errorf("record tool call file: %w", err)
	}
	if n == 0 {
		return errForkToolCallFileRecorded
	}
	return nil
}
