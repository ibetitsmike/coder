package chatd

// This file holds the fork-spawn-failures experiment. With it on, a failed
// spawn_agent call returns JSON that tells the model whether to fix an
// argument, wait, choose another model or stop. An error site wraps its error
// with forkSpawnFailure, which does not change the error text, and
// forkSpawnErrorResponse builds the result. An error that no site wrapped is
// an internal_error, so its text never reaches the model.

import (
	"cmp"
	"context"
	"errors"
	"sort"

	"charm.land/fantasy"

	"cdr.dev/slog/v3"
	stringutil "github.com/coder/coder/v2/coderd/util/strings"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
)

const (
	spawnInvalidArgument      = "invalid_argument"
	spawnModelUnavailable     = "model_unavailable"
	spawnPolicyDenied         = "policy_denied"
	spawnDepthExceeded        = "depth_exceeded"
	spawnCapacityExceeded     = "capacity_exceeded"
	spawnQuotaExceeded        = "quota_exceeded"
	spawnCreationLimit        = "creation_limit"
	spawnWorkspaceUnavailable = "workspace_unavailable"
	spawnHookDenied           = "hook_denied"
	spawnParentArchived       = "parent_archived"
	spawnInternalError        = "internal_error"
)

// spawnFailureClasses says for each code whether the same call can succeed
// later and what the model does next. text, if set, replaces the error text,
// which can carry database, agent or provisioner output.
var spawnFailureClasses = map[string]struct {
	retryable      bool
	nextStep, text string
}{
	spawnInvalidArgument:      {false, "Fix the argument that the error names, then call spawn_agent again.", ""},
	spawnModelUnavailable:     {false, "Call list_subagent_models and spawn with a listed model, or omit the model to use the default.", ""},
	spawnPolicyDenied:         {false, "Do the work in this chat. It can't spawn a child agent.", ""},
	spawnDepthExceeded:        {false, "Do the work in this chat. It is at the maximum subagent depth.", ""},
	spawnCapacityExceeded:     {true, "Wait for a running child with wait_agent, then call spawn_agent again.", ""},
	spawnQuotaExceeded:        {false, "Spawn with isolation shared or worktree, or ask the user to free workspace quota.", "the chat owner's workspace quota is used up, so the child's workspace was not built"},
	spawnCreationLimit:        {false, "Do not repeat this call before the time that the error names. Use an agent that you have, or do the work in this chat.", ""},
	spawnWorkspaceUnavailable: {true, "Call spawn_agent again later, or spawn with isolation shared.", "the child's workspace or worktree could not be prepared"},
	spawnHookDenied:           {false, "Change the prompt to address the denial, or do the work in this chat.", ""},
	spawnParentArchived:       {false, "Stop. An archived chat can't spawn a child agent.", "cannot create a child agent because the parent chat is archived"},
	spawnInternalError:        {true, "Call spawn_agent again. If it fails again, do the work in this chat.", "spawn_agent failed because of an internal error"},
}

// forkSpawnError adds what the model needs to act on to a spawn error.
type forkSpawnError struct {
	code, field, text string
	limit             *int
	err               error
}

func (e *forkSpawnError) Error() string { return e.err.Error() }

func (e *forkSpawnError) Unwrap() error { return e.err }

// forkSpawnFailure returns err with a code of spawnFailureClasses. field is
// the argument at fault, or "", and limit the limit that was hit, or nil. text
// replaces the text of an err that the model must not read.
func forkSpawnFailure(code, field string, limit *int, err error, text ...string) error {
	failure := &forkSpawnError{code: code, field: field, limit: limit, err: err}
	if len(text) > 0 {
		failure.text = text[0]
	}
	return failure
}

type forkSpawnTextErrorsKey struct{}

// withForkSpawnTextErrors keeps the text errors of spawn_agent for a caller
// that is not the spawn_agent tool, such as the Task tool.
func withForkSpawnTextErrors(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkSpawnTextErrorsKey{}, true)
}

func (p *Server) forkSpawnFailuresEnabled(ctx context.Context) bool {
	return ctx.Value(forkSpawnTextErrorsKey{}) == nil && p.experiments.Enabled(codersdk.ExperimentForkSpawnFailures)
}

// forkSpawnErrorResponse is the result of a spawn_agent call that failed with
// err. It uses the text of the typed error and not of the errors around it,
// because a failed rollback adds its database error there.
func (p *Server) forkSpawnErrorResponse(ctx context.Context, err error) fantasy.ToolResponse {
	if !p.forkSpawnFailuresEnabled(ctx) {
		return fantasy.NewTextErrorResponse(err.Error())
	}
	failure := &forkSpawnError{code: spawnInternalError, err: err}
	if denied, ok := errors.AsType[*chathooks.UserPromptDeniedError](err); ok {
		failure = &forkSpawnError{code: spawnHookDenied, field: "prompt", err: denied}
	} else if errors.Is(err, chatstate.ErrChatFamilyArchived) {
		failure.code = spawnParentArchived
	} else {
		errors.As(err, &failure)
	}
	class := spawnFailureClasses[failure.code]
	text := failure.Error()
	if fixed := cmp.Or(failure.text, class.text); fixed != "" {
		p.logger.Warn(ctx, "spawn_agent failed", slog.F("code", failure.code), slog.Error(err))
		text = fixed
	}
	result := map[string]any{
		"code":      failure.code,
		"error":     text,
		"next_step": class.nextStep,
		"retryable": class.retryable,
	}
	if failure.field != "" {
		result["field"] = failure.field
	}
	if failure.limit != nil {
		result["limit"] = *failure.limit
	}
	resp := toolJSONErrorResponse(result)
	if len(resp.Content) <= forkclijournal.MaxErrorMessage {
		return resp
	}
	// The journal would cut the JSON, and the chat could not show it. Find the
	// first length of the error text that is too long, and use one rune less.
	cut := func(runes int) fantasy.ToolResponse {
		result["error"] = stringutil.Truncate(text, runes, stringutil.TruncateWithEllipsis)
		return toolJSONErrorResponse(result)
	}
	return cut(sort.Search(forkclijournal.MaxErrorMessage, func(runes int) bool {
		return len(cut(runes).Content) > forkclijournal.MaxErrorMessage
	}) - 1)
}
