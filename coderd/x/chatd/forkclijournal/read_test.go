package forkclijournal_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// TestSnapshotOrder checks that pages follow the message order when calls
// start in another order, split inside one message and between calls that
// start at the same time, and keep the message bounds. Each call shows once.
func TestSnapshotOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	msgs := []int64{f.msg.ID}
	for range 2 {
		msgs = append(msgs, dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: f.chat.ID, Role: database.ChatMessageRoleAssistant}).ID)
	}
	// A background script of an old message goes on while newer messages
	// start calls, so each round starts a call in every message, the newest
	// message first. The clock moves only between the rounds, so the two
	// calls that one round starts in a message have the same start time.
	byMessage := map[int64][]forkclitool.JournalKey{}
	for range 2 {
		for i := len(msgs) - 1; i >= 0; i-- {
			for range 2 {
				s := f.start(`{}`, true)
				s.Key.AssistantMessageID = msgs[i]
				_, err := f.journal.Begin(ctx, s)
				require.NoError(t, err)
				byMessage[msgs[i]] = append(byMessage[msgs[i]], s.Key)
			}
		}
		f.clock.Advance(time.Second)
	}

	for name, tc := range map[string]struct {
		first forkclijournal.Page
		want  []int64
	}{
		"whole chat": {forkclijournal.Page{}, msgs},
		"min":        {forkclijournal.Page{MessageID: msgs[1]}, msgs[1:]},
		"before":     {forkclijournal.Page{BeforeMessageID: msgs[2]}, msgs[:2]},
		"both":       {forkclijournal.Page{MessageID: msgs[1], BeforeMessageID: msgs[2]}, msgs[1:2]},
		"empty":      {forkclijournal.Page{MessageID: msgs[2] + 1}, nil},
	} {
		want := []forkclitool.JournalKey{}
		for _, id := range tc.want {
			want = append(want, byMessage[id]...)
		}
		// Size 3 splits a message, 1 also splits equal start times.
		for _, limit := range []int32{1, 3, 200} {
			got := []forkclijournal.Call{}
			for page := &tc.first; page != nil; {
				_, calls, next, err := f.journal.Snapshot(ctx, f.chat.ID, *page, limit)
				require.NoError(t, err)
				require.LessOrEqual(t, len(calls), int(limit))
				got = append(got, calls...)
				page = next
			}
			keys := []forkclitool.JournalKey{}
			for i, c := range got {
				keys = append(keys, c.Key)
				if i == 0 {
					continue
				}
				prev := got[i-1]
				require.LessOrEqual(t, prev.Key.AssistantMessageID, c.Key.AssistantMessageID, "%s: message order", name)
				if prev.Key.AssistantMessageID == c.Key.AssistantMessageID {
					require.False(t, c.CreatedAt.Before(prev.CreatedAt), "%s: start order in a message", name)
				}
			}
			require.ElementsMatch(t, want, keys, "%s with limit %d", name, limit)
		}
	}
}

// TestEventsCall checks that only the last event of each call in a read
// carries the call, and that this is the call a snapshot shows, with the
// stored redaction, with an omitted result and after the payload purge.
func TestEventsCall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	asked := f.start(`{"questions":[{"secret":true},{"secret":false},{"secret":"true"},{"api_key":"sk-secret"}]}`, true)
	claim, err := f.journal.Begin(ctx, asked)
	require.NoError(t, err)
	big := f.start(`{}`, true)
	bigClaim, err := f.journal.Begin(ctx, big)
	require.NoError(t, err)
	require.NoError(t, f.journal.Associate(ctx, asked.Key, claim.Fence, forkclitool.Association{Kind: "chat", ID: uuid.NewString()}))
	require.NoError(t, f.journal.Finish(ctx, big.Key, bigClaim.Fence, completed(big, strings.Repeat("x", 300<<10))))
	require.NoError(t, f.journal.Finish(ctx, asked.Key, claim.Fence, completed(asked, "ok")))

	// check reads all events and returns the calls they carry.
	check := func() map[uuid.UUID]forkclijournal.Call {
		events, _, err := f.journal.Events(ctx, f.chat.ID, 0, 100)
		require.NoError(t, err)
		require.Len(t, events, 5)
		carried := map[uuid.UUID]forkclijournal.Call{}
		for _, e := range events {
			if e.Call != nil {
				require.Equal(t, e.Seq, e.Call.Seq, "the last event of the call carries it")
				require.NotContains(t, carried, e.Key.RequestID)
				carried[e.Key.RequestID] = *e.Call
			}
		}
		_, calls, _, err := f.journal.Snapshot(ctx, f.chat.ID, forkclijournal.Page{}, 10)
		require.NoError(t, err)
		require.Len(t, calls, 2)
		for _, c := range calls {
			require.Equal(t, c, carried[c.Key.RequestID], "an event shows the call as a snapshot does")
		}
		return carried
	}

	carried := check()
	require.JSONEq(t,
		`{"questions":[{"secret":true},{"secret":false},{"secret":"[REDACTED]"},{"api_key":"[REDACTED]"}]}`,
		string(carried[asked.Key.RequestID].Input))
	require.Equal(t, "ok", carried[asked.Key.RequestID].Result.Content[0].Text)
	require.Len(t, carried[asked.Key.RequestID].Associations, 1)
	require.Empty(t, carried[big.Key.RequestID].Result.Content)
	require.Contains(t, carried[big.Key.RequestID].Result.Notices[0], "not stored")

	// A read that ends before the last event still carries the call, at its
	// stored seq, and the next read carries it again.
	events, next, err := f.journal.Events(ctx, f.chat.ID, 0, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Greater(t, events[0].Call.Seq, events[0].Seq)
	events, _, err = f.journal.Events(ctx, f.chat.ID, next, 100)
	require.NoError(t, err)
	require.Len(t, events, 4)

	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	purged, err := fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{
		Before: f.clock.Now().Add(time.Hour), LimitCount: 10,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, purged)
	for _, c := range check() {
		require.Nil(t, c.Input)
		require.Equal(t, forkclitool.CallCompleted, c.Result.Status)
		require.Empty(t, c.Result.Content)
		encoded, err := json.Marshal(c)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "secret")
	}
}
