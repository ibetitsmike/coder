package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"time"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/toolschema"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
)

// forkCLIShellAsyncAfterDefault is how long a bash command runs in the
// foreground when the call sets no async_after_ms. After it the command
// keeps running and the call returns a process ID.
const forkCLIShellAsyncAfterDefault = 60 * time.Second

// forkCLIShellHooks runs the tool use hooks of one bash call. Hooks see the
// call once, as an execute call, so policies written for execute apply to
// bash unchanged. The bash call keeps its own name, call ID and description
// for the transcript. The tool calls a script makes run their own hooks
// through the dispatcher, and a control action runs the hooks of its tool
// under the tool's own name, through the dispatcher on the server and
// through preClientTool and postClientTool on the client, so every hook
// runs once per call.
//
// The caller must use Pre and Post instead of the generic pre and post tool
// use hooks for a bash call, never both.
type forkCLIShellHooks struct {
	Hooks *chathooks.Trigger
	Chat  chathooks.Chat
	// Admit is the policy that decides whether the shell may run the input,
	// such as a mode that limits the shell or a rule that a command runs in
	// the foreground. It checks the call before the hooks run and again
	// after a hook rewrites it, so no rewrite gets more than the policy
	// allows. Nil refuses every call.
	Admit func(forkCLIShellInput) error
}

// forkCLIShellInput is the input of a bash call. A nil AsyncAfterMS means
// forkCLIShellAsyncAfterDefault.
type forkCLIShellInput struct {
	Command      string `json:"command"`
	Description  string `json:"description"`
	AsyncAfterMS *int64 `json:"async_after_ms,omitempty"`
}

// forkCLIShellPreflight is the outcome of the pre tool use hooks of a bash
// call. When Result is set the call does not run and Result is its result.
// Err fails the turn, as a hook dispatch failure does for a model call.
type forkCLIShellPreflight struct {
	Call        fantasy.ToolCallContent
	Input       forkCLIShellInput
	Result      *fantasy.ToolResultContent
	HookResults []*chathooks.Result
	Err         error
}

// forkCLIExecuteOverride is the execute input a hook returns. Workdir is
// decoded only to refuse it, because bash has no working directory field.
type forkCLIExecuteOverride struct {
	Command         *string         `json:"command"`
	Timeout         *string         `json:"timeout"`
	WorkDir         json.RawMessage `json:"workdir"`
	RunInBackground *bool           `json:"run_in_background"`
}

var (
	forkCLIShellInputKeys = map[string]any{
		"command": map[string]any{}, "description": map[string]any{}, "async_after_ms": map[string]any{},
	}
	forkCLIExecuteInputKeys = map[string]any{
		"command": map[string]any{}, "timeout": map[string]any{}, "workdir": map[string]any{}, "run_in_background": map[string]any{},
	}
)

func (h forkCLIShellHooks) Pre(ctx context.Context, call fantasy.ToolCallContent) forkCLIShellPreflight {
	refuse := func(message string) forkCLIShellPreflight {
		return forkCLIShellPreflight{Result: forkCLIShellRefusal(call, message)}
	}
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return refuse("invalid input: " + err.Error())
	}
	if err := h.admit(input); err != nil {
		return refuse(err.Error())
	}
	presented, err := json.Marshal(forkCLIExecuteView(input))
	if err != nil {
		return refuse("invalid input: " + err.Error())
	}
	if ctx.Err() != nil {
		return refuse("the call was canceled before it started")
	}
	preflight, err := h.Hooks.PreflightPendingToolCalls(ctx, h.Chat, []fantasy.ToolCallContent{{
		ToolCallID: call.ToolCallID,
		ToolName:   chattool.ExecuteToolName,
		Input:      string(presented),
	}})
	if err != nil && ctx.Err() != nil {
		return refuse("the call was canceled before it started")
	}
	if err != nil {
		return forkCLIShellPreflight{Err: chathooks.GenerationDispatchError(agenthooks.EventPreToolUse, err)}
	}
	out := forkCLIShellPreflight{Call: call, Input: input, HookResults: preflight.Results}
	if len(preflight.Denied) > 0 {
		denied := preflight.Denied[0]
		denied.ToolName = call.ToolName
		out.Result = &denied
		return out
	}
	override, overridden := preflight.Overrides[call.ToolCallID]
	if !overridden {
		return out
	}
	rewritten, err := forkCLIApplyExecuteOverride(input, override)
	if err != nil {
		out.Err = xerrors.Errorf("hook input override for tool %s: %w", chattool.ExecuteToolName, err)
		return out
	}
	if err := h.admit(rewritten); err != nil {
		refused := refuse("the hook's rewrite is not allowed: " + err.Error())
		refused.HookResults = out.HookResults
		return refused
	}
	encoded, err := json.Marshal(rewritten)
	if err != nil {
		out.Err = xerrors.Errorf("encode rewritten bash input: %w", err)
		return out
	}
	out.Input = rewritten
	out.Call.Input = string(encoded)
	return out
}

// Post runs the post tool use hooks for the result of a bash call, presented
// as the result of an execute call.
func (h forkCLIShellHooks) Post(ctx context.Context, result fantasy.ToolResultContent) ([]*chathooks.Result, error) {
	result.ToolName = chattool.ExecuteToolName
	results, err := h.Hooks.PostToolUseResults(ctx, h.Chat, []fantasy.Content{result})
	if err != nil {
		return results, chathooks.GenerationDispatchError(agenthooks.EventPostToolUse, err)
	}
	return results, nil
}

// forkCLIShellRefusal is the error result of a bash call that does not run.
func forkCLIShellRefusal(call fantasy.ToolCallContent, message string) *fantasy.ToolResultContent {
	return &fantasy.ToolResultContent{
		ToolCallID: call.ToolCallID,
		ToolName:   call.ToolName,
		Result:     fantasy.ToolResultOutputContentError{Error: xerrors.New(message)},
	}
}

func (h forkCLIShellHooks) admit(input forkCLIShellInput) error {
	if h.Admit == nil {
		return xerrors.New("the shell is not available")
	}
	return h.Admit(input)
}

// forkCLIExecuteView is the execute input hooks see for a bash input. A
// threshold of zero runs the command in the background, which execute says
// with run_in_background. Otherwise the threshold is execute's timeout,
// which hands the command off to the background when it expires.
func forkCLIExecuteView(input forkCLIShellInput) chattool.ExecuteArgs {
	view := chattool.ExecuteArgs{Command: input.Command}
	if input.AsyncAfterMS != nil && *input.AsyncAfterMS == 0 {
		background := true
		view.RunInBackground = &background
		return view
	}
	timeout := forkCLIShellAsyncAfter(input).String()
	view.Timeout = &timeout
	return view
}

func forkCLIShellAsyncAfter(input forkCLIShellInput) time.Duration {
	if input.AsyncAfterMS == nil {
		return forkCLIShellAsyncAfterDefault
	}
	return time.Duration(*input.AsyncAfterMS) * time.Millisecond
}

func forkCLIDecodeShellInput(raw []byte) (forkCLIShellInput, error) {
	var decoded struct {
		Command      *string `json:"command"`
		Description  *string `json:"description"`
		AsyncAfterMS *int64  `json:"async_after_ms"`
	}
	if err := forkCLIDecodeStrict(forkCLIShellInputKeys, raw, &decoded); err != nil {
		return forkCLIShellInput{}, err
	}
	switch {
	case decoded.Command == nil:
		return forkCLIShellInput{}, xerrors.New("command is required")
	case decoded.Description == nil:
		return forkCLIShellInput{}, xerrors.New("description is required")
	case decoded.AsyncAfterMS != nil && *decoded.AsyncAfterMS < 0:
		return forkCLIShellInput{}, xerrors.New("async_after_ms must not be negative")
	case decoded.AsyncAfterMS != nil && *decoded.AsyncAfterMS > math.MaxInt64/int64(time.Millisecond):
		return forkCLIShellInput{}, xerrors.New("async_after_ms is too large")
	}
	return forkCLIShellInput{
		Command:      *decoded.Command,
		Description:  *decoded.Description,
		AsyncAfterMS: decoded.AsyncAfterMS,
	}, nil
}

// forkCLIApplyExecuteOverride maps an execute input a hook returned back to
// a bash input. The override replaces the presented input, as it does for
// execute. The description stays, because execute has none. An override
// bash cannot express fails.
func forkCLIApplyExecuteOverride(original forkCLIShellInput, raw json.RawMessage) (forkCLIShellInput, error) {
	var override forkCLIExecuteOverride
	if err := forkCLIDecodeStrict(forkCLIExecuteInputKeys, raw, &override); err != nil {
		return forkCLIShellInput{}, err
	}
	if override.Command == nil {
		return forkCLIShellInput{}, xerrors.New("command is required")
	}
	if len(override.WorkDir) > 0 && !bytes.Equal(override.WorkDir, []byte("null")) {
		return forkCLIShellInput{}, xerrors.New("bash does not support workdir")
	}
	rewritten := forkCLIShellInput{Command: *override.Command, Description: original.Description}
	background := override.RunInBackground != nil && *override.RunInBackground
	var timeout *time.Duration
	if override.Timeout != nil {
		parsed, err := forkCLIParseMilliseconds(*override.Timeout)
		if err != nil {
			return forkCLIShellInput{}, err
		}
		// A foreground execute call with a zero timeout ends at once. Bash
		// has no such call, and only run_in_background asks for the
		// background.
		if parsed == 0 && !background {
			return forkCLIShellInput{}, xerrors.Errorf("timeout %q is zero; use run_in_background for the background", *override.Timeout)
		}
		timeout = &parsed
	}
	switch {
	case background:
		zero := int64(0)
		rewritten.AsyncAfterMS = &zero
	case timeout == nil:
	case original.AsyncAfterMS == nil && *timeout == forkCLIShellAsyncAfterDefault:
		// The hook kept the default it was shown.
	default:
		ms := timeout.Milliseconds()
		rewritten.AsyncAfterMS = &ms
	}
	return rewritten, nil
}

// forkCLIParseMilliseconds parses an execute timeout the way execute does
// and refuses one that is negative, that time.ParseDuration rounds, or that
// is not a whole number of milliseconds, so a rewrite never changes the
// threshold without saying so.
func forkCLIParseMilliseconds(text string) (time.Duration, error) {
	// The exact parse is arbitrary precision, so its input is bounded first.
	// The longest time.Duration.String output is 25 bytes. The value is not
	// echoed.
	if len(text) > forkCLITimeoutMaxBytes {
		return 0, xerrors.Errorf("timeout is longer than %d bytes", forkCLITimeoutMaxBytes)
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return 0, xerrors.Errorf("invalid timeout %q: %w", text, err)
	}
	exact, ok := forkCLIExactNanoseconds(text)
	switch {
	case !ok || exact.Cmp(new(big.Rat).SetInt64(int64(parsed))) != 0:
		return 0, xerrors.Errorf("timeout %q is not a whole number of nanoseconds", text)
	case parsed < 0:
		return 0, xerrors.Errorf("timeout %q must not be negative", text)
	case parsed%time.Millisecond != 0:
		return 0, xerrors.Errorf("timeout %q is not a whole number of milliseconds", text)
	}
	return parsed, nil
}

const forkCLITimeoutMaxBytes = 128

var forkCLIDurationUnits = map[string]int64{
	"ns": int64(time.Nanosecond), "us": int64(time.Microsecond), "\u00b5s": int64(time.Microsecond),
	"\u03bcs": int64(time.Microsecond), "ms": int64(time.Millisecond), "s": int64(time.Second),
	"m": int64(time.Minute), "h": int64(time.Hour),
}

// forkCLIExactNanoseconds reads a duration in the syntax of
// time.ParseDuration as an exact number of nanoseconds, without rounding.
func forkCLIExactNanoseconds(text string) (*big.Rat, bool) {
	total := new(big.Rat)
	if text == "0" {
		return total, true
	}
	negative := false
	if text != "" && (text[0] == '-' || text[0] == '+') {
		negative = text[0] == '-'
		text = text[1:]
	}
	if text == "" {
		return nil, false
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	for text != "" {
		i := 0
		for i < len(text) && isDigit(text[i]) {
			i++
		}
		whole := text[:i]
		fraction := ""
		if i < len(text) && text[i] == '.' {
			j := i + 1
			for j < len(text) && isDigit(text[j]) {
				j++
			}
			fraction = text[i+1 : j]
			i = j
		}
		if whole == "" && fraction == "" {
			return nil, false
		}
		j := i
		for j < len(text) && text[j] != '.' && !isDigit(text[j]) {
			j++
		}
		unit, ok := forkCLIDurationUnits[text[i:j]]
		if !ok {
			return nil, false
		}
		numerator, ok := new(big.Int).SetString("0"+whole+fraction, 10)
		if !ok {
			return nil, false
		}
		denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(fraction))), nil)
		value := new(big.Rat).SetFrac(numerator.Mul(numerator, big.NewInt(unit)), denominator)
		total.Add(total, value)
		text = text[j:]
	}
	if negative {
		total.Neg(total)
	}
	return total, true
}

// forkCLIDecodeStrict decodes one JSON object into target. It refuses keys
// that differ from a known key only by case, repeated keys, unknown keys
// and trailing data.
func forkCLIDecodeStrict(keys map[string]any, raw []byte, target any) error {
	if err := toolschema.ValidateUnambiguous(keys, raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return xerrors.New("unexpected data after the input")
	}
	return nil
}
