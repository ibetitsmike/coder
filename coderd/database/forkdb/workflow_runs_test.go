package forkdb_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/testutil"
)

// TestUpdateWorkflowStepKeepsAReport checks that a reported row of a running
// run keeps its value against a later report and every engine write, so of
// two racing reports the first wins in the journal, while a report to an
// interrupted run replaces the value.
func TestUpdateWorkflowStepKeepsAReport(t *testing.T) {
	t.Parallel()

	db, _ := dbtestutil.NewDB(t)
	ctx := testutil.Context(t, testutil.WaitLong)
	chat := wakeupTestChat(t, db)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)

	owner := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	runID, stepID := uuid.New(), uuid.New()
	require.NoError(t, fdb.InsertWorkflowRun(ctx, forkdb.InsertWorkflowRunParams{
		ID: runID, ChatID: chat.ID, ModelConfigID: chat.LastModelConfigID, Script: "run()",
		Args: json.RawMessage(`{}`), Status: "running", OwnerID: owner,
	}))
	_, err = fdb.InsertWorkflowStep(ctx, forkdb.InsertWorkflowStepParams{
		ID: stepID, RunID: runID, SpecKey: "step", Status: "running", OwnerID: owner,
	})
	require.NoError(t, err)
	report := func(value string, ownerID uuid.NullUUID, status string) int64 {
		n, err := fdb.UpdateWorkflowStep(ctx, forkdb.UpdateWorkflowStepParams{
			ID: stepID, Status: status, OwnerID: ownerID,
			Value: pqtype.NullRawMessage{RawMessage: json.RawMessage(value), Valid: value != ""},
		})
		require.NoError(t, err)
		return n
	}
	value := func() string {
		row, err := fdb.GetWorkflowStep(ctx, stepID)
		require.NoError(t, err)
		return row.Status + " " + string(row.Value.RawMessage)
	}

	require.EqualValues(t, 1, report(`"first"`, uuid.NullUUID{}, "reported"))
	require.EqualValues(t, 0, report(`"second"`, uuid.NullUUID{}, "reported"), "a later report of a running run")
	require.EqualValues(t, 0, report("", owner, "failed"), "the engine fails a reported step")
	require.EqualValues(t, 0, report("", owner, "reminded"), "the engine reminds a reported step")
	require.Equal(t, `reported "first"`, value())

	_, err = fdb.UpdateWorkflowRunStatus(ctx, forkdb.UpdateWorkflowRunStatusParams{
		ID: runID, Status: "interrupted", OwnerID: owner,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, report(`"latest"`, uuid.NullUUID{}, "reported"), "a report to an interrupted run")
	require.Equal(t, `reported "latest"`, value())
}
