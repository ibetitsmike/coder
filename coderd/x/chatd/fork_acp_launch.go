package chatd

// This file launches an ACP agent as the first action of a new chat (#614).
// CreateChat stores a server-made bash call of acp_spawn_agent behind the
// user message, and the worker runs it like any call without a result, before
// a model step. With WaitForResult, fork_acp_wait.go adds a call that waits.
// The model reads the calls and their results as text, see forkACPCallText in
// chatprompt.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chaterror"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
)

// MaxACPLaunchPromptBytes bounds the prompt of an ACP launch, after a hook
// changed it. The call journal keeps no input above 64 KiB.
const MaxACPLaunchPromptBytes = 32 << 10

const generationFinishReasonACPLaunched generationFinishReason = "acp_launched"

// ACPLaunch is the ACP agent that a new root chat starts as its first action,
// with the initial user message as its prompt. The turn ends after the
// launch, without a model step, unless WaitForResult is set.
type ACPLaunch struct {
	// HarnessID names the harness as acp_spawn_agent does.
	HarnessID string
	// WorkingDirectory is an absolute directory in the workspace.
	// PrepareACPLaunch replaces an empty one with the agent's directory.
	WorkingDirectory string
	// Config is the session configuration of the harness, by option ID.
	Config map[string]string
	// WaitForResult makes the turn wait for the agent, and then the model
	// answers from the result.
	WaitForResult bool
}

// ACPLaunchError refuses an ACP launch before the chat exists.
type ACPLaunchError struct {
	// Reason is a sentence for the caller.
	Reason string
	// NotReady tells that the same launch can work later, when the
	// workspace is ready.
	NotReady bool
}

// Error returns the reason.
func (e *ACPLaunchError) Error() string { return e.Reason }

// validate refuses a launch in a chat that never has the ACP tools. A nil
// launch is valid.
func (l *ACPLaunch) validate(opts CreateOptions) error {
	switch {
	case l == nil:
		return nil
	case strings.TrimSpace(l.HarnessID) == "":
		return &ACPLaunchError{Reason: "The ACP launch names no agent."}
	case !opts.WorkspaceID.Valid:
		return &ACPLaunchError{Reason: "An ACP launch needs a workspace."}
	case opts.ParentChatID.Valid:
		return &ACPLaunchError{Reason: "A subagent chat cannot launch an ACP agent."}
	case opts.PlanMode.Valid && opts.PlanMode.ChatPlanMode == database.ChatPlanModePlan:
		return &ACPLaunchError{Reason: "A chat in plan mode cannot launch an ACP agent."}
	case !opts.RootAgent.keepsACPTools():
		return &ACPLaunchError{Reason: fmt.Sprintf("The agent type %q has no ACP tools.", opts.RootAgent.Name)}
	}
	return nil
}

// withCall appends the launch call to the initial messages of a chat.
// content is the user message after its hooks, and its text is the prompt. A
// nil launch returns messages as they are.
func (l *ACPLaunch) withCall(messages []chatstate.Message, content []codersdk.ChatMessagePart, modelConfigID uuid.UUID) ([]chatstate.Message, error) {
	if l == nil {
		return messages, nil
	}
	var texts []string
	for _, part := range content {
		if part.Type == codersdk.ChatMessagePartTypeText {
			texts = append(texts, part.Text)
		}
	}
	args := acpSpawnArgs{Prompt: strings.Join(texts, "\n\n"), WorkingDirectory: l.WorkingDirectory}
	args.Agent.HarnessID, args.Agent.Config = l.HarnessID, l.Config
	switch {
	case strings.TrimSpace(args.WorkingDirectory) == "":
		return nil, &ACPLaunchError{Reason: "The ACP launch names no working directory."}
	case strings.TrimSpace(args.Prompt) == "":
		return nil, &ACPLaunchError{Reason: "The ACP launch has no prompt."}
	case len(args.Prompt) > MaxACPLaunchPromptBytes:
		return nil, &ACPLaunchError{Reason: fmt.Sprintf("The prompt of the ACP launch is longer than %d bytes.", MaxACPLaunchPromptBytes)}
	}
	input, err := json.Marshal(args)
	if err != nil {
		return nil, xerrors.Errorf("marshal ACP launch: %w", err)
	}
	call, err := json.Marshal(map[string]string{
		"command":     "coder tool acp_spawn_agent --json " + shellQuote(string(input)),
		"description": fmt.Sprintf("Start the ACP agent %s in %s", l.HarnessID, l.WorkingDirectory),
	})
	if err != nil {
		return nil, xerrors.Errorf("marshal ACP launch call: %w", err)
	}
	prefix := chatprompt.ForkACPLaunchCallIDPrefix
	if l.WaitForResult {
		prefix = acpLaunchWaitCallIDPrefix
	}
	message, err := acpCallMessage(prefix, call, modelConfigID)
	if err != nil {
		return nil, err
	}
	return append(messages, message), nil
}

// acpCallMessage is the assistant message of one server-made bash call.
func acpCallMessage(idPrefix string, call json.RawMessage, modelConfigID uuid.UUID) (chatstate.Message, error) {
	raw, err := chatprompt.MarshalParts([]codersdk.ChatMessagePart{
		codersdk.ChatMessageToolCall(idPrefix+uuid.NewString(), forkCLIBashToolName, call),
	})
	if err != nil {
		return chatstate.Message{}, xerrors.Errorf("marshal ACP call message: %w", err)
	}
	return chatstate.Message{
		Role:           database.ChatMessageRoleAssistant,
		Content:        raw,
		Visibility:     database.ChatMessageVisibilityBoth,
		ModelConfigID:  uuid.NullUUID{UUID: modelConfigID, Valid: modelConfigID != uuid.Nil},
		ContentVersion: chatprompt.CurrentContentVersion,
	}, nil
}

// isACPLaunchCall reports whether toolCallID is the ID of a launch call.
func isACPLaunchCall(toolCallID string) bool {
	return strings.HasPrefix(toolCallID, chatprompt.ForkACPLaunchCallIDPrefix)
}

// acpLaunchOutcome is a launch call that has its result.
type acpLaunchOutcome struct {
	call      fantasy.ToolCallContent
	messageID int64
	result    codersdk.ChatMessagePart
}

// acpLaunched returns the launch when it is the last step of the current
// turn and has its result, and ok is false otherwise.
func acpLaunched(messages []database.ChatMessage) (launch acpLaunchOutcome, ok bool, err error) {
	turn := messages[currentTurnStartIndex(messages):]
	calls, answered, messageID, err := lastStepToolCalls(turn)
	if err != nil {
		return acpLaunchOutcome{}, false, err
	}
	if len(calls) != 1 || !isACPLaunchCall(calls[0].ToolCallID) || !answered[calls[0].ToolCallID] {
		return acpLaunchOutcome{}, false, nil
	}
	launch = acpLaunchOutcome{call: calls[0], messageID: messageID}
	for _, message := range turn {
		if message.ID <= messageID || message.Role != database.ChatMessageRoleTool {
			continue
		}
		parts, err := chatprompt.ParseContent(message)
		if err != nil {
			return acpLaunchOutcome{}, false, xerrors.Errorf("parse ACP launch result: %w", err)
		}
		i := slices.IndexFunc(parts, func(part codersdk.ChatMessagePart) bool {
			return part.Type == codersdk.ChatMessagePartTypeToolResult && part.ToolCallID == launch.call.ToolCallID
		})
		if i >= 0 {
			launch.result = parts[i]
			return launch, true, nil
		}
	}
	return acpLaunchOutcome{}, false, nil
}

// forkACPLaunchDecision ends the turn once its launch call has a result, so
// no model step follows. A failed launch fails the turn. ok is false while
// the call has no result and on every other turn. A launch that waits has its
// next call by now, from syncACPWait, so it gets here only when it failed or
// when that call could not be made.
func forkACPLaunchDecision(messages []database.ChatMessage) (decision generationDecision, ok bool, err error) {
	launch, ok, err := acpLaunched(messages)
	if err != nil || !ok {
		return generationDecision{}, false, err
	}
	if err := acpLaunchFailure(launch.result); err != nil {
		return generationDecision{}, false, terminalGeneration(err)
	}
	if strings.HasPrefix(launch.call.ToolCallID, acpLaunchWaitCallIDPrefix) {
		return generationDecision{}, false, terminalGeneration(acpLaunchError("The ACP agent runs, but the server could not wait for it."))
	}
	return generationDecision{kind: generationActionFinishTurn, finishReason: generationFinishReasonACPLaunched}, true, nil
}

// acpLaunchFailure returns the error of the chat when result is a failure.
func acpLaunchFailure(result codersdk.ChatMessagePart) error {
	if !result.IsError {
		return nil
	}
	var failed, inner struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(result.Result, &failed)
	// acp_spawn_agent reports its errors as JSON inside that error.
	if json.Unmarshal([]byte(failed.Error), &inner) == nil && inner.Error != "" {
		failed.Error = inner.Error
	}
	return acpLaunchError("The ACP agent did not start: " + failed.Error)
}

func acpLaunchError(message string) error {
	return chaterror.WithClassification(xerrors.New(message), chaterror.ClassifiedError{
		Message: message,
		Kind:    codersdk.ChatErrorKindGeneric,
	})
}
