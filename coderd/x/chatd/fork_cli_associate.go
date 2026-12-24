package chatd

import (
	"context"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// Association kinds of a journaled call: the child chat that spawn_agent or
// Task created, and the run that run_workflow started.
const (
	forkCLIAssociationChat        = "chat"
	forkCLIAssociationWorkflowRun = "workflow_run"
)

// forkCLIAssociateKey holds the callback of a claimed call that records what
// the running tool created.
type forkCLIAssociateKey struct{}

// withAssociate returns ctx with the callback that records an association on
// the journal row of the claimed call c.
func (c *forkCLIJournalClaim) withAssociate(ctx context.Context) context.Context {
	return context.WithValue(ctx, forkCLIAssociateKey{}, c.associate)
}

// associate records a on the row of c. It runs after the tool committed what
// a names, in a transaction of its own. A failure only logs: the call goes
// on, and a rerun of a replay safe tool finds what the first run created.
func (c *forkCLIJournalClaim) associate(ctx context.Context, a forkclitool.Association) {
	if err := c.scope.journal.Associate(ctx, c.key, c.fence, a); err != nil {
		c.scope.Logger.Warn(ctx, "record what a script tool call created",
			slog.F("request_id", c.inv.RequestID), slog.F("kind", a.Kind), slog.F("id", a.ID), slog.Error(err))
	}
}

// forkCLIAssociate records that the call running under ctx created the chat
// or run a names. A tool calls it right after the commit. Outside a claimed
// call, as in a model step, it does nothing.
func forkCLIAssociate(ctx context.Context, kind, id string) {
	if record, ok := ctx.Value(forkCLIAssociateKey{}).(func(context.Context, forkclitool.Association)); ok {
		record(ctx, forkclitool.Association{Kind: kind, ID: id})
	}
}
