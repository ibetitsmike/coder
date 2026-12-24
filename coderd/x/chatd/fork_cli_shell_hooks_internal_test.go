package chatd

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

func forkCLIAllowShell(forkCLIShellInput) error { return nil }

func newForkCLIShellHooks(hooks *chathooks.Trigger) forkCLIShellHooks {
	return forkCLIShellHooks{
		Hooks: hooks,
		Chat:  chathooks.Chat{ID: uuid.New(), OwnerID: uuid.New()},
		Admit: forkCLIAllowShell,
	}
}

func forkCLIBashCall(input string) fantasy.ToolCallContent {
	return fantasy.ToolCallContent{ToolCallID: uuid.NewString(), ToolName: "bash", Input: input}
}

func forkCLIAllowOverride(override string) string {
	return `{"permission":{"decision":"allow","input_override":` + override + `}}`
}

func forkCLIAsync(ms int64) *int64 { return &ms }

func requireForkCLIShellRefused(t *testing.T, call fantasy.ToolCallContent, pre forkCLIShellPreflight, text string) {
	t.Helper()
	require.NoError(t, pre.Err)
	require.NotNil(t, pre.Result)
	require.Equal(t, call.ToolCallID, pre.Result.ToolCallID)
	require.Equal(t, "bash", pre.Result.ToolName)
	output, ok := pre.Result.Result.(fantasy.ToolResultOutputContentError)
	require.True(t, ok, "result is %T", pre.Result.Result)
	require.Contains(t, output.Error.Error(), text)
}

// TestForkCLIShellHooksOncePerCall runs a bash call the way the shell runs
// it: the bash pre hooks, the script's tool calls, then the bash post hooks.
// A hook that sees every event sees the bash call once before and once after
// as execute, and each inner call once before and once after.
func TestForkCLIShellHooksOncePerCall(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	hooks, consumer := newForkCLIEventHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, "{}"
	})
	shell := newForkCLIShellHooks(hooks)
	first, second := newForkCLITestTool("write_file"), newForkCLITestTool("edit_files")
	d := newForkCLITestDispatcher(t, hooks, first, second)
	d.HookChat = shell.Chat
	call := forkCLIBashCall(`{"command":"./run.sh","description":"Run the script"}`)

	pre := shell.Pre(ctx, call)
	require.NoError(t, pre.Err)
	require.Nil(t, pre.Result)
	require.Equal(t, call, pre.Call)
	require.Len(t, pre.HookResults, 1)

	c := newForkCLICoordinator(ctx, d, forkCLITestGrant(t, d), 4)
	inner := []forkCLIInvocation{forkCLITestCall("write_file", `{}`), forkCLITestCall("edit_files", `{}`)}
	done := []<-chan forkCLIOutcome{goForkCLICall(ctx, c, inner[0]), goForkCLICall(ctx, c, inner[1])}
	for _, ch := range done {
		outcome := testutil.RequireReceive(ctx, t, ch)
		require.NoError(t, outcome.Err)
		require.Equal(t, forkclitool.CallCompleted, outcome.Result.Status)
	}
	c.Close()

	post, err := shell.Post(ctx, fantasy.ToolResultContent{
		ToolCallID: call.ToolCallID,
		ToolName:   call.ToolName,
		Result:     fantasy.ToolResultOutputContentText{Text: "script output"},
	})
	require.NoError(t, err)
	require.Len(t, post, 1)

	events := consumer.recorded()
	require.Len(t, events, 6)
	outer := []forkCLIHookEvent{events[0], events[len(events)-1]}
	require.Equal(t, agenthooks.EventPreToolUse, outer[0].Type)
	require.Equal(t, `{"command":"./run.sh","timeout":"1m0s"}`, outer[0].Input)
	require.Equal(t, agenthooks.EventPostToolUse, outer[1].Type)
	require.Contains(t, outer[1].Response, "script output")
	for _, event := range outer {
		require.Equal(t, chattool.ExecuteToolName, event.ToolName)
		require.Equal(t, call.ToolCallID, event.ToolUseID)
		require.Equal(t, shell.Chat.OwnerID, event.OwnerID)
	}
	counts := map[string]int{}
	for _, event := range events {
		require.NotEqual(t, "bash", event.ToolName)
		counts[string(event.Type)+" "+event.ToolName+" "+event.ToolUseID]++
	}
	for i, name := range []string{"write_file", "edit_files"} {
		require.Equal(t, 1, counts[string(agenthooks.EventPreToolUse)+" "+name+" "+inner[i].RequestID.String()])
		require.Equal(t, 1, counts[string(agenthooks.EventPostToolUse)+" "+name+" "+inner[i].RequestID.String()])
	}
	require.Equal(t, 1, counts[string(agenthooks.EventPreToolUse)+" execute "+call.ToolCallID])
	require.Equal(t, 1, counts[string(agenthooks.EventPostToolUse)+" execute "+call.ToolCallID])
}

// TestForkCLIShellHooksExecuteMatcher shows that a policy written for
// execute decides bash calls, and that a denial of an inner call leaves the
// bash call itself alone.
func TestForkCLIShellHooksExecuteMatcher(t *testing.T) {
	t.Parallel()

	policy := func(event forkCLIHookEvent) (int, string) {
		if event.ToolName == chattool.ExecuteToolName && strings.Contains(event.Input, "rm -rf") {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no deletes"}}`
		}
		if event.ToolName == "edit_files" {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"not second"}}`
		}
		return http.StatusOK, "{}"
	}

	t.Run("OuterDeny", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		hooks, consumer := newForkCLIHookTrigger(t, policy)
		call := forkCLIBashCall(`{"command":"rm -rf /","description":"Clean up"}`)

		pre := newForkCLIShellHooks(hooks).Pre(ctx, call)

		requireForkCLIShellRefused(t, call, pre, "no deletes")
		require.Len(t, pre.HookResults, 1)
		require.Len(t, consumer.recorded(), 1)
	})

	t.Run("InnerDeny", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		hooks, consumer := newForkCLIHookTrigger(t, policy)
		shell := newForkCLIShellHooks(hooks)
		second := newForkCLITestTool("edit_files")
		d := newForkCLITestDispatcher(t, hooks, second)
		call := forkCLIBashCall(`{"command":"./run.sh","description":"Run"}`)

		pre := shell.Pre(ctx, call)
		require.NoError(t, pre.Err)
		require.Nil(t, pre.Result)
		outcome := d.Dispatch(ctx, forkCLITestGrant(t, d), forkCLITestCall("edit_files", `{}`))
		requireForkCLIError(t, outcome, forkclitool.CallDenied, forkclitool.ErrorDenied)
		_, err := shell.Post(ctx, fantasy.ToolResultContent{
			ToolCallID: call.ToolCallID, ToolName: call.ToolName,
			Result: fantasy.ToolResultOutputContentText{Text: "exit 1"},
		})
		require.NoError(t, err)

		events := consumer.recorded()
		require.Len(t, events, 3)
		require.Equal(t, chattool.ExecuteToolName, events[0].ToolName)
		require.Equal(t, "edit_files", events[1].ToolName)
		require.Equal(t, chattool.ExecuteToolName, events[2].ToolName)
		require.Equal(t, agenthooks.EventPostToolUse, events[2].Type)
		require.Empty(t, second.calls())
	})
}

// TestForkCLIShellHooksBackground shows that a threshold of zero reaches
// hooks as a background execute call, so a policy that refuses background
// commands refuses it, and that other thresholds reach hooks as the exact
// execute timeout.
func TestForkCLIShellHooksBackground(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		input     string
		presented string
		denied    bool
	}{
		{name: "Zero", input: `{"command":"serve","description":"d","async_after_ms":0}`, presented: `{"command":"serve","run_in_background":true}`, denied: true},
		{name: "Omitted", input: `{"command":"serve","description":"d"}`, presented: `{"command":"serve","timeout":"1m0s"}`},
		{name: "Positive", input: `{"command":"serve","description":"d","async_after_ms":1500}`, presented: `{"command":"serve","timeout":"1.5s"}`},
		{name: "One", input: `{"command":"serve","description":"d","async_after_ms":1}`, presented: `{"command":"serve","timeout":"1ms"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			hooks, consumer := newForkCLIHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
				var args chattool.ExecuteArgs
				if err := json.Unmarshal([]byte(event.Input), &args); err != nil {
					return http.StatusBadRequest, ""
				}
				if args.RunInBackground != nil && *args.RunInBackground {
					return http.StatusOK, `{"permission":{"decision":"deny","reason":"foreground only"}}`
				}
				return http.StatusOK, "{}"
			})
			call := forkCLIBashCall(tt.input)

			pre := newForkCLIShellHooks(hooks).Pre(ctx, call)

			events := consumer.recorded()
			require.Len(t, events, 1)
			require.Equal(t, tt.presented, events[0].Input)
			if tt.denied {
				requireForkCLIShellRefused(t, call, pre, "foreground only")
				return
			}
			require.NoError(t, pre.Err)
			require.Nil(t, pre.Result)
			require.Equal(t, call, pre.Call)
		})
	}
}

// TestForkCLIShellHooksRewrite maps execute rewrites back to bash input. A
// hook that returns what it was shown leaves the input as it was.
func TestForkCLIShellHooksRewrite(t *testing.T) {
	t.Parallel()

	largest := math.MaxInt64 / int64(time.Millisecond)
	tests := []struct {
		name     string
		input    string
		override string
		want     forkCLIShellInput
	}{
		{name: "UnchangedDefault", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"1m0s"}`, want: forkCLIShellInput{Command: "ls", Description: "d"}},
		{name: "DefaultSpelledOut", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"60s"}`, want: forkCLIShellInput{Command: "ls", Description: "d"}},
		{name: "UnchangedExplicit", input: `{"command":"ls","description":"d","async_after_ms":60000}`, override: `{"command":"ls","timeout":"1m0s"}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(60000)}},
		{name: "UnchangedBackground", input: `{"command":"ls","description":"d","async_after_ms":0}`, override: `{"command":"ls","run_in_background":true}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(0)}},
		{name: "UnchangedLargest", input: `{"command":"ls","description":"d","async_after_ms":` + jsonInt(largest) + `}`, override: `{"command":"ls","timeout":"` + (time.Duration(largest) * time.Millisecond).String() + `"}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(largest)}},
		{name: "Command", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls -a","timeout":"1m0s"}`, want: forkCLIShellInput{Command: "ls -a", Description: "d"}},
		{name: "Timeout", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"2.5s"}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(2500)}},
		{name: "TimeoutOmitted", input: `{"command":"ls","description":"d","async_after_ms":5}`, override: `{"command":"ls"}`, want: forkCLIShellInput{Command: "ls", Description: "d"}},
		{name: "TimeoutFraction", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"0.5m"}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(30000)}},
		{name: "TimeoutMixedUnits", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"1m2500000us"}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(62500)}},
		{name: "ZeroWithBackground", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"0s","run_in_background":true}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(0)}},
		{name: "ToBackground", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","timeout":"1m0s","run_in_background":true}`, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(0)}},
		{name: "ToForeground", input: `{"command":"ls","description":"d","async_after_ms":0}`, override: `{"command":"ls","run_in_background":false}`, want: forkCLIShellInput{Command: "ls", Description: "d"}},
		{name: "NullWorkdir", input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","workdir":null}`, want: forkCLIShellInput{Command: "ls", Description: "d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
				return http.StatusOK, forkCLIAllowOverride(tt.override)
			})
			call := forkCLIBashCall(tt.input)

			pre := newForkCLIShellHooks(hooks).Pre(ctx, call)

			require.NoError(t, pre.Err)
			require.Nil(t, pre.Result)
			require.Equal(t, tt.want, pre.Input)
			require.Equal(t, call.ToolCallID, pre.Call.ToolCallID)
			require.Equal(t, "bash", pre.Call.ToolName)
			decoded, err := forkCLIDecodeShellInput([]byte(pre.Call.Input))
			require.NoError(t, err)
			require.Equal(t, tt.want, decoded)
		})
	}
}

// TestForkCLIShellHooksTimeoutSpelling accepts every exact spelling that
// execute's parser accepts, so the strict check refuses only rounding.
func TestForkCLIShellHooksTimeoutSpelling(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]time.Duration{
		"+1s":            time.Second,
		".5s":            500 * time.Millisecond,
		"1.s":            time.Second,
		"1500000\u00b5s": 1500 * time.Millisecond,
		"1500000\u03bcs": 1500 * time.Millisecond,
		"1h2m3.004s":     time.Hour + 2*time.Minute + 3004*time.Millisecond,
		"0.001s":         time.Millisecond,
		"2000000ns":      2 * time.Millisecond,
	} {
		parsed, err := forkCLIParseMilliseconds(text)
		require.NoError(t, err, text)
		require.Equal(t, want, parsed, text)
		standard, err := time.ParseDuration(text)
		require.NoError(t, err, text)
		require.Equal(t, standard, parsed, text)
	}
}

// TestForkCLIShellHooksTimeoutLength refuses a timeout longer than the bound
// before the exact parse, without echoing it, even when it is a valid
// duration.
func TestForkCLIShellHooksTimeoutLength(t *testing.T) {
	t.Parallel()

	pad := func(n int) string {
		return strings.Repeat("0", n-len("1000ms")) + "1000ms"
	}
	parsed, err := forkCLIParseMilliseconds(pad(forkCLITimeoutMaxBytes))
	require.NoError(t, err)
	require.Equal(t, time.Second, parsed)

	long := pad(forkCLITimeoutMaxBytes + 1)
	_, err = time.ParseDuration(long)
	require.NoError(t, err)
	_, err = forkCLIParseMilliseconds(long)
	require.ErrorContains(t, err, "longer than 128 bytes")
	require.NotContains(t, err.Error(), long)

	_, err = forkCLIApplyExecuteOverride(forkCLIShellInput{Command: "ls", Description: "d"},
		json.RawMessage(`{"command":"ls","timeout":"`+long+`"}`))
	require.ErrorContains(t, err, "longer than 128 bytes")
	require.NotContains(t, err.Error(), long)
}

func jsonInt(n int64) string {
	encoded, _ := json.Marshal(n)
	return string(encoded)
}

// TestForkCLIShellHooksInvalidOverride fails the turn for a rewrite bash
// cannot express, as an invalid rewrite of a model call does.
func TestForkCLIShellHooksInvalidOverride(t *testing.T) {
	t.Parallel()

	overrides := map[string]string{
		"Workdir":         `{"command":"ls","workdir":"/tmp"}`,
		"UnknownKey":      `{"command":"ls","env":{"A":"1"}}`,
		"Description":     `{"command":"ls","description":"other"}`,
		"FoldedKey":       `{"Command":"ls"}`,
		"FoldedTwin":      `{"command":"ls","Command":"rm"}`,
		"DuplicateKey":    `{"command":"ls","command":"rm"}`,
		"MissingCommand":  `{"timeout":"1s"}`,
		"BadTimeout":      `{"command":"ls","timeout":"soon"}`,
		"NegativeTimeout": `{"command":"ls","timeout":"-1s"}`,
		"SubMillisecond":  `{"command":"ls","timeout":"1500us"}`,
		// A zero foreground timeout ends the call at once in execute, so
		// only run_in_background asks for the background.
		"ZeroOmitted":        `{"command":"ls","timeout":"0s"}`,
		"ZeroFalse":          `{"command":"ls","timeout":"0s","run_in_background":false}`,
		"ZeroBare":           `{"command":"ls","timeout":"0"}`,
		"ZeroNegative":       `{"command":"ls","timeout":"-0s"}`,
		"SubNanosecondZero":  `{"command":"ls","timeout":"0.1ns"}`,
		"RoundsToZero":       `{"command":"ls","timeout":"0.0000001ms"}`,
		"RoundsToSecond":     `{"command":"ls","timeout":"1.0000000001s"}`,
		"RoundsToMillis":     `{"command":"ls","timeout":"1.0000009ms"}`,
		"RoundsInBackground": `{"command":"ls","timeout":"0.1ns","run_in_background":true}`,
		"OverflowTimeout":    `{"command":"ls","timeout":"9999999999h"}`,
		"WrongType":          `{"command":"ls","run_in_background":"yes"}`,
		"NotObject":          `["ls"]`,
	}
	for name, override := range overrides {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
				return http.StatusOK, forkCLIAllowOverride(override)
			})
			admitted := 0
			shell := newForkCLIShellHooks(hooks)
			shell.Admit = func(forkCLIShellInput) error {
				admitted++
				return nil
			}

			pre := shell.Pre(ctx, forkCLIBashCall(`{"command":"ls","description":"d"}`))

			require.Error(t, pre.Err)
			require.Nil(t, pre.Result)
			require.Equal(t, 1, admitted)
			require.Len(t, consumer.recorded(), 1)
		})
	}
}

// TestForkCLIShellHooksInvalidInput refuses bash input the shell would not
// run before any hook sees it.
func TestForkCLIShellHooksInvalidInput(t *testing.T) {
	t.Parallel()

	inputs := map[string]string{
		"MissingCommand":     `{"description":"d"}`,
		"MissingDescription": `{"command":"ls"}`,
		"NullCommand":        `{"command":null,"description":"d"}`,
		"UnknownKey":         `{"command":"ls","description":"d","timeout":"1s"}`,
		"FoldedKey":          `{"Command":"ls","description":"d"}`,
		"DuplicateKey":       `{"command":"ls","command":"rm","description":"d"}`,
		"Negative":           `{"command":"ls","description":"d","async_after_ms":-1}`,
		"Fraction":           `{"command":"ls","description":"d","async_after_ms":1.5}`,
		"Overflow":           `{"command":"ls","description":"d","async_after_ms":` + jsonInt(math.MaxInt64/int64(time.Millisecond)+1) + `}`,
		"TooLarge":           `{"command":"ls","description":"d","async_after_ms":99999999999999999999}`,
		"Trailing":           `{"command":"ls","description":"d"}{}`,
		"TrailingBrace":      `{"command":"ls","description":"d"}}`,
		"NotObject":          `"ls"`,
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			hooks, consumer := newForkCLIHookTrigger(t, nil)
			call := forkCLIBashCall(input)

			pre := newForkCLIShellHooks(hooks).Pre(ctx, call)

			requireForkCLIShellRefused(t, call, pre, "invalid input")
			require.Empty(t, consumer.recorded())
		})
	}
}

// TestForkCLIShellHooksAdmit checks the shell policy before the hooks and
// again after a rewrite, so a hook cannot widen what the call may do.
func TestForkCLIShellHooksAdmit(t *testing.T) {
	t.Parallel()

	// foregroundOnly refuses background commands and network tools, as a
	// mode that limits the shell could.
	foregroundOnly := func(input forkCLIShellInput) error {
		if input.AsyncAfterMS != nil && *input.AsyncAfterMS == 0 {
			return xerrors.New("commands must run in the foreground")
		}
		if strings.Contains(input.Command, "curl") {
			return xerrors.New("network tools are not allowed")
		}
		return nil
	}
	tests := []struct {
		name     string
		admit    func(forkCLIShellInput) error
		input    string
		override string
		refusal  string
		hooks    int
	}{
		{name: "Nil", input: `{"command":"ls","description":"d"}`, refusal: "the shell is not available"},
		{name: "Original", admit: foregroundOnly, input: `{"command":"curl x","description":"d"}`, refusal: "network tools"},
		{name: "RewriteCommand", admit: foregroundOnly, input: `{"command":"ls","description":"d"}`, override: `{"command":"curl x"}`, refusal: "network tools", hooks: 1},
		{name: "RewriteBackground", admit: foregroundOnly, input: `{"command":"ls","description":"d"}`, override: `{"command":"ls","run_in_background":true}`, refusal: "foreground", hooks: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
				return http.StatusOK, forkCLIAllowOverride(tt.override)
			})
			shell := newForkCLIShellHooks(hooks)
			shell.Admit = tt.admit
			call := forkCLIBashCall(tt.input)

			pre := shell.Pre(ctx, call)

			requireForkCLIShellRefused(t, call, pre, tt.refusal)
			require.Len(t, consumer.recorded(), tt.hooks)
			require.Len(t, pre.HookResults, tt.hooks)
		})
	}
}

func TestForkCLIShellHooksFailures(t *testing.T) {
	t.Parallel()

	t.Run("PreDispatch", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusInternalServerError, ""
		})

		pre := newForkCLIShellHooks(hooks).Pre(ctx, forkCLIBashCall(`{"command":"ls","description":"d"}`))

		require.Error(t, pre.Err)
		require.Nil(t, pre.Result)
	})

	t.Run("PostDispatch", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		hooks, consumer := newForkCLIEventHookTrigger(t, func(event forkCLIHookEvent) (int, string) {
			if event.Type == agenthooks.EventPostToolUse {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		})
		call := forkCLIBashCall(`{"command":"ls","description":"d"}`)

		_, err := newForkCLIShellHooks(hooks).Post(ctx, fantasy.ToolResultContent{
			ToolCallID: call.ToolCallID, ToolName: call.ToolName,
			Result: fantasy.ToolResultOutputContentText{Text: "ok"},
		})

		require.Error(t, err)
		require.Len(t, consumer.recorded(), 1)
	})

	t.Run("Canceled", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		cancel()
		hooks, consumer := newForkCLIHookTrigger(t, nil)
		call := forkCLIBashCall(`{"command":"ls","description":"d"}`)

		pre := newForkCLIShellHooks(hooks).Pre(ctx, call)

		requireForkCLIShellRefused(t, call, pre, "canceled")
		require.Empty(t, consumer.recorded())
	})

	t.Run("CanceledDuringPreToolUseHook", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		release := make(chan struct{})
		hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			cancel()
			<-release
			return http.StatusOK, "{}"
		})
		t.Cleanup(func() { close(release) })
		call := forkCLIBashCall(`{"command":"ls","description":"d"}`)

		pre := newForkCLIShellHooks(hooks).Pre(ctx, call)

		requireForkCLIShellRefused(t, call, pre, "canceled")
		require.Len(t, consumer.recorded(), 1)
	})
}
