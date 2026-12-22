package chatd

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

const forkCLILiteralRead = "coder tool read_file --path /tmp/a.txt"

const forkCLIReadFileTool = "read_file"

// forkCLILiteralEvents are the hook events of one literal read_file call.
var forkCLILiteralEvents = []string{
	forkCLIToolEvent(agenthooks.EventPreToolUse, chattool.ExecuteToolName),
	forkCLIToolEvent(agenthooks.EventPreToolUse, forkCLIReadFileTool),
	forkCLIToolEvent(agenthooks.EventPostToolUse, forkCLIReadFileTool),
	forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName),
}

// literalResult is the execute result of the chat's one tool result.
func (f *forkCLIParkFixture) literalResult(t *testing.T) workspacetools.ExecuteResult {
	t.Helper()
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	var got workspacetools.ExecuteResult
	require.NoError(t, json.Unmarshal(results[0].Result, &got), string(results[0].Result))
	return got
}

// literalRow is the chat's one journal row, for tool.
func (f *forkCLIParkFixture) literalRow(t *testing.T, tool string) forkdb.ChatNestedCall {
	t.Helper()
	rows := f.controlRows(t)
	require.Len(t, rows, 1)
	require.Equal(t, "builtin:"+tool, rows[0].ToolID)
	return rows[0]
}

// latestBuild is the latest build of the chat's workspace.
func (f *forkCLIParkFixture) latestBuild(t *testing.T) database.WorkspaceBuild {
	t.Helper()
	build, err := f.store.db.GetLatestWorkspaceBuildByWorkspaceID(f.ctx, f.chat.WorkspaceID.UUID)
	require.NoError(t, err)
	return build
}

// forkCLIBlockingConn is a parity connection whose process output and
// file writes block until their context ends.
type forkCLIBlockingConn struct {
	*forkCLIParityConn

	started  chan struct{}
	canceled chan error
}

func newForkCLIBlockingConn() *forkCLIBlockingConn {
	return &forkCLIBlockingConn{forkCLIParityConn: &forkCLIParityConn{}, started: make(chan struct{}, 8), canceled: make(chan error, 8)}
}

func (c *forkCLIBlockingConn) block(ctx context.Context) error {
	c.started <- struct{}{}
	<-ctx.Done()
	c.canceled <- ctx.Err()
	return ctx.Err()
}

func (c *forkCLIBlockingConn) ProcessOutput(ctx context.Context, id string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
	c.record("output " + id)
	if opts == nil || !opts.Wait {
		return workspacesdk.ProcessOutputResponse{}, xerrors.New("snapshot after the wait")
	}
	return workspacesdk.ProcessOutputResponse{}, c.block(ctx)
}

func (c *forkCLIBlockingConn) WriteFile(ctx context.Context, path string, _ io.Reader) error {
	c.record("write " + path)
	return c.block(ctx)
}

// TestForkCLILiteralStep runs one literal read_file through bash in each
// shell state. The server runs it with its hooks and its journal row, and
// the model reads the execute result the shell would give. A stopped or
// building workspace gives the dial error of the inner tool, and nothing
// starts the workspace.
func TestForkCLILiteralStep(t *testing.T) {
	t.Parallel()
	dialErr := xerrors.New("the agent is unreachable")
	cases := []struct {
		name    string
		ready   bool
		stopped bool
		dialErr error
		want    string
	}{
		{name: "Ready", ready: true},
		{name: "Stopped", stopped: true, dialErr: dialErr, want: "workspace has no running agent"},
		{name: "Building", dialErr: dialErr, want: dialErr.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := &forkCLIParityConn{}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz:   true,
				conn:    conn,
				ready:   tc.ready,
				stopped: tc.stopped,
				dialErr: tc.dialErr,
				control: forkCLIControlScope(),
				steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLILiteralRead)},
			})
			before := f.latestBuild(t)
			f.wait(t, database.ChatStatusWaiting)
			require.Len(t, f.streams(), 2)
			require.Equal(t, forkCLILiteralEvents, f.toolEvents())
			row := f.literalRow(t, forkCLIReadFileTool)
			require.Equal(t, string(forkclitool.EventCompleted), row.State)
			got := f.literalResult(t)
			after := f.latestBuild(t)
			require.Equal(t, before.ID, after.ID, "no build starts")
			if tc.dialErr == nil {
				require.Equal(t, forkclitool.ExitOK, got.ExitCode)
				require.True(t, got.Success)
				require.Contains(t, got.Output, "contents")
				require.Equal(t, []string{"read /tmp/a.txt"}, conn.recorded())
				return
			}
			require.Equal(t, forkclitool.ExitToolError, got.ExitCode)
			require.False(t, got.Success)
			require.Contains(t, got.Output, tc.want)
			require.Empty(t, conn.recorded())
		})
	}
}

// TestForkCLILiteralStepJSON renders a literal call with --output json as
// the CLI does: the call result as one JSON document.
func TestForkCLILiteralStepJSON(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    &forkCLIParityConn{},
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLILiteralRead+" --output json")},
	})
	f.wait(t, database.ChatStatusWaiting)
	got := f.literalResult(t)
	require.Equal(t, forkclitool.ExitOK, got.ExitCode)
	var result forkclitool.CallResult
	require.NoError(t, json.Unmarshal([]byte(got.Output), &result), got.Output)
	require.Equal(t, forkclitool.CallCompleted, result.Status)
	require.Equal(t, "builtin:"+forkCLIReadFileTool, result.ToolID)
}

// TestForkCLILiteralStepTwoCalls sends two literal calls in one step. A
// literal server call must be the only call of its step, as a control
// action must, so both are refused before their hooks and neither runs.
func TestForkCLILiteralStepTwoCalls(t *testing.T) {
	t.Parallel()
	conn := &forkCLIParityConn{}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, "coder tool read_file --path /tmp/b.txt"),
		)},
	})
	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	for _, result := range results {
		require.Contains(t, string(result.Result), "read_file runs on the server, so it must be the only tool call of its step")
	}
	require.Empty(t, f.toolEvents())
	require.Empty(t, f.controlRows(t))
	require.Empty(t, conn.recorded())
}

// TestForkCLILiteralStepAsync sends literal calls that set async_after_ms,
// as a background or timeout request does. They are not literal server
// calls: a ready shell would run them, and with none the call is refused
// with the reason.
func TestForkCLILiteralStepAsync(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		input string
	}{
		{name: "Background", input: `{"command":"` + forkCLILiteralRead + `","description":"d","async_after_ms":0}`},
		{name: "Timeout", input: `{"command":"` + forkCLILiteralRead + `","description":"d","async_after_ms":10000}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := &forkCLIParityConn{}
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				conn:    conn,
				stopped: true,
				control: forkCLIControlScope(),
				steps:   [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, tc.input)},
			})
			f.wait(t, database.ChatStatusWaiting)
			results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
			require.Len(t, results, 1)
			require.Contains(t, string(results[0].Result), "unavailable: the workspace is stopped, so bash runs only literal coder tool commands that need no shell")
			require.Empty(t, f.controlRows(t))
			require.Empty(t, conn.recorded())
		})
	}
}

// TestForkCLILiteralStepInterrupt interrupts the chat while a literal
// process_output waits for its process. The inner call's context ends, the
// interrupt answers the bash call, and the bash post hook does not run.
func TestForkCLILiteralStepInterrupt(t *testing.T) {
	t.Parallel()
	conn := newForkCLIBlockingConn()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool process_output --process_id p1 --wait_timeout 10m")},
	})
	testutil.RequireReceive(f.ctx, t, conn.started)
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, conn.canceled), context.Canceled)

	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 1)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 1)
	require.Contains(t, string(results[0].Result), interruptedToolResultErrorMessage)
	require.NotContains(t, f.toolEvents(), forkCLIToolEvent(agenthooks.EventPostToolUse, chattool.ExecuteToolName))
	require.Equal(t, []string{"output p1"}, conn.recorded())
}

// TestForkCLILiteralStepLostLease takes the lease of a running literal
// write_file, as a worker that found it expired would. The write's context
// ends, the call ends uncertain, and the write never runs a second time.
func TestForkCLILiteralStepLostLease(t *testing.T) {
	t.Parallel()
	conn := newForkCLIBlockingConn()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, "coder tool write_file --path /tmp/a.txt --content hi")},
	})
	testutil.RequireReceive(f.ctx, t, conn.started)
	row := f.literalRow(t, chattool.WriteFileToolName)
	require.False(t, row.ReplaySafe)
	_, err := f.store.fdb.UpdateChatNestedCall(f.ctx, forkdb.UpdateChatNestedCallParams{
		State:          row.State,
		Associations:   row.Associations,
		Result:         row.Result,
		ResultDigest:   row.ResultDigest,
		NewFence:       row.Fence + 1,
		LeaseOwner:     uuid.NullUUID{UUID: uuid.New(), Valid: true},
		LeaseExpiresAt: row.LeaseExpiresAt,
		LastSeq:        row.LastSeq,
		Deliveries:     row.Deliveries,
		FinishedAt:     row.FinishedAt,
		Now:            dbtime.Now(),
		RequestID:      row.RequestID,
		ChatID:         row.ChatID,
		Fence:          row.Fence,
	})
	require.NoError(t, err)
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, conn.canceled), context.Canceled)

	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 2)
	got := f.literalResult(t)
	require.Equal(t, forkclitool.ExitToolError, got.ExitCode)
	require.Contains(t, got.Output, "the outcome of the call could not be recorded")
	require.Equal(t, []string{"write /tmp/a.txt"}, conn.recorded())
}
