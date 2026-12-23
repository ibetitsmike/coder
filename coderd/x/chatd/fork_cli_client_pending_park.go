package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"maps"

	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// forkGenerateClientPending admits and commits a generated step of a turn
// with the CLI runtime, and parks the chat in requires_action when the step
// is one client control action. handled is false when forkAdmitCLIStep
// leaves the step to the upstream path.
//
// The park is one machine.Update: the generation fence, the commit of the
// step, the row, the marker and the entry of requires_action, so the step
// never lands without its park. The pre tool use hooks ran once, before
// the Update. When the rows of the chat refuse the park, the Update rolls
// back and the step commits once more, with the bash call answered by the
// refusal and the hook results kept, so no hook runs again and the model
// is not asked again. A store error, a lost fence or a canceled context
// takes the path of a failed commitGenerationStep. A store error that
// chaterror classifies as retryable generates the step again, and the new
// step runs its pre tool use hooks again, as the upstream commit does. Any
// other store error fails the chat.
func (s *taskStarter) forkGenerateClientPending(
	ctx context.Context,
	machine *chatstate.ChatMachine,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	attempt int64,
	step chatloop.PersistedStep,
) (bool, error) {
	preflight, park, handled, err := s.forkAdmitCLIStep(ctx, input, prepared, step.Content)
	if !handled {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if park == nil {
		return true, s.forkCommitAdmittedStep(ctx, machine, input, prepared, attempt, step, preflight)
	}
	messages, err := s.forkStepMessages(ctx, prepared, step, preflight, park)
	if err != nil {
		return true, s.finishGenerationError(ctx, machine, input, err, requireGenerationAttempt(attempt))
	}
	committed, err := s.forkParkClientPending(ctx, machine, input, prepared.forkCLI.snap, attempt, messages, *park)
	if refusal, ok := errors.AsType[*forkCLIParkRefusalError](err); ok {
		preflight.Denied = append(preflight.Denied, *forkCLIShellRefusal(park.call, forkCLICannotHand(refusal)))
		return true, s.forkCommitAdmittedStep(ctx, machine, input, prepared, attempt, step, preflight)
	}
	if err != nil {
		return true, normalizeTaskTransitionError(err, "park client pending")
	}
	// The client's result opens the next turn, as in enterRequiresAction.
	input.TurnSpan.Complete(input.TurnToken)
	if err := s.publishWatchAndRoute(ctx, committed, codersdk.ChatWatchEventKindActionRequired); err != nil {
		return true, xerrors.Errorf("publish watch and route: %w", err)
	}
	return true, s.afterGenerationOutcome(ctx, generationOutcome{
		Chat: committed,
		Kind: runnerActionKindEnterRequiresAction,
	})
}

// forkCommitAdmittedStep commits an admitted step as generateAssistant
// does.
func (s *taskStarter) forkCommitAdmittedStep(
	ctx context.Context,
	machine *chatstate.ChatMachine,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	attempt int64,
	step chatloop.PersistedStep,
	preflight chathooks.PreToolUseExecutionResult,
) error {
	messages, err := s.forkStepMessages(ctx, prepared, step, preflight, nil)
	if err != nil {
		return s.finishGenerationError(ctx, machine, input, err, requireGenerationAttempt(attempt))
	}
	return s.commitGenerationStep(ctx, machine, input, attempt, generationActionGenerateAssistant, messages, generationCommitHooks{})
}

// forkStepMessages builds the messages of an admitted step as
// generateAssistant does. It does not change step.
//
// park is the step's park, nil for a step that commits without one. When a
// pre hook of the parked bash call or of its client tool rewrote the input,
// the bash call is marked hook rewritten and keeps the model's command, as
// an override marks the other bash calls, because no journal
// row records the rewrite and the pending row is deleted when the call
// completes. The mark is not an override, so ApplyAdmittedToolCalls
// leaves the bash input as the model sent it.
func (s *taskStarter) forkStepMessages(
	ctx context.Context,
	prepared turnEnvironment,
	step chatloop.PersistedStep,
	preflight chathooks.PreToolUseExecutionResult,
	park *forkCLIPark,
) (stepMessagesForCommit, error) {
	rewritten := preflight.Overrides
	if park != nil && park.plan.rewritten {
		rewritten = maps.Clone(preflight.Overrides)
		if rewritten == nil {
			rewritten = make(map[string]json.RawMessage, 1)
		}
		rewritten[park.call.ToolCallID] = park.plan.Decision.Input
	}
	step.Content = chathooks.ApplyAdmittedToolCalls(step.Content, preflight)
	messages, err := buildCommitStepMessages(buildCommitStepMessagesInput{
		modelConfigID:          prepared.ModelConfigID,
		step:                   stepDataFromPersisted(step),
		toolNameToConfigID:     prepared.ToolNameToConfigID,
		logger:                 s.opts.Logger,
		contentVersion:         chatprompt.CurrentContentVersion,
		hookRewrittenToolCalls: rewritten,
		reasoningProvenance:    prepared.stepReasoningProvenance(),
	})
	if err != nil {
		return stepMessagesForCommit{}, err
	}
	messages, err = appendHookResultMessages(messages, preflight.Results, prepared.ModelConfigID)
	if err != nil {
		return stepMessagesForCommit{}, err
	}
	messages.Messages = s.server.forkWithSchemaNotice(ctx, prepared, messages.Messages)
	return messages, nil
}

// forkParkClientPending commits the step and parks the chat on park in one
// machine.Update. The row binds to the call as the transaction holds it.
// A binding that the history refuses and every refusal of
// forkCLIInsertClientPending is a *forkCLIParkRefusalError.
func (s *taskStarter) forkParkClientPending(
	ctx context.Context,
	machine *chatstate.ChatMachine,
	input chatWorkerTaskStartInput,
	snap *forkCLISnapshot,
	attempt int64,
	messages stepMessagesForCommit,
	park forkCLIPark,
) (database.Chat, error) {
	commitCtx, commitSpan := s.server.stages.Start(ctx, chatloop.StageCommit,
		attribute.String(chatloop.AttrGenerationAction, string(generationActionGenerateAssistant)),
		attribute.Int64(chatloop.AttrGenerationAttempt, attempt),
	)
	committed, err := machine.Update(commitCtx, func(tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
		if _, err := verifyLockedGenerationFence(snapshot, input, requireGenerationAttempt(attempt)); err != nil {
			return xerrors.Errorf("verify generation fence: %w", err)
		}
		result, err := tx.CommitStep(chatstate.CommitStepInput{
			Snapshot:                 snapshot,
			Messages:                 messages.Messages,
			ConsumeCompactionRequest: messages.ConsumeCompactionRequest,
		})
		if err != nil {
			return xerrors.Errorf("tx.CommitStep: %w", err)
		}
		assistantID := int64(0)
		for _, msg := range result.InsertedMessages {
			if msg.Role == database.ChatMessageRoleAssistant {
				assistantID = msg.ID
				break
			}
		}
		if assistantID == 0 {
			return forkCLIRefusePark("the step has no assistant message")
		}
		now, err := store.GetDatabaseNow(commitCtx)
		if err != nil {
			return xerrors.Errorf("get db now: %w", err)
		}
		history, err := store.GetChatMessagesForPromptByChatID(commitCtx, input.ChatID)
		if err != nil {
			return xerrors.Errorf("get chat history: %w", err)
		}
		params, err := snap.clientPendingRowFrom(input.ChatID, history, assistantID, park.call, park.plan, now)
		if err != nil {
			return &forkCLIParkRefusalError{err: err}
		}
		fdb, err := forkdb.From(store)
		if err != nil {
			return xerrors.Errorf("fork queries: %w", err)
		}
		return forkCLIInsertClientPending(commitCtx, tx, fdb, snapshot, params, false)
	})
	commitSpan.End(err)
	return committed, err
}
