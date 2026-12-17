package chatd

// This file is fork code: the fork-spawn-failures experiment. A failed
// builtin spawn_agent call returns a JSON error the model can act on: a
// stable code, a safe message, whether a retry can succeed, the field or limit
// at fault and a next step. Errors are typed where they arise, so nothing here
// matches error text. With the experiment off every error keeps its text.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"

	"charm.land/fantasy"
	"github.com/google/jsonschema-go/jsonschema"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/toolschema"
	"github.com/coder/coder/v2/codersdk"
)

// Stable codes of a spawn_agent failure.
const (
	spawnFailureMalformedInput       = "malformed_input"
	spawnFailureInvalidArgument      = "invalid_argument"
	spawnFailureDepthExceeded        = "depth_exceeded"
	spawnFailurePolicyDenied         = "policy_denied"
	spawnFailureTypeUnavailable      = "type_unavailable"
	spawnFailureModelUnavailable     = "model_unavailable"
	spawnFailureCapacityExceeded     = "capacity_exceeded"
	spawnFailureQuotaExceeded        = "quota_exceeded"
	spawnFailureWorkspaceUnavailable = "workspace_unavailable"
	spawnFailureHookDenied           = "hook_denied"
	spawnFailureHookFailed           = "hook_failed"
	spawnFailureParentArchived       = "parent_archived"
	spawnFailureReplayConflict       = "replay_conflict"
	spawnFailureInternal             = "internal_error"
)

// forkSpawnError is a classified spawn_agent failure. Error returns the text
// the failure had before the experiment, so callers that print it, and the
// experiment off, see no change. message is what the model sees instead.
type forkSpawnError struct {
	code      string
	message   string
	retryable bool
	field     string
	limit     *int
	expected  []string
	schema    map[string]any
	nextStep  string
	legacy    string
	cause     error
}

func (e *forkSpawnError) Error() string { return e.legacy }

func (e *forkSpawnError) Unwrap() error { return e.cause }

func (e *forkSpawnError) result() map[string]any {
	result := map[string]any{
		"code":      e.code,
		"error":     e.message,
		"next_step": e.nextStep,
		"retryable": e.retryable,
	}
	if e.field != "" {
		result["field"] = e.field
	}
	if e.limit != nil {
		result["limit"] = *e.limit
	}
	if len(e.expected) > 0 {
		result["expected"] = e.expected
	}
	if len(e.schema) > 0 {
		result["schema"] = e.schema
	}
	return result
}

func (e *forkSpawnError) json() string {
	data, err := json.Marshal(e.result())
	if err != nil {
		return `{"code":"internal_error"}`
	}
	return string(data)
}

// spawnInvalidArgument reports an argument the model can fix. message is the
// error text, which names only the call's own values.
func spawnInvalidArgument(field string, expected []string, message string) error {
	next := "Fix " + field + " and call spawn_agent again."
	if len(expected) > 0 {
		next = "Set " + field + " to one of the expected values and call spawn_agent again."
	}
	if field == "" {
		next = "Fix the arguments to match the spawn_agent schema and call spawn_agent again."
	}
	return &forkSpawnError{
		code: spawnFailureInvalidArgument, message: message, field: field,
		expected: expected, nextStep: next, legacy: message,
	}
}

// spawnModelUnavailable reports a model that does not exist or cannot be
// used. message is what the model sees; cause keeps the error text.
func spawnModelUnavailable(field, message string, cause error) error {
	return &forkSpawnError{
		code: spawnFailureModelUnavailable, message: message, field: field,
		nextStep: "Call " + listSubagentModelsToolName + " and spawn with a listed model, or omit the model to use the default.",
		legacy:   cause.Error(), cause: cause,
	}
}

// spawnPolicyDenied reports a parent that may never spawn this child.
func spawnPolicyDenied(message string) error {
	return &forkSpawnError{
		code: spawnFailurePolicyDenied, message: message,
		nextStep: "Do the work in this chat; this chat cannot spawn this child.",
		legacy:   message,
	}
}

// spawnDepthExceeded reports a parent at the deepest allowed level.
func spawnDepthExceeded(message string, maxDepth int) error {
	return &forkSpawnError{
		code: spawnFailureDepthExceeded, message: message, limit: &maxDepth,
		nextStep: "Do the work in this chat; it is at the maximum subagent depth.",
		legacy:   message,
	}
}

// spawnCapacityExceeded reports a family at its live subagent limit, which
// frees up as children finish.
func spawnCapacityExceeded(message string, maxLive int) error {
	return &forkSpawnError{
		code: spawnFailureCapacityExceeded, message: message, limit: &maxLive, retryable: true,
		nextStep: "Wait for a live child with wait_agent, or archive one you no longer need, then call spawn_agent again.",
		legacy:   message,
	}
}

// spawnQuotaExceeded reports a child's workspace whose build Coder refused
// because the chat owner's workspace quota is used up. Unlike the live
// subagent limit, quota does not free up as children finish, so a retry of
// the same call does not help. budget is the owner's allowance, when known.
func spawnQuotaExceeded(budget *int, cause error) error {
	return &forkSpawnError{
		code:    spawnFailureQuotaExceeded,
		message: "the chat owner's workspace quota is used up, so the child's workspace could not be built",
		field:   "isolation", limit: budget,
		nextStep: "Spawn with isolation shared or worktree, or ask the user to free workspace quota.",
		legacy:   cause.Error(), cause: cause,
	}
}

// spawnWorkspaceCreateRefused reports a child's workspace that Coder refused
// to create for a reason a retry of the same call does not change. message
// and nextStep are fixed text; cause keeps the error text.
func spawnWorkspaceCreateRefused(code, message, nextStep string, cause error) error {
	return &forkSpawnError{
		code: code, message: message, field: "isolation", nextStep: nextStep,
		legacy: cause.Error(), cause: cause,
	}
}

// spawnInvalidParameters reports input that does not decode into the
// spawn_agent arguments. The decoder's text can quote the input, so the
// model sees fixed text; cause keeps the error text.
func spawnInvalidParameters(cause error) error {
	return &forkSpawnError{
		code:     spawnFailureInvalidArgument,
		message:  "the input does not decode into the spawn_agent arguments",
		nextStep: "Fix the arguments to match the spawn_agent schema and call spawn_agent again.",
		legacy:   fmt.Sprintf("invalid parameters: %s", cause), cause: cause,
	}
}

// spawnTypeUnavailable reports a type that exists but cannot be spawned now.
func spawnTypeUnavailable(message string) error {
	return &forkSpawnError{
		code: spawnFailureTypeUnavailable, message: message,
		nextStep: "Spawn another type listed in the spawn_agent description, or do the work in this chat.",
		legacy:   message,
	}
}

// spawnHookFailed reports a lifecycle hook whose result could not be used.
// The hook's own text stays out of the model's view.
func spawnHookFailed(cause error) error {
	return &forkSpawnError{
		code: spawnFailureHookFailed, message: "a lifecycle hook returned a prompt override that could not be used",
		nextStep: "Do the work in this chat, or ask the user to fix the hook.",
		legacy:   cause.Error(), cause: cause,
	}
}

// spawnWorkspaceRefused reports a workspace or worktree that cannot be
// prepared for this spawn. message names only the call's own values.
func spawnWorkspaceRefused(field, message string) error {
	return &forkSpawnError{
		code: spawnFailureWorkspaceUnavailable, message: message, field: field,
		nextStep: "Spawn with isolation shared, or do the work in this chat.",
		legacy:   message,
	}
}

// forkWorktreeRefused reports a worktree the workspace agent did not
// create. The model sees the agent's message, not its detail, which carries
// git output. A 5xx status is a setup failure in the workspace, such as a
// filesystem error, that a later call can get past; a 4xx status refuses
// the request itself.
func forkWorktreeRefused(status int, message string, cause error) error {
	if status >= http.StatusInternalServerError {
		return &forkSpawnError{
			code: spawnFailureWorkspaceUnavailable, message: message, field: "isolation",
			retryable: true,
			nextStep:  "Call spawn_agent again later, or spawn with isolation shared.",
			legacy:    cause.Error(), cause: cause,
		}
	}
	return &forkSpawnError{
		code: spawnFailureWorkspaceUnavailable, message: message, field: "isolation",
		nextStep: "Spawn with isolation shared, or do the work in this chat.",
		legacy:   cause.Error(), cause: cause,
	}
}

// spawnWorkspaceUnavailable classifies a failure to prepare the child's
// workspace or worktree. A failure classifySpawnFailure knows keeps its
// class. Any other is masked, because its text can carry agent or
// provisioner output.
func spawnWorkspaceUnavailable(cause error) error {
	if cause == nil {
		return nil
	}
	if errors.As(cause, new(*forkSpawnError)) {
		return cause
	}
	if errors.As(cause, new(*chathooks.UserPromptDeniedError)) {
		return cause
	}
	if errors.Is(cause, chatstate.ErrChatFamilyArchived) {
		return cause
	}
	return &forkSpawnError{
		code: spawnFailureWorkspaceUnavailable, message: "the child's workspace or worktree could not be prepared",
		retryable: true,
		nextStep:  "Call spawn_agent again later, or spawn with isolation shared.",
		legacy:    cause.Error(), cause: cause,
	}
}

// spawnReplayConflict reports a replayed spawn_agent call that met the state
// of another run of the same call.
func spawnReplayConflict(message string, retryable bool, nextStep string) error {
	return &forkSpawnError{
		code: spawnFailureReplayConflict, message: message, retryable: retryable,
		nextStep: nextStep, legacy: message,
	}
}

// classifySpawnFailure returns the class of a spawn_agent failure. An error
// nobody typed is masked: its text can carry database or provider details.
func (p *Server) classifySpawnFailure(ctx context.Context, err error) *forkSpawnError {
	if typed, ok := errors.AsType[*forkSpawnError](err); ok {
		return typed
	}
	if denied, ok := errors.AsType[*chathooks.UserPromptDeniedError](err); ok {
		message := denied.UserMessage
		if message == "" {
			message = "a lifecycle hook denied the child's prompt"
		}
		return &forkSpawnError{
			code: spawnFailureHookDenied, message: message, field: "prompt",
			nextStep: "Change the prompt to address the hook's message, or do the work in this chat.",
			legacy:   err.Error(), cause: err,
		}
	}
	if errors.Is(err, chatstate.ErrChatFamilyArchived) {
		return &forkSpawnError{
			code: spawnFailureParentArchived, message: "this chat is archived and cannot create child agents",
			nextStep: "Stop spawning; this chat family is archived.",
			legacy:   err.Error(), cause: err,
		}
	}
	p.logger.Warn(ctx, "spawn_agent failed", slog.Error(err))
	return &forkSpawnError{
		code: spawnFailureInternal, message: "spawn_agent failed because of an internal error", retryable: true,
		nextStep: "Call spawn_agent again; if it fails again, do the work in this chat.",
		legacy:   err.Error(), cause: err,
	}
}

type forkLegacySpawnFailuresKey struct{}

// withForkLegacySpawnFailures marks a spawn whose caller reads the failure as
// text, such as the Task tool, which keeps its own error contract.
func withForkLegacySpawnFailures(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkLegacySpawnFailuresKey{}, true)
}

func (p *Server) forkSpawnFailuresActive(ctx context.Context) bool {
	legacy, _ := ctx.Value(forkLegacySpawnFailuresKey{}).(bool)
	return !legacy && p.experiments.Enabled(codersdk.ExperimentForkSpawnFailures)
}

// forkSpawnErrorResponse is the tool response of a failed spawn_agent call.
func (p *Server) forkSpawnErrorResponse(ctx context.Context, err error) fantasy.ToolResponse {
	if !p.forkSpawnFailuresActive(ctx) {
		return fantasy.NewTextErrorResponse(err.Error())
	}
	return toolJSONErrorResponse(p.classifySpawnFailure(ctx, err).result())
}

// forkSpawnInputFailure rejects malformed or schema-invalid input of the
// builtin spawn_agent with a structured error, before hooks or execution.
// ok is false for any other call, for valid input and with the experiment
// off, so the generic rejection applies.
func forkSpawnInputFailure(prepared turnEnvironment, toolCall fantasy.ToolCallContent) (fantasy.ToolResultContent, bool) {
	if !prepared.ForkSpawnFailures || toolCall.ToolName != spawnAgentToolName || !prepared.BuiltinToolNames[spawnAgentToolName] {
		return fantasy.ToolResultContent{}, false
	}
	var failure *forkSpawnError
	// chatloop answers calls cut off by the provider's output limit, the one
	// positive sign of harness truncation, before this runs. Here only the
	// bytes are known, so bad JSON is malformed_input from the model.
	if !json.Valid([]byte(toolCall.Input)) {
		failure = &forkSpawnError{
			code:     spawnFailureMalformedInput,
			message:  spawnMalformedInputMessage(inspectMalformedToolInput(toolCall.Input)),
			nextStep: "Call spawn_agent again with one JSON object that matches its schema.",
		}
	} else if err := validateBuiltinToolInput(prepared, spawnAgentToolName, []byte(toolCall.Input)); err != nil {
		// The generic check decides what is rejected; this only names the
		// field at fault.
		for _, tool := range prepared.Tools {
			if info := tool.Info(); info.Name == spawnAgentToolName {
				failure = spawnInputSchemaFailure(info, []byte(toolCall.Input))
				break
			}
		}
		if failure == nil {
			failure = &forkSpawnError{
				code:     spawnFailureInvalidArgument,
				message:  "the input does not match the spawn_agent schema",
				schema:   map[string]any{"type": "object", "required": spawnRequired(prepared)},
				nextStep: "Fix the arguments to match the spawn_agent schema and call spawn_agent again.",
			}
		}
	}
	if failure == nil {
		return fantasy.ToolResultContent{}, false
	}
	return fantasy.ToolResultContent{
		ToolCallID: toolCall.ToolCallID,
		ToolName:   toolCall.ToolName,
		Result:     fantasy.ToolResultOutputContentError{Error: xerrors.New(failure.json())},
	}, true
}

// spawnMalformedInputMessage describes input that is not one JSON value.
// It leaves out the decoder's text, which quotes bytes of the input.
func spawnMalformedInputMessage(m malformedToolInput) string {
	var message string
	switch {
	case m.NoInput:
		message = "the call had no input"
	case m.Truncated:
		message = fmt.Sprintf("the input ended after %d bytes, before the JSON value was complete", m.Bytes)
	case m.ConcatenatedValues > 0:
		message = fmt.Sprintf("the %d bytes received hold %d concatenated JSON values, not one object", m.Bytes, m.ConcatenatedValues)
	default:
		message = fmt.Sprintf("the %d bytes received are not valid JSON (byte offset %d)", m.Bytes, m.Offset)
	}
	return message
}

// spawnRequired returns the required properties of the spawn_agent schema.
func spawnRequired(prepared turnEnvironment) []string {
	for _, tool := range prepared.Tools {
		if info := tool.Info(); info.Name == spawnAgentToolName {
			return info.Required
		}
	}
	return nil
}

// spawnInputSchemaFailure validates input against the spawn_agent schema and
// names the first field at fault: a missing required field in schema order,
// then an invalid property in name order.
func spawnInputSchemaFailure(info fantasy.ToolInfo, input []byte) *forkSpawnError {
	if err := toolschema.ValidateUnambiguous(info.Parameters, input); err != nil {
		// The validator's text quotes the input's key, so only a declared
		// property name is reported.
		return &forkSpawnError{
			code:     spawnFailureMalformedInput,
			message:  "the input repeats a property, or spells one with different case than the schema",
			field:    spawnAmbiguousProperty(info, input),
			nextStep: "Send each property once, spelled as in the spawn_agent schema, and call spawn_agent again.",
		}
	}
	properties, err := spawnSchemaProperties(info)
	if err != nil {
		// validateBuiltinToolInput reports a schema that does not compile.
		return nil
	}
	var value any
	if err := json.Unmarshal(input, &value); err != nil {
		return nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return &forkSpawnError{
			code:     spawnFailureMalformedInput,
			message:  fmt.Sprintf("the input is a JSON %s, not an object", jsonTypeName(value)),
			schema:   map[string]any{"type": "object", "required": info.Required},
			nextStep: "Call spawn_agent again with one JSON object that matches its schema.",
		}
	}
	for _, name := range info.Required {
		if _, present := object[name]; !present {
			return &forkSpawnError{
				code:     spawnFailureInvalidArgument,
				message:  name + " is required",
				field:    name,
				schema:   spawnPropertyFragment(info, name),
				nextStep: "Call spawn_agent again with " + name + " set.",
			}
		}
	}
	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		property, declared := properties[name]
		if !declared {
			continue
		}
		if err := property.Validate(object[name]); err != nil {
			// The validator's text quotes the value, so the message is
			// fixed text and the schema fragment says what is expected.
			fragment := spawnPropertyFragment(info, name)
			failure := &forkSpawnError{
				code:     spawnFailureInvalidArgument,
				message:  name + " does not match its schema",
				field:    name,
				schema:   fragment,
				nextStep: "Fix " + name + " to match its schema and call spawn_agent again.",
			}
			if typ, ok := fragment["type"].(string); ok && !spawnSchemaTypeMatches(typ, object[name]) {
				failure.message = name + " must be a JSON " + typ
			} else if enum, ok := fragment["enum"].([]string); ok {
				failure.message = name + " is not one of the expected values"
				failure.expected = enum
				failure.nextStep = "Set " + name + " to one of the expected values and call spawn_agent again."
			}
			return failure
		}
	}
	return nil
}

// spawnSchemaProperties compiles each declared property of the spawn_agent
// schema on its own, as validateBuiltinToolInput compiles the whole schema.
func spawnSchemaProperties(info fantasy.ToolInfo) (map[string]*jsonschema.Resolved, error) {
	schemaJSON, err := json.Marshal(info.Parameters)
	if err != nil {
		return nil, xerrors.Errorf("marshal tool schema: %w", err)
	}
	var properties map[string]*jsonschema.Schema
	if err := json.Unmarshal(schemaJSON, &properties); err != nil {
		return nil, xerrors.Errorf("decode tool schema: %w", err)
	}
	resolved := make(map[string]*jsonschema.Resolved, len(properties))
	for name, property := range properties {
		normalizeToolMapSchemas(property)
		compiled, err := property.Resolve(nil)
		if err != nil {
			return nil, xerrors.Errorf("compile schema of %s: %w", name, err)
		}
		resolved[name] = compiled
	}
	return resolved, nil
}

// spawnPropertyFragment returns the type and allowed values of a property,
// which is all of its schema the model needs to fix it.
func spawnPropertyFragment(info fantasy.ToolInfo, name string) map[string]any {
	property, ok := info.Parameters[name].(map[string]any)
	if !ok {
		return nil
	}
	fragment := map[string]any{}
	if typ, ok := property["type"]; ok {
		fragment["type"] = typ
	}
	if enum := spawnEnumValues(property["enum"]); len(enum) > 0 {
		fragment["enum"] = enum
	}
	return fragment
}

func spawnEnumValues(raw any) []string {
	switch values := raw.(type) {
	case []string:
		return slices.Clone(values)
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

// spawnAmbiguousProperty returns the declared property that a top-level key
// of input repeats or spells with different case, or "" when the ambiguity
// is deeper or names no declared property.
func spawnAmbiguousProperty(info fantasy.ToolInfo, input []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(input))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return ""
		}
		if _, declared := info.Parameters[key]; declared {
			if seen[key] {
				return key
			}
			seen[key] = true
			continue
		}
		for name := range info.Parameters {
			if strings.EqualFold(name, key) {
				return name
			}
		}
	}
	return ""
}

// spawnSchemaTypeMatches reports whether a decoded value has the JSON schema
// type typ.
func spawnSchemaTypeMatches(typ string, value any) bool {
	switch typ {
	case "integer":
		number, ok := value.(float64)
		return ok && number == math.Trunc(number)
	case "object":
		_, ok := value.(map[string]any)
		return ok
	default:
		return jsonTypeName(value) == typ
	}
}

func jsonTypeName(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	default:
		return "value"
	}
}
