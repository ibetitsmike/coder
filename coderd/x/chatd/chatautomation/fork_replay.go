package chatautomation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
)

// A replay of a manage_automations call that created an automation returns
// that automation. chatd marks the context of a call with its tool call ID
// when fork-tool-ordering is on, and the call's chat_automation_tool_calls
// row, which the create inserts in its transaction, records what the first
// run created. A call without the mark creates on every run, as upstream.

type forkToolCallKey struct{}

// WithForkToolCall marks ctx as the context of the manage_automations call
// with tool call ID id, so that a replay of the call creates nothing again.
func WithForkToolCall(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, forkToolCallKey{}, id)
}

func forkToolCallFrom(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(forkToolCallKey{}).(uuid.UUID)
	return id, ok
}

// errForkReplayed means that another run of the same call created the
// automation first.
var errForkReplayed = xerrors.New("the tool call already created an automation")

// forkDeletedError is the answer to a replay of a call whose automation was
// deleted after the first run created it.
type forkDeletedError struct {
	automationID uuid.UUID
}

func (e *forkDeletedError) Error() string {
	return fmt.Sprintf("This call already created automation %s, which was deleted since. The call did not create it again. Make a new call to create another automation.", e.automationID)
}

// forkToolErrorText is the text that the model reads for a fork error.
func forkToolErrorText(err error) (string, bool) {
	var deleted *forkDeletedError
	if errors.As(err, &deleted) {
		return deleted.Error(), true
	}
	return "", false
}

// forkRunReplayable runs a create or subscribe of a marked call once: a run
// of a call that has a record returns the recorded automation and audits
// nothing. ok is false for any other action or an unmarked call, which runTool
// then runs as upstream.
func forkRunReplayable(ctx context.Context, options ToolOptions, args toolArgs, now time.Time) (result any, ok bool, err error) {
	if _, marked := forkToolCallFrom(ctx); !marked || (args.Action != toolActionCreate && args.Action != toolActionSubscribe) {
		return nil, false, nil
	}
	result, found, err := forkRecordedAutomation(ctx, options, now)
	if found || err != nil {
		return result, true, err
	}
	if args.Action == toolActionCreate {
		result, err = createHeartbeat(ctx, options, args, now)
	} else {
		result, err = subscribe(ctx, options, args, now)
	}
	if errors.Is(err, errForkReplayed) {
		result, _, err = forkRecordedAutomation(ctx, options, now)
	}
	return result, true, err
}

// forkRecordedAutomation returns the automation that the marked call created,
// with found false when the call has no record.
func forkRecordedAutomation(ctx context.Context, options ToolOptions, now time.Time) (result any, found bool, err error) {
	callID, _ := forkToolCallFrom(ctx)
	fdb, err := forkdb.From(options.DB)
	if err != nil {
		return nil, false, err
	}
	call, err := fdb.GetChatAutomationToolCall(ctx, forkdb.GetChatAutomationToolCallParams{ChatID: options.Chat.ID, ToolCallID: callID})
	if httpapi.Is404Error(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, xerrors.Errorf("get tool call record: %w", err)
	}
	automation, err := options.DB.GetChatAutomationByID(ctx, call.AutomationID)
	if httpapi.Is404Error(err) {
		return nil, true, &forkDeletedError{automationID: call.AutomationID}
	}
	if err != nil {
		return nil, true, xerrors.Errorf("get chat automation: %w", err)
	}
	refs, err := subscriptionRefs(ctx, options, []uuid.UUID{automation.ID})
	if err != nil {
		return nil, true, err
	}
	return toToolAutomation(automation, refs, now), true, nil
}

// forkClaimToolCall records the marked call that is about to insert params,
// in the transaction and under the owner lock of the insert, so that two runs
// of one call create one automation. It returns errForkReplayed when another
// run recorded the call first. The automation gets its ID here, so the record
// can precede it.
func forkClaimToolCall(ctx context.Context, tx database.Store, params *database.InsertChatAutomationParams) error {
	callID, ok := forkToolCallFrom(ctx)
	if !ok || !params.CreatedByChatID.Valid {
		return nil
	}
	ftx, err := forkdb.From(tx)
	if err != nil {
		return err
	}
	if !params.ID.Valid {
		params.ID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
	}
	n, err := ftx.InsertChatAutomationToolCall(ctx, forkdb.InsertChatAutomationToolCallParams{
		ToolCallID:   callID,
		ChatID:       params.CreatedByChatID.UUID,
		AutomationID: params.ID.UUID,
	})
	if err != nil {
		return xerrors.Errorf("record tool call: %w", err)
	}
	if n == 0 {
		return errForkReplayed
	}
	return nil
}

// forkForgetToolCall deletes the record of the call that created an
// automation which a failed subscribe discards, so that a replay of the call
// may subscribe again.
func forkForgetToolCall(ctx context.Context, tx database.Store, automation database.ChatAutomation) error {
	if _, ok := forkToolCallFrom(ctx); !ok || !automation.CreatedByChatID.Valid {
		return nil
	}
	ftx, err := forkdb.From(tx)
	if err != nil {
		return err
	}
	return ftx.DeleteChatAutomationToolCallsByAutomationID(ctx, forkdb.DeleteChatAutomationToolCallsByAutomationIDParams{
		ChatID:       automation.CreatedByChatID.UUID,
		AutomationID: automation.ID,
	})
}
