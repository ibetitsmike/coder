package chatd

import (
	"context"
	"io"
	"slices"
	"strings"

	"charm.land/fantasy"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/x/chatd/forkclicommand"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
)

// forkCLIShellPlan is how one bash call runs after its pre tool use hooks.
// Decision is the decision for the effective input, the one after any
// rewrite. For a client control action, preClientTool then replaces
// Decision.Input with the rewrite of the client tool's hooks. When
// Preflight.Result or Preflight.Err is set, nothing runs and Decision is
// the zero decision, a rejection with no route.
type forkCLIShellPlan struct {
	Preflight forkCLIShellPreflight
	Decision  forkCLIForegroundDecision
	// origin and original are the snapshot that made the plan and the call
	// as the model sent it, before any rewrite, so a plan cannot be used
	// for another call or snapshot.
	origin   *forkCLISnapshot
	original fantasy.ToolCallContent
	// rewritten is true when a pre hook of the bash call rewrote its input
	// or a pre hook of the client tool rewrote Decision.Input.
	rewritten bool
}

// preflightShell runs the pre tool use hooks of one bash call under the
// foreground rules. The caller supplies the server's shell state and the
// turn's shell policy in hooks.Admit; neither comes from the model. The
// policy and the foreground decision must both admit the input before the
// hooks run and again after a rewrite. A rewrite must also keep the kind of
// the call, and a control action, a bootstrap call or a literal server call
// must keep its tool and route, so a hook cannot turn a script into a
// control action, a control action into a script or another tool, a
// bootstrap or literal call into another tool, or move a control action to
// the background.
// forkAdmitCLIStep calls it for a client control action of a step.
func (s *forkCLISnapshot) preflightShell(ctx context.Context, hooks forkCLIShellHooks, shell forkCLIShellState, call fantasy.ToolCallContent) forkCLIShellPlan {
	policy := hooks.Admit
	var initial *forkCLIForegroundDecision
	if input, err := forkCLIDecodeShellInput([]byte(call.Input)); err == nil {
		decision := s.admitShell(shell, input)
		initial = &decision
	}
	hooks.Admit = func(input forkCLIShellInput) error {
		if policy == nil {
			return xerrors.New("the shell is not available")
		}
		if err := policy(input); err != nil {
			return err
		}
		if initial == nil {
			return xerrors.New("the call's input is invalid")
		}
		decision := s.admitShell(shell, input)
		if decision.Kind == forkCLIForegroundRejected {
			return decision.Refusal
		}
		if decision.Kind != initial.Kind ||
			decision.Kind.serverKind() && (decision.Route != initial.Route || decision.Entry.ID != initial.Entry.ID) {
			return forkclitool.NewError(forkclitool.ErrorDenied, "the rewrite changes how the call runs")
		}
		return nil
	}

	plan := forkCLIShellPlan{Preflight: hooks.Pre(ctx, call), origin: s, original: call}
	if plan.Preflight.Result != nil || plan.Preflight.Err != nil {
		return plan
	}
	// Pre checks the context only before the hooks and when they fail, so
	// a call canceled while its hooks succeeded is refused here.
	if ctx.Err() != nil {
		plan.Preflight.Result = forkCLIShellRefusal(call, "the call was canceled before it started")
		return plan
	}
	decision := s.admitShell(shell, plan.Preflight.Input)
	if decision.Kind == forkCLIForegroundRejected {
		plan.Preflight.Result = forkCLIShellRefusal(call, decision.Refusal.Error())
		return plan
	}
	plan.Decision = decision
	plan.rewritten = plan.Preflight.Call.Input != call.Input
	return plan
}

// admitShell is admitForeground with the reason a turn that offers a shell
// cannot use it. A call that a ready shell would take as a script is
// refused with the state of the workspace shell. The ready decision only
// picks the message and admits nothing. Discovery, control actions,
// bootstrap calls and literal server calls, which need no shell, are
// decided as before. A literal bootstrap or server call is never a script,
// so a refused one keeps its own refusal, because a shell would not fix it.
func (s *forkCLISnapshot) admitShell(shell forkCLIShellState, input forkCLIShellInput) forkCLIForegroundDecision {
	decision := s.admitForeground(shell, input)
	if decision.Kind != forkCLIForegroundRejected || shell == forkCLIShellReady || !s.permitsShell() {
		return decision
	}
	if s.admitForeground(forkCLIShellReady, input).Kind != forkCLIForegroundScript {
		return decision
	}
	return forkCLIRejectForeground(forkCLINoShellError(shell))
}

// serverCandidate reports whether input is one literal call that
// admitForeground runs on the server even with a shell: a bound and listed
// built-in bootstrap tool, deferred or not, or a workspace tool a script may call
// with no async_after_ms, with --json read from neither stdin nor a file.
// It admits nothing.
func (s *forkCLISnapshot) serverCandidate(input forkCLIShellInput) bool {
	invocation, err := forkclicommand.ParseInvocation(input.Command)
	if err != nil || invocation.Kind != forktoolcli.KindTool {
		return false
	}
	i := slices.IndexFunc(s.catalog.Entries, func(e forkCLICatalogEntry) bool { return e.Name == invocation.Tool })
	if i < 0 || s.refusals[i] != nil || !s.isBootstrap(i) && (!s.isServerLiteral(i) || input.AsyncAfterMS != nil) {
		return false
	}
	entry := s.catalog.Entries[i]
	if bound, refusal := s.bind(entry.ID); refusal != nil || bound != i {
		return false
	}
	if !forkclitool.Disposition(entry.Disposition).Listed() {
		return false
	}
	schema, err := forkCLIInputSchema(entry.Tool)
	return err == nil && !forkCLIReadsInput(schema, invocation)
}

// forkCLIReadsInput reports whether parsing the invocation reads --json
// from stdin or a file, which only a shell can serve. The sources are
// in-memory stubs, so the parse touches nothing on the host.
func forkCLIReadsInput(schema []byte, invocation forktoolcli.Invocation) bool {
	read := false
	_, _ = forktoolcli.ParseCall(schema, invocation.Args, forktoolcli.Inputs{
		Stdin: forkCLIReadProbe{read: &read},
		Open: func(string) (io.ReadCloser, error) {
			read = true
			return io.NopCloser(strings.NewReader("{}")), nil
		},
	})
	return read
}

type forkCLIReadProbe struct{ read *bool }

func (p forkCLIReadProbe) Read([]byte) (int, error) {
	*p.read = true
	return 0, io.EOF
}

func forkCLINoShellError(shell forkCLIShellState) *forkclitool.Error {
	const rest = ", so bash runs only literal coder tool commands that need no shell"
	switch shell {
	case forkCLIShellStopped:
		return forkclitool.NewError(forkclitool.ErrorUnavailable, "the workspace is stopped"+rest)
	case forkCLIShellDetached:
		return forkclitool.NewError(forkclitool.ErrorUnavailable, "this chat has no workspace attached"+rest)
	case forkCLIShellBuilding:
		return forkclitool.NewError(forkclitool.ErrorUnavailable,
			"the workspace is building"+rest+". Try again when the build finishes.")
	case forkCLIShellBuildFailed:
		return forkclitool.NewError(forkclitool.ErrorUnavailable,
			"the last workspace build failed"+rest+". Start or create the workspace.")
	default:
		return forkclitool.NewError(forkclitool.ErrorUnavailable, "the workspace shell is not available"+rest)
	}
}
