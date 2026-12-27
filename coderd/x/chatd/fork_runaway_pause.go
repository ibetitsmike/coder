package chatd

// This file holds what the loop detection of the fork-runaway-guard experiment
// does in mode pause, right before a model call: it saves a hint for the model,
// and later it pauses the chat, see fork_safety_pause.go. The texts have only
// the rule and numbers, never a tool name, a command or a result.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sqlc-dev/pqtype"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatdebug"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// runawayModePause sends a hint and then pauses the chat. The API does not
// accept it yet.
const runawayModePause codersdk.ForkRunawayMode = "pause"

var (
	runawayRepeats = [runawayRuleCount]string{
		runawaySameResult:      "repeated the same tool call %d times with the same result",
		runawaySameFailure:     "repeated the same tool call %d times and it failed in the same way",
		runawaySameFailureSlow: "repeated the same tool call %d times and it failed in the same way",
		runawayNoNewCommand:    "made %d tool calls without a new one",
	}
	errRunawaySteerFirst = xerrors.New("queued messages go before the pause")
)

// runawayAction is a hint or a pause for a count.
type runawayAction struct {
	// rule is an index of runawayRuleNames, and pauseAt the count at which it
	// pauses the chat.
	rule, count, pauseAt int
	tool                 string
	originKnown          bool
}

func (a *runawayAction) hintText() string {
	return fmt.Sprintf("You "+runawayRepeats[a.rule]+". One more will not change that. Try another approach, or tell the user what blocks you. At %d this chat pauses until the user continues it.", a.count, a.pauseAt)
}

// pauseText is the last error of the chat. Clients that do not know the pause
// show it like any other error, so it says what to do. safetyPauseReason cuts
// that off for other agents.
func (a *runawayAction) pauseText() string {
	return fmt.Sprintf("Paused: the agent "+runawayRepeats[a.rule]+"."+safetyPauseAdvice, a.count)
}

// act keeps what to do about the count of a finished call. A pause does not
// depend on the levels that were reported before, so a call that repeats after
// a rebuild, a "send now" or a change of the mode still pauses.
func (t *runawayTracker) act(rule, count int, level runawayLevel, tool string) {
	action := &runawayAction{rule: rule, count: count, pauseAt: t.limits[rule][runawayPause], tool: tool, originKnown: t.turn.originKnown}
	switch {
	case count >= action.pauseAt:
		if t.pause == nil {
			t.pause = action
		}
	case level == runawayHint && t.hint == nil:
		t.hint = action
	}
}

// forkRunawayDue returns the hint or the pause that comes now, or nil. With a
// pause there is no hint.
func (t *runnerTurnSpan) forkRunawayDue() (hint, pause *runawayAction) {
	if t == nil {
		return nil, nil
	}
	t.runaway.mu.Lock()
	defer t.runaway.mu.Unlock()
	if t.runaway.pause != nil {
		return nil, t.runaway.pause
	}
	return t.runaway.hint, nil
}

// forkRunawayDone forgets the action that forkRunawayDue returned.
func (t *runnerTurnSpan) forkRunawayDone() {
	t.runaway.mu.Lock()
	defer t.runaway.mu.Unlock()
	t.runaway.hint, t.runaway.pause = nil, nil
}

// syncRunawayHint saves the hint that is due as a message that only the model
// sees, so that later steps have it too. The detection does not read it.
func (s *taskStarter) syncRunawayHint(ctx context.Context, machine *chatstate.ChatMachine, input chatWorkerTaskStartInput, chat database.Chat, history []database.ChatMessage) (sessionStartResult, error) {
	hint, _ := input.TurnSpan.forkRunawayDue()
	if hint == nil {
		return sessionStartResult{}, nil
	}
	deferred, err := forkContextDeferred(chat, history)
	if err != nil || deferred {
		if err != nil {
			s.server.logger.Warn(ctx, "failed to check for a runaway hint", slog.F("chat_id", chat.ID), slog.Error(err))
		}
		return sessionStartResult{}, nil
	}
	message, err := forkContextTextMessage(chat, hint.hintText())
	if err != nil {
		return sessionStartResult{}, xerrors.Errorf("marshal runaway hint: %w", err)
	}
	synced, err := s.commitForkContextMessage(ctx, machine, input, message)
	if err != nil {
		return sessionStartResult{}, err
	}
	input.TurnSpan.forkRunawayDone()
	s.server.runawayGuard.record(ctx, chat.ID, hint.rule, "hint", hint.count, hint.tool, hint.originKnown)
	return synced, nil
}

// pauseRunaway pauses the chat in place of a model call, so every tool call has
// its result. It reports false when no pause is due, and when steer messages
// wait: the model call delivers those first, and the next pass pauses the chat
// unless one of them started the counts again.
func (s *taskStarter) pauseRunaway(ctx context.Context, machine *chatstate.ChatMachine, input chatWorkerTaskStartInput) (bool, error) {
	_, pause := input.TurnSpan.forkRunawayDue()
	if pause == nil {
		return false, nil
	}
	text := pause.pauseText()
	committed, err := machine.Update(ctx, func(tx *chatstate.Tx, store database.Store, snapshot *chatstate.ChatSnapshot) error {
		if _, err := verifyLockedGenerationFence(snapshot, input, generationAttemptNotRequired); err != nil {
			return xerrors.Errorf("verify generation fence: %w", err)
		}
		steer, err := tx.DeliverSteerMessages(chatstate.DeliverSteerMessagesInput{Snapshot: snapshot})
		if err != nil {
			return xerrors.Errorf("tx.DeliverSteerMessages: %w", err)
		}
		if len(steer.DeliveredMessages) > 0 {
			return errRunawaySteerFirst // Rolls the delivery back.
		}
		if IsWorkflowStepChat(snapshot.Chat) {
			// The user cannot message a step.
			text = strings.TrimSuffix(text, safetyPauseAdvice)
		}
		lastError, err := json.Marshal(codersdk.ChatError{Message: text, Kind: codersdk.ChatErrorKindSafetyPause})
		if err != nil {
			return xerrors.Errorf("marshal safety pause: %w", err)
		}
		if _, err := tx.FinishError(chatstate.FinishErrorInput{Snapshot: snapshot, LastError: pqtype.NullRawMessage{RawMessage: lastError, Valid: true}}); err != nil {
			return xerrors.Errorf("tx.FinishError: %w", err)
		}
		fdb, err := forkdb.From(store)
		if err != nil {
			return xerrors.Errorf("fork queries: %w", err)
		}
		// A pause that ended while the experiment was off left its row open.
		if err := fdb.EndChatSafetyPause(ctx, forkdb.EndChatSafetyPauseParams{ChatID: input.ChatID, EndReason: "replaced"}); err != nil {
			return xerrors.Errorf("replace safety pause: %w", err)
		}
		if err := fdb.InsertChatSafetyPause(ctx, forkdb.InsertChatSafetyPauseParams{
			ChatID: input.ChatID, Rule: runawayRuleNames[pause.rule], ToolName: pause.tool,
			Repeats: int32(pause.count), Threshold: int32(pause.pauseAt), //nolint:gosec // At most runawayWindow.
		}); err != nil {
			return xerrors.Errorf("insert safety pause: %w", err)
		}
		return nil
	})
	if errors.Is(err, errRunawaySteerFirst) {
		return false, nil
	}
	if err != nil {
		err = normalizeTaskTransitionError(err, "pause chat")
		recordGenerationFinishFailure(input.DebugTurn, err)
		return false, err
	}
	input.TurnSpan.forkRunawayDone()
	s.server.runawayGuard.record(ctx, input.ChatID, pause.rule, "pause", pause.count, pause.tool, pause.originKnown)
	input.TurnSpan.Invalidate(input.TurnToken, chatloop.TurnOutcomeError, ErrChatSafetyPaused)
	input.DebugTurn.RecordOutcome(chatdebug.StatusError)
	if err := s.publishWatchAndRoute(ctx, committed, codersdk.ChatWatchEventKindStatusChange); err != nil {
		return true, xerrors.Errorf("publish watch and route: %w", err)
	}
	return true, s.afterGenerationOutcome(ctx, generationOutcome{Chat: committed, Kind: runnerActionKindFinishError, LastError: text})
}
