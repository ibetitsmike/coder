package chatd

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLIFence records why a fenced claim of a bash call failed. The first
// error wins, and claims may record at the same time.
type forkCLIFence struct {
	mu  sync.Mutex
	err error
}

func (f *forkCLIFence) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
	}
}

// Err is the first fence error since the last Reset, or nil.
func (f *forkCLIFence) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// Reset forgets the recorded error before a retry.
func (f *forkCLIFence) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
}

// forkCLIStepJournal fills base with the journal scope of one bash call of a
// generation step. Its claims commit only while this task owns the running
// chat and the generation attempt, so an interrupt or a new worker wins. The
// fence records a claim that failed for that reason.
func (s *taskStarter) forkCLIStepJournal(
	machine *chatstate.ChatMachine,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	attempt int64,
	messageID int64,
	providerCallID string,
	base forkCLIJournalScope,
) (forkCLIJournalScope, *forkCLIFence) {
	journal := base
	if journal.Store == nil {
		journal.Store = s.server.db
	}
	if journal.Owner == uuid.Nil {
		journal.Owner = uuid.New()
	}
	if journal.ActorID == uuid.Nil {
		journal.ActorID = prepared.Chat.OwnerID
	}
	journal.Clock = s.opts.Clock
	journal.Logger = s.opts.Logger
	journal.Key = forkclitool.JournalKey{
		OrganizationID:     prepared.Chat.OrganizationID,
		ChatID:             prepared.Chat.ID,
		AssistantMessageID: messageID,
		ProviderCallID:     providerCallID,
	}
	fence := &forkCLIFence{}
	journal.ClaimTx = func(ctx context.Context, claim func(forkdb.Store) error) error {
		var claimErr error
		err := machine.Lock(ctx, func(store database.Store) error {
			chat, err := store.GetChatByID(ctx, input.ChatID)
			if err != nil {
				return xerrors.Errorf("get chat: %w", err)
			}
			if err := verifyTaskFence(chat, input, database.ChatStatusRunning, taskFenceOptions{requireHistory: true}); err != nil {
				return err
			}
			if _, err := verifyGenerationFence(chat, requireGenerationAttempt(attempt)); err != nil {
				return err
			}
			tx, err := forkdb.From(store)
			if err != nil {
				return err
			}
			claimErr = claim(tx)
			return claimErr
		})
		if err != nil && claimErr == nil {
			fence.set(err)
		}
		return err
	}
	return journal, fence
}
