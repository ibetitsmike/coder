package chatd

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// forkCLIShellState is the server's record of whether the turn's workspace
// can run the bash command in a compatible shell. Only the server sets it,
// never the model. The zero value is unknown and fails closed. Building
// covers a build that has not finished, and build failed a failed or
// canceled build with no agent bound to the chat.
type forkCLIShellState string

const (
	forkCLIShellUnknown     forkCLIShellState = ""
	forkCLIShellReady       forkCLIShellState = "ready"
	forkCLIShellDetached    forkCLIShellState = "detached"
	forkCLIShellStopped     forkCLIShellState = "stopped"
	forkCLIShellBuilding    forkCLIShellState = "building"
	forkCLIShellBuildFailed forkCLIShellState = "build_failed"
)

type forkCLIForegroundKind int

const (
	// forkCLIForegroundRejected is the zero value, so a decision that was
	// never made refuses the call.
	forkCLIForegroundRejected forkCLIForegroundKind = iota
	// forkCLIForegroundScript makes the command a candidate for the shell.
	// It authorizes no tool: the dispatcher decides each call the script
	// makes and refuses every control action.
	forkCLIForegroundScript
	// forkCLIForegroundDiscovery is literal help, list or whoami that the
	// server answers when the turn has no shell.
	forkCLIForegroundDiscovery
	// forkCLIForegroundControl is one literal call of a tool that must be
	// the only foreground command of the bash call.
	forkCLIForegroundControl
	// forkCLIForegroundBootstrap is one literal call of a bootstrap tool
	// that the server answers in the foreground in every shell state, so a
	// chat without a workspace can pick a template to create one.
	forkCLIForegroundBootstrap
	// forkCLIForegroundLiteral is one literal foreground call of a workspace
	// tool that a script may call. The server runs it in every shell state
	// and answers with the execute result the shell would give for the same
	// command, so the call does not depend on the shell.
	forkCLIForegroundLiteral
)

// serverKind reports whether the kind runs one bound tool on the server
// or its client, outside any shell.
func (k forkCLIForegroundKind) serverKind() bool {
	return k == forkCLIForegroundControl || k == forkCLIForegroundBootstrap || k == forkCLIForegroundLiteral
}

// forkCLIBootstrapTools are the tools the server runs for one literal call
// in every shell state. They read only the templates the server offers the
// chat's owner, so a chat without a workspace can pick one before
// create_workspace. A script that calls them still runs in the shell.
var forkCLIBootstrapTools = map[string]bool{"list_templates": true, "read_template": true}

// forkCLIControlRoute is where an admitted control action runs.
type forkCLIControlRoute string

const (
	forkCLIControlServer forkCLIControlRoute = "server"
	// forkCLIControlClient is a dynamic tool, which only its client runs.
	// It never reaches a server handler.
	forkCLIControlClient forkCLIControlRoute = "client"
)

type forkCLIForegroundDecision struct {
	Kind forkCLIForegroundKind
	// Refusal is set when Kind is forkCLIForegroundRejected.
	Refusal    *forkclitool.Error
	Invocation forktoolcli.Invocation
	Options    forktoolcli.Options
	// Entry is the bound tool of a control action, a bootstrap call or
	// tool help.
	Entry forkCLICatalogEntry
	Route forkCLIControlRoute
	// Input is the inline input of a control action or a bootstrap call.
	// Nothing was read from stdin or a file.
	Input json.RawMessage
}

func forkCLIRejectForeground(err error) forkCLIForegroundDecision {
	refusal, ok := errors.AsType[*forkclitool.Error](err)
	if !ok {
		refusal = forkclitool.NewError(forkclitool.ErrorInternal, "the command could not be admitted")
	}
	return forkCLIForegroundDecision{Refusal: refusal}
}

// admitForeground decides how one bash call may run before anything runs.
// A control action is admitted only as the whole command: one literal
// `coder tool` call that runs in the foreground. It keeps the foreground
// whatever threshold the call sets, so nothing may hand it to the
// background. Every other command goes to the shell when the turn may use a
// ready one, and is refused otherwise, so nothing falls through to the host.
// A command over the size bound is refused before any parse, even with a
// shell, so it is never a script that hides a control action. One literal
// call of a bootstrap tool is admitted under the same rules as a control
// action in every shell state, when the turn offers it and lets scripts
// call it. One literal foreground call of any other workspace tool a script
// may call runs on the server too, in every shell state. A call that sets
// async_after_ms, which a background or timeout request also sets, goes to
// the shell instead.
func (s *forkCLISnapshot) admitForeground(shell forkCLIShellState, input forkCLIShellInput) forkCLIForegroundDecision {
	if len(input.Command) > forkclicommand.MaxCommandBytes {
		return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorTooLarge,
			fmt.Sprintf("the command is longer than %d bytes", forkclicommand.MaxCommandBytes)))
	}
	hasShell := shell == forkCLIShellReady && s.permitsShell()
	invocation, err := forkclicommand.ParseInvocation(input.Command)
	if err != nil {
		for _, name := range forkclicommand.CalledTools(input.Command) {
			if i := slices.IndexFunc(s.catalog.Entries, func(e forkCLICatalogEntry) bool { return e.Name == name }); i >= 0 {
				if _, control := s.controlRoute(i); control {
					return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorStandalone,
						name+" must be the only command of the bash call, in the foreground"))
				}
			}
		}
		if hasShell {
			return forkCLIForegroundDecision{Kind: forkCLIForegroundScript}
		}
		return forkCLIRejectForeground(err)
	}

	if invocation.Kind != forktoolcli.KindTool {
		if hasShell {
			return forkCLIForegroundDecision{Kind: forkCLIForegroundScript, Invocation: invocation}
		}
		if !s.hasCLI() {
			return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorUnavailable,
				"this chat has no coder tool commands"))
		}
		options, err := forkclicommand.ParseOptions(invocation)
		if err != nil {
			return forkCLIRejectForeground(err)
		}
		return forkCLIForegroundDecision{Kind: forkCLIForegroundDiscovery, Invocation: invocation, Options: options}
	}

	i := slices.IndexFunc(s.catalog.Entries, func(e forkCLICatalogEntry) bool { return e.Name == invocation.Tool })
	if i < 0 || s.catalog.Entries[i].ID == "" {
		return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorUnknownTool,
			"the tool is not available in this chat; run coder tool list"))
	}
	if bound, refusal := s.bind(s.catalog.Entries[i].ID); refusal != nil {
		return forkCLIRejectForeground(refusal)
	} else if bound != i {
		return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorUnavailable,
			"the tool's name and ID name different tools"))
	}
	entry := s.catalog.Entries[i]
	route, control := s.controlRoute(i)
	if !control {
		if hasShell && !s.serverCandidate(input) {
			return forkCLIForegroundDecision{Kind: forkCLIForegroundScript, Invocation: invocation}
		}
		if !forkclitool.Disposition(entry.Disposition).Listed() {
			return forkCLIRejectForeground(forkCLIUnavailableError(entry.Name))
		}
	}
	schema, err := forkCLIInputSchema(entry.Tool)
	if err != nil {
		return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorInternal,
			"the tool's input schema cannot be read"))
	}
	call, err := forkclicommand.ParseCall(schema, invocation)
	if err != nil {
		return forkCLIRejectForeground(err)
	}
	if call.Help {
		if hasShell {
			return forkCLIForegroundDecision{Kind: forkCLIForegroundScript, Invocation: invocation}
		}
		return forkCLIForegroundDecision{
			Kind: forkCLIForegroundDiscovery, Invocation: invocation, Options: call.Options, Entry: entry,
		}
	}
	kind := forkCLIForegroundControl
	if !control {
		if refusal := s.refusals[i]; refusal != nil {
			return forkCLIRejectForeground(refusal)
		}
		switch {
		case s.isBootstrap(i):
			kind = forkCLIForegroundBootstrap
		case s.isServerLiteral(i) && input.AsyncAfterMS == nil:
			kind = forkCLIForegroundLiteral
		case s.isServerLiteral(i):
			return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorUnavailable,
				entry.Name+" runs without a shell only in the foreground; omit async_after_ms"))
		default:
			return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorUnavailable,
				entry.Name+" needs a shell, and this turn has none yet"))
		}
		route = forkCLIControlServer
	}
	if input.AsyncAfterMS != nil && *input.AsyncAfterMS == 0 {
		return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorStandalone,
			entry.Name+" must run in the foreground; omit async_after_ms 0"))
	}
	// The flags parse to JSON but do not prove the input is complete, so a
	// server handler gets only input that matches its schema. The
	// validator's message can quote the input, so it is dropped. A client
	// tool's input is its client's to check.
	if route == forkCLIControlServer {
		if err := validateBuiltinToolInput(s.env, entry.Name, call.Input); err != nil {
			return forkCLIRejectForeground(forkclitool.NewError(forkclitool.ErrorInvalidInput,
				entry.Name+" input does not match its schema; run coder tool "+entry.Name+" --help"))
		}
	}
	return forkCLIForegroundDecision{
		Kind:       kind,
		Invocation: invocation,
		Options:    call.Options,
		Entry:      entry,
		Route:      route,
		Input:      call.Input,
	}
}

// controlRoute reports whether entry i is a control action and where it
// runs. A built-in tool is one when the dispatcher refuses it to scripts as
// standalone, so the turn's restrictions decide. A dynamic tool is one when
// the catalog lists it, and only its client runs it. No MCP or provider tool
// is a control action. A script calls an MCP tool the classifier allows, and
// the dispatcher refuses every provider tool to a script.
func (s *forkCLISnapshot) controlRoute(i int) (forkCLIControlRoute, bool) {
	entry, refusal := s.catalog.Entries[i], s.refusals[i]
	if refusal == nil || s.names[entry.Name] != 1 {
		return "", false
	}
	switch {
	case entry.Source == forkCLISourceBuiltin && refusal.Code == forkclitool.ErrorStandalone:
		return forkCLIControlServer, true
	case entry.Source == forkCLISourceDynamic && entry.Disposition == forkCLIStandaloneCLI &&
		s.env.DynamicToolNames[entry.Name] && !s.env.BuiltinToolNames[entry.Name] &&
		!forkCLIShellToolNames[entry.Name]:
		return forkCLIControlClient, true
	default:
		return "", false
	}
}

// isBootstrap reports whether entry i is an active built-in bootstrap
// tool. The caller has bound the entry by its unique name and checked that
// the dispatcher does not refuse it, which refuses a builtin the turn does
// not offer, a name a client tool shares and a standalone tool.
func (s *forkCLISnapshot) isBootstrap(i int) bool {
	entry := s.catalog.Entries[i]
	return forkCLIBootstrapTools[entry.Name] && entry.ID == string(forkCLISourceBuiltin)+":"+entry.Name && !entry.Deferred
}

// isServerLiteral reports whether entry i is an active built-in workspace
// tool that a script may call, which the server runs for one literal
// foreground call. The caller has bound the entry by its unique name and
// checked that the dispatcher does not refuse it.
func (s *forkCLISnapshot) isServerLiteral(i int) bool {
	entry := s.catalog.Entries[i]
	return entry.Source == forkCLISourceBuiltin && entry.Disposition == forkCLIWorkspaceCLI &&
		entry.ID == string(forkCLISourceBuiltin)+":"+entry.Name && !entry.Deferred && s.names[entry.Name] == 1
}

// permitsShell reports whether the turn offers exactly one active built-in
// shell tool. A deferred one is not offered until find_tools activates it.
// The server's shell state must also be ready to use it.
func (s *forkCLISnapshot) permitsShell() bool {
	return slices.ContainsFunc(s.catalog.Entries, func(e forkCLICatalogEntry) bool {
		return e.Disposition == forkCLIShell && e.Source == forkCLISourceBuiltin && !e.Deferred &&
			s.env.BuiltinToolNames[e.Name] && s.names[e.Name] == 1
	})
}

// hasCLI reports whether any tool is a coder tool command, so discovery has
// something to show.
func (s *forkCLISnapshot) hasCLI() bool {
	return slices.ContainsFunc(s.catalog.Entries, func(e forkCLICatalogEntry) bool {
		return e.Disposition == forkCLIWorkspaceCLI || e.Disposition == forkCLIStandaloneCLI
	})
}
