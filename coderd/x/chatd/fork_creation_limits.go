package chatd

// This file holds the creation limits of the fork-runaway-guard experiment.
// They limit how many chats agents and automations create in a rolling hour,
// per root chat and per user in an organization. The check runs in the
// transaction that creates the chat, under a lock per user, so concurrent
// creations cannot pass together and a creation that rolls back does not
// count. A chat that a person starts never counts.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

const (
	creationKindChat = "chat"
	// GetChatCreationLimitHit returns this scope or "user".
	creationScopeRootChat = "root_chat"
	creationWindow        = time.Hour
)

// creationLimits is how many of one kind may be created in creationWindow.
type creationLimits struct {
	perRootChat, perUser int32
}

// forkCreationGuard checks the creation limits. It is nil when the
// experiment is off, and a nil guard runs no query.
type forkCreationGuard struct {
	chats, workspaces creationLimits
	limited           *prometheus.CounterVec
}

func newForkCreationGuard(experiments codersdk.Experiments, registerer prometheus.Registerer) *forkCreationGuard {
	if !experiments.Enabled(codersdk.ExperimentForkRunawayGuard) {
		return nil
	}
	g := &forkCreationGuard{
		chats:      creationLimits{perRootChat: 100, perUser: 200},
		workspaces: creationLimits{perRootChat: 10, perUser: 20},
		limited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "coderd",
			Subsystem: "chatd",
			Name:      "creation_limited_total",
			Help:      "Number of creations by agents and automations that a creation limit refused.",
		}, []string{"kind", "scope"}),
	}
	if registerer != nil {
		registerer.MustRegister(g.limited)
	}
	return g
}

// creationLimitError refuses a creation.
type creationLimitError struct {
	kind, scope string
	limit       int
	next        time.Time
}

func (e *creationLimitError) Error() string {
	creator, instead := "This chat and its subagents", "Continue with the agents that you have (list_agents, message_agent), or do the work in this chat."
	if e.scope != creationScopeRootChat {
		creator = "The agents and automations of this user"
	}
	if e.kind == creationKindWorkspace {
		instead = "Use a workspace that exists, or ask the user."
	}
	// Round up, so that a retry at the named minute succeeds.
	next := e.next.UTC().Add(time.Minute - 1).Format("15:04 MST")
	return fmt.Sprintf("%s created %d %ss in the last hour, the most allowed. The next one is possible at %s. %s Do not retry before then.",
		creator, e.limit, e.kind, next, instead)
}

// creationLockID is the lock that serializes the creations of one kind for a
// user in an organization. A transaction takes it after its chat row locks
// and its other advisory locks, right before it counts.
func creationLockID(kind string, organizationID, ownerID uuid.UUID) int64 {
	return database.GenLockID("fork_creation_limit:" + kind + ":" + organizationID.String() + ":" + ownerID.String())
}

// checkChat takes the lock for the new chat that arg names and checks the
// limits. The chats rows are the record, so the insert of the chat counts it.
func (g *forkCreationGuard) checkChat(ctx context.Context, tx database.Store, arg forkdb.GetChatCreationLimitHitParams) error {
	if g == nil {
		return nil
	}
	if err := tx.AcquireLock(ctx, creationLockID(creationKindChat, arg.OrganizationID, arg.OwnerID)); err != nil {
		return xerrors.Errorf("lock chat creations: %w", err)
	}
	ftx, err := forkdb.From(tx)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	arg.PerRootChat, arg.PerUser = g.chats.perRootChat, g.chats.perUser
	hit, err := ftx.GetChatCreationLimitHit(ctx, arg)
	err = g.limitError(creationKindChat, g.chats, hit.Scope, hit.CreatedAt, err)
	if limited, ok := errors.AsType[*creationLimitError](err); ok {
		return forkSpawnFailure(spawnCreationLimit, "", &limited.limit, limited)
	}
	return err
}

// limitError returns a creationLimitError for the limit that a query found,
// and nil when the query returned no row.
func (g *forkCreationGuard) limitError(kind string, limits creationLimits, scope string, createdAt time.Time, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return xerrors.Errorf("check %s creation limit: %w", kind, err)
	}
	g.limited.WithLabelValues(kind, scope).Inc()
	limit := limits.perUser
	if scope == creationScopeRootChat {
		limit = limits.perRootChat
	}
	return &creationLimitError{kind: kind, scope: scope, limit: int(limit), next: createdAt.Add(creationWindow)}
}

// beforeSubagentInsert returns the check that runs first in the transaction
// that inserts the child chatID of parent, or nil when the experiment is off.
func (g *forkCreationGuard) beforeSubagentInsert(ctx context.Context, chatID uuid.UUID, parent database.Chat) func(database.Store) error {
	if g == nil {
		return nil
	}
	return func(tx database.Store) error {
		// CreateChatWithID locks the root after this. Family operations
		// lock it first, so do that before the creation lock.
		rootChatID := subagentRootChatID(parent)
		if _, err := tx.GetChatByIDForShare(ctx, rootChatID); err != nil {
			return xerrors.Errorf("lock root chat: %w", err)
		}
		return g.checkChat(ctx, tx, forkdb.GetChatCreationLimitHitParams{
			ChatID:         chatID,
			OrganizationID: parent.OrganizationID,
			OwnerID:        parent.OwnerID,
			RootChatID:     uuid.NullUUID{UUID: rootChatID, Valid: true},
		})
	}
}
