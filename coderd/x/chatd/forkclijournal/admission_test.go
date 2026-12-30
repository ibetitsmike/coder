package forkclijournal_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

const rewriter = "pre_tool_use"

// TestAdmission proves the journal keeps the exact input a hook rewrote,
// keeps only the length of an oversized one, and refuses a write under a
// stale fence or after the call finished.
func TestAdmission(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"path":"a.txt"}`, false)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	got, err := f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.EffectiveInput{State: forkclijournal.InputOriginal}, got)

	merged, err := f.journal.RecordAdmission(ctx, s.Key, claim.Fence, forkclijournal.Admission{TouchedPaths: []string{"/w/a.txt"}})
	require.NoError(t, err)
	require.Equal(t, 1, merged)
	got, err = f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.InputOriginal, got.State, "paths alone are no rewrite")
	require.Equal(t, []string{"/w/a.txt"}, f.call(ctx, t, s).TouchedPaths)

	// The exact bytes, spacing and key order included.
	exact := json.RawMessage(`{ "path" : "b.txt",  "api_key":"sk-1" }`)
	merged, err = f.journal.RecordAdmission(ctx, s.Key, claim.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: exact, TouchedPaths: []string{"/w/b.txt", "/w/a.txt"},
	})
	require.NoError(t, err)
	require.Equal(t, 2, merged)
	got, err = f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.EffectiveInput{
		State: forkclijournal.InputStored, RewrittenBy: rewriter, Input: exact, Bytes: len(exact),
	}, got)
	require.Equal(t, []string{"/w/a.txt", "/w/b.txt"}, f.call(ctx, t, s).TouchedPaths)

	_, err = f.journal.RecordAdmission(ctx, s.Key, claim.Fence+1, forkclijournal.Admission{TouchedPaths: []string{"/w/c.txt"}})
	require.ErrorIs(t, err, forkclijournal.ErrFenced)
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, completed(s, "ok")))
	_, err = f.journal.RecordAdmission(ctx, s.Key, claim.Fence, forkclijournal.Admission{TouchedPaths: []string{"/w/c.txt"}})
	require.ErrorIs(t, err, forkclijournal.ErrFenced, "a finished call takes no admission")
	got, err = f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.InputStored, got.State)
	require.Equal(t, []string{"/w/a.txt", "/w/b.txt"}, f.call(ctx, t, s).TouchedPaths)

	big := f.start(`{}`, false)
	claim, err = f.journal.Begin(ctx, big)
	require.NoError(t, err)
	oversized := json.RawMessage(`{"content":"` + strings.Repeat("x", forkdb.MaxChatNestedCallEffectiveInputBytes) + `"}`)
	_, err = f.journal.RecordAdmission(ctx, big.Key, claim.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: oversized,
	})
	require.NoError(t, err)
	got, err = f.journal.EffectiveInput(ctx, big.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.EffectiveInput{
		State: forkclijournal.InputOversized, RewrittenBy: rewriter, Bytes: len(oversized),
	}, got, "an oversized input is never cut")
	require.Nil(t, f.call(ctx, t, big).TouchedPaths)

	missing := big.Key
	missing.RequestID = uuid.New()
	_, err = f.journal.EffectiveInput(ctx, missing)
	require.ErrorIs(t, err, forkclijournal.ErrNotFound)
}

// TestAdmissionLost proves a call that recorded its rewrite and was lost
// before its result ends uncertain and keeps the rewrite it may have run
// with.
func TestAdmissionLost(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"path":"a.txt"}`, false)
	first, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	rewritten := json.RawMessage(`{"path":"b.txt"}`)
	_, err = f.journal.RecordAdmission(ctx, s.Key, first.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: rewritten, TouchedPaths: []string{"/w/b.txt"},
	})
	require.NoError(t, err)
	// The worker crashes after the write and before the tool runs.
	f.clock.Advance(2 * time.Minute)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Replay, claim.Decision, "the write does not make the call safe to run again")
	require.Equal(t, forkclitool.CallUncertain, claim.Result.Status)

	got, err := f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.EffectiveInput{
		State: forkclijournal.InputStored, RewrittenBy: rewriter, Input: rewritten, Bytes: len(rewritten),
	}, got)
	require.Equal(t, []string{"/w/b.txt"}, f.call(ctx, t, s).TouchedPaths)
}

// TestAdmissionTakeover proves a replay safe call that is taken over after
// its write runs again from the input the CLI sent: the lost run's rewrite
// goes, its paths stay, and the lost owner can no longer write.
func TestAdmissionTakeover(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"path":"a.txt"}`, true)
	first, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	_, err = f.journal.RecordAdmission(ctx, s.Key, first.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: json.RawMessage(`{"path":"b.txt"}`), TouchedPaths: []string{"/w/b.txt"},
	})
	require.NoError(t, err)

	f.clock.Advance(2 * time.Minute)
	second, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, second.Decision)
	require.Equal(t, first.Fence+1, second.Fence)
	got, err := f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.EffectiveInput{State: forkclijournal.InputOriginal}, got)
	require.Equal(t, []string{"/w/b.txt"}, f.call(ctx, t, s).TouchedPaths, "the lost run may have touched its paths")

	_, err = f.journal.RecordAdmission(ctx, s.Key, first.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: json.RawMessage(`{"path":"late.txt"}`),
	})
	require.ErrorIs(t, err, forkclijournal.ErrFenced)

	again := json.RawMessage(`{"path":"c.txt"}`)
	_, err = f.journal.RecordAdmission(ctx, s.Key, second.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: again, TouchedPaths: []string{"/w/c.txt"},
	})
	require.NoError(t, err)
	got, err = f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.InputStored, got.State)
	require.Equal(t, again, got.Input)
	require.Equal(t, []string{"/w/b.txt", "/w/c.txt"}, f.call(ctx, t, s).TouchedPaths)
}

// TestAdmissionPurged proves the payload purge drops the effective input,
// keeps who rewrote it and the paths, and that a reader sees the input as
// unavailable rather than original.
func TestAdmissionPurged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := testutil.Context(t, testutil.WaitLong)

	s := f.start(`{"path":"a.txt"}`, false)
	claim, err := f.journal.Begin(ctx, s)
	require.NoError(t, err)
	_, err = f.journal.RecordAdmission(ctx, s.Key, claim.Fence, forkclijournal.Admission{
		Rewritten: true, RewrittenBy: rewriter, Input: json.RawMessage(`{"path":"sensitive.txt"}`), TouchedPaths: []string{"/w/b.txt"},
	})
	require.NoError(t, err)
	require.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, completed(s, "ok")))

	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	purged, err := fdb.PurgeChatNestedCallPayloads(ctx, forkdb.PurgeChatNestedCallPayloadsParams{
		Before: f.clock.Now().Add(time.Hour), LimitCount: 10,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, purged)

	got, err := f.journal.EffectiveInput(ctx, s.Key)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.EffectiveInput{State: forkclijournal.InputUnavailable, RewrittenBy: rewriter}, got)
	row := f.call(ctx, t, s)
	require.Equal(t, []string{"/w/b.txt"}, row.TouchedPaths)
	require.Equal(t, rewriter, row.RewrittenBy)
}
