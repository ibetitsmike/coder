// Package sandboxdb stores the operation log of the sandbox engine in the
// sandbox_operations table of the fork-sandbox-provisioner experiment.
package sandboxdb

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/provisioner/sandbox"
	"github.com/coder/quartz"
)

// Operations implements sandbox.Operations over the fork queries. It acts
// as the provisioner daemon, because the engine runs a job that coderd
// already authorized and the session context carries no actor.
type Operations struct {
	db    forkdb.Store
	clock quartz.Clock
}

const (
	// leasePoll is how often Begin looks again for a live lease of an
	// older operation.
	leasePoll = time.Second
	// leaseSeconds is sandbox.LeaseTTL for the queries, which set and
	// compare leases on the database clock.
	leaseSeconds = int32(sandbox.LeaseTTL / time.Second)
)

var _ sandbox.Operations = (*Operations)(nil)

// New returns the operation log of db, which must be a store that dbauthz
// wraps. Begin waits on the timers of clock.
func New(db database.Store, clock quartz.Clock) (*Operations, error) {
	fdb, err := forkdb.From(db)
	if err != nil {
		return nil, xerrors.Errorf("fork queries: %w", err)
	}
	return &Operations{db: fdb, clock: clock}, nil
}

// Begin writes the intent of the build, supersedes the unfinished
// operations of older builds, waits for their live leases and claims the
// intent. A superseded operation can no longer renew its lease, so the wait
// ends when its worker releases the lease or the lease expires.
func (o *Operations) Begin(ctx context.Context, workspaceID, buildID uuid.UUID) (sandbox.Operation, error) {
	//nolint:gocritic // The engine runs a job that coderd already authorized.
	ctx = dbauthz.AsProvisionerd(ctx)
	row, err := o.db.InsertSandboxOperation(ctx, forkdb.InsertSandboxOperationParams{
		ID:               uuid.New(),
		WorkspaceBuildID: buildID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.Operation{}, xerrors.Errorf("build %s does not exist", buildID)
	}
	if err != nil {
		return sandbox.Operation{}, xerrors.Errorf("insert intent: %w", err)
	}
	if row.WorkspaceID != workspaceID {
		return sandbox.Operation{}, xerrors.Errorf("build %s belongs to another workspace", buildID)
	}
	superseded, err := o.db.SupersedeSandboxOperations(ctx, forkdb.SupersedeSandboxOperationsParams{
		WorkspaceID: workspaceID,
		Generation:  row.Generation,
	})
	if err != nil {
		return sandbox.Operation{}, xerrors.Errorf("supersede older operations: %w", err)
	}
	if err := o.waitForOlderLeases(ctx, workspaceID, row.Generation); err != nil {
		return sandbox.Operation{}, err
	}
	_, err = o.db.ClaimSandboxOperation(ctx, forkdb.ClaimSandboxOperationParams{
		ID:           row.ID,
		WorkspaceID:  workspaceID,
		LeaseSeconds: leaseSeconds,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.Operation{}, xerrors.Errorf("claim: %w", sandbox.ErrSuperseded)
	}
	if err != nil {
		return sandbox.Operation{}, xerrors.Errorf("claim: %w", err)
	}
	return sandbox.Operation{
		ID:          row.ID,
		WorkspaceID: workspaceID,
		BuildID:     buildID,
		Generation:  row.Generation,
		Abandoned:   len(superseded) > 0,
	}, nil
}

func (o *Operations) waitForOlderLeases(ctx context.Context, workspaceID uuid.UUID, generation int64) error {
	for {
		older, err := o.db.GetLiveOlderSandboxLease(ctx, forkdb.GetLiveOlderSandboxLeaseParams{
			WorkspaceID: workspaceID,
			Generation:  generation,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return xerrors.Errorf("read older leases: %w", err)
		}
		timer := o.clock.NewTimer(min(leasePoll, time.Duration(older.RemainingMs)*time.Millisecond), "sandboxdb", "lease")
		select {
		case <-ctx.Done():
			timer.Stop()
			return xerrors.Errorf("wait for the lease of build %d: %w", older.Generation, ctx.Err())
		case <-timer.C:
		}
	}
}

// Renew extends the lease of a claimed operation of the newest build.
func (o *Operations) Renew(ctx context.Context, op sandbox.Operation) error {
	//nolint:gocritic // The engine runs a job that coderd already authorized.
	_, err := o.db.RenewSandboxOperationLease(dbauthz.AsProvisionerd(ctx), forkdb.RenewSandboxOperationLeaseParams{
		ID:           op.ID,
		WorkspaceID:  op.WorkspaceID,
		LeaseSeconds: leaseSeconds,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return xerrors.Errorf("renew lease: %w", sandbox.ErrSuperseded)
	}
	if err != nil {
		return xerrors.Errorf("renew lease: %w", err)
	}
	return nil
}

// Release ends the lease of the operation.
func (o *Operations) Release(ctx context.Context, op sandbox.Operation) error {
	//nolint:gocritic // The engine runs a job that coderd already authorized.
	err := o.db.ReleaseSandboxOperationLease(dbauthz.AsProvisionerd(ctx), forkdb.ReleaseSandboxOperationLeaseParams{
		ID:          op.ID,
		WorkspaceID: op.WorkspaceID,
	})
	if err != nil {
		return xerrors.Errorf("release lease: %w", err)
	}
	return nil
}

// Complete records the result of a claimed operation.
func (o *Operations) Complete(ctx context.Context, op sandbox.Operation, applyErr error) error {
	status := forkdb.SandboxOperationStatusDone
	if applyErr != nil {
		status = forkdb.SandboxOperationStatusFailed
	}
	//nolint:gocritic // The engine runs a job that coderd already authorized.
	_, err := o.db.CompleteSandboxOperation(dbauthz.AsProvisionerd(ctx), forkdb.CompleteSandboxOperationParams{
		ID:          op.ID,
		WorkspaceID: op.WorkspaceID,
		Status:      status,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return xerrors.Errorf("complete: %w", sandbox.ErrSuperseded)
	}
	if err != nil {
		return xerrors.Errorf("complete: %w", err)
	}
	return nil
}
