package chatd

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIPreflightFixture is one turn with a shell tool, control actions on
// both routes and workspace tools, and hooks that answer every pre tool use
// event with respond.
type forkCLIPreflightFixture struct {
	snap     *forkCLISnapshot
	tools    []forkCLIFakeTool
	hooks    forkCLIShellHooks
	consumer *forkCLIHookConsumer
}

func newForkCLIPreflightFixture(t *testing.T, respond func(forkCLIHookEvent) (int, string), setup func(*forkCLIDispatcher)) forkCLIPreflightFixture {
	t.Helper()
	d, tools := newForkCLIForegroundDispatcher(t, chattool.ExecuteToolName)
	if setup != nil {
		setup(d)
	}
	snap, err := d.snapshot()
	require.NoError(t, err)
	trigger, consumer := newForkCLIHookTrigger(t, respond)
	return forkCLIPreflightFixture{snap: snap, tools: tools, hooks: newForkCLIShellHooks(trigger), consumer: consumer}
}

func forkCLIShellJSON(t *testing.T, command string) string {
	t.Helper()
	input, err := json.Marshal(forkCLIShellInput{Command: command, Description: "d"})
	require.NoError(t, err)
	return string(input)
}

// forkCLIShellRefusals is the refusal of every command that needs a shell.
func forkCLIShellRefusals(text string) map[string]string {
	return map[string]string{"Script": text, "WorkspaceToolAsync": text}
}

// requireForkCLIPlanRefused checks that the call does not run and that the
// plan carries no route, whatever the original call would have been.
func requireForkCLIPlanRefused(t *testing.T, call fantasy.ToolCallContent, plan forkCLIShellPlan, text string) {
	t.Helper()
	requireForkCLIShellRefused(t, call, plan.Preflight, text)
	require.Equal(t, forkCLIForegroundDecision{}, plan.Decision)
}

// TestForkCLIPreflightShellStates runs the real Pre with a ready shell and
// with every state that is no shell. A script runs only in a ready shell,
// and is otherwise refused with the reason before any hook runs. Control
// actions and discovery need no shell.
func TestForkCLIPreflightShellStates(t *testing.T) {
	t.Parallel()
	restricted := func(input forkCLIShellInput) error {
		if strings.HasPrefix(input.Command, "ls") {
			return xerrors.New("the mode does not allow ls")
		}
		return nil
	}
	states := []struct {
		name   string
		shell  forkCLIShellState
		policy func(forkCLIShellInput) error
		setup  func(*forkCLIDispatcher)
		// ready is whether the turn can run a script.
		ready bool
		// refusals maps a command case to its refusal. A command without
		// one is admitted.
		refusals map[string]string
	}{
		{name: "Ready", shell: forkCLIShellReady, ready: true},
		{name: "Restricted", shell: forkCLIShellReady, ready: true, policy: restricted, refusals: map[string]string{"Script": "the mode does not allow ls"}},
		{name: "NotOffered", shell: forkCLIShellReady, setup: func(d *forkCLIDispatcher) {
			delete(d.Env.BuiltinToolNames, chattool.ExecuteToolName)
		}, refusals: map[string]string{"Script": string(forkclitool.ErrorUsage), "WorkspaceToolAsync": "read_file runs without a shell only in the foreground"}},
		{name: "Detached", shell: forkCLIShellDetached, refusals: forkCLIShellRefusals("unavailable: this chat has no workspace attached, so bash runs only literal coder tool commands that need no shell")},
		{name: "Stopped", shell: forkCLIShellStopped, refusals: forkCLIShellRefusals("unavailable: the workspace is stopped")},
		{name: "Unknown", shell: forkCLIShellUnknown, refusals: forkCLIShellRefusals("unavailable: the workspace shell is not available")},
		{name: "Building", shell: forkCLIShellBuilding, refusals: forkCLIShellRefusals("unavailable: the workspace is building")},
		{name: "BuildFailed", shell: forkCLIShellBuildFailed, refusals: forkCLIShellRefusals("unavailable: the last workspace build failed")},
		{name: "Unrecognized", shell: forkCLIShellState("ready "), refusals: forkCLIShellRefusals("unavailable: the workspace shell is not available")},
	}
	commands := []struct {
		name    string
		command string
		// kind is the decision without a shell. A ready shell takes a
		// command with shell set as a script.
		kind  forkCLIForegroundKind
		shell bool
		route forkCLIControlRoute
		id    string
		async string
	}{
		{name: "Script", command: "ls -la | head", kind: forkCLIForegroundScript, shell: true},
		{name: "WorkspaceTool", command: "coder tool read_file --path a.txt", kind: forkCLIForegroundLiteral, route: forkCLIControlServer, id: "builtin:read_file"},
		{name: "WorkspaceToolAsync", command: "coder tool read_file --path a.txt", async: "5000", kind: forkCLIForegroundScript, shell: true},
		{name: "Discovery", command: "coder tool list", kind: forkCLIForegroundDiscovery},
		{name: "Whoami", command: "coder tool whoami", kind: forkCLIForegroundDiscovery},
		{name: "ServerControl", command: "coder tool create_workspace", kind: forkCLIForegroundControl, route: forkCLIControlServer, id: "builtin:create_workspace"},
		{name: "ClientControl", command: `coder tool client_tool --json '{}'`, kind: forkCLIForegroundControl, route: forkCLIControlClient, id: "dynamic:client_tool"},
		{name: "Bootstrap", command: "coder tool list_templates --query go", kind: forkCLIForegroundBootstrap, route: forkCLIControlServer, id: "builtin:list_templates"},
	}
	for _, state := range states {
		for _, tc := range commands {
			t.Run(state.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := testutil.Context(t, testutil.WaitShort)
				f := newForkCLIPreflightFixture(t, nil, state.setup)
				if state.policy != nil {
					f.hooks.Admit = state.policy
				}
				input := forkCLIShellJSON(t, tc.command)
				if tc.async != "" {
					input = strings.TrimSuffix(input, "}") + `,"async_after_ms":` + tc.async + "}"
				}
				call := forkCLIBashCall(input)

				plan := f.snap.preflightShell(ctx, f.hooks, state.shell, call)

				kind := tc.kind
				if state.ready && tc.shell {
					kind = forkCLIForegroundScript
				}
				route, id := tc.route, tc.id
				if kind == forkCLIForegroundScript {
					route, id = "", ""
				}
				if refusal, ok := state.refusals[tc.name]; ok {
					requireForkCLIPlanRefused(t, call, plan, refusal)
					require.Empty(t, f.consumer.recorded())
				} else {
					require.NoError(t, plan.Preflight.Err)
					require.Nil(t, plan.Preflight.Result)
					require.Equal(t, call, plan.Preflight.Call)
					require.Equal(t, kind, plan.Decision.Kind)
					require.Equal(t, route, plan.Decision.Route)
					require.Equal(t, id, plan.Decision.Entry.ID)
					require.Len(t, f.consumer.recorded(), 1)
				}
				requireForkCLINoneRan(t, f.tools)
			})
		}
	}
}

// TestForkCLIPreflightBootstrapRefusals runs the real Pre on list_templates
// calls that are refused in a turn that offers a shell it cannot use. A
// literal call keeps its own refusal, which a shell would not fix, and a
// call that needs a shell gets the shell state. No hook runs for either.
func TestForkCLIPreflightBootstrapRefusals(t *testing.T) {
	t.Parallel()
	const (
		usage      = "usage: the tool's flags are not valid"
		standalone = "standalone_required: list_templates must run in the foreground; omit async_after_ms 0"
		invalid    = "invalid_input: list_templates input does not match its schema: page must be an integer; run coder tool list_templates --help"
	)
	states := []struct {
		name  string
		shell forkCLIShellState
		text  string
	}{
		{name: "Detached", shell: forkCLIShellDetached, text: "unavailable: this chat has no workspace attached"},
		{name: "Stopped", shell: forkCLIShellStopped, text: "unavailable: the workspace is stopped"},
		{name: "Unknown", shell: forkCLIShellUnknown, text: "unavailable: the workspace shell is not available"},
		{name: "Building", shell: forkCLIShellBuilding, text: "unavailable: the workspace is building"},
		{name: "BuildFailed", shell: forkCLIShellBuildFailed, text: "unavailable: the last workspace build failed"},
	}
	commands := []struct {
		name    string
		command string
		async   string
		// refusal is the call's own refusal, or empty when the call needs a
		// shell and gets the shell state.
		refusal string
	}{
		{name: "BadFlag", command: "coder tool list_templates --bogus x", refusal: usage},
		{name: "BadFlagValue", command: "coder tool list_templates --page x", refusal: usage},
		{name: "ImmediateBackground", command: "coder tool list_templates", async: "0", refusal: standalone},
		{name: "WrongType", command: `coder tool list_templates --json '{"page":"x"}'`, refusal: invalid},
		{name: "Stdin", command: "coder tool list_templates --json -"},
		{name: "File", command: "coder tool list_templates --json @in.json"},
		{name: "Ampersand", command: "coder tool list_templates &"},
		{name: "Pipe", command: "coder tool list_templates | head"},
		{name: "Script", command: "ls"},
		{name: "WorkspaceToolAsync", command: "coder tool read_file --path a.txt", async: "5000"},
		{name: "WorkspaceToolBadFlag", command: "coder tool read_file --bogus x", refusal: usage},
	}
	for _, state := range states {
		for _, tc := range commands {
			t.Run(state.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := testutil.Context(t, testutil.WaitShort)
				f := newForkCLIPreflightFixture(t, nil, nil)
				require.True(t, f.snap.permitsShell())
				input := forkCLIShellJSON(t, tc.command)
				if tc.async != "" {
					input = strings.TrimSuffix(input, "}") + `,"async_after_ms":` + tc.async + "}"
				}
				call := forkCLIBashCall(input)

				plan := f.snap.preflightShell(ctx, f.hooks, state.shell, call)

				text := tc.refusal
				if text == "" {
					text = state.text
				}
				requireForkCLIPlanRefused(t, call, plan, text)
				require.Empty(t, f.consumer.recorded())
				requireForkCLINoneRan(t, f.tools)

				// A ready shell keeps the literal call's own refusal and takes
				// every other command as a script.
				ready := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)
				if tc.refusal != "" {
					requireForkCLIPlanRefused(t, call, ready, tc.refusal)
				} else {
					require.Nil(t, ready.Preflight.Result)
					require.Equal(t, forkCLIForegroundScript, ready.Decision.Kind)
				}
			})
		}
	}
}

// TestForkCLIPreflightRewrite checks every hook rewrite against the policy
// and the foreground rules. A rewrite keeps the kind of the call and the
// tool and route of a control action, and the plan holds the decision for
// the rewritten input.
func TestForkCLIPreflightRewrite(t *testing.T) {
	t.Parallel()
	noNetwork := func(input forkCLIShellInput) error {
		if strings.Contains(input.Command, "curl") {
			return xerrors.New("network tools are not allowed")
		}
		return nil
	}
	cases := []struct {
		name     string
		shell    forkCLIShellState
		command  string
		async    string
		override string
		// refusal is the error result, or empty when the rewrite runs.
		refusal string
		kind    forkCLIForegroundKind
		input   string
		want    forkCLIShellInput
	}{
		{
			name: "ScriptToScript", shell: forkCLIShellReady, command: "ls", override: `{"command":"ls -a"}`,
			kind: forkCLIForegroundScript, want: forkCLIShellInput{Command: "ls -a", Description: "d"},
		},
		{
			name: "ScriptToBackground", shell: forkCLIShellReady, command: "ls", override: `{"command":"ls","run_in_background":true}`,
			kind: forkCLIForegroundScript, want: forkCLIShellInput{Command: "ls", Description: "d", AsyncAfterMS: forkCLIAsync(0)},
		},
		{name: "ScriptToPolicyDenied", shell: forkCLIShellReady, command: "ls", override: `{"command":"curl x"}`, refusal: "network tools are not allowed"},
		{name: "ScriptToControl", shell: forkCLIShellReady, command: "ls", override: `{"command":"coder tool create_workspace"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ScriptToClientControl", shell: forkCLIShellReady, command: "ls", override: `{"command":"coder tool client_tool"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ScriptToTooLarge", shell: forkCLIShellReady, command: "ls", override: `{"command":"echo ` + strings.Repeat("a", forkclicommand.MaxCommandBytes) + `"}`, refusal: string(forkclitool.ErrorTooLarge)},
		{name: "ControlToScript", shell: forkCLIShellReady, command: "coder tool create_workspace", override: `{"command":"ls"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ControlToNoShellScript", shell: forkCLIShellDetached, command: "coder tool create_workspace", override: `{"command":"ls"}`, refusal: "no workspace attached"},
		{name: "ControlToOtherControl", shell: forkCLIShellDetached, command: "coder tool create_workspace", override: `{"command":"coder tool ask_user_question --question hi"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ServerToClient", shell: forkCLIShellDetached, command: "coder tool create_workspace", override: `{"command":"coder tool client_tool"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ClientToServer", shell: forkCLIShellReady, command: "coder tool client_tool", override: `{"command":"coder tool create_workspace"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ControlToBackground", shell: forkCLIShellReady, command: "coder tool create_workspace", override: `{"command":"coder tool create_workspace","run_in_background":true}`, refusal: string(forkclitool.ErrorStandalone)},
		{name: "ControlToAmpersand", shell: forkCLIShellReady, command: "coder tool create_workspace", override: `{"command":"coder tool create_workspace &"}`, refusal: string(forkclitool.ErrorStandalone)},
		{name: "ClientToBackground", shell: forkCLIShellDetached, command: "coder tool client_tool", override: `{"command":"coder tool client_tool","run_in_background":true}`, refusal: string(forkclitool.ErrorStandalone)},
		{name: "ControlToInvalidInput", shell: forkCLIShellDetached, command: "coder tool ask_user_question --question a", override: `{"command":"coder tool ask_user_question"}`, refusal: string(forkclitool.ErrorInvalidInput)},
		{name: "ControlToPolicyDenied", shell: forkCLIShellDetached, command: "coder tool create_workspace", override: `{"command":"coder tool create_workspace # curl"}`, refusal: "network tools are not allowed"},
		{name: "DiscoveryToControl", shell: forkCLIShellDetached, command: "coder tool list", override: `{"command":"coder tool create_workspace"}`, refusal: "the rewrite changes how the call runs"},
		{name: "BootstrapToControl", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool create_workspace"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ControlToBootstrap", shell: forkCLIShellDetached, command: "coder tool create_workspace", override: `{"command":"coder tool list_templates"}`, refusal: "the rewrite changes how the call runs"},
		{name: "DiscoveryToBootstrap", shell: forkCLIShellDetached, command: "coder tool list", override: `{"command":"coder tool list_templates"}`, refusal: "the rewrite changes how the call runs"},
		{name: "BootstrapToOtherBootstrap", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool read_template --template_id abc"}`, refusal: "the rewrite changes how the call runs"},
		{name: "BootstrapToOtherBootstrapReverse", shell: forkCLIShellUnknown, command: "coder tool read_template --template_id abc", override: `{"command":"coder tool list_templates"}`, refusal: "the rewrite changes how the call runs"},
		{name: "BootstrapToDiscovery", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool list"}`, refusal: "the rewrite changes how the call runs"},
		{name: "BootstrapToScript", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"ls"}`, refusal: "no workspace attached"},
		{name: "BootstrapToAmpersand", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool list_templates &"}`, refusal: "no workspace attached"},
		{name: "BootstrapToWorkspaceTool", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool read_file --path a"}`, refusal: "the rewrite changes how the call runs"},
		{name: "LiteralToBootstrap", shell: forkCLIShellReady, command: "coder tool read_file --path a", override: `{"command":"coder tool list_templates"}`, refusal: "the rewrite changes how the call runs"},
		{name: "LiteralToControl", shell: forkCLIShellDetached, command: "coder tool read_file --path a", override: `{"command":"coder tool create_workspace"}`, refusal: "the rewrite changes how the call runs"},
		{name: "LiteralToScript", shell: forkCLIShellReady, command: "coder tool read_file --path a", override: `{"command":"cat a"}`, refusal: "the rewrite changes how the call runs"},
		{name: "ScriptToLiteral", shell: forkCLIShellReady, command: "cat a", override: `{"command":"coder tool read_file --path a"}`, refusal: "the rewrite changes how the call runs"},
		// A timeout sends the call to a ready shell, and without a shell the
		// call cannot run.
		{name: "LiteralToTimeout", shell: forkCLIShellReady, command: "coder tool read_file --path a", override: `{"command":"coder tool read_file --path a","timeout":"10s"}`, refusal: "the rewrite changes how the call runs"},
		{name: "LiteralToTimeoutStopped", shell: forkCLIShellStopped, command: "coder tool read_file --path a", override: `{"command":"coder tool read_file --path a","timeout":"10s"}`, refusal: "unavailable: the workspace is stopped"},
		{
			name: "LiteralInput", shell: forkCLIShellReady, command: "coder tool read_file --path a",
			override: `{"command":"coder tool read_file --path b"}`, kind: forkCLIForegroundLiteral, input: `{"path":"b"}`,
			want: forkCLIShellInput{Command: "coder tool read_file --path b", Description: "d"},
		},
		// This turn offers a shell it cannot use. A rewrite that is still a
		// literal list_templates call keeps its own refusal, which a shell
		// would not fix.
		{name: "BootstrapToBackground", shell: forkCLIShellStopped, command: "coder tool list_templates", override: `{"command":"coder tool list_templates","run_in_background":true}`, refusal: "standalone_required: list_templates must run in the foreground; omit async_after_ms 0"},
		{name: "BootstrapToBadFlag", shell: forkCLIShellUnknown, command: "coder tool list_templates", override: `{"command":"coder tool list_templates --bogus x"}`, refusal: "usage: the tool's flags are not valid"},
		{name: "BootstrapToInvalidInput", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool list_templates --page x"}`, refusal: "usage: the tool's flags are not valid"},
		{name: "BootstrapToWrongType", shell: forkCLIShellUnknown, command: "coder tool list_templates", override: `{"command":"coder tool list_templates --json '{\"page\":\"x\"}'"}`, refusal: "invalid_input: list_templates input does not match its schema: page must be an integer; run coder tool list_templates --help"},
		// Input from stdin or a file needs a shell.
		{name: "BootstrapToStdin", shell: forkCLIShellStopped, command: "coder tool list_templates", override: `{"command":"coder tool list_templates --json -"}`, refusal: "unavailable: the workspace is stopped"},
		{name: "BootstrapToFile", shell: forkCLIShellUnknown, command: "coder tool list_templates", override: `{"command":"coder tool list_templates --json @in.json"}`, refusal: "unavailable: the workspace shell is not available"},
		{name: "BootstrapToPolicyDenied", shell: forkCLIShellDetached, command: "coder tool list_templates", override: `{"command":"coder tool list_templates # curl"}`, refusal: "network tools are not allowed"},
		{
			name: "BootstrapInput", shell: forkCLIShellDetached, command: "coder tool list_templates --query a",
			override: `{"command":"coder tool list_templates --query b"}`, kind: forkCLIForegroundBootstrap, input: `{"query":"b"}`,
			want: forkCLIShellInput{Command: "coder tool list_templates --query b", Description: "d"},
		},
		{
			name: "BootstrapThreshold", shell: forkCLIShellStopped, command: "coder tool list_templates", async: "5000",
			override: `{"command":"coder tool list_templates","timeout":"10s"}`, kind: forkCLIForegroundBootstrap, input: `{}`,
			want: forkCLIShellInput{Command: "coder tool list_templates", Description: "d", AsyncAfterMS: forkCLIAsync(10000)},
		},
		{
			name: "ControlInput", shell: forkCLIShellDetached, command: "coder tool ask_user_question --question a",
			override: `{"command":"coder tool ask_user_question --question b"}`, kind: forkCLIForegroundControl, input: `{"question":"b"}`,
			want: forkCLIShellInput{Command: "coder tool ask_user_question --question b", Description: "d"},
		},
		{
			name: "ControlThreshold", shell: forkCLIShellReady, command: "coder tool create_workspace", async: "5000",
			override: `{"command":"coder tool create_workspace","timeout":"10s"}`, kind: forkCLIForegroundControl, input: `{}`,
			want: forkCLIShellInput{Command: "coder tool create_workspace", Description: "d", AsyncAfterMS: forkCLIAsync(10000)},
		},
		{
			name: "ClientThreshold", shell: forkCLIShellDetached, command: "coder tool client_tool",
			override: `{"command":"coder tool client_tool","timeout":"1ms"}`, kind: forkCLIForegroundControl, input: `{}`,
			want: forkCLIShellInput{Command: "coder tool client_tool", Description: "d", AsyncAfterMS: forkCLIAsync(1)},
		},
		{
			name: "DiscoveryToDiscovery", shell: forkCLIShellDetached, command: "coder tool list", override: `{"command":"coder tool whoami"}`,
			kind: forkCLIForegroundDiscovery, want: forkCLIShellInput{Command: "coder tool whoami", Description: "d"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			f := newForkCLIPreflightFixture(t, func(forkCLIHookEvent) (int, string) {
				return http.StatusOK, forkCLIAllowOverride(tc.override)
			}, nil)
			f.hooks.Admit = noNetwork
			input := forkCLIShellJSON(t, tc.command)
			if tc.async != "" {
				input = strings.TrimSuffix(input, "}") + `,"async_after_ms":` + tc.async + "}"
			}
			call := forkCLIBashCall(input)
			initial := f.snap.admitShell(tc.shell, forkCLIShellInput{Command: tc.command})
			require.NotEqual(t, forkCLIForegroundRejected, initial.Kind, "the original call must be admitted")

			plan := f.snap.preflightShell(ctx, f.hooks, tc.shell, call)

			require.Len(t, f.consumer.recorded(), 1)
			requireForkCLINoneRan(t, f.tools)
			if tc.refusal != "" {
				requireForkCLIPlanRefused(t, call, plan, "the hook's rewrite is not allowed")
				requireForkCLIShellRefused(t, call, plan.Preflight, tc.refusal)
				require.Len(t, plan.Preflight.HookResults, 1)
				return
			}
			require.NoError(t, plan.Preflight.Err)
			require.Nil(t, plan.Preflight.Result)
			require.Equal(t, tc.want, plan.Preflight.Input)
			require.Equal(t, tc.kind, plan.Decision.Kind)
			require.Equal(t, initial.Route, plan.Decision.Route)
			require.Equal(t, initial.Entry.ID, plan.Decision.Entry.ID)
			if tc.input != "" {
				require.JSONEq(t, tc.input, string(plan.Decision.Input))
			}
			decoded, err := forkCLIDecodeShellInput([]byte(plan.Preflight.Call.Input))
			require.NoError(t, err)
			require.Equal(t, tc.want, decoded)
		})
	}
}

// TestForkCLIPreflightFailures returns no route for a control action that
// a hook denies, whose hooks fail, or that is canceled, so a caller cannot
// run the route the call asked for.
func TestForkCLIPreflightFailures(t *testing.T) {
	t.Parallel()
	const command = "coder tool create_workspace"

	t.Run("NilPolicy", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		f := newForkCLIPreflightFixture(t, nil, nil)
		f.hooks.Admit = nil
		call := forkCLIBashCall(forkCLIShellJSON(t, command))

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		requireForkCLIPlanRefused(t, call, plan, "the shell is not available")
		require.Empty(t, f.consumer.recorded())
	})

	t.Run("InvalidInput", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		f := newForkCLIPreflightFixture(t, nil, nil)
		call := forkCLIBashCall(`{"command":"coder tool create_workspace"}`)

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		requireForkCLIPlanRefused(t, call, plan, "invalid input")
		require.Empty(t, f.consumer.recorded())
	})

	t.Run("Denied", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		f := newForkCLIPreflightFixture(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no workspaces"}}`
		}, nil)
		call := forkCLIBashCall(forkCLIShellJSON(t, command))

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		requireForkCLIPlanRefused(t, call, plan, "no workspaces")
		require.Len(t, plan.Preflight.HookResults, 1)
	})

	t.Run("HookFailed", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		f := newForkCLIPreflightFixture(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusInternalServerError, ""
		}, nil)
		call := forkCLIBashCall(forkCLIShellJSON(t, command))

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		require.Error(t, plan.Preflight.Err)
		require.Nil(t, plan.Preflight.Result)
		require.Equal(t, forkCLIForegroundDecision{}, plan.Decision)
	})

	t.Run("InvalidRewrite", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)
		f := newForkCLIPreflightFixture(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAllowOverride(`{"command":"` + command + `","workdir":"/tmp"}`)
		}, nil)
		call := forkCLIBashCall(forkCLIShellJSON(t, command))

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		require.Error(t, plan.Preflight.Err)
		require.Equal(t, forkCLIForegroundDecision{}, plan.Decision)
	})

	t.Run("CanceledBefore", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		cancel()
		f := newForkCLIPreflightFixture(t, nil, nil)
		call := forkCLIBashCall(forkCLIShellJSON(t, command))

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		requireForkCLIPlanRefused(t, call, plan, "canceled")
		require.Empty(t, f.consumer.recorded())
	})

	// The policy cancels the call while it checks the rewrite, so the
	// hooks succeed and only the check after Pre sees the cancellation.
	t.Run("CanceledAfterHooks", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(testutil.Context(t, testutil.WaitShort))
		defer cancel()
		f := newForkCLIPreflightFixture(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAllowOverride(`{"command":"` + command + `","timeout":"2s"}`)
		}, nil)
		checks := 0
		f.hooks.Admit = func(forkCLIShellInput) error {
			checks++
			if checks == 2 {
				cancel()
			}
			return nil
		}
		call := forkCLIBashCall(forkCLIShellJSON(t, command))

		plan := f.snap.preflightShell(ctx, f.hooks, forkCLIShellReady, call)

		requireForkCLIPlanRefused(t, call, plan, "canceled")
		require.Equal(t, 2, checks)
		require.Len(t, plan.Preflight.HookResults, 1)
		requireForkCLINoneRan(t, f.tools)
	})
}
