package chatd

// This file makes the turn of an ACP launch wait for the agent (#614).

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// acpLaunchWaitTimeout bounds the wait. The agent goes on after it, and
	// the model may wait again.
	acpLaunchWaitTimeout = 30 * time.Minute

	// acpLaunchWaitCallIDPrefix starts the ID of a launch call whose turn
	// waits for the agent, so the choice needs no other record.
	acpLaunchWaitCallIDPrefix = chatprompt.ForkACPLaunchCallIDPrefix + "wait-"
)

// isServerACPCall reports whether toolCallID is the ID of a launch call or
// of the wait that follows it.
func isServerACPCall(toolCallID string) bool {
	return isACPLaunchCall(toolCallID) || strings.HasPrefix(toolCallID, chatprompt.ForkACPWaitCallIDPrefix)
}

// syncACPWait commits the call that waits for the agent when the last step
// is a launch that waits and that started its session. The returned Chat is
// zero when it committed nothing.
func (s *taskStarter) syncACPWait(ctx context.Context, machine *chatstate.ChatMachine, input chatWorkerTaskStartInput, chat database.Chat, history []database.ChatMessage) (sessionStartResult, error) {
	launch, ok, err := acpLaunched(history)
	if err != nil || !ok || launch.result.IsError || !strings.HasPrefix(launch.call.ToolCallID, acpLaunchWaitCallIDPrefix) {
		return sessionStartResult{}, err
	}
	message, err := retryGenerationPhase(ctx, s, "acp_wait", func() (chatstate.Message, error) {
		return s.server.acpWaitMessage(ctx, chat, launch)
	})
	if errors.Is(err, errTaskExpectedExit) {
		return sessionStartResult{}, err
	}
	if err != nil {
		// The step goes on without the wait, so forkACPLaunchDecision fails
		// the turn. An error here would repeat the task without an end.
		s.opts.Logger.Error(ctx, "wait for the launched ACP agent", slog.F("chat_id", chat.ID), slog.Error(err))
		return sessionStartResult{}, nil
	}
	return s.commitForkContextMessage(ctx, machine, input, message)
}

// acpWaitMessage is the message with the call that waits for the session of
// launch.
func (p *Server) acpWaitMessage(ctx context.Context, chat database.Chat, launch acpLaunchOutcome) (chatstate.Message, error) {
	var wait acpWaitArgs
	if err := json.Unmarshal(launch.result.Result, &wait); err != nil {
		return chatstate.Message{}, xerrors.Errorf("read the session: %w", err)
	}
	directory, err := p.acpLaunchDirectory(ctx, chat.ID, launch)
	if err != nil {
		return chatstate.Message{}, err
	}
	wait.WorkingDirectory = directory
	wait.TimeoutSeconds = new(int(acpLaunchWaitTimeout / time.Second))
	args, err := json.Marshal(wait)
	if err != nil {
		return chatstate.Message{}, xerrors.Errorf("marshal ACP wait: %w", err)
	}
	call, err := json.Marshal(map[string]string{
		"command":     "coder tool acp_wait_agent --json " + shellQuote(string(args)),
		"description": "Wait for the ACP agent " + wait.HarnessID,
	})
	if err != nil {
		return chatstate.Message{}, xerrors.Errorf("marshal ACP wait call: %w", err)
	}
	return acpCallMessage(chatprompt.ForkACPWaitCallIDPrefix, call, chat.LastModelConfigID)
}

// acpLaunchDirectory is the directory that the session of launch runs in,
// which the result does not name. A pre tool use hook can have changed it, so
// the stored call counts only when the journal knows that no hook rewrote it.
// A rewritten input that the journal does not hold is an error, because a wait
// on another directory looks for another session.
func (p *Server) acpLaunchDirectory(ctx context.Context, chatID uuid.UUID, launch acpLaunchOutcome) (string, error) {
	effective, err := forkclijournal.New(p.db, nil, 0).EffectiveInput(ctx, forkclitool.JournalKey{
		RequestID: forkCLIControlRequestID(chatID, launch.messageID, launch.call.ToolCallID), ChatID: chatID,
	})
	if err != nil {
		return "", xerrors.Errorf("read the input of the launch: %w", err)
	}
	var input json.RawMessage
	switch effective.State {
	case forkclijournal.InputStored:
		input = effective.Input
	case forkclijournal.InputOriginal:
		shell, err := forkCLIDecodeShellInput([]byte(launch.call.Input))
		if err != nil {
			return "", xerrors.Errorf("read the launch call: %w", err)
		}
		// withCall wrote acp_spawn_agent, --json and the input.
		words, err := forkclicommand.Parse(shell.Command)
		if err != nil || len(words) != 3 {
			return "", xerrors.Errorf("read the launch command of %d words: %w", len(words), err)
		}
		input = json.RawMessage(words[2])
	case forkclijournal.InputOversized:
		return "", terminalGeneration(xerrors.Errorf("hook %q rewrote the input of the launch to %d bytes, which the journal does not hold", effective.RewrittenBy, effective.Bytes))
	default:
		return "", terminalGeneration(xerrors.Errorf("the journal no longer holds the input of the launch that hook %q rewrote", effective.RewrittenBy))
	}
	var args acpSpawnArgs
	if err := json.Unmarshal(input, &args); err != nil {
		return "", xerrors.Errorf("read the directory of the launch: %w", err)
	}
	return args.WorkingDirectory, nil
}
