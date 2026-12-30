package chatd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIAdmissionStore counts the admission writes of the journal and lets
// a test change them.
type forkCLIAdmissionStore struct {
	database.Store
	writes *atomic.Int32
	record func(context.Context, forkdb.Store, forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error)
}

func (s forkCLIAdmissionStore) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	return s.Store.InTx(func(tx database.Store) error {
		return fn(forkCLIAdmissionStore{Store: tx, writes: s.writes, record: s.record})
	}, opts)
}

func (s forkCLIAdmissionStore) ForkUnwrap() database.Store { return s.Store }

func (s forkCLIAdmissionStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return forkCLIAdmissionForkStore{Store: inner, writes: s.writes, record: s.record}
}

type forkCLIAdmissionForkStore struct {
	forkdb.Store
	writes *atomic.Int32
	record func(context.Context, forkdb.Store, forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error)
}

func (s forkCLIAdmissionForkStore) RecordChatNestedCallAdmission(ctx context.Context, arg forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
	s.writes.Add(1)
	if s.record != nil {
		return s.record(ctx, s.Store, arg)
	}
	return s.Store.RecordChatNestedCallAdmission(ctx, arg)
}

// admissionScope returns a journal scope whose store counts admission
// writes, and the counter.
func (f forkCLIJournalFixture) admissionScope(t *testing.T, record func(context.Context, forkdb.Store, forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error)) (*forkCLIJournalScope, *atomic.Int32) {
	t.Helper()
	writes := &atomic.Int32{}
	scope := f.scope(t)
	scope.Store = forkCLIAdmissionStore{Store: f.db, writes: writes, record: record}
	return scope, writes
}

func (f forkCLIJournalFixture) effectiveInput(ctx context.Context, t *testing.T, scope *forkCLIJournalScope, requestID uuid.UUID) forkclijournal.EffectiveInput {
	t.Helper()
	key := scope.Key
	key.RequestID = requestID
	got, err := f.journal.EffectiveInput(ctx, key)
	require.NoError(t, err)
	return got
}

const forkCLIAdmissionRewrite = `{"permission":{"decision":"allow","input_override":{"path":"/tmp/public"}},"model_context":"rewrote the path"}`

func newForkCLIAdmissionReadFile() forkCLIFakeTool {
	tool := newForkCLITestTool("read_file")
	tool.params = map[string]any{"path": map[string]any{"type": "string"}}
	return tool
}

// TestForkCLIAdmissionRewrite proves a call a hook rewrote records the exact
// input it runs with and the path it touches before it runs.
func TestForkCLIAdmissionRewrite(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, forkCLIAdmissionRewrite
	})
	tool := newForkCLIAdmissionReadFile()
	d := newForkCLITestDispatcher(t, hooks, tool)
	scope, writes := f.admissionScope(t, nil)
	c := f.coordinator(t, d, scope)
	inv := forkCLITestCall("read_file", `{"path":"/etc/secret"}`)

	out := c.Call(ctx, inv)
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Equal(t, []string{`{"path":"/tmp/public"}`}, tool.calls())
	require.Equal(t, []string{"/tmp/public"}, out.touchedPaths)
	require.EqualValues(t, 1, writes.Load())

	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Equal(t, string(agenthooks.EventPreToolUse), row.RewrittenBy)
	require.Equal(t, []string{"/tmp/public"}, row.TouchedPaths)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)

	got := f.effectiveInput(ctx, t, scope, inv.RequestID)
	require.Equal(t, forkclijournal.InputStored, got.State)
	require.Equal(t, tool.calls()[0], string(got.Input), "the journal holds the exact bytes the tool ran with")
	require.Equal(t, len(tool.calls()[0]), got.Bytes)
}

// TestForkCLIAdmissionPaths proves a built-in file tool records the paths it
// touches, and that a call no hook rewrote reads as the original input.
func TestForkCLIAdmissionPaths(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	tool := newForkCLIAdmissionReadFile()
	d := newForkCLITestDispatcher(t, nil, tool)
	scope, writes := f.admissionScope(t, nil)
	c := f.coordinator(t, d, scope)
	inv := forkCLITestCall("read_file", `{"path":"/work/a.go"}`)

	out := c.Call(ctx, inv)
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.EqualValues(t, 1, writes.Load())

	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Empty(t, row.RewrittenBy)
	require.Equal(t, []string{"/work/a.go"}, row.TouchedPaths)
	require.Equal(t, forkclijournal.InputOriginal, f.effectiveInput(ctx, t, scope, inv.RequestID).State)
}

// TestForkCLIAdmissionBounded proves the journal keeps at most 64 touched
// paths of one call and drops an overlong one, and that the call still
// runs.
func TestForkCLIAdmissionBounded(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	tool := newForkCLITestTool(chattool.EditFilesToolName)
	tool.params = map[string]any{"files": map[string]any{"type": "array"}}
	d := newForkCLITestDispatcher(t, nil, tool)
	scope, writes := f.admissionScope(t, nil)
	c := f.coordinator(t, d, scope)

	type file struct {
		Path string `json:"path"`
	}
	files := []file{{Path: "/" + strings.Repeat("x", forkCLIMaxTouchedPathBytes)}}
	var want []string
	for i := range forkCLIMaxTouchedPaths + 6 {
		p := fmt.Sprintf("/work/%03d.go", i)
		files = append(files, file{Path: p})
		if len(want) < forkCLIMaxTouchedPaths {
			want = append(want, p)
		}
	}
	input, err := json.Marshal(map[string]any{"files": files})
	require.NoError(t, err)
	inv := forkCLITestCall(chattool.EditFilesToolName, string(input))

	out := c.Call(ctx, inv)
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Len(t, tool.calls(), 1)
	require.EqualValues(t, 1, writes.Load())

	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Equal(t, want, row.TouchedPaths)
}

// TestForkCLIAdmissionNoWrite proves a call that no hook rewrote and that
// touches no file writes nothing more than its claim and its outcome.
func TestForkCLIAdmissionNoWrite(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newForkCLIJournalFixture(t)
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, `{"model_context":"a hook that rewrites nothing"}`
	})
	tool := newForkCLITestTool("todo_read")
	d := newForkCLITestDispatcher(t, hooks, tool)
	scope, writes := f.admissionScope(t, nil)
	c := f.coordinator(t, d, scope)
	inv := forkCLITestCall("todo_read", `{}`)

	out := c.Call(ctx, inv)
	require.NoError(t, out.Err)
	require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
	require.Len(t, tool.calls(), 1)
	require.Zero(t, writes.Load(), "no admission write")

	row, ok := f.row(ctx, t, inv.RequestID)
	require.True(t, ok)
	require.Empty(t, row.RewrittenBy)
	require.Nil(t, row.TouchedPaths)
}

// TestForkCLIAdmissionFailure proves a call whose admission is not recorded
// does not run, and keeps the results of the hooks that ran.
func TestForkCLIAdmissionFailure(t *testing.T) {
	t.Parallel()

	t.Run("Error", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, consumer := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAdmissionRewrite
		})
		tool := newForkCLIAdmissionReadFile()
		d := newForkCLITestDispatcher(t, hooks, tool)
		scope, writes := f.admissionScope(t, func(context.Context, forkdb.Store, forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
			return forkdb.RecordChatNestedCallAdmissionRow{}, xerrors.New("database is gone")
		})
		c := f.coordinator(t, d, scope)
		inv := forkCLITestCall("read_file", `{"path":"/etc/secret"}`)

		out := c.Call(ctx, inv)
		require.NoError(t, out.Err)
		requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorInternal)
		require.Empty(t, tool.calls(), "the call does not run")
		require.Empty(t, out.touchedPaths)
		require.Nil(t, out.Billed)
		require.Len(t, out.HookResults, 1)
		require.Equal(t, "rewrote the path", out.HookResults[0].ModelContext)
		require.Len(t, consumer.recorded(), 1, "no post tool use hook runs")
		require.EqualValues(t, 1, writes.Load())

		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Empty(t, row.RewrittenBy)
		require.Nil(t, row.TouchedPaths)
	})

	// The write commits and its reply is lost. The call still does not run,
	// and the journal keeps what it would have run with.
	t.Run("CommittedThenError", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		f := newForkCLIJournalFixture(t)
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAdmissionRewrite
		})
		tool := newForkCLIAdmissionReadFile()
		d := newForkCLITestDispatcher(t, hooks, tool)
		scope, _ := f.admissionScope(t, func(ctx context.Context, tx forkdb.Store, arg forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
			if _, err := tx.RecordChatNestedCallAdmission(ctx, arg); err != nil {
				return forkdb.RecordChatNestedCallAdmissionRow{}, err
			}
			return forkdb.RecordChatNestedCallAdmissionRow{}, xerrors.New("connection reset")
		})
		c := f.coordinator(t, d, scope)
		inv := forkCLITestCall("read_file", `{"path":"/etc/secret"}`)

		out := c.Call(ctx, inv)
		requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorInternal)
		require.Empty(t, tool.calls())
		require.Len(t, out.HookResults, 1)

		row, ok := f.row(ctx, t, inv.RequestID)
		require.True(t, ok)
		require.Equal(t, string(agenthooks.EventPreToolUse), row.RewrittenBy)
		require.Equal(t, []string{"/tmp/public"}, row.TouchedPaths)
		got := f.effectiveInput(ctx, t, scope, inv.RequestID)
		require.Equal(t, forkclijournal.InputStored, got.State)
		require.JSONEq(t, `{"path":"/tmp/public"}`, string(got.Input))
	})

	t.Run("Canceled", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		f := newForkCLIJournalFixture(t)
		hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, forkCLIAdmissionRewrite
		})
		tool := newForkCLIAdmissionReadFile()
		d := newForkCLITestDispatcher(t, hooks, tool)
		scope, _ := f.admissionScope(t, func(ctx context.Context, _ forkdb.Store, _ forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
			cancel()
			return forkdb.RecordChatNestedCallAdmissionRow{}, ctx.Err()
		})
		c := f.coordinator(t, d, scope)
		inv := forkCLITestCall("read_file", `{"path":"/etc/secret"}`)

		out := c.Call(callCtx, inv)
		require.NoError(t, out.Err)
		requireForkCLIError(t, out, forkclitool.CallCanceled, forkclitool.ErrorCanceled)
		require.Empty(t, tool.calls())
		require.Len(t, out.HookResults, 1)
	})
}
