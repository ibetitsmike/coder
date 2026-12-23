package chatd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/toolsdk/workspacetools"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/websocket"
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

// forkCLIMeetConn is a parity connection whose reads and edits wait until
// n of them run at the same time, so a test sees that they overlap. A call
// that waits longer than testutil.WaitShort fails.
type forkCLIMeetConn struct {
	*forkCLIParityConn

	n   int
	mu  sync.Mutex
	in  int
	met chan struct{}
}

func newForkCLIMeetConn(n int) *forkCLIMeetConn {
	return &forkCLIMeetConn{forkCLIParityConn: &forkCLIParityConn{}, n: n, met: make(chan struct{})}
}

func (c *forkCLIMeetConn) meet(ctx context.Context) error {
	c.mu.Lock()
	c.in++
	if c.in == c.n {
		close(c.met)
	}
	c.mu.Unlock()
	timer := time.NewTimer(testutil.WaitShort)
	defer timer.Stop()
	select {
	case <-c.met:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return xerrors.New("the calls did not run at the same time")
	}
}

func (c *forkCLIMeetConn) ReadFileLines(ctx context.Context, path string, offset, limit int64, limits workspacesdk.ReadFileLinesLimits) (workspacesdk.ReadFileLinesResponse, error) {
	if err := c.meet(ctx); err != nil {
		return workspacesdk.ReadFileLinesResponse{}, err
	}
	return c.forkCLIParityConn.ReadFileLines(ctx, path, offset, limit, limits)
}

func (c *forkCLIMeetConn) EditFiles(ctx context.Context, req workspacesdk.FileEditRequest) (workspacesdk.FileEditResponse, error) {
	if err := c.meet(ctx); err != nil {
		return workspacesdk.FileEditResponse{}, err
	}
	return c.forkCLIParityConn.EditFiles(ctx, req)
}

// literalResults is the execute result of each tool result of the chat, in
// call order.
func (f *forkCLIParkFixture) literalResults(t *testing.T) []workspacetools.ExecuteResult {
	t.Helper()
	var out []workspacetools.ExecuteResult
	for _, part := range f.toolParts(t, codersdk.ChatMessagePartTypeToolResult) {
		var got workspacetools.ExecuteResult
		require.NoError(t, json.Unmarshal(part.Result, &got), string(part.Result))
		out = append(out, got)
	}
	return out
}

// TestForkCLILiteralStepTwoReads sends two literal reads in one step. Both
// run on the server at the same time, as two native read_file calls do,
// and each has its own journal row and result.
func TestForkCLILiteralStepTwoReads(t *testing.T) {
	t.Parallel()
	conn := newForkCLIMeetConn(2)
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
	require.Len(t, f.streams(), 2)
	results := f.literalResults(t)
	require.Len(t, results, 2)
	for _, got := range results {
		require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
		require.Contains(t, got.Output, "contents")
	}
	rows := f.controlRows(t)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, "builtin:"+forkCLIReadFileTool, row.ToolID)
		require.Equal(t, string(forkclitool.EventCompleted), row.State)
	}
	require.NotEqual(t, rows[0].RequestID, rows[1].RequestID)
	require.ElementsMatch(t, []string{"read /tmp/a.txt", "read /tmp/b.txt"}, conn.recorded())
}

// TestForkCLILiteralStepTwoEdits sends two literal edit_files calls on one
// file in one step. They keep the native rule of edit_files, which runs
// its calls of a step at the same time, and both edits reach the agent.
func TestForkCLILiteralStepTwoEdits(t *testing.T) {
	t.Parallel()
	edit := func(text string) string {
		return `coder tool edit_files --json '{"files":[{"path":"/home/coder/a.txt","edits":[{"old_text":"old","new_text":"` + text + `"}]}]}'`
	}
	conn := newForkCLIMeetConn(2)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, edit("one")),
			forkCLIBashStep(t, edit("two")),
		)},
	})
	f.wait(t, database.ChatStatusWaiting)
	results := f.literalResults(t)
	require.Len(t, results, 2)
	for _, got := range results {
		require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
	}
	rows := f.controlRows(t)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, "builtin:"+chattool.EditFilesToolName, row.ToolID)
		require.Equal(t, string(forkclitool.EventCompleted), row.State)
	}
	recorded := conn.recorded()
	require.Len(t, recorded, 2)
	require.Contains(t, strings.Join(recorded, "\n"), `"new_text":"one"`)
	require.Contains(t, strings.Join(recorded, "\n"), `"new_text":"two"`)
}

// forkCLIScriptParityConn is a parity connection that runs processes, so a
// script bash call runs on it. It has no bridge, and every process prints
// "ok" and exits 0. ReadFile serves attach_file.
type forkCLIScriptParityConn struct {
	*forkCLIParityConn
}

func (c forkCLIScriptParityConn) StartProcess(_ context.Context, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	c.record("start " + req.Command)
	return workspacesdk.StartProcessResponse{ID: "p1", Started: true}, nil
}

func (forkCLIScriptParityConn) ProcessOutput(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
	return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
}

func (c forkCLIScriptParityConn) ReadFile(_ context.Context, path string, _, _ int64) (io.ReadCloser, string, error) {
	c.record("attach " + path)
	return io.NopCloser(strings.NewReader("attached\n")), "text/plain", nil
}

// TestForkCLILiteralStepBesideScript sends a literal read and a script in
// one step. The read runs on the server and the script runs in the
// workspace, and each answers its own call.
func TestForkCLILiteralStepBesideScript(t *testing.T) {
	t.Parallel()
	conn := forkCLIScriptParityConn{&forkCLIParityConn{}}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		script:  true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, forkCLIScriptCommand),
		)},
	})
	f.wait(t, database.ChatStatusWaiting)
	results := f.literalResults(t)
	require.Len(t, results, 2)
	require.Equal(t, forkclitool.ExitOK, results[0].ExitCode, results[0].Output)
	require.Contains(t, results[0].Output, "contents")
	require.True(t, results[1].Success, results[1].Output)
	require.Equal(t, "ok", results[1].Output)
	row := f.literalRow(t, forkCLIReadFileTool)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)
	require.ElementsMatch(t, []string{"read /tmp/a.txt", "start " + forkCLIScriptCommand}, conn.recorded())
}

// forkCLIPlatformConn is the connection of a current agent whose platform
// has no tool bridge: its bridged route answers 501, and its jobs run with
// bash and keep a log.
type forkCLIPlatformConn struct {
	forkCLIScriptParityConn
}

func (c forkCLIPlatformConn) StartProcess(ctx context.Context, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	resp, err := c.forkCLIScriptParityConn.StartProcess(ctx, req)
	resp.Shell = forkclitool.ShellBash
	return resp, err
}

func (c forkCLIPlatformConn) ProcessOutput(ctx context.Context, id string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
	resp, err := c.forkCLIScriptParityConn.ProcessOutput(ctx, id, opts)
	resp.Shell = forkclitool.ShellBash
	resp.Log = &workspacesdk.ForkJobLog{Path: "/tmp/p1.log"}
	return resp, err
}

func (forkCLIPlatformConn) ForkDialBridgedProcess(context.Context) (*websocket.Conn, error) {
	return nil, forkCLIScriptDialStatus(http.StatusNotImplemented)
}

// TestForkCLILiteralStepNoBridgePlatform runs a step on a macOS agent whose
// bridged route answers 501. The guidance asks for one `coder tool` command
// per bash call, the literal read runs on the server, and a script with
// `coder tool` runs without the bridge and gets the platform note.
func TestForkCLILiteralStepNoBridgePlatform(t *testing.T) {
	t.Parallel()
	conn := forkCLIPlatformConn{forkCLIScriptParityConn{&forkCLIParityConn{}}}
	script := "coder tool read_file --path /tmp/a.txt | head"
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		agentOS: "darwin",
		script:  true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, script),
		)},
	})
	f.wait(t, database.ChatStatusWaiting)
	system := forkCLIRequestSystem(t, f.streams()[0])
	require.Contains(t, system, "This workspace agent runs on macOS, where `coder tool` does not work inside a script.")
	require.NotContains(t, system, "`--json @file`")
	results := f.literalResults(t)
	require.Len(t, results, 2)
	require.Equal(t, forkclitool.ExitOK, results[0].ExitCode, results[0].Output)
	require.Contains(t, results[0].Output, "contents")
	require.Empty(t, results[0].Note)
	require.Equal(t, "ok", results[1].Output)
	require.Equal(t, forkCLIUnbridgedPlatform.note(), results[1].Note)
	row := f.literalRow(t, forkCLIReadFileTool)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)
	require.ElementsMatch(t, []string{"read /tmp/a.txt", "start " + script}, conn.recorded())
}

// TestForkCLILiteralStepUnbridgedHint runs each command that
// forkCLIScriptLiteralHint lists on an agent without the bridged route.
// Inline input, as flags or as a JSON object, list, whoami and help run on
// the server. Input from @file or from stdin is a script, which starts
// without tool access and gets the note.
func TestForkCLILiteralStepUnbridgedHint(t *testing.T) {
	t.Parallel()
	parity := &forkCLIParityConn{}
	const (
		fromFile  = "coder tool read_file --json @input.json"
		fromStdin = "coder tool read_file --json -"
	)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    &forkCLIE2EUnbridgedConn{AgentConn: forkCLIScriptParityConn{parity}},
		ready:   true,
		script:  true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, `coder tool read_file --json '{"path":"/tmp/b.txt"}'`),
			forkCLIBashStep(t, "coder tool list"),
			forkCLIBashStep(t, "coder tool whoami"),
			forkCLIBashStep(t, "coder tool read_file --help"),
			forkCLIBashStep(t, fromFile),
			forkCLIBashStep(t, fromStdin),
		},
	})
	f.wait(t, database.ChatStatusWaiting)
	results := f.literalResults(t)
	require.Len(t, results, 7)
	for i, got := range results[:5] {
		require.Equal(t, forkclitool.ExitOK, got.ExitCode, "step %d: %s", i, got.Output)
		require.Empty(t, got.Note, "step %d", i)
	}
	require.Contains(t, results[0].Output, "contents")
	require.Contains(t, results[1].Output, "contents")
	require.Contains(t, results[2].Output, forkCLIReadFileTool)
	require.Contains(t, results[3].Output, f.chat.ID.String())
	require.Contains(t, results[4].Output, "--path")
	// An agent without the bridged route also reports no shell, so a
	// script result also says the agent ran it with sh and kept no log.
	// The fixture's agent row has no started_at, so no step remembers
	// that the note was shown.
	for _, got := range results[5:] {
		require.Equal(t, forkCLIUnbridgedOutdated.note()+"\n"+forkCLIScriptLegacyNote, got.Note)
	}
	require.Equal(t, []string{
		"read /tmp/a.txt",
		"read /tmp/b.txt",
		"start " + fromFile,
		"start " + fromStdin,
	}, parity.recorded())
	rows := f.controlRows(t)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, "builtin:"+forkCLIReadFileTool, row.ToolID)
	}
}

// TestForkCLILiteralStepBesideAttach sends a literal read and a native
// attach_file call in one step. Both run, and each answers its own call.
func TestForkCLILiteralStepBesideAttach(t *testing.T) {
	t.Parallel()
	conn := forkCLIScriptParityConn{&forkCLIParityConn{}}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			chattest.AnthropicToolCallChunks("attach_file", `{"path":"/tmp/b.txt"}`),
		)},
	})
	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	var read workspacetools.ExecuteResult
	require.NoError(t, json.Unmarshal(results[0].Result, &read), string(results[0].Result))
	require.Equal(t, forkclitool.ExitOK, read.ExitCode, read.Output)
	require.Contains(t, read.Output, "contents")
	require.Equal(t, "attach_file", results[1].ToolName)
	require.False(t, results[1].IsError, string(results[1].Result))
	row := f.literalRow(t, forkCLIReadFileTool)
	require.Equal(t, string(forkclitool.EventCompleted), row.State)
	require.ElementsMatch(t, []string{"read /tmp/a.txt", "attach /tmp/b.txt"}, conn.recorded())
}

// TestForkCLILiteralStepInterruptSibling interrupts the chat while one
// literal call of the step waits and another has finished. The waiting
// call ends, and the finished call keeps its completed row. As for native
// tools, the interrupt answers every call of the step with the interrupt
// result, and neither call runs again.
func TestForkCLILiteralStepInterruptSibling(t *testing.T) {
	t.Parallel()
	conn := newForkCLIBlockingConn()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, "coder tool process_output --process_id p1 --wait_timeout 10m"),
		)},
	})
	testutil.RequireReceive(f.ctx, t, conn.started)
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		for _, row := range f.controlRows(t) {
			if row.ToolID == "builtin:"+forkCLIReadFileTool {
				return row.State == string(forkclitool.EventCompleted)
			}
		}
		return false
	}, testutil.IntervalFast)
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, conn.canceled), context.Canceled)

	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 1)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	for _, result := range results {
		require.Contains(t, string(result.Result), interruptedToolResultErrorMessage)
	}
	var states []string
	for _, row := range f.controlRows(t) {
		states = append(states, strings.TrimPrefix(row.ToolID, "builtin:")+"="+row.State)
	}
	require.Contains(t, states, forkCLIReadFileTool+"="+string(forkclitool.EventCompleted))
	require.Len(t, states, 2)
	require.ElementsMatch(t, []string{"read /tmp/a.txt", "output p1"}, conn.recorded())
}

// TestForkCLILiteralStepFenceLost loses the chat inside the claim of the
// first of two literal reads. The step commits no result of either call,
// and neither read runs.
func TestForkCLILiteralStepFenceLost(t *testing.T) {
	t.Parallel()
	var claimed, lost atomic.Bool
	conn := &forkCLIParityConn{}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, "coder tool read_file --path /tmp/b.txt"),
		)},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{
				Store: db,
				nested: func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
					row, err := tx.InsertChatNestedCall(ctx, arg)
					if err == nil && !lost.Load() {
						claimed.Store(true)
					}
					return row, err
				},
				commit: func() error {
					if claimed.CompareAndSwap(true, false) {
						lost.Store(true)
						return errors.Join(errTaskExpectedExit, xerrors.New("chat not owned by task"))
					}
					return nil
				},
			}
		},
	})
	testutil.Eventually(f.ctx, t, func(context.Context) bool { return lost.Load() }, testutil.IntervalFast)
	require.NoError(t, f.server.Close())

	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, chat.Status, string(chat.LastError.RawMessage))
	require.Empty(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult))
	require.Empty(t, f.controlRows(t))
	require.Empty(t, conn.recorded())
	require.Len(t, f.streams(), 1)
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
// ends and this worker ends the call uncertain. write_file is replay safe,
// so a later worker that finds the lease expired may run it again.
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
	require.True(t, row.ReplaySafe)
	f.takeLease(t, row)
	require.ErrorIs(t, testutil.RequireReceive(f.ctx, t, conn.canceled), context.Canceled)

	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 2)
	got := f.literalResult(t)
	require.Equal(t, forkclitool.ExitToolError, got.ExitCode)
	require.Contains(t, got.Output, "the outcome of the call could not be recorded")
	require.Equal(t, []string{"write /tmp/a.txt"}, conn.recorded())
}

// takeLease gives row's lease to another worker, as a worker that took
// over the call would.
func (f *forkCLIParkFixture) takeLease(t *testing.T, row forkdb.ChatNestedCall) {
	t.Helper()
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
}

// forkCLIHoldConn is a meet connection whose reads, after they meet, also
// wait until release is closed.
type forkCLIHoldConn struct {
	*forkCLIMeetConn

	release chan struct{}
}

func (c *forkCLIHoldConn) ReadFileLines(ctx context.Context, path string, offset, limit int64, limits workspacesdk.ReadFileLinesLimits) (workspacesdk.ReadFileLinesResponse, error) {
	if err := c.meet(ctx); err != nil {
		return workspacesdk.ReadFileLinesResponse{}, err
	}
	select {
	case <-c.release:
	case <-ctx.Done():
		return workspacesdk.ReadFileLinesResponse{}, ctx.Err()
	}
	return c.forkCLIParityConn.ReadFileLines(ctx, path, offset, limit, limits)
}

// forkCLICallsStep is one model step with every call of calls.
func forkCLICallsStep(calls ...[]chattest.AnthropicChunk) []chattest.AnthropicChunk {
	out := append([]chattest.AnthropicChunk(nil), calls[0][:len(calls[0])-2]...)
	for i, call := range calls[1:] {
		end := len(call)
		if i < len(calls)-2 {
			end -= 2
		}
		for _, chunk := range call[1:end] {
			if strings.HasPrefix(chunk.Type, "content_block") {
				chunk.Index = i + 1
			}
			out = append(out, chunk)
		}
	}
	return out
}

// forkCLIBusyClaim is a claim of arg that finds another worker's live
// row, which the claim's rollback removes.
func forkCLIBusyClaim(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
	other := arg
	other.LeaseOwner = uuid.NullUUID{UUID: uuid.New(), Valid: true}
	if _, err := tx.InsertChatNestedCall(ctx, other); err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	return forkdb.ChatNestedCall{}, sql.ErrNoRows
}

// forkCLIReplayClaim is a claim of arg that finds the completed outcome
// another worker recorded, with text as its content.
func forkCLIReplayClaim(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams, text string) (forkdb.ChatNestedCall, error) {
	result, err := json.Marshal(forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: arg.RequestID, ToolID: arg.ToolID, Status: forkclitool.CallCompleted,
		Content: []forkclitool.Content{{Type: "text", Text: text}},
	})
	if err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	digest := sha256.Sum256(result)
	other := arg
	other.State = string(forkclitool.EventCompleted)
	other.LeaseOwner, other.LeaseExpiresAt = uuid.NullUUID{}, sql.NullTime{}
	other.FinishedAt = sql.NullTime{Time: dbtime.Now(), Valid: true}
	other.Result = pqtype.NullRawMessage{RawMessage: result, Valid: true}
	other.ResultDigest = digest[:]
	if _, err := tx.InsertChatNestedCall(ctx, other); err != nil {
		return forkdb.ChatNestedCall{}, err
	}
	return forkdb.ChatNestedCall{}, sql.ErrNoRows
}

// TestForkCLILiteralStepBilling sends three literal reads in one step. The
// first two run at the same time. The third finds a claim that another
// worker holds, waits for it, and then replays the outcome that worker
// recorded. The step bills the union of the two runs, as two native reads
// would bill, and neither the busy wait nor the replay is billed.
func TestForkCLILiteralStepBilling(t *testing.T) {
	t.Parallel()
	const (
		// heldAttempts is how many busy claims of the third call pass
		// while the first two calls run.
		heldAttempts = 10
		// waitAttempts is how many more busy claims pass after the first
		// two calls end. A billed wait would be at least twice as long as
		// the overlap.
		waitAttempts = 25
	)
	conn := &forkCLIHoldConn{forkCLIMeetConn: newForkCLIMeetConn(2), release: make(chan struct{})}
	var (
		mu       sync.Mutex
		attempts int
		metAt    time.Time
		freedAt  time.Time
	)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLICallsStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, "coder tool read_file --path /tmp/b.txt"),
			forkCLIBashStep(t, "coder tool read_file --path /tmp/c.txt"),
		)},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{Store: db, nested: func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
				if !strings.Contains(string(arg.Input.RawMessage), "/tmp/c.txt") {
					return tx.InsertChatNestedCall(ctx, arg)
				}
				mu.Lock()
				defer mu.Unlock()
				if metAt.IsZero() {
					select {
					case <-conn.met:
						metAt = time.Now()
					default:
						return forkCLIBusyClaim(ctx, tx, arg)
					}
				}
				attempts++
				switch {
				case attempts == heldAttempts:
					freedAt = time.Now()
					close(conn.release)
				case attempts > heldAttempts+waitAttempts:
					return forkCLIReplayClaim(ctx, tx, arg, "replayed contents")
				}
				return forkCLIBusyClaim(ctx, tx, arg)
			}}
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	results := f.literalResults(t)
	require.Len(t, results, 3)
	for _, got := range results {
		require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
	}
	require.Contains(t, results[2].Output, "replayed contents")
	require.ElementsMatch(t, []string{"read /tmp/a.txt", "read /tmp/b.txt"}, conn.recorded())

	usage := f.batchUsage(t)
	require.Len(t, usage, 1)
	mu.Lock()
	overlap := freedAt.Sub(metAt)
	mu.Unlock()
	billed := time.Duration(usage[0].BilledMs) * time.Millisecond
	require.Equal(t, 2, usage[0].BilledCalls, "the replay is not billed")
	// Both reads ran through the whole overlap.
	require.GreaterOrEqual(t, usage[0].BilledMs, overlap.Milliseconds())
	// A sum of the two runs, or a billed wait, is at least twice the
	// overlap.
	require.Less(t, billed, 2*overlap, "billed %s, overlap %s", billed, overlap)
}

// batchUsage is the tool batch usage of each step of the chat. Each one
// matches the runtime of its message.
func (f *forkCLIParkFixture) batchUsage(t *testing.T) []toolBatchUsagePayload {
	t.Helper()
	var usage []toolBatchUsagePayload
	for _, msg := range f.store.allMessages(t, f.chat.ID) {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if part.Type != toolBatchUsagePartType {
				continue
			}
			var got toolBatchUsagePayload
			require.NoError(t, json.Unmarshal(part.Result, &got))
			require.Equal(t, sql.NullInt64{Int64: got.BilledMs, Valid: true}, msg.RuntimeMs)
			usage = append(usage, got)
		}
	}
	return usage
}

const (
	forkCLINotesWrite = `coder tool notes --json '{"action":"write","path":"a.md","content":"from this step"}'`
	forkCLINotesRead  = `coder tool notes --json '{"action":"read","path":"a.md"}'`
)

// forkCLINotesOptions are the options of a token budget chat, which has the
// notes tool, whose write claim nested decides.
func forkCLINotesOptions(t *testing.T, nested func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error)) forkCLIParkOptions {
	return forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkTokenBudget},
		seed: func(db database.Store, org database.Organization, _ database.ChatModelConfig) {
			setForkTokenBudget(t, db, org.ID, codersdk.ForkTokenBudgetStrategyTokenBudget, codersdk.ForkTokenBudgetFallbackNewWindow)
		},
		steps: [][]chattest.AnthropicChunk{forkCLICallsStep(
			forkCLIBashStep(t, forkCLINotesWrite),
			forkCLIBashStep(t, forkCLINotesRead),
		)},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{Store: db, nested: func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
				if !strings.Contains(string(arg.Input.RawMessage), `"write"`) {
					return tx.InsertChatNestedCall(ctx, arg)
				}
				return nested(ctx, tx, arg)
			}}
		},
	}
}

// TestForkCLILiteralStepBusySerial sends a literal notes write whose claim
// another worker holds, then a notes read. notes is serial, so the read
// waits for the write, as it would after a native write, and reads the
// note the other worker wrote.
func TestForkCLILiteralStepBusySerial(t *testing.T) {
	t.Parallel()
	const heldAttempts = 10
	var (
		mu       sync.Mutex
		attempts int
	)
	f := newForkCLIParkFixture(t, forkCLINotesOptions(t, func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if attempts < heldAttempts {
			return forkCLIBusyClaim(ctx, tx, arg)
		}
		// The other worker's write commits with the outcome it recorded.
		if _, err := tx.WriteChatNote(ctx, forkdb.WriteChatNoteParams{
			ChatID: arg.ChatID, Path: "a.md", Content: "from the other worker", MaxNotes: 10,
		}); err != nil {
			return forkdb.ChatNestedCall{}, err
		}
		return forkCLIReplayClaim(ctx, tx, arg, "written by the other worker")
	}))
	f.wait(t, database.ChatStatusWaiting)

	results := f.literalResults(t)
	require.Len(t, results, 2)
	for _, got := range results {
		require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
	}
	require.Contains(t, results[0].Output, "written by the other worker")
	require.Contains(t, results[1].Output, "from the other worker")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, heldAttempts, attempts)
}

// TestForkCLILiteralStepBusySerialInterrupt interrupts a notes read that
// waits for a notes write whose claim another worker holds. Both calls
// end with the interrupt result, and the read never runs.
func TestForkCLILiteralStepBusySerialInterrupt(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLINotesOptions(t, forkCLIBusyClaim))
	readRow := func() (forkdb.ChatNestedCall, bool) {
		for _, row := range f.controlRows(t) {
			if strings.Contains(string(row.Input.RawMessage), `"read"`) {
				return row, true
			}
		}
		return forkdb.ChatNestedCall{}, false
	}
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		_, ok := readRow()
		return ok
	}, testutil.IntervalFast)
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)

	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	for _, result := range results {
		require.Contains(t, string(result.Result), interruptedToolResultErrorMessage)
	}
	row, ok := readRow()
	require.True(t, ok)
	require.NotEqual(t, string(forkclitool.EventCompleted), row.State)
}

// TestForkCLILiteralStepBusyUnrelated sends a literal read whose claim
// another worker holds, then a read of another file. read_file has no
// order, so the second read runs while the first one waits.
func TestForkCLILiteralStepBusyUnrelated(t *testing.T) {
	t.Parallel()
	const maxAttempts = 500
	conn := &forkCLIParityConn{}
	var (
		mu       sync.Mutex
		attempts int
		ranFirst bool
	)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    conn,
		ready:   true,
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLICallsStep(
			forkCLIBashStep(t, forkCLILiteralRead),
			forkCLIBashStep(t, "coder tool read_file --path /tmp/b.txt"),
		)},
		wrap: func(db database.Store) database.Store {
			return forkCLIControlFailStore{Store: db, nested: func(ctx context.Context, tx forkdb.Store, arg forkdb.InsertChatNestedCallParams) (forkdb.ChatNestedCall, error) {
				if !strings.Contains(string(arg.Input.RawMessage), "/tmp/a.txt") {
					return tx.InsertChatNestedCall(ctx, arg)
				}
				mu.Lock()
				defer mu.Unlock()
				attempts++
				if slices.Contains(conn.recorded(), "read /tmp/b.txt") {
					ranFirst = true
					return forkCLIReplayClaim(ctx, tx, arg, "replayed contents")
				}
				if attempts >= maxAttempts {
					return forkCLIReplayClaim(ctx, tx, arg, "replayed contents")
				}
				return forkCLIBusyClaim(ctx, tx, arg)
			}}
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	results := f.literalResults(t)
	require.Len(t, results, 2)
	for _, got := range results {
		require.Equal(t, forkclitool.ExitOK, got.ExitCode, got.Output)
	}
	require.Contains(t, results[0].Output, "replayed contents")
	require.Equal(t, []string{"read /tmp/b.txt"}, conn.recorded())
	mu.Lock()
	defer mu.Unlock()
	require.True(t, ranFirst, "the second read waited for the busy one")
}

// TestForkCLILiteralStepBillingPostHook bills a literal read whose post
// tool use hook is slow. The bash call bills only the inner run, as a
// native call does not bill its hooks.
func TestForkCLILiteralStepBillingPostHook(t *testing.T) {
	t.Parallel()
	const hookDelay = 500 * time.Millisecond
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		conn:    &forkCLIParityConn{},
		ready:   true,
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLILiteralRead)},
		respondAll: func(event forkCLIHookEvent) (int, string) {
			// The step bills on the server's real clock, so the hook
			// takes real time.
			if event.Type == agenthooks.EventPostToolUse && event.ToolName == forkCLIReadFileTool {
				<-time.After(hookDelay)
			}
			return http.StatusOK, "{}"
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	require.Equal(t, forkclitool.ExitOK, f.literalResult(t).ExitCode)
	require.Equal(t, forkCLILiteralEvents, f.toolEvents())
	// A read that bills under a millisecond records no usage row.
	usage := f.batchUsage(t)
	require.LessOrEqual(t, len(usage), 1)
	for _, got := range usage {
		require.Equal(t, 1, got.BilledCalls)
		require.Less(t, got.BilledMs, hookDelay.Milliseconds())
	}
}
