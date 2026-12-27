package chatd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// forkCLIControlPauseNames are the server control actions that pause, end
// or redirect the turn. A bash call runs them, and a reader of the history
// that looks for one of these tools by its result's name also takes a bash
// call that ran it, through forkCLIControlPaused.
var forkCLIControlPauseNames = map[string]struct{}{
	askUserQuestionToolName: {},
	"propose_plan":          {},
	newContextToolName:      {},
	workflowReportToolName:  {},
	"request_workspace":     {},
}

// forkCLIControlPauseToolID is the journal's tool ID of the builtin name.
// The names are reserved for builtins, so a control action that ran one of
// them carries this ID whatever the catalog of a later turn holds.
func forkCLIControlPauseToolID(name string) string {
	return forkclitool.ToolID{Source: forkclitool.SourceBuiltin, Name: name}.String()
}

// forkCLIControlPause is a bash call whose persisted command is one literal
// coder tool call of a wanted name and whose result is not an error. Only
// the journal tells whether the server ran it as a control action.
type forkCLIControlPause struct {
	// row and part place the bash result among the rows scanned.
	row, part  int
	messageID  int64
	callID     string
	invocation forktoolcli.Invocation
}

// forkCLIControlBashMarker is in the raw content of every row that holds
// a bash call or result, as the parts name their tool in JSON.
var forkCLIControlBashMarker = []byte(`"` + forkCLIBashToolName + `"`)

// after reports whether the result of p comes after part of row.
func (p forkCLIControlPause) after(row, part int) bool {
	return p.row > row || p.row == row && p.part > part
}

// forkCLIControlPauses returns the bash calls of rows that may have run a
// control action named in wanted, in the order of their results. It reads
// no store, so a history without such a call costs no query. A call pairs
// with its own result through a queue per call ID, as the runtime keeps
// duplicate call IDs in one batch. A script, a compound command or a
// command that is not a tool call never matches. A row whose raw content
// does not name the bash tool is skipped unparsed, as the decision runs
// on every step.
func forkCLIControlPauses(rows []database.ChatMessage, wanted map[string]struct{}) []forkCLIControlPause {
	if len(wanted) == 0 {
		return nil
	}
	type pending struct {
		messageID  int64
		invocation forktoolcli.Invocation
		ok         bool
	}
	calls := map[string][]pending{}
	var pauses []forkCLIControlPause
	for i, row := range rows {
		if row.Role != database.ChatMessageRoleAssistant && row.Role != database.ChatMessageRoleTool {
			continue
		}
		if !bytes.Contains(row.Content.RawMessage, forkCLIControlBashMarker) {
			continue
		}
		parts, err := chatprompt.ParseContent(row)
		if err != nil {
			continue
		}
		for j, part := range parts {
			if part.ToolName != forkCLIBashToolName || part.ProviderExecuted {
				continue
			}
			switch {
			case row.Role == database.ChatMessageRoleAssistant && part.Type == codersdk.ChatMessagePartTypeToolCall:
				call := pending{messageID: row.ID}
				call.invocation, call.ok = forkCLIControlPauseInvocation(part.Args, wanted)
				calls[part.ToolCallID] = append(calls[part.ToolCallID], call)
			case row.Role == database.ChatMessageRoleTool && part.Type == codersdk.ChatMessagePartTypeToolResult:
				queue := calls[part.ToolCallID]
				if len(queue) == 0 {
					continue
				}
				call := queue[0]
				if len(queue) > 1 {
					calls[part.ToolCallID] = queue[1:]
				} else {
					delete(calls, part.ToolCallID)
				}
				if call.ok && !part.IsError {
					pauses = append(pauses, forkCLIControlPause{
						row: i, part: j, messageID: call.messageID, callID: part.ToolCallID, invocation: call.invocation,
					})
				}
			}
		}
	}
	return pauses
}

// forkCLIControlVisibleRows returns the rows of rows that are neither
// deleted nor compressed.
func forkCLIControlVisibleRows(rows []database.ChatMessage) []database.ChatMessage {
	visible := make([]database.ChatMessage, 0, len(rows))
	for _, row := range rows {
		if !row.Deleted && !row.Compressed {
			visible = append(visible, row)
		}
	}
	return visible
}

// forkCLIControlPauseInvocation parses the persisted bash input args. ok is
// true when its command is one literal call of a tool in wanted.
func forkCLIControlPauseInvocation(args json.RawMessage, wanted map[string]struct{}) (forktoolcli.Invocation, bool) {
	input, err := forkCLIDecodeShellInput(args)
	if err != nil {
		return forktoolcli.Invocation{}, false
	}
	invocation, err := forkclicommand.ParseInvocation(input.Command)
	if err != nil || invocation.Kind != forktoolcli.KindTool {
		return forktoolcli.Invocation{}, false
	}
	_, ok := wanted[invocation.Tool]
	return invocation, ok
}

// forkCLIControlPaused returns the latest of pauses that the server ran as
// a control action: its journal row is the completed call of the builtin
// the command names, by the bash call's request ID, with a completed
// result. accept, when set, also has to take the pause and its row. It
// queries the store once per pause it checks and none for no pauses.
func forkCLIControlPaused(
	ctx context.Context,
	db database.Store,
	chatID uuid.UUID,
	pauses []forkCLIControlPause,
	accept func(forkCLIControlPause, forkdb.ChatNestedCall) bool,
) (forkCLIControlPause, bool, error) {
	if len(pauses) == 0 {
		return forkCLIControlPause{}, false, nil
	}
	fdb, err := forkdb.From(db)
	if err != nil {
		return forkCLIControlPause{}, false, xerrors.Errorf("fork queries: %w", err)
	}
	for i := len(pauses) - 1; i >= 0; i-- {
		pause := pauses[i]
		requestID := forkCLIControlRequestID(chatID, pause.messageID, pause.callID)
		row, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: requestID, ChatID: chatID})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return forkCLIControlPause{}, false, xerrors.Errorf("read control action %s: %w", requestID, err)
		}
		if !forkCLIControlPauseCompleted(row, chatID, pause) {
			continue
		}
		if accept == nil || accept(pause, row) {
			return pause, true, nil
		}
	}
	return forkCLIControlPause{}, false, nil
}

func forkCLIControlPauseCompleted(row forkdb.ChatNestedCall, chatID uuid.UUID, pause forkCLIControlPause) bool {
	if row.ChatID != chatID || row.AssistantMessageID != pause.messageID || row.ProviderCallID != pause.callID ||
		row.ToolID != forkCLIControlPauseToolID(pause.invocation.Tool) ||
		row.State != string(forkclitool.EventCompleted) || !row.Result.Valid {
		return false
	}
	// A purge keeps the status of the result.
	var result struct {
		Status forkclitool.CallStatus `json:"status"`
	}
	return json.Unmarshal(row.Result.RawMessage, &result) == nil && result.Status == forkclitool.CallCompleted
}

// forkDecideGenerationAction decides the next action as
// decideGenerationAction does, and also ends the turn after a bash call
// that ran a stop-after tool of the turn as a control action.
func (p *Server) forkDecideGenerationAction(ctx context.Context, input generationDecisionInput) (generationDecision, error) {
	if decision, ok, err := forkACPLaunchDecision(input.messages); ok || err != nil {
		return decision, err
	}
	wanted := map[string]struct{}{}
	for name := range input.stopAfterTools {
		if _, ok := forkCLIControlPauseNames[name]; ok {
			wanted[name] = struct{}{}
		}
	}
	turn := input.messages[currentTurnStartIndex(input.messages):]
	_, paused, err := forkCLIControlPaused(ctx, p.db, input.chat.ID, forkCLIControlPauses(forkCLIControlVisibleRows(turn), wanted), forkWorkspacePauses)
	if err != nil {
		return generationDecision{}, err
	}
	if paused {
		// The turn holds the bash call's result, which is not an error, so
		// the stop check that counts bash ends the turn as the tool's own
		// result would, after the same checks.
		input.stopAfterTools = maps.Clone(input.stopAfterTools)
		input.stopAfterTools[forkCLIBashToolName] = struct{}{}
	}
	return decideGenerationAction(input)
}

// forkNewContextRequested reports whether a new_context call succeeded in
// the window promptRows hold, called directly or by a bash call that ran
// it as a control action.
func (p *Server) forkNewContextRequested(ctx context.Context, chatID uuid.UUID, promptRows []database.ChatMessage) (bool, error) {
	if newContextRequested(promptRows) {
		return true, nil
	}
	wanted := map[string]struct{}{newContextToolName: {}}
	_, ok, err := forkCLIControlPaused(ctx, p.db, chatID, forkCLIControlPauses(forkCLIControlVisibleRows(promptRows), wanted), nil)
	return ok, err
}

// errForkCLIWorkflowReportUnavailable means the latest workflow_report
// that a bash call ran as a control action ran with a hook-rewritten input
// the journal no longer holds in full. The step has no value then: the
// persisted command is not what the tool ran with.
var errForkCLIWorkflowReportUnavailable = xerrors.New("the " + workflowReportToolName + " input is not available")

// forkCLIWorkflowReport returns the value of the latest workflow_report
// that a bash call of msgs ran as a control action after part of row, or
// nil. The value is the input the tool ran with. The persisted command
// makes it through the step's schema, when its digest is the one the
// journal recorded. A hook that rewrote the input makes it the journal's
// effective input, and one the journal holds only by its length or no
// longer holds is errForkCLIWorkflowReportUnavailable. A chat that is not
// a workflow step has none.
func forkCLIWorkflowReport(ctx context.Context, db database.Store, chatID uuid.UUID, msgs []database.ChatMessage, row, part int) (json.RawMessage, error) {
	var pauses []forkCLIControlPause
	for _, pause := range forkCLIControlPauses(msgs, map[string]struct{}{workflowReportToolName: {}}) {
		if pause.after(row, part) {
			pauses = append(pauses, pause)
		}
	}
	if len(pauses) == 0 {
		return nil, nil
	}
	chat, err := db.GetChatByID(ctx, chatID)
	if err != nil {
		return nil, xerrors.Errorf("get step chat: %w", err)
	}
	def, ok := workflowStepDef(chat)
	if !ok {
		return nil, nil
	}
	tool, err := newWorkflowReportTool(def.InputSchema)
	if err != nil {
		return nil, xerrors.Errorf("build workflow_report for chat %s: %w", chatID, err)
	}
	schema, err := forkCLIInputSchema(tool)
	if err != nil {
		return nil, xerrors.Errorf("read workflow_report schema: %w", err)
	}
	var (
		value   json.RawMessage
		readErr error
	)
	_, _, err = forkCLIControlPaused(ctx, db, chatID, pauses, func(pause forkCLIControlPause, call forkdb.ChatNestedCall) bool {
		parsed, err := forkclicommand.ParseCall(schema, pause.invocation)
		if err != nil || parsed.Help || !bytes.Equal(forkclijournal.CallDigest(call.RequestID, parsed.Input, parsed.NoAttach), call.InputDigest) {
			return false
		}
		if call.RewrittenBy == "" {
			value = parsed.Input
			return true
		}
		effective, err := forkclijournal.New(db, nil, 0).EffectiveInput(ctx, forkclitool.JournalKey{RequestID: call.RequestID, ChatID: chatID})
		if err != nil {
			readErr = xerrors.Errorf("read the effective input of control action %s: %w", call.RequestID, err)
			return true
		}
		switch effective.State {
		case forkclijournal.InputOriginal:
			value = parsed.Input
		case forkclijournal.InputStored:
			value = effective.Input
		case forkclijournal.InputOversized:
			readErr = xerrors.Errorf("%w: hook %q rewrote it to %d bytes", errForkCLIWorkflowReportUnavailable, effective.RewrittenBy, effective.Bytes)
		default:
			readErr = xerrors.Errorf("%w: the journal no longer holds the input hook %q rewrote", errForkCLIWorkflowReportUnavailable, effective.RewrittenBy)
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	return value, readErr
}
