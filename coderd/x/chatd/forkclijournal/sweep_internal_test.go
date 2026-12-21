package forkclijournal

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// TestSweepRenewed proves the sweep spares a call whose worker renewed the
// lease after the sweep listed it. The renewal has to land between the list
// and the lock, so the test calls sweepOne with the stale listed row.
func TestSweepRenewed(t *testing.T) {
	t.Parallel()
	db, _ := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := dbgen.Chat(t, db, database.Chat{
		OrganizationID:    dbgen.Organization(t, db, database.Organization{}).ID,
		OwnerID:           dbgen.User(t, db, database.User{}).ID,
		LastModelConfigID: dbgen.ChatModelConfig(t, db, database.ChatModelConfig{}).ID,
	})
	msg := dbgen.ChatMessage(t, db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	j := New(db, clock, time.Minute)
	s := Start{
		Key: forkclitool.JournalKey{
			OrganizationID:     chat.OrganizationID,
			ChatID:             chat.ID,
			AssistantMessageID: msg.ID,
			ProviderCallID:     "call_bash",
			RequestID:          uuid.New(),
		},
		ActorID:   chat.OwnerID,
		ProcessID: "proc-1",
		ToolID:    "coder:list_templates",
		Input:     json.RawMessage(`{}`),
		Owner:     uuid.New(),
	}

	claim, err := j.Begin(ctx, s)
	require.NoError(t, err)
	clock.Advance(3 * time.Minute)
	cutoff := clock.Now().Add(-time.Minute)

	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	listed, err := fdb.ListChatNestedCallsLeaseExpired(ctx, forkdb.ListChatNestedCallsLeaseExpiredParams{Now: cutoff, LimitCount: 10})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.NoError(t, j.Renew(ctx, s.Key, claim.Fence))

	ended, err := j.sweepOne(ctx, listed[0], cutoff, clock.Now())
	require.NoError(t, err)
	require.False(t, ended, "a renewed lease keeps the call")
	row, err := fdb.GetChatNestedCall(ctx, forkdb.GetChatNestedCallParams{RequestID: s.Key.RequestID, ChatID: s.Key.ChatID})
	require.NoError(t, err)
	require.False(t, forkclitool.EventState(row.State).Terminal())
	require.Equal(t, claim.Fence, row.Fence)
}
