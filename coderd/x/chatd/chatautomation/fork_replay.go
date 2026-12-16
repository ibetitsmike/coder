package chatautomation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
)

// A replay of a manage_automations call that created an automation returns
// that automation. chatd marks the context of a call with its tool call ID
// when fork-tool-ordering is on, and the call's chat_automation_tool_calls
// row, which the create inserts in its transaction, records what the first
// run created. A call without the mark creates on every run, as upstream.
//
// A webhook subscribe that the MCP server refused deletes the record, so a
// replay may subscribe again. A subscribe whose outcome is unknown, such as
// one whose answer was lost, keeps the record and marks it, so a replay
// reports the unknown outcome and does not subscribe again. A replay while
// the first run's subscribe is pending reports that and does not subscribe.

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

// forkReplayError is the answer to a run of a call whose first run did not
// leave an automation to return.
type forkReplayError struct {
	text string
}

func (e *forkReplayError) Error() string {
	return e.text
}

func forkDeletedError(id uuid.UUID) error {
	return &forkReplayError{text: fmt.Sprintf("This call already created automation %s, which was deleted since. The call did not create it again. Make a new call to create another automation.", id)}
}

func forkUnknownOutcomeError(id uuid.UUID) error {
	return &forkReplayError{text: fmt.Sprintf("This call already tried to subscribe with automation %s, but it got no usable answer from the MCP server, so whether the server subscribed is unknown. Coder removed the automation and refuses its deliveries, and the call did not subscribe again. Make a new call to subscribe again.", id)}
}

func forkPendingError(id uuid.UUID) error {
	return &forkReplayError{text: fmt.Sprintf("This call already created automation %s, whose subscription is still pending: its subscribe is in progress or did not finish. The call did not subscribe again. Run list later to see whether it becomes active, or delete it and make a new call.", id)}
}

func forkDroppedError() error {
	return &forkReplayError{text: "Another run of this call created an automation and then dropped it, for example because the MCP server refused its subscription. This run did not create or subscribe anything. Run list to see whether the call left an automation, and make the call again if it did not."}
}

// forkToolErrorText is the text that the model reads for a fork error.
func forkToolErrorText(err error) (string, bool) {
	var replay *forkReplayError
	if errors.As(err, &replay) {
		return replay.Error(), true
	}
	return "", false
}

type forkSubscribeErrKey struct{}

// forkWithSubscribeError marks ctx with the error of a failed webhook
// subscribe, which tells forkForgetToolCall whether the server refused it.
func forkWithSubscribeError(ctx context.Context, err error) context.Context {
	return context.WithValue(ctx, forkSubscribeErrKey{}, err)
}

// Codes that the go-sdk client makes up for local failures, from
// internal/jsonrpc2/wire.go. ErrRejected wraps any failed HTTP exchange,
// including one whose request reached the server and whose answer was lost.
const (
	forkCodeUnknown       = -32001
	forkCodeClientClosing = -32003
	forkCodeServerClosing = -32004
	forkCodeRejected      = -32005
)

// forkRefused reports whether err is an answer of the MCP server that refused
// the subscribe, so that the server holds no subscription. Any other error,
// such as a lost answer, a canceled context, an internal error of the server
// or a failure after the subscribe, leaves the outcome unknown.
func forkRefused(err error) bool {
	var eventsErr *mcpclient.EventsError
	if !errors.As(err, &eventsErr) {
		return false
	}
	switch eventsErr.Code {
	case jsonrpc.CodeInternalError, forkCodeUnknown, forkCodeClientClosing, forkCodeServerClosing, forkCodeRejected:
		return false
	}
	return true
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
	switch {
	case errors.Is(err, errForkReplayed):
		// The other run may drop its record before this lookup, and this
		// run does not subscribe in its place.
		var found bool
		result, found, err = forkRecordedAutomation(ctx, options, now)
		if err == nil && !found {
			err = forkDroppedError()
		}
	case err != nil:
		err = forkOutcomeUnknown(ctx, options, err)
	}
	return result, true, err
}

// forkOutcomeUnknown returns the unknown outcome error when the failed run
// marked its record, in place of err, which may claim a refusal.
func forkOutcomeUnknown(ctx context.Context, options ToolOptions, err error) error {
	callID, _ := forkToolCallFrom(ctx)
	fdb, ferr := forkdb.From(options.DB)
	if ferr != nil {
		return err
	}
	call, ferr := fdb.GetChatAutomationToolCall(ctx, forkdb.GetChatAutomationToolCallParams{ChatID: options.Chat.ID, ToolCallID: callID})
	if ferr != nil || !call.OutcomeUnknown {
		return err
	}
	return forkUnknownOutcomeError(call.AutomationID)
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
	if call.OutcomeUnknown {
		return nil, true, forkUnknownOutcomeError(call.AutomationID)
	}
	automation, err := options.DB.GetChatAutomationByID(ctx, call.AutomationID)
	if httpapi.Is404Error(err) {
		return nil, true, forkDeletedError(call.AutomationID)
	}
	if err != nil {
		return nil, true, xerrors.Errorf("get chat automation: %w", err)
	}
	refs, err := subscriptionRefs(ctx, options, []uuid.UUID{automation.ID})
	if err != nil {
		return nil, true, err
	}
	if sub, ok := refs.Subscriptions[automation.ID]; ok && sub.State == database.ChatAutomationSubscriptionStatePending {
		return nil, true, forkPendingError(automation.ID)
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

// forkForgetToolCall handles the record of the call that created an
// automation which a failed subscribe discards. It deletes the record when the
// server refused the subscribe, so that a replay of the call may subscribe
// again, and otherwise marks the outcome unknown, so that a replay does not
// subscribe a second time.
func forkForgetToolCall(ctx context.Context, tx database.Store, automation database.ChatAutomation) error {
	if _, ok := forkToolCallFrom(ctx); !ok || !automation.CreatedByChatID.Valid {
		return nil
	}
	ftx, err := forkdb.From(tx)
	if err != nil {
		return err
	}
	subscribeErr, _ := ctx.Value(forkSubscribeErrKey{}).(error)
	if !forkRefused(subscribeErr) {
		return ftx.MarkChatAutomationToolCallOutcomeUnknown(ctx, forkdb.MarkChatAutomationToolCallOutcomeUnknownParams{
			ChatID:       automation.CreatedByChatID.UUID,
			AutomationID: automation.ID,
		})
	}
	return ftx.DeleteChatAutomationToolCallsByAutomationID(ctx, forkdb.DeleteChatAutomationToolCallsByAutomationIDParams{
		ChatID:       automation.CreatedByChatID.UUID,
		AutomationID: automation.ID,
	})
}
